//! 串口线程入口与轮询调度。
//!
//! 负责启动串口通信线程，以及主/备机模式的轮询逻辑。
//!
//! 使用 `tokio::task::spawn_blocking` 在主运行时的阻塞线程池中
//! 运行同步串口 I/O，通过 `Handle` 桥接异步操作。

use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::mpsc::{Receiver, Sender};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use bounded_vec_deque::BoundedVecDeque;
use log::{debug, error, info, warn};
use tokio::task::JoinHandle;
use tokio_util::sync::CancellationToken;

use super::manager::{QueuedCommand, SerialConfig, SerialManager};
use super::port_config::SerialPortConfig;
use crate::broadcast::Broadcaster;
use crate::config;
use crate::config::RunLocation;
use crate::model::{
    get_sum, Command, CommandAckStatus, CommandAckUpdate, CommandType, SendData, SystemState,
};
use crate::protocol::{cmd, threshold};
use crate::runtime_cache::LatestStatusCache;

const WORKER_HEARTBEAT_INTERVAL: Duration = Duration::from_secs(30);
const MAX_COMMANDS_PER_CYCLE: usize = 1024;
const MAX_QUEUED_COMMANDS_PER_PORT: usize = 64;
const SLOW_RECEIVE_LOG_THRESHOLD: Duration = Duration::from_secs(2);
const CANCEL_SLEEP_SLICE: Duration = Duration::from_millis(20);

/// 分片休眠并在每个片段检查取消信号，避免优雅退出被长时间 `sleep` 阻塞。
pub(super) fn sleep_with_cancel(duration: Duration, cancel: &CancellationToken) -> bool {
    if cancel.is_cancelled() {
        return true;
    }
    if duration.is_zero() {
        return false;
    }
    let deadline = Instant::now() + duration;
    loop {
        if cancel.is_cancelled() {
            return true;
        }
        let remaining = deadline.saturating_duration_since(Instant::now());
        if remaining.is_zero() {
            return false;
        }
        std::thread::sleep(remaining.min(CANCEL_SLEEP_SLICE));
    }
}

enum CycleResult {
    Idle,
    QuerySent(SendData),
    PassiveReceive,
    CommandHandled,
}

// ============================================================
//  串口线程入口
// ============================================================

/// 启动串口通信工作线程。
///
/// 使用 `tokio::task::spawn_blocking` 在主运行时的阻塞线程池中运行，
/// 无需创建独立的 tokio `Runtime`。
#[allow(clippy::too_many_arguments)]
pub fn spawn_serial_worker(
    broadcaster: Broadcaster,
    serial_config: SerialConfig,
    port_config: SerialPortConfig,
    rx: Receiver<Command>,
    ack_status_tx: Sender<CommandAckUpdate>,
    software_config: config::Config,
    system_state: SystemState,
    system_record: Arc<Mutex<BoundedVecDeque<String>>>,
    latest_status_cache: LatestStatusCache,
    cancel: CancellationToken,
) -> JoinHandle<()> {
    tokio::task::spawn_blocking(move || {
        let port_name = serial_config.port_name.clone();
        let poll_interval = Duration::from_millis(software_config.settings.poll_interval_ms);
        let command_retry_count = software_config.settings.command_retry_count.max(1);
        let run_on = software_config.server.run_on.clone();
        let current_run = software_config.server.current_run.clone();
        let mut manager = SerialManager::new(
            serial_config,
            port_config,
            broadcaster,
            latest_status_cache,
            run_on,
            current_run,
            system_record,
            &cancel,
        );
        if cancel.is_cancelled() {
            info!(
                "串口 {} worker 启动等待期间收到取消信号，立即退出",
                port_name
            );
            return;
        }

        info!(
            "串口 {} worker 已启动，当前角色: {:?}，设备数: {}，端口启用: {}",
            port_name,
            manager.current_run,
            manager.port_config.devices.len(),
            manager.port_config.status
        );

        let mut restart_count = 0u32;
        loop {
            let result = catch_unwind(AssertUnwindSafe(|| {
                run_worker_loop(
                    &mut manager,
                    &port_name,
                    &rx,
                    &ack_status_tx,
                    &system_state,
                    &cancel,
                    poll_interval,
                    command_retry_count,
                );
            }));

            match result {
                Ok(()) => break,
                Err(payload) => {
                    restart_count = restart_count.saturating_add(1);
                    let panic_text = panic_payload_text(payload.as_ref());
                    error!(
                        "[串口worker异常] port={} restart_count={} panic={:?} action=publish_all_offline_restart_worker",
                        port_name, restart_count, panic_text,
                    );
                    manager.log_record(format!(
                        "串口 worker 异常: restart_count={} panic={:?} action=publish_all_offline_restart_worker",
                        restart_count, panic_text
                    ));
                    manager.prepare_worker_restart();
                    reject_queued_commands(&mut manager, None, &ack_status_tx, "worker_panic");
                    if sleep_with_cancel(Duration::from_secs(1), &cancel) {
                        break;
                    }
                    manager.reconnect();
                    info!(
                        "[串口worker重启] port={} restart_count={} action=resume_polling",
                        port_name, restart_count
                    );
                }
            }
        }
    })
}

#[allow(clippy::too_many_arguments)]
fn run_worker_loop(
    manager: &mut SerialManager,
    port_name: &str,
    rx: &Receiver<Command>,
    ack_status_tx: &Sender<CommandAckUpdate>,
    system_state: &SystemState,
    cancel: &CancellationToken,
    poll_interval: Duration,
    command_retry_count: u32,
) {
    let mut last_idle_log: Option<Instant> = None;
    let mut last_heartbeat_log: Option<Instant> = None;

    loop {
        log_worker_heartbeat(manager, port_name, &mut last_heartbeat_log);

        if cancel.is_cancelled() {
            info!("串口 {} worker 收到取消信号，退出", port_name);
            return;
        }

        process_incoming_commands(manager, rx, system_state, ack_status_tx);

        if !manager.port_config.status {
            log_idle_reason(
                port_name,
                &mut last_idle_log,
                "端口被上层设置为禁用，暂停轮询发送",
            );
            if sleep_with_cancel(Duration::from_millis(100), cancel) {
                info!("串口 {} worker 收到取消信号，退出", port_name);
                return;
            }
            continue;
        }

        if manager.port_config.devices.is_empty() {
            log_idle_reason(port_name, &mut last_idle_log, "没有设备配置，暂停轮询发送");
            if sleep_with_cancel(Duration::from_millis(100), cancel) {
                info!("串口 {} worker 收到取消信号，退出", port_name);
                return;
            }
            continue;
        }

        let cycle_result = match manager.current_run {
            RunLocation::Primary => {
                run_primary_cycle(manager, ack_status_tx, command_retry_count, cancel)
            }
            RunLocation::Secondary => {
                run_secondary_cycle(manager, ack_status_tx, command_retry_count, cancel)
            }
        };

        if manager.current_run == RunLocation::Secondary {
            log_idle_reason(
                port_name,
                &mut last_idle_log,
                "当前是备机监听模式，不主动轮询发送",
            );
        } else if matches!(&cycle_result, CycleResult::Idle) {
            log_idle_reason(
                port_name,
                &mut last_idle_log,
                "本轮没有发送命令，通常是设备禁用或超时跳过窗口",
            );
        }

        match cycle_result {
            CycleResult::QuerySent(query) => {
                let device_id = manager
                    .port_config
                    .devices
                    .get(manager.index)
                    .map(|d| d.config.device_id)
                    .unwrap_or_default();
                debug!(
                    "串口 {} 进入查询接收: role={:?}, index={}, device_id={}",
                    port_name, manager.current_run, manager.index, device_id
                );
                let receive_started = Instant::now();
                manager.receive_query_with_retry(query);
                let elapsed = receive_started.elapsed();
                if elapsed >= SLOW_RECEIVE_LOG_THRESHOLD {
                    debug!(
                        "串口 {} 查询收发耗时 {:?}，可能包含一次读取超时和补发",
                        port_name, elapsed
                    );
                }
            }
            CycleResult::PassiveReceive => {
                debug!(
                    "串口 {} 进入备机监听接收: role={:?}",
                    port_name, manager.current_run
                );
                let receive_started = Instant::now();
                manager.receive_data();
                let elapsed = receive_started.elapsed();
                if elapsed >= SLOW_RECEIVE_LOG_THRESHOLD {
                    warn!(
                        "串口 {} 接收耗时 {:?}，可能存在串口 read 阻塞或设备响应异常",
                        port_name, elapsed
                    );
                }
            }
            CycleResult::Idle | CycleResult::CommandHandled => {}
        }

        // 主机模式：轮询下一个设备；备机模式：index 由 extract_frame 从转发头解析。
        if manager.current_run == RunLocation::Primary {
            manager.index = (manager.index + 1) % manager.port_config.devices.len();
        }
        if sleep_with_cancel(poll_interval, cancel) {
            info!("串口 {} worker 收到取消信号，退出", port_name);
            return;
        }
    }
}

fn panic_payload_text(payload: &(dyn std::any::Any + Send)) -> String {
    if let Some(message) = payload.downcast_ref::<&str>() {
        (*message).to_string()
    } else if let Some(message) = payload.downcast_ref::<String>() {
        message.clone()
    } else {
        "non-string panic payload".to_string()
    }
}

fn should_emit_periodic_log(last_log: Option<Instant>, now: Instant, interval: Duration) -> bool {
    last_log.is_none_or(|last| now.saturating_duration_since(last) >= interval)
}

fn log_idle_reason(port_name: &str, last_log: &mut Option<Instant>, reason: &str) {
    let now = Instant::now();
    if should_emit_periodic_log(*last_log, now, WORKER_HEARTBEAT_INTERVAL) {
        debug!("串口 {} worker 正常运行但未发送: {}", port_name, reason);
        *last_log = Some(now);
    }
}

fn log_worker_heartbeat(manager: &SerialManager, port_name: &str, last_log: &mut Option<Instant>) {
    let now = Instant::now();
    if !should_emit_periodic_log(*last_log, now, WORKER_HEARTBEAT_INTERVAL) {
        return;
    }

    let device = manager.port_config.devices.get(manager.index);
    let device_id = device.map(|d| d.config.device_id).unwrap_or_default();
    let timeout_count = manager
        .device_states
        .get(manager.index)
        .map(|s| s.timeout_count)
        .unwrap_or_default();
    let queued_commands = manager
        .command_queue
        .lock()
        .map(|q| q.len())
        .unwrap_or_default();

    debug!(
        "串口 {} worker 心跳: role={:?}, port_enabled={}, index={}, device_id={}, timeout_count={}, queued_commands={}",
        port_name,
        manager.current_run,
        manager.port_config.status,
        manager.index,
        device_id,
        timeout_count,
        queued_commands
    );
    *last_log = Some(now);
}

/// 处理接收通道中的所有待处理命令。
fn process_incoming_commands(
    manager: &mut SerialManager,
    rx: &Receiver<Command>,
    system_state: &SystemState,
    ack_status_tx: &Sender<CommandAckUpdate>,
) {
    let mut processed = 0usize;
    while processed < MAX_COMMANDS_PER_CYCLE {
        let cmd = match rx.try_recv() {
            Ok(cmd) => cmd,
            Err(_) => return,
        };
        processed += 1;
        let Command {
            command,
            ack_id,
            expires_at,
            ..
        } = cmd;
        match command {
            CommandType::SendData(data) => {
                enqueue_or_reject_command(manager, data, false, ack_id, expires_at, ack_status_tx);
            }
            CommandType::SendDataWithAck(data) => {
                enqueue_or_reject_command(manager, data, true, ack_id, expires_at, ack_status_tx);
            }
            CommandType::PortStatus(status) => {
                let previous = manager.port_config.status;
                manager.port_config.status = status.device_status;
                if previous != status.device_status {
                    if status.device_status {
                        manager.on_port_enabled();
                        info!(
                            "[串口已启用] port={} action=wait_for_valid_device_frames",
                            manager.serial_config.port_name
                        );
                        manager.log_record(
                            "串口已启用: action=wait_for_valid_device_frames".to_string(),
                        );
                    } else {
                        manager.publish_port_disabled();
                        reject_queued_commands(manager, None, ack_status_tx, "port_disabled");
                    }
                }
                if let Err(e) = system_state
                    .set_port_status(&manager.port_config.port_number, status.device_status)
                {
                    error!("设置端口状态失败: {}", e);
                }
            }
            CommandType::DeviceSetting(setting) => {
                let matching_indexes: Vec<usize> = manager
                    .port_config
                    .devices
                    .iter()
                    .enumerate()
                    .filter_map(|(index, dev)| {
                        (dev.config.device_id == setting.device_id).then_some(index)
                    })
                    .collect();
                for index in matching_indexes {
                    let previous = manager.device_states[index].is_enabled;
                    manager.device_states[index].is_enabled = setting.device_status;
                    if previous != setting.device_status {
                        if setting.device_status {
                            manager.on_device_enabled(index);
                            info!(
                                "[串口设备已启用] port={} device_id={} index={} action=wait_for_valid_frame",
                                manager.serial_config.port_name,
                                setting.device_id,
                                index,
                            );
                            manager.log_record(format!(
                                "串口设备已启用: device_id={} index={} action=wait_for_valid_frame",
                                setting.device_id, index
                            ));
                        } else {
                            manager.publish_device_disabled(index);
                        }
                    }
                }
                if !setting.device_status {
                    reject_queued_commands(
                        manager,
                        Some(u32::from(setting.device_id)),
                        ack_status_tx,
                        "device_disabled",
                    );
                }
                if let Err(e) = system_state.set_device_status(
                    &manager.port_config.port_number,
                    setting.device_id,
                    setting.device_status,
                ) {
                    error!("设置设备状态失败: {}", e);
                }
            }
        }
    }

    warn!(
        "串口 {} 单轮处理命令达到上限 {}，本轮先进入轮询，剩余命令下轮继续处理",
        manager.serial_config.port_name, MAX_COMMANDS_PER_CYCLE
    );
}

fn enqueue_or_reject_command(
    manager: &mut SerialManager,
    data: SendData,
    report_ack: bool,
    ack_id: Option<u64>,
    expires_at: Option<Instant>,
    ack_status_tx: &Sender<CommandAckUpdate>,
) {
    let configured_device_disabled = manager
        .port_config
        .devices
        .iter()
        .position(|device| u32::from(device.config.device_id) == data.device_id)
        .is_some_and(|index| !manager.device_states[index].is_enabled);
    let reject_reason = if !manager.port_config.status {
        Some("port_disabled")
    } else if configured_device_disabled {
        Some("device_disabled")
    } else {
        None
    };

    if let Some(reason) = reject_reason {
        warn!(
            "[串口命令拒绝] port={} device_id={} reason={} report_ack={} action=drop_command",
            manager.serial_config.port_name, data.device_id, reason, report_ack,
        );
        if report_ack {
            send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Failed);
        }
        return;
    }

    let queue_full = {
        let mut queue = manager.command_queue.lock().unwrap_or_else(|e| {
            warn!("命令队列锁中毒，恢复: {}", e);
            e.into_inner()
        });
        if queue.len() >= MAX_QUEUED_COMMANDS_PER_PORT {
            true
        } else {
            queue.push_back(QueuedCommand {
                data: data.clone(),
                report_ack,
                ack_id,
                expires_at,
            });
            false
        }
    };
    if queue_full {
        warn!(
            "[串口命令拒绝] port={} device_id={} reason=queue_full limit={} report_ack={} action=drop_command",
            manager.serial_config.port_name,
            data.device_id,
            MAX_QUEUED_COMMANDS_PER_PORT,
            report_ack,
        );
        if report_ack {
            send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Failed);
        }
    }
}

/// 丢弃因端口或设备被禁用而不再允许执行的命令，并立即结束其 ACK 等待状态。
fn reject_queued_commands(
    manager: &mut SerialManager,
    target_device_id: Option<u32>,
    ack_status_tx: &Sender<CommandAckUpdate>,
    reason: &str,
) {
    let rejected = {
        let mut queue = manager.command_queue.lock().unwrap_or_else(|e| {
            warn!("命令队列锁中毒，恢复: {}", e);
            e.into_inner()
        });
        let mut retained = std::collections::VecDeque::with_capacity(queue.len());
        let mut rejected = Vec::new();
        while let Some(command) = queue.pop_front() {
            if target_device_id.is_none_or(|device_id| command.data.device_id == device_id) {
                rejected.push(command);
            } else {
                retained.push_back(command);
            }
        }
        *queue = retained;
        rejected
    };

    if rejected.is_empty() {
        return;
    }
    warn!(
        "[串口命令队列清理] port={} reason={} target_device_id={:?} dropped={} action=fail_pending_ack",
        manager.serial_config.port_name,
        reason,
        target_device_id,
        rejected.len(),
    );
    for command in rejected {
        if command.report_ack {
            send_ack_status(
                manager,
                ack_status_tx,
                command.ack_id,
                CommandAckStatus::Failed,
            );
        }
    }
}

/// 主机模式的一次轮询周期。
///
/// 返回本轮的接收动作，查询成功发送时保留原始帧用于可能的一次补发。
fn run_primary_cycle(
    manager: &mut SerialManager,
    ack_status_tx: &Sender<CommandAckUpdate>,
    command_retry_count: u32,
    cancel: &CancellationToken,
) -> CycleResult {
    let mut queue = manager.command_queue.lock().unwrap_or_else(|e| {
        warn!("命令队列锁中毒，恢复: {}", e);
        e.into_inner()
    });
    if let Some(cmd) = queue.pop_front() {
        drop(queue);
        execute_queued_command(manager, cmd, ack_status_tx, command_retry_count, cancel);
        return CycleResult::CommandHandled;
    }
    drop(queue);

    if manager.port_config.devices.is_empty() {
        return CycleResult::Idle;
    }

    let idx = manager.index;

    // 设备超时过多时跳过若干轮
    if manager.device_states[idx].timeout_count > threshold::DEVICE_TIMEOUT_SKIP {
        if manager.device_states[idx].current_round > threshold::DEVICE_SKIP_ROUNDS {
            manager.device_states[idx].current_round = 0;
        } else {
            manager.device_states[idx].current_round += 1;
            let _ = sleep_with_cancel(Duration::from_millis(10), cancel);
            return CycleResult::Idle;
        }
    }

    if !manager.device_states[idx].is_enabled {
        let _ = sleep_with_cancel(Duration::from_millis(20), cancel);
        return CycleResult::Idle;
    }

    // 构造轮询查询命令
    let dev = &manager.port_config.devices[idx];
    let device_id = dev.config.device_id;
    let data_len = dev.config.data_len;
    let mut frame = vec![
        device_id,
        cmd::READ_STATUS,
        cmd::READ_SUBCMD,
        cmd::STATUS_PAGE,
        cmd::STATUS_OFFSET,
        data_len,
    ];
    frame.push(get_sum(&frame));

    debug!(
        "串口 {} 准备发送轮询: index={}, device_id={}, data_len={}",
        manager.serial_config.port_name, idx, device_id, data_len
    );

    let query = SendData {
        device_id: u32::from(device_id),
        command: frame,
    };
    manager.prepare_automatic_query(device_id, idx);
    let sent = manager.send_command(query.clone());

    debug!(
        "串口 {} 轮询发送完成: index={}, device_id={}, success={}",
        manager.serial_config.port_name, idx, device_id, sent
    );

    if sent {
        CycleResult::QuerySent(query)
    } else {
        CycleResult::Idle
    }
}

/// 备机模式的一次轮询周期。
///
/// 备机始终被动监听主机转发帧，不使用自动查询补发。
fn run_secondary_cycle(
    manager: &mut SerialManager,
    ack_status_tx: &Sender<CommandAckUpdate>,
    command_retry_count: u32,
    cancel: &CancellationToken,
) -> CycleResult {
    let mut queue = manager.command_queue.lock().unwrap_or_else(|e| {
        warn!("命令队列锁中毒，恢复: {}", e);
        e.into_inner()
    });
    if let Some(cmd) = queue.pop_front() {
        drop(queue);
        let report_ack = cmd.report_ack;
        if report_ack {
            // 下发需要 ACK 的命令前会清空 RX；先把 rx_pending 中已经完整的转发帧消费掉，
            // 避免备机多帧粘包场景下无故丢失已收到的状态数据。
            manager.drain_buffered_forwarded_frames();
        }
        execute_queued_command(manager, cmd, ack_status_tx, command_retry_count, cancel);
        if report_ack {
            return CycleResult::CommandHandled;
        }
    }
    // 备机始终需要监听转发数据
    CycleResult::PassiveReceive
}

fn execute_queued_command(
    manager: &mut SerialManager,
    command: QueuedCommand,
    ack_status_tx: &Sender<CommandAckUpdate>,
    command_retry_count: u32,
    cancel: &CancellationToken,
) -> bool {
    if cancel.is_cancelled() {
        if command.report_ack {
            send_ack_status(
                manager,
                ack_status_tx,
                command.ack_id,
                CommandAckStatus::Failed,
            );
        }
        return false;
    }

    if command
        .expires_at
        .is_some_and(|deadline| Instant::now() >= deadline)
    {
        warn!(
            "[串口命令过期] port={} device_id={} ack_id={:?} action=drop_without_sending",
            manager.serial_config.port_name, command.data.device_id, command.ack_id,
        );
        if command.report_ack {
            send_ack_status(
                manager,
                ack_status_tx,
                command.ack_id,
                CommandAckStatus::Failed,
            );
        }
        return false;
    }

    if !command.report_ack {
        return manager.send_command(command.data);
    }

    execute_command_with_ack(
        manager,
        command.data,
        command.ack_id,
        command.expires_at,
        ack_status_tx,
        command_retry_count,
        cancel,
    )
}

fn execute_command_with_ack(
    manager: &mut SerialManager,
    command: SendData,
    ack_id: Option<u64>,
    expires_at: Option<Instant>,
    ack_status_tx: &Sender<CommandAckUpdate>,
    command_retry_count: u32,
    cancel: &CancellationToken,
) -> bool {
    let attempts = command_retry_count.max(1);
    for attempt in 1..=attempts {
        if cancel.is_cancelled() {
            warn!(
                "[串口命令取消] port={} device_id={} ack_id={:?} attempt={} action=stop_retrying",
                manager.serial_config.port_name, command.device_id, ack_id, attempt,
            );
            send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Failed);
            return false;
        }
        if expires_at.is_some_and(|deadline| Instant::now() >= deadline) {
            warn!(
                "[串口命令过期] port={} device_id={} ack_id={:?} attempt={} action=stop_retrying",
                manager.serial_config.port_name, command.device_id, ack_id, attempt,
            );
            send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Failed);
            return false;
        }
        debug!(
            "串口 {} 下发命令 ACK 尝试 {}/{}",
            manager.serial_config.port_name, attempt, attempts
        );
        manager.prepare_command_ack_send(command.device_id, ack_id, attempt);
        if expires_at.is_some_and(|deadline| Instant::now() >= deadline) {
            warn!(
                "[串口命令过期] port={} device_id={} ack_id={:?} attempt={} action=stop_before_send",
                manager.serial_config.port_name, command.device_id, ack_id, attempt,
            );
            send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Failed);
            return false;
        }
        if !manager.send_command(command.clone()) {
            send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Failed);
            return false;
        }

        send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Waiting);
        if manager.receive_command_ack(expires_at) {
            send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Received);
            return true;
        }
        if cancel.is_cancelled() {
            warn!(
                "[串口命令取消] port={} device_id={} ack_id={:?} attempt={} action=stop_retrying",
                manager.serial_config.port_name, command.device_id, ack_id, attempt,
            );
            send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Failed);
            return false;
        }
    }

    send_ack_status(manager, ack_status_tx, ack_id, CommandAckStatus::Failed);
    false
}

fn send_ack_status(
    manager: &SerialManager,
    ack_status_tx: &Sender<CommandAckUpdate>,
    ack_id: Option<u64>,
    status: CommandAckStatus,
) {
    match status {
        CommandAckStatus::Received => info!(
            "[串口命令结果] port={} ack_id={:?} result=ack_received",
            manager.serial_config.port_name, ack_id,
        ),
        CommandAckStatus::Failed => warn!(
            "[串口命令结果] port={} ack_id={:?} result=failed",
            manager.serial_config.port_name, ack_id,
        ),
        CommandAckStatus::Waiting => {}
    }
    if let Err(e) = ack_status_tx.send(CommandAckUpdate {
        com: manager.port_config.port_number.clone(),
        ack_id,
        status,
    }) {
        warn!(
            "串口 {} 命令 ACK 状态回写通道发送失败: {:?}",
            manager.serial_config.port_name, e
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::VecDeque;
    use std::io::{self, Read, Write};
    use std::sync::mpsc;

    use serialport::{ClearBuffer, DataBits, FlowControl, Parity, SerialPort, StopBits};

    struct ClearingAckPortState {
        rx_queue: VecDeque<u8>,
        post_write_replies: VecDeque<Vec<u8>>,
        input_clears: usize,
        writes: usize,
        timeout: Duration,
        timeout_sleep: Duration,
    }

    struct ClearingAckPort {
        state: Arc<Mutex<ClearingAckPortState>>,
    }

    impl ClearingAckPort {
        fn new(
            initial_stale_rx: Vec<u8>,
            post_write_replies: Vec<Vec<u8>>,
        ) -> (Self, Arc<Mutex<ClearingAckPortState>>) {
            let state = Arc::new(Mutex::new(ClearingAckPortState {
                rx_queue: initial_stale_rx.into(),
                post_write_replies: post_write_replies.into(),
                input_clears: 0,
                writes: 0,
                timeout: Duration::from_millis(20),
                timeout_sleep: Duration::ZERO,
            }));
            (
                Self {
                    state: state.clone(),
                },
                state,
            )
        }
    }

    impl Read for ClearingAckPort {
        fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
            let mut state = self.state.lock().unwrap();
            if state.rx_queue.is_empty() {
                let sleep_for = state.timeout_sleep.min(state.timeout);
                drop(state);
                if !sleep_for.is_zero() {
                    std::thread::sleep(sleep_for);
                }
                return Err(io::Error::new(io::ErrorKind::TimedOut, "no ack reply"));
            }
            let count = state.rx_queue.len().min(buf.len());
            for slot in buf.iter_mut().take(count) {
                *slot = state.rx_queue.pop_front().unwrap();
            }
            Ok(count)
        }
    }

    impl Write for ClearingAckPort {
        fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
            let mut state = self.state.lock().unwrap();
            state.writes += 1;
            if let Some(reply) = state.post_write_replies.pop_front() {
                state.rx_queue.extend(reply);
            }
            Ok(buf.len())
        }

        fn flush(&mut self) -> io::Result<()> {
            Ok(())
        }
    }

    impl SerialPort for ClearingAckPort {
        fn name(&self) -> Option<String> {
            Some("clearing-ack-port".to_string())
        }

        fn baud_rate(&self) -> serialport::Result<u32> {
            Ok(9_600)
        }

        fn data_bits(&self) -> serialport::Result<DataBits> {
            Ok(DataBits::Eight)
        }

        fn flow_control(&self) -> serialport::Result<FlowControl> {
            Ok(FlowControl::None)
        }

        fn parity(&self) -> serialport::Result<Parity> {
            Ok(Parity::None)
        }

        fn stop_bits(&self) -> serialport::Result<StopBits> {
            Ok(StopBits::One)
        }

        fn timeout(&self) -> Duration {
            self.state.lock().unwrap().timeout
        }

        fn set_baud_rate(&mut self, _baud_rate: u32) -> serialport::Result<()> {
            Ok(())
        }

        fn set_data_bits(&mut self, _data_bits: DataBits) -> serialport::Result<()> {
            Ok(())
        }

        fn set_flow_control(&mut self, _flow_control: FlowControl) -> serialport::Result<()> {
            Ok(())
        }

        fn set_parity(&mut self, _parity: Parity) -> serialport::Result<()> {
            Ok(())
        }

        fn set_stop_bits(&mut self, _stop_bits: StopBits) -> serialport::Result<()> {
            Ok(())
        }

        fn set_timeout(&mut self, timeout: Duration) -> serialport::Result<()> {
            self.state.lock().unwrap().timeout = timeout;
            Ok(())
        }

        fn write_request_to_send(&mut self, _level: bool) -> serialport::Result<()> {
            Ok(())
        }

        fn write_data_terminal_ready(&mut self, _level: bool) -> serialport::Result<()> {
            Ok(())
        }

        fn read_clear_to_send(&mut self) -> serialport::Result<bool> {
            Ok(false)
        }

        fn read_data_set_ready(&mut self) -> serialport::Result<bool> {
            Ok(false)
        }

        fn read_ring_indicator(&mut self) -> serialport::Result<bool> {
            Ok(false)
        }

        fn read_carrier_detect(&mut self) -> serialport::Result<bool> {
            Ok(false)
        }

        fn bytes_to_read(&self) -> serialport::Result<u32> {
            Ok(self.state.lock().unwrap().rx_queue.len() as u32)
        }

        fn bytes_to_write(&self) -> serialport::Result<u32> {
            Ok(0)
        }

        fn clear(&self, buffer_to_clear: ClearBuffer) -> serialport::Result<()> {
            if matches!(buffer_to_clear, ClearBuffer::Input | ClearBuffer::All) {
                let mut state = self.state.lock().unwrap();
                state.input_clears += 1;
                state.rx_queue.clear();
            }
            Ok(())
        }

        fn try_clone(&self) -> serialport::Result<Box<dyn SerialPort>> {
            Err(serialport::Error::new(
                serialport::ErrorKind::Unknown,
                "mock cannot be cloned",
            ))
        }

        fn set_break(&self) -> serialport::Result<()> {
            Ok(())
        }

        fn clear_break(&self) -> serialport::Result<()> {
            Ok(())
        }
    }

    #[test]
    fn periodic_log_fires_immediately_when_never_logged_without_instant_subtraction() {
        let now = Instant::now();
        assert!(should_emit_periodic_log(
            None,
            now,
            WORKER_HEARTBEAT_INTERVAL
        ));
        assert!(!should_emit_periodic_log(
            Some(now),
            now,
            WORKER_HEARTBEAT_INTERVAL
        ));
        assert!(!should_emit_periodic_log(
            Some(now),
            now + WORKER_HEARTBEAT_INTERVAL - Duration::from_millis(1),
            WORKER_HEARTBEAT_INTERVAL
        ));
        assert!(should_emit_periodic_log(
            Some(now),
            now + WORKER_HEARTBEAT_INTERVAL,
            WORKER_HEARTBEAT_INTERVAL
        ));
    }

    #[test]
    fn stale_ack_in_rx_buffer_before_command_send_does_not_trigger_false_positive_ack() {
        let mut manager = SerialManager::new_for_test(RunLocation::Primary, RunLocation::Primary);
        manager.serial_config.read_timeout = Duration::from_millis(20);
        manager.rx_pending = vec![0x00, 0x50, 0x50];
        let (port, state) = ClearingAckPort::new(vec![0x00, 0x50, 0x50], vec![]);
        manager.port = Some(Box::new(port));

        let (ack_tx, ack_rx) = mpsc::channel();
        let command = SendData {
            device_id: 1,
            command: vec![0x01, 0x02, 0x03],
        };

        let cancel = CancellationToken::new();
        let ok =
            execute_command_with_ack(&mut manager, command, Some(77), None, &ack_tx, 2, &cancel);

        assert!(!ok, "历史残留的 00 50 50 绝不能触发误判 ACK");
        assert!(manager.rx_pending.is_empty());
        let state = state.lock().unwrap();
        assert_eq!(
            state.input_clears, 2,
            "首次下发和每次重试前都应清理输入缓冲"
        );
        assert_eq!(state.writes, 2);
        drop(state);

        let statuses: Vec<CommandAckStatus> = std::iter::from_fn(|| ack_rx.try_recv().ok())
            .map(|u| u.status)
            .collect();
        assert_eq!(
            statuses,
            vec![
                CommandAckStatus::Waiting,
                CommandAckStatus::Waiting,
                CommandAckStatus::Failed,
            ]
        );
    }

    #[test]
    fn retry_clears_stale_rx_and_accepts_fresh_ack_after_resend() {
        let mut manager = SerialManager::new_for_test(RunLocation::Primary, RunLocation::Primary);
        manager.serial_config.read_timeout = Duration::from_millis(20);
        // 首次发送前有残留 ACK；首次发送后设备无回复；第二次发送后设备回复真实 ACK。
        let (port, state) =
            ClearingAckPort::new(vec![0x00, 0x50, 0x50], vec![vec![], vec![0x00, 0x50, 0x50]]);
        manager.port = Some(Box::new(port));

        let (ack_tx, ack_rx) = mpsc::channel();
        let command = SendData {
            device_id: 1,
            command: vec![0x01, 0x02, 0x03],
        };

        let cancel = CancellationToken::new();
        let ok =
            execute_command_with_ack(&mut manager, command, Some(88), None, &ack_tx, 2, &cancel);

        assert!(ok, "第二次发送后收到的真实 ACK 应成功");
        let state = state.lock().unwrap();
        assert_eq!(state.input_clears, 2);
        assert_eq!(state.writes, 2);
        drop(state);

        let statuses: Vec<CommandAckStatus> = std::iter::from_fn(|| ack_rx.try_recv().ok())
            .map(|u| u.status)
            .collect();
        assert_eq!(
            statuses,
            vec![
                CommandAckStatus::Waiting,
                CommandAckStatus::Waiting,
                CommandAckStatus::Received,
            ]
        );
    }

    #[test]
    fn execute_command_with_ack_stops_retrying_immediately_when_cancelled() {
        let mut manager = SerialManager::new_for_test(RunLocation::Primary, RunLocation::Primary);
        manager.serial_config.read_timeout = Duration::from_millis(20);
        let (port, state) = ClearingAckPort::new(vec![], vec![]);
        manager.port = Some(Box::new(port));

        let (ack_tx, ack_rx) = mpsc::channel();
        let command = SendData {
            device_id: 1,
            command: vec![0x01, 0x02, 0x03],
        };
        let cancel = CancellationToken::new();
        cancel.cancel();

        let ok =
            execute_command_with_ack(&mut manager, command, Some(91), None, &ack_tx, 5, &cancel);

        assert!(!ok);
        let state = state.lock().unwrap();
        assert_eq!(state.writes, 0, "已取消时不应继续发送命令重试");
        drop(state);
        let statuses: Vec<CommandAckStatus> = std::iter::from_fn(|| ack_rx.try_recv().ok())
            .map(|u| u.status)
            .collect();
        assert_eq!(statuses, vec![CommandAckStatus::Failed]);
    }

    #[test]
    fn sleep_with_cancel_returns_promptly_when_cancelled() {
        let cancel = CancellationToken::new();
        let cancel_trigger = cancel.clone();
        let handle = std::thread::spawn(move || {
            std::thread::sleep(Duration::from_millis(30));
            cancel_trigger.cancel();
        });

        let started = Instant::now();
        let cancelled = sleep_with_cancel(Duration::from_secs(5), &cancel);
        handle.join().unwrap();

        assert!(cancelled);
        assert!(started.elapsed() < Duration::from_secs(1));
    }

    #[test]
    fn secondary_cycle_drains_buffered_forwarded_frame_before_ack_command_clears_rx() {
        let mut manager =
            SerialManager::new_for_test(RunLocation::Secondary, RunLocation::Secondary);
        manager.serial_config.read_timeout = Duration::from_millis(20);
        let (port, state) = ClearingAckPort::new(vec![], vec![vec![0x00, 0x50, 0x50]]);
        manager.port = Some(Box::new(port));

        // 构造一帧已完整暂存在 rx_pending 中的备机转发帧（匹配 test_device data_len=3）
        let mut header = vec![1u8, 0x08, 0x02, 0x30, 0x10, 0x03];
        header.push(get_sum(&header));
        let mut payload = vec![1u8, 0x08, 0x03, 0x11, 0x22, 0x33, 0x44];
        payload.push(get_sum(&payload));
        let mut forwarded = header;
        forwarded.extend_from_slice(&[0x00, 0x00]);
        forwarded.extend_from_slice(&payload);
        manager.rx_pending = forwarded;

        manager
            .command_queue
            .lock()
            .unwrap()
            .push_back(QueuedCommand {
                data: SendData {
                    device_id: 1,
                    command: vec![0x01, 0x02, 0x03],
                },
                report_ack: true,
                ack_id: Some(55),
                expires_at: None,
            });

        let (ack_tx, ack_rx) = mpsc::channel();
        let cancel = CancellationToken::new();
        let result = run_secondary_cycle(&mut manager, &ack_tx, 1, &cancel);
        assert!(matches!(result, CycleResult::CommandHandled));

        // 转发帧必须在 clear_rx_input 前被消费并写入 latest_status_cache
        let snapshot = manager.latest_status_cache.snapshot_statuses();
        assert_eq!(snapshot.len(), 1);
        assert_eq!(snapshot[0].device_id, 1);
        assert!(snapshot[0].device_status);
        assert_eq!(snapshot[0].raw_data, payload);

        // ACK 命令仍然正常执行并收到 ACK
        assert_eq!(state.lock().unwrap().writes, 1);
        let statuses: Vec<CommandAckStatus> = std::iter::from_fn(|| ack_rx.try_recv().ok())
            .map(|u| u.status)
            .collect();
        assert_eq!(
            statuses,
            vec![CommandAckStatus::Waiting, CommandAckStatus::Received]
        );
    }

    #[test]
    fn execute_command_with_ack_does_not_transmit_after_expiration() {
        let mut manager = SerialManager::new_for_test(RunLocation::Primary, RunLocation::Primary);
        manager.serial_config.read_timeout = Duration::from_millis(20);
        let (port, state) = ClearingAckPort::new(vec![], vec![]);
        manager.port = Some(Box::new(port));

        let (ack_tx, ack_rx) = mpsc::channel();
        let command = SendData {
            device_id: 1,
            command: vec![0x01, 0x02, 0x03],
        };
        let cancel = CancellationToken::new();
        let expired = Instant::now() - Duration::from_millis(1);

        let ok = execute_command_with_ack(
            &mut manager,
            command,
            Some(101),
            Some(expired),
            &ack_tx,
            3,
            &cancel,
        );

        assert!(!ok);
        assert_eq!(
            state.lock().unwrap().writes,
            0,
            "已过期命令绝不能发送硬件帧"
        );
        let statuses: Vec<CommandAckStatus> = std::iter::from_fn(|| ack_rx.try_recv().ok())
            .map(|u| u.status)
            .collect();
        assert_eq!(statuses, vec![CommandAckStatus::Failed]);
    }

    #[test]
    fn execute_command_with_ack_stops_before_second_retry_when_deadline_elapses() {
        let mut manager = SerialManager::new_for_test(RunLocation::Primary, RunLocation::Primary);
        manager.serial_config.read_timeout = Duration::from_secs(2);
        let (port, state) = ClearingAckPort::new(vec![], vec![]);
        state.lock().unwrap().timeout_sleep = Duration::from_millis(50);
        manager.port = Some(Box::new(port));

        let (ack_tx, ack_rx) = mpsc::channel();
        let command = SendData {
            device_id: 1,
            command: vec![0x01, 0x02, 0x03],
        };
        let cancel = CancellationToken::new();
        let expires_at = Instant::now() + Duration::from_millis(40);

        let started = Instant::now();
        let ok = execute_command_with_ack(
            &mut manager,
            command,
            Some(102),
            Some(expires_at),
            &ack_tx,
            3,
            &cancel,
        );

        assert!(!ok);
        assert!(started.elapsed() < Duration::from_millis(400));
        assert_eq!(
            state.lock().unwrap().writes,
            1,
            "首轮等待受 expires_at 截断后已过期，绝不能继续发送第 2 轮硬件帧"
        );
        let statuses: Vec<CommandAckStatus> = std::iter::from_fn(|| ack_rx.try_recv().ok())
            .map(|u| u.status)
            .collect();
        assert_eq!(
            statuses,
            vec![CommandAckStatus::Waiting, CommandAckStatus::Failed]
        );
    }

    #[test]
    fn enqueue_or_reject_command_enforces_per_port_queue_bound() {
        let mut manager = SerialManager::new_for_test(RunLocation::Primary, RunLocation::Primary);
        let (ack_tx, ack_rx) = mpsc::channel();

        for i in 0..MAX_QUEUED_COMMANDS_PER_PORT {
            enqueue_or_reject_command(
                &mut manager,
                SendData {
                    device_id: 1,
                    command: vec![0x01, 0x02, (i & 0xFF) as u8],
                },
                false,
                None,
                None,
                &ack_tx,
            );
        }
        assert_eq!(
            manager.command_queue.lock().unwrap().len(),
            MAX_QUEUED_COMMANDS_PER_PORT
        );

        // 超出上限的新 ACK 命令应被拒绝并立即回报 Failed
        enqueue_or_reject_command(
            &mut manager,
            SendData {
                device_id: 1,
                command: vec![0x01, 0x02, 0x03],
            },
            true,
            Some(999),
            None,
            &ack_tx,
        );
        assert_eq!(
            manager.command_queue.lock().unwrap().len(),
            MAX_QUEUED_COMMANDS_PER_PORT
        );
        let update = ack_rx.try_recv().expect("队列满时应立即回报 Failed");
        assert_eq!(update.ack_id, Some(999));
        assert_eq!(update.status, CommandAckStatus::Failed);
    }
}
