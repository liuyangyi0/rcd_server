//! 串口通信管理器。
//!
//! 负责串口的打开、重连、数据收发、协议解析以及将解析结果分发给上层订阅者。
//!
//! 串口 I/O 是同步阻塞操作，运行在 `tokio::task::spawn_blocking` 线程池中。
//! 需要执行异步操作（广播、日志、延时）时，通过持有的 `tokio::runtime::Handle`
//! 调用 `block_on` 桥接到主运行时。

use std::collections::VecDeque;
use std::io::{self, ErrorKind};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use bounded_vec_deque::BoundedVecDeque;
use chrono::{DateTime, Local};
use log::{error, info, warn};
use serialport::{ClearBuffer, DataBits, Parity, SerialPort, StopBits};
use tokio_util::sync::CancellationToken;

use super::port_config::{zero_values_for_records, SerialPortConfig};
use crate::broadcast::Broadcaster;
use crate::config::RunLocation;
use crate::logging;
use crate::model::{DeviceStatus, SendData};
use crate::protocol::{self, threshold};
use crate::runtime_cache::LatestStatusCache;

/// 自定义下行命令帧的最大允许字节数（含末尾 1 字节校验和）。
pub const MAX_CUSTOM_COMMAND_LEN: usize = 512;

const COMMAND_ACK_BYTES: [u8; 3] = [0x00, 0x50, 0x50];
const FORWARD_HEADER_LEN: usize = 7;
const FORWARD_SEPARATOR_LEN: usize = 2;
const FORWARD_PREFIX_LEN: usize = FORWARD_HEADER_LEN + FORWARD_SEPARATOR_LEN;
// 协议帧总长为 Len + 地址、命令、长度、状态和校验共 5 个固定字节。
const RESPONSE_FRAME_OVERHEAD: usize = 5;
// 部分历史配置把 data_len 写成实际状态区长度（协议 Len + 1）。
const RESPONSE_FRAME_OVERHEAD_WITH_STATUS_LEN: usize = 4;
const FORWARD_PREFIX_GRACE: Duration = Duration::from_millis(5);
const FAILURE_LOG_SUMMARY_INTERVAL: Duration = Duration::from_secs(60);
const BAD_FRAME_LOG_MAX_BYTES: usize = 64;
const TRANSMIT_SETTLE_MARGIN: Duration = Duration::from_millis(25);
const MAX_TRANSMIT_TIMEOUT: Duration = Duration::from_secs(5);
const SECONDARY_STALE_SCAN_CYCLES: u32 = 2;
const SECONDARY_PER_DEVICE_POLL_OVERHEAD: Duration = Duration::from_millis(50);
const SECONDARY_MAX_STALE_THRESHOLD: Duration = Duration::from_secs(60);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum DeviceFailureKind {
    ReadTimeout,
    BadFrame,
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum QueryFailure {
    ReadTimeout,
    BadFrame { reason: String, frame: Vec<u8> },
}

impl QueryFailure {
    fn kind(&self) -> DeviceFailureKind {
        match self {
            Self::ReadTimeout => DeviceFailureKind::ReadTimeout,
            Self::BadFrame { .. } => DeviceFailureKind::BadFrame,
        }
    }

    fn cause_name(&self) -> &'static str {
        device_failure_kind_name(self.kind())
    }

    fn reason(&self) -> Option<&str> {
        match self {
            Self::ReadTimeout => None,
            Self::BadFrame { reason, .. } => Some(reason),
        }
    }

    fn frame(&self) -> Option<&[u8]> {
        match self {
            Self::ReadTimeout => None,
            Self::BadFrame { frame, .. } => Some(frame),
        }
    }
}

#[derive(Debug, PartialEq, Eq)]
enum ReceiveDataOutcome {
    Success,
    Retryable(QueryFailure),
    TransportHandled,
    UnattributedHandled,
    DisabledDeviceIgnored,
}

#[derive(Clone, Debug)]
struct QueryFailureContext {
    attempts: u8,
    first_failure: QueryFailure,
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct QueryRetryEpisodeStats {
    duration: Duration,
    retries_succeeded: u32,
    first_timeouts: u32,
    first_bad_frames: u32,
    suppressed: u32,
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum QueryRetryLogAction {
    Immediate(QueryRetryEpisodeStats),
    Summary(QueryRetryEpisodeStats),
    Suppressed,
}

#[derive(Debug, Default)]
struct QueryRetryLogState {
    started_at: Option<Instant>,
    last_log_at: Option<Instant>,
    last_retry_at: Option<Instant>,
    retries_succeeded: u32,
    first_timeouts: u32,
    first_bad_frames: u32,
    suppressed_since_summary: u32,
    timeout_logged: bool,
    bad_frame_logged: bool,
}

impl QueryRetryLogState {
    fn record_retry_success(
        &mut self,
        first_failure: DeviceFailureKind,
        now: Instant,
    ) -> QueryRetryLogAction {
        // 单次查询成功不再立即结束日志周期。现场的间歇性超时通常表现为
        // “补发成功 -> 下一轮首发成功 -> 再次补发”，若每次首发成功都重置，
        // 限频会失效并为每次补发产生两条日志。只有连续 60 秒没有补发时，
        // 才在下一次补发到来时开始新的诊断周期。
        if self
            .last_retry_at
            .is_some_and(|last| now.saturating_duration_since(last) >= FAILURE_LOG_SUMMARY_INTERVAL)
        {
            *self = Self::default();
        }

        if self.started_at.is_none() {
            self.started_at = Some(now);
            self.last_log_at = Some(now);
        }
        self.last_retry_at = Some(now);
        self.retries_succeeded = self.retries_succeeded.saturating_add(1);

        let first_of_kind = match first_failure {
            DeviceFailureKind::ReadTimeout => {
                self.first_timeouts = self.first_timeouts.saturating_add(1);
                let first = !self.timeout_logged;
                self.timeout_logged = true;
                first
            }
            DeviceFailureKind::BadFrame => {
                self.first_bad_frames = self.first_bad_frames.saturating_add(1);
                let first = !self.bad_frame_logged;
                self.bad_frame_logged = true;
                first
            }
        };

        if first_of_kind {
            self.last_log_at = Some(now);
            return QueryRetryLogAction::Immediate(self.stats(now));
        }

        if self
            .last_log_at
            .is_some_and(|last| now.saturating_duration_since(last) >= FAILURE_LOG_SUMMARY_INTERVAL)
        {
            let stats = self.stats(now);
            self.last_log_at = Some(now);
            self.suppressed_since_summary = 0;
            QueryRetryLogAction::Summary(stats)
        } else {
            self.suppressed_since_summary = self.suppressed_since_summary.saturating_add(1);
            QueryRetryLogAction::Suppressed
        }
    }

    fn stats(&self, now: Instant) -> QueryRetryEpisodeStats {
        QueryRetryEpisodeStats {
            duration: self
                .started_at
                .map(|started| now.saturating_duration_since(started))
                .unwrap_or_default(),
            retries_succeeded: self.retries_succeeded,
            first_timeouts: self.first_timeouts,
            first_bad_frames: self.first_bad_frames,
            suppressed: self.suppressed_since_summary,
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct FailureEpisodeStats {
    duration: Duration,
    timeouts: u32,
    bad_frames: u32,
    suppressed: u32,
}

impl FailureEpisodeStats {
    fn total_failures(&self) -> u32 {
        self.timeouts.saturating_add(self.bad_frames)
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum FailureLogAction {
    Immediate(FailureEpisodeStats),
    Summary(FailureEpisodeStats),
    Suppressed,
}

#[derive(Debug, Default)]
struct DeviceFailureLogState {
    started_at: Option<Instant>,
    last_log_at: Option<Instant>,
    timeouts: u32,
    bad_frames: u32,
    suppressed_since_summary: u32,
    timeout_logged: bool,
    bad_frame_logged: bool,
}

impl DeviceFailureLogState {
    fn record_failure(&mut self, kind: DeviceFailureKind, now: Instant) -> FailureLogAction {
        if self.started_at.is_none() {
            self.started_at = Some(now);
            self.last_log_at = Some(now);
        }

        let first_of_kind = match kind {
            DeviceFailureKind::ReadTimeout => {
                self.timeouts = self.timeouts.saturating_add(1);
                let first = !self.timeout_logged;
                self.timeout_logged = true;
                first
            }
            DeviceFailureKind::BadFrame => {
                self.bad_frames = self.bad_frames.saturating_add(1);
                let first = !self.bad_frame_logged;
                self.bad_frame_logged = true;
                first
            }
        };

        if first_of_kind {
            self.last_log_at = Some(now);
            return FailureLogAction::Immediate(self.stats(now));
        }

        if self
            .last_log_at
            .is_some_and(|last| now.saturating_duration_since(last) >= FAILURE_LOG_SUMMARY_INTERVAL)
        {
            let stats = self.stats(now);
            self.last_log_at = Some(now);
            self.suppressed_since_summary = 0;
            FailureLogAction::Summary(stats)
        } else {
            self.suppressed_since_summary = self.suppressed_since_summary.saturating_add(1);
            FailureLogAction::Suppressed
        }
    }

    fn recover(&mut self, now: Instant) -> Option<FailureEpisodeStats> {
        self.started_at?;
        let stats = self.stats(now);
        *self = Self::default();
        Some(stats)
    }

    fn stats(&self, now: Instant) -> FailureEpisodeStats {
        FailureEpisodeStats {
            duration: self
                .started_at
                .map(|started| now.saturating_duration_since(started))
                .unwrap_or_default(),
            timeouts: self.timeouts,
            bad_frames: self.bad_frames,
            suppressed: self.suppressed_since_summary,
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct ReconnectEpisodeStats {
    duration: Duration,
    attempts: u32,
    suppressed: u32,
    last_error: String,
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum ReconnectLogAction {
    Immediate(ReconnectEpisodeStats),
    Summary(ReconnectEpisodeStats),
    Suppressed,
}

#[derive(Debug, Default)]
struct ReconnectFailureLogState {
    started_at: Option<Instant>,
    last_log_at: Option<Instant>,
    attempts: u32,
    suppressed_since_summary: u32,
    last_error: String,
}

impl ReconnectFailureLogState {
    fn record_failure(&mut self, error: &str, now: Instant) -> ReconnectLogAction {
        let first_failure = self.started_at.is_none();
        if first_failure {
            self.started_at = Some(now);
            self.last_log_at = Some(now);
        }
        self.attempts = self.attempts.saturating_add(1);

        let error_changed = !first_failure && self.last_error != error;
        self.last_error.clear();
        self.last_error.push_str(error);

        if first_failure || error_changed {
            self.last_log_at = Some(now);
            return ReconnectLogAction::Immediate(self.stats(now));
        }

        if self
            .last_log_at
            .is_some_and(|last| now.saturating_duration_since(last) >= FAILURE_LOG_SUMMARY_INTERVAL)
        {
            let stats = self.stats(now);
            self.last_log_at = Some(now);
            self.suppressed_since_summary = 0;
            ReconnectLogAction::Summary(stats)
        } else {
            self.suppressed_since_summary = self.suppressed_since_summary.saturating_add(1);
            ReconnectLogAction::Suppressed
        }
    }

    fn recover(&mut self, now: Instant) -> Option<ReconnectEpisodeStats> {
        self.started_at?;
        let stats = self.stats(now);
        *self = Self::default();
        Some(stats)
    }

    fn stats(&self, now: Instant) -> ReconnectEpisodeStats {
        ReconnectEpisodeStats {
            duration: self
                .started_at
                .map(|started| now.saturating_duration_since(started))
                .unwrap_or_default(),
            attempts: self.attempts,
            suppressed: self.suppressed_since_summary,
            last_error: self.last_error.clone(),
        }
    }
}

// ============================================================
//  串口参数
// ============================================================

/// 串口物理参数。
pub struct SerialConfig {
    pub port_name: String,
    pub baud_rate: u32,
    pub data_bits: DataBits,
    pub stop_bits: StopBits,
    pub parity: Parity,
    pub read_timeout: Duration,
}

impl SerialConfig {
    pub fn new(
        port_name: String,
        baud_rate: u32,
        data_bits: DataBits,
        stop_bits: StopBits,
        parity: Parity,
        read_timeout: Duration,
    ) -> Self {
        Self {
            port_name,
            baud_rate,
            data_bits,
            stop_bits,
            parity,
            read_timeout,
        }
    }
}

// ============================================================
//  设备运行时状态
// ============================================================

/// 单个设备的运行时状态（与 SerialPortConfig::devices 一一对应）。
pub(crate) struct DeviceRuntimeState {
    /// 连续超时次数。
    pub(crate) timeout_count: u32,
    /// 当前轮询轮次（超时后用于跳过若干轮）。
    pub(crate) current_round: u32,
    /// 连续解析失败次数。
    pub(crate) parse_fail_count: u32,
    /// 上次收到的原始数据。
    last_data: Vec<u8>,
    /// 上次广播的串口在线状态。
    last_com_status: Option<bool>,
    /// 上次广播的设备在线状态。
    last_device_status: Option<bool>,
    /// 连续收到相同数据的次数。
    same_count: u32,
    /// 是否处于轮询读取状态。
    pub(crate) is_enabled: bool,
    /// 最近一次收到合法有效帧的时间（备机模式按设备静默离线判定用）。
    pub(crate) last_valid_at: Option<Instant>,
    /// 本次进入备机监测/启用状态的起始时间（防止启动或刚切换时过早标离线）。
    pub(crate) secondary_tracking_since: Instant,
    /// 备机模式下是否已因静默超时发布离线，避免重复广播和刷日志。
    pub(crate) secondary_stale_offline: bool,
    /// 当前设备通信故障周期的限频日志状态。
    failure_log: DeviceFailureLogState,
    /// 查询需要补发才能成功时的限频日志状态。
    query_retry_log: QueryRetryLogState,
}

impl DeviceRuntimeState {
    fn new() -> Self {
        let now = Instant::now();
        Self {
            timeout_count: 0,
            current_round: 0,
            parse_fail_count: 0,
            last_data: Vec::new(),
            last_com_status: None,
            last_device_status: None,
            same_count: 0,
            is_enabled: true,
            last_valid_at: None,
            secondary_tracking_since: now,
            secondary_stale_offline: false,
            failure_log: DeviceFailureLogState::default(),
            query_retry_log: QueryRetryLogState::default(),
        }
    }

    /// 判断新数据是否应该推送给上层。
    ///
    /// 规则：数据或在线状态变化时立即推送；连续完全相同时按阈值定期推送。
    pub(crate) fn should_broadcast(
        &mut self,
        data: &[u8],
        com_status: bool,
        device_status: bool,
    ) -> bool {
        let status_changed = self.last_com_status != Some(com_status)
            || self.last_device_status != Some(device_status);

        if data == self.last_data && !status_changed {
            self.same_count += 1;
            if self.same_count >= threshold::SAME_DATA_BROADCAST {
                self.same_count = 0;
                true
            } else {
                false
            }
        } else {
            self.same_count = 0;
            self.last_data = data.to_vec();
            self.last_com_status = Some(com_status);
            self.last_device_status = Some(device_status);
            true
        }
    }
}

// ============================================================
//  串口管理器
// ============================================================

/// 管理单个串口上所有设备的轮询与数据收发。
struct RxInputClearReport {
    clear_result: &'static str,
    clear_error: Option<serialport::Error>,
    queued_before: Option<u32>,
    queued_after: Option<u32>,
    pending_len: usize,
    pending_hex: String,
    pending_truncated: bool,
}

pub(crate) struct QueuedCommand {
    pub(crate) data: SendData,
    pub(crate) report_ack: bool,
    pub(crate) ack_id: Option<u64>,
    pub(crate) expires_at: Option<Instant>,
}

pub(crate) struct SerialManager {
    pub(crate) port: Option<Box<dyn SerialPort>>,
    pub(crate) command_queue: Arc<Mutex<VecDeque<QueuedCommand>>>,
    pub(crate) serial_config: SerialConfig,
    pub(crate) port_config: SerialPortConfig,
    pub(crate) broadcaster: Broadcaster,
    pub(crate) latest_status_cache: LatestStatusCache,
    /// 每个设备的运行时状态（与 port_config.devices 一一对应）。
    pub(crate) device_states: Vec<DeviceRuntimeState>,
    /// 当前轮询的设备索引。
    pub(crate) index: usize,
    pub(crate) run_on: RunLocation,
    pub(crate) current_run: RunLocation,
    /// 整个串口连续超时次数。
    pub(crate) time_out_count: u32,
    /// 整个串口连续解析失败次数。
    pub(crate) parse_fail_count: u32,
    pub(crate) system_record: Arc<Mutex<BoundedVecDeque<String>>>,
    /// 复用的读取缓冲区，避免每次 receive_data 堆分配。
    read_buf: Vec<u8>,
    /// 尚未消费的串口输入。备机一次 read 收到多帧时保留后续完整帧。
    pub(crate) rx_pending: Vec<u8>,
    /// 上次重连尝试的时间，用于冷却控制。
    last_reconnect: Instant,
    /// 当前端口掉线状态是否已向全部设备发布，避免重连冷却期间重复广播。
    port_offline_published: bool,
    /// 串口打开/重连故障周期的限频日志状态。
    reconnect_failure_log: ReconnectFailureLogState,
    /// 备机无法归属帧的端口级限频日志状态。
    unattributed_failure_log: DeviceFailureLogState,
    /// 串口接收尝试序号，仅用于把交错的多端口诊断日志关联到同一次 read/组帧。
    receive_sequence: u64,
    /// 进入备机监听模式的起始时间。
    secondary_started_at: Instant,
}

impl SerialManager {
    /// 创建管理器并尝试打开串口。
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn new(
        serial_config: SerialConfig,
        port_config: SerialPortConfig,
        broadcaster: Broadcaster,
        latest_status_cache: LatestStatusCache,
        run_on: RunLocation,
        current_run: RunLocation,
        system_record: Arc<Mutex<BoundedVecDeque<String>>>,
        cancel: &CancellationToken,
    ) -> Self {
        // 首次启动等待设备就绪（可被取消信号中断，避免启动阶段退出阻塞 2 秒）
        let cancelled = super::worker::sleep_with_cancel(Duration::from_millis(2000), cancel);

        let mut reconnect_failure_log = ReconnectFailureLogState::default();
        let (port, initial_open_error) = if cancelled {
            (None, None)
        } else {
            let opened = open_serial_port(
                &serial_config.port_name,
                serial_config.baud_rate,
                serial_config.data_bits,
                serial_config.stop_bits,
                serial_config.parity,
                serial_config.read_timeout,
            );
            match opened {
                Ok(port) => (Some(port), None),
                Err(error) => {
                    let error_text = format!("{error:?}");
                    let _ = reconnect_failure_log.record_failure(&error_text, Instant::now());
                    error!(
                        "[串口打开失败] port={} baud_rate={} affected_devices={} error={:?}",
                        serial_config.port_name,
                        serial_config.baud_rate,
                        port_config.devices.len(),
                        error_text,
                    );
                    (None, Some(error_text))
                }
            }
        };

        let now = Instant::now();
        let device_states = port_config
            .devices
            .iter()
            .map(|_| {
                let mut state = DeviceRuntimeState::new();
                state.secondary_tracking_since = now;
                state
            })
            .collect();

        let mut manager = Self {
            port,
            command_queue: Arc::new(Mutex::new(VecDeque::new())),
            serial_config,
            port_config,
            broadcaster,
            latest_status_cache,
            device_states,
            index: 0,
            run_on,
            current_run,
            time_out_count: 0,
            parse_fail_count: 0,
            system_record,
            read_buf: vec![0u8; 1024],
            rx_pending: Vec::new(),
            last_reconnect: now,
            port_offline_published: false,
            reconnect_failure_log,
            unattributed_failure_log: DeviceFailureLogState::default(),
            receive_sequence: 0,
            secondary_started_at: now,
        };

        if let Some(error) = initial_open_error {
            manager.log_record(format!("串口打开失败: error={error:?}"));
            manager.publish_port_offline_once();
        }

        manager
    }

    #[cfg(test)]
    pub(crate) fn new_for_test(run_on: RunLocation, current_run: RunLocation) -> Self {
        tests::test_manager(run_on, current_run)
    }

    // ---- 连接管理 ----

    /// 进入重连路径时先将整口设备发布为离线零值，再尝试重新打开串口。
    ///
    /// 内置 2 秒冷却：距上次重连不足 2 秒时仅跳过打开操作；整口离线状态仍会
    /// 在当前故障周期首次进入时发布。串口打开成功只清除离线发布标记，各设备
    /// 必须收到有效帧后才恢复在线状态。
    pub(crate) fn reconnect(&mut self) {
        const RECONNECT_COOLDOWN: Duration = Duration::from_secs(2);

        // 连接恢复前，端口下所有设备都已经失去可信数据。该动作必须发生在
        // 冷却判断之前，否则冷却期间会继续向 OPC 暴露旧值。
        self.publish_port_offline_once();

        if self.last_reconnect.elapsed() < RECONNECT_COOLDOWN {
            return;
        }
        let now = Instant::now();
        self.last_reconnect = now;

        match open_serial_port(
            &self.serial_config.port_name,
            self.serial_config.baud_rate,
            self.serial_config.data_bits,
            self.serial_config.stop_bits,
            self.serial_config.parity,
            self.serial_config.read_timeout,
        ) {
            Ok(port) => {
                self.port = Some(port);
                self.port_offline_published = false;
                self.reset_secondary_staleness_window(now);
                if let Some(stats) = self.reconnect_failure_log.recover(now) {
                    let message = format!(
                        "串口重新连接成功: duration_ms={} attempts={} last_error={:?}",
                        stats.duration.as_millis(),
                        stats.attempts,
                        stats.last_error,
                    );
                    info!(
                        "[串口重新连接成功] port={} duration_ms={} attempts={} suppressed={} last_error={:?}",
                        self.serial_config.port_name,
                        stats.duration.as_millis(),
                        stats.attempts,
                        stats.suppressed,
                        stats.last_error,
                    );
                    self.log_record(message);
                } else {
                    info!("[串口重新连接成功] port={}", self.serial_config.port_name);
                }
            }
            Err(e) => {
                let error_text = format!("{e:?}");
                match self
                    .reconnect_failure_log
                    .record_failure(&error_text, now)
                {
                    ReconnectLogAction::Immediate(stats) => {
                        error!(
                            "[串口重连失败] port={} attempts={} duration_ms={} error={:?}",
                            self.serial_config.port_name,
                            stats.attempts,
                            stats.duration.as_millis(),
                            stats.last_error,
                        );
                        if stats.attempts == 1 {
                            self.log_record(format!(
                                "串口重连失败: attempts=1 error={:?}",
                                stats.last_error
                            ));
                        }
                    }
                    ReconnectLogAction::Summary(stats) => warn!(
                        "[串口重连持续失败] port={} duration_s={} attempts={} suppressed={} last_error={:?}",
                        self.serial_config.port_name,
                        stats.duration.as_secs(),
                        stats.attempts,
                        stats.suppressed,
                        stats.last_error,
                    ),
                    ReconnectLogAction::Suppressed => {}
                }
                self.port = None;
            }
        }
    }

    /// 将当前设备的全零状态发送给所有订阅者。
    pub(crate) fn send_zero_status(&mut self, com_status: bool, device_status: bool) {
        self.send_zero_status_for_index(self.index, com_status, device_status);
    }

    /// 将指定设备的全零状态写入缓存并按状态变化规则广播。
    fn send_zero_status_for_index(&mut self, index: usize, com_status: bool, device_status: bool) {
        let (zero_data, status) = {
            let Some(dev) = self.port_config.devices.get(index) else {
                return;
            };
            let zero_data = vec![0u8; dev.config.data_len as usize];
            let parsed = zero_values_for_records(&dev.records);
            let status = DeviceStatus {
                id: dev.config.com_index as u64,
                device_id: dev.config.device_id,
                com: self.port_config.port_number.clone(),
                com_status,
                device_status,
                value: parsed,
                raw_data: zero_data.clone(),
            };
            (zero_data, status)
        };
        let seq = self.latest_status_cache.update(status.clone());

        if self
            .device_states
            .get_mut(index)
            .is_some_and(|state| state.should_broadcast(&zero_data, com_status, device_status))
        {
            self.broadcaster.broadcast_sequenced(seq, status);
        }
    }

    /// 重置当前端口及所有设备的备机静默跟踪窗口（重连、切回备机或端口启用时调用）。
    fn reset_secondary_staleness_window(&mut self, now: Instant) {
        self.secondary_started_at = now;
        for state in &mut self.device_states {
            state.secondary_tracking_since = now;
            state.secondary_stale_offline = false;
        }
    }

    /// 上层重新启用端口时重置备机静默跟踪起点，避免尚未收到首轮转发帧前即被标离线。
    pub(crate) fn on_port_enabled(&mut self) {
        self.reset_secondary_staleness_window(Instant::now());
    }

    /// 上层重新启用单个设备时重置其备机静默跟踪起点。
    pub(crate) fn on_device_enabled(&mut self, index: usize) {
        if let Some(state) = self.device_states.get_mut(index) {
            state.last_valid_at = None;
            state.secondary_tracking_since = Instant::now();
            state.secondary_stale_offline = false;
        }
    }

    /// 首次检测到整口不可用时，将该端口下全部设备发布为离线零值。
    fn publish_port_offline_once(&mut self) {
        if self.port_offline_published {
            return;
        }
        self.port_offline_published = true;

        for state in &mut self.device_states {
            state.secondary_stale_offline = false;
        }
        for index in 0..self.port_config.devices.len() {
            self.send_zero_status_for_index(index, false, false);
        }
    }

    /// 上层主动禁用端口时立即撤销该端口全部 OPC 有效值。
    /// 这是管理状态变化，不占用物理串口掉线周期的去重标记。
    pub(crate) fn publish_port_disabled(&mut self) {
        for state in &mut self.device_states {
            state.secondary_stale_offline = false;
        }
        for index in 0..self.port_config.devices.len() {
            self.send_zero_status_for_index(index, false, false);
        }
        info!(
            "[串口已禁用] port={} affected_devices={} action=publish_all_zero_bad_no_communication",
            self.serial_config.port_name,
            self.port_config.devices.len(),
        );
        self.log_record(format!(
            "串口已禁用: affected_devices={} action=publish_all_zero_bad_no_communication",
            self.port_config.devices.len()
        ));
    }

    /// 上层主动禁用单个设备时立即撤销该设备的 OPC 有效值。
    pub(crate) fn publish_device_disabled(&mut self, index: usize) {
        let Some(device_id) = self
            .port_config
            .devices
            .get(index)
            .map(|device| device.config.device_id)
        else {
            return;
        };
        if let Some(state) = self.device_states.get_mut(index) {
            state.secondary_stale_offline = false;
        }
        self.send_zero_status_for_index(index, self.port.is_some(), false);
        info!(
            "[串口设备已禁用] port={} device_id={} index={} action=publish_zero_bad_no_communication",
            self.serial_config.port_name, device_id, index,
        );
        self.log_record(format!(
            "串口设备已禁用: device_id={} index={} action=publish_zero_bad_no_communication",
            device_id, index
        ));
    }

    /// worker panic 后释放串口并向全部设备发布离线，随后由监督循环重新进入重连。
    pub(crate) fn prepare_worker_restart(&mut self) {
        self.port = None;
        self.rx_pending.clear();
        self.publish_port_offline_once();
    }

    /// 清理驱动输入队列与内存 `rx_pending`，返回用于诊断日志的快照。
    fn clear_rx_input(&mut self, frame_diagnostics: bool) -> RxInputClearReport {
        let pending_len = self.rx_pending.len();
        let (pending_hex, pending_truncated) =
            format_hex_preview(&self.rx_pending, BAD_FRAME_LOG_MAX_BYTES);
        let mut queued_before = None;
        let mut queued_after = None;
        let mut clear_result = "port_not_open";
        let mut clear_error = None;

        if let Some(port) = self.port.as_ref() {
            if frame_diagnostics {
                queued_before = port.bytes_to_read().ok();
            }
            if let Err(error) = port.clear(ClearBuffer::Input) {
                clear_result = "failed";
                clear_error = Some(error);
            } else {
                clear_result = "success";
            }
            if frame_diagnostics {
                queued_after = port.bytes_to_read().ok();
            }
        }
        self.rx_pending.clear();

        RxInputClearReport {
            clear_result,
            clear_error,
            queued_before,
            queued_after,
            pending_len,
            pending_hex,
            pending_truncated,
        }
    }

    /// 主机自动查询发送前清除上一轮迟到数据和驱动接收状态。
    ///
    /// 该操作只清输入队列；当前查询尚未发送，因此不会丢弃本轮响应，也不会影响
    /// 输出缓冲、命令下发或备机被动监听。
    pub(crate) fn prepare_automatic_query(&mut self, device_id: u8, index: usize) {
        let frame_diagnostics = logging::serial_frame_logs_enabled();
        let report = self.clear_rx_input(frame_diagnostics);

        if let Some(error) = report.clear_error {
            warn!(
                "[串口查询前清理失败] port={} device_id={} index={} error={:?} action=continue_query",
                self.serial_config.port_name, device_id, index, error,
            );
        }

        if frame_diagnostics {
            info!(
                "[串口查询前清理诊断] port={} device_id={} index={} result={} kernel_bytes_before={:?} kernel_bytes_after={:?} pending_len={} pending_hex={:?} pending_truncated={} action=clear_input_before_first_send",
                self.serial_config.port_name,
                device_id,
                index,
                report.clear_result,
                report.queued_before,
                report.queued_after,
                report.pending_len,
                report.pending_hex,
                report.pending_truncated,
            );
        }
    }

    /// 下发需要 ACK 的命令前（首次与每次重试）清除残留输入缓冲，
    /// 防止历史迟到字节（如恰好包含 `00 50 50`）被误判为本次命令的 ACK。
    pub(crate) fn prepare_command_ack_send(
        &mut self,
        device_id: u32,
        ack_id: Option<u64>,
        attempt: u32,
    ) {
        let frame_diagnostics = logging::serial_frame_logs_enabled();
        let report = self.clear_rx_input(frame_diagnostics);

        if let Some(error) = report.clear_error {
            warn!(
                "[串口ACK命令前清理失败] port={} device_id={} ack_id={:?} attempt={} error={:?} action=continue_send",
                self.serial_config.port_name, device_id, ack_id, attempt, error,
            );
        }

        if frame_diagnostics {
            info!(
                "[串口ACK命令前清理诊断] port={} device_id={} ack_id={:?} attempt={} result={} kernel_bytes_before={:?} kernel_bytes_after={:?} pending_len={} pending_hex={:?} pending_truncated={} action=clear_input_before_ack_send",
                self.serial_config.port_name,
                device_id,
                ack_id,
                attempt,
                report.clear_result,
                report.queued_before,
                report.queued_after,
                report.pending_len,
                report.pending_hex,
                report.pending_truncated,
            );
        }
    }

    /// 记录一条系统日志。
    pub(crate) fn log_record(&self, msg: String) {
        let local: DateTime<Local> = Local::now();
        let mut record = self.system_record.lock().unwrap_or_else(|e| {
            warn!("system_record 锁中毒，恢复: {}", e);
            e.into_inner()
        });
        record.push_back(format!(
            "串口 {} 时间 {} {}",
            self.serial_config.port_name,
            local.format("%Y-%m-%d %H:%M:%S"),
            msg,
        ));
    }

    // ---- 数据发送 ----

    /// 向设备发送命令帧。
    pub(crate) fn send_command(&mut self, command: SendData) -> bool {
        if command.command.is_empty() {
            warn!(
                "[串口发送失败] port={} device_id={} phase=validate cause=empty_command action=drop_command",
                self.serial_config.port_name, command.device_id
            );
            return false;
        }
        if command.command.len() > MAX_CUSTOM_COMMAND_LEN {
            warn!(
                "[串口发送失败] port={} device_id={} phase=validate cause=frame_exceeds_max_len frame_len={} limit_bytes={} action=drop_command",
                self.serial_config.port_name,
                command.device_id,
                command.command.len(),
                MAX_CUSTOM_COMMAND_LEN,
            );
            return false;
        }
        let required_timeout =
            minimum_transmit_timeout(command.command.len(), self.serial_config.baud_rate);
        if required_timeout > MAX_TRANSMIT_TIMEOUT {
            warn!(
                "[串口发送失败] port={} device_id={} phase=validate cause=frame_too_long frame_len={} estimated_timeout_ms={} limit_ms={} action=drop_command",
                self.serial_config.port_name,
                command.device_id,
                command.command.len(),
                required_timeout.as_millis(),
                MAX_TRANSMIT_TIMEOUT.as_millis(),
            );
            return false;
        }
        let frame_diagnostics = logging::serial_frame_logs_enabled();
        let send_started = Instant::now();
        if frame_diagnostics {
            info!(
                "[串口发送诊断开始] port={} device_id={} index={} role={:?} special={} baud_rate={} frame_len={} frame_hex={:?}",
                self.serial_config.port_name,
                command.device_id,
                self.index,
                self.current_run,
                self.port_config.is_special,
                self.serial_config.baud_rate,
                command.command.len(),
                format_hex(&command.command),
            );
        }

        // 特殊串口：直接写入全部数据
        if self.port_config.is_special {
            let result = self.write_segment(None, &command.command, Duration::ZERO, false);
            if let Err(error) = result {
                return self.handle_send_transport_error(
                    command.device_id,
                    "write_special_frame",
                    error,
                );
            }
            if frame_diagnostics {
                let queued_after = self
                    .port
                    .as_ref()
                    .and_then(|port| port.bytes_to_write().ok());
                info!(
                    "[串口发送诊断结束] port={} device_id={} index={} result=success mode=special elapsed_us={} queued_after={:?}",
                    self.serial_config.port_name,
                    command.device_id,
                    self.index,
                    send_started.elapsed().as_micros(),
                    queued_after,
                );
            }
            return true;
        }

        // 普通串口：地址字节使用 Mark 校验，数据部分使用 Space 校验
        let addr_byte = [command.command[0]];
        let payload = &command.command[1..];

        // 发送地址字节（Mark 奇偶校验）
        let address_started = Instant::now();
        if let Err(error) = self.write_segment(
            Some(Parity::Mark),
            &addr_byte,
            Duration::from_millis(25),
            true,
        ) {
            return self.handle_send_transport_error(
                command.device_id,
                "write_address_mark",
                error,
            );
        }
        if frame_diagnostics {
            let queued_after = self
                .port
                .as_ref()
                .and_then(|port| port.bytes_to_write().ok());
            info!(
                "[串口发送诊断阶段] port={} device_id={} index={} phase=address_mark bytes={} elapsed_us={} queued_after={:?}",
                self.serial_config.port_name,
                command.device_id,
                self.index,
                addr_byte.len(),
                address_started.elapsed().as_micros(),
                queued_after,
            );
        }

        // 发送数据部分（Space 奇偶校验）
        let payload_started = Instant::now();
        if let Err(error) = self.write_segment(Some(Parity::Space), payload, Duration::ZERO, true) {
            return self.handle_send_transport_error(
                command.device_id,
                "write_payload_space",
                error,
            );
        }
        if frame_diagnostics {
            let queued_after = self
                .port
                .as_ref()
                .and_then(|port| port.bytes_to_write().ok());
            info!(
                "[串口发送诊断结束] port={} device_id={} index={} result=success mode=mark_space rx_parity=Space payload_bytes={} payload_elapsed_us={} total_elapsed_us={} queued_after={:?}",
                self.serial_config.port_name,
                command.device_id,
                self.index,
                payload.len(),
                payload_started.elapsed().as_micros(),
                send_started.elapsed().as_micros(),
                queued_after,
            );
        }

        true
    }

    /// 在有限总时限内写入一段数据；普通串口在每段写入后按波特率和字节数等待
    /// 线速发送时间，并增加驱动缓冲余量。XR17 驱动的 `tcdrain` 可能永久阻塞，
    /// 因此这里不能调用 `flush`。
    fn write_segment(
        &mut self,
        parity: Option<Parity>,
        data: &[u8],
        pre_write_delay: Duration,
        wait_for_settle: bool,
    ) -> io::Result<()> {
        let segment_started = Instant::now();
        let timeout = transmit_timeout(
            data.len(),
            self.serial_config.baud_rate,
            self.serial_config.read_timeout,
        );
        let deadline = Instant::now() + timeout;
        let port = self
            .port
            .as_mut()
            .ok_or_else(|| io::Error::new(ErrorKind::NotConnected, "serial port is not open"))?;

        if let Some(parity) = parity {
            port.set_parity(parity).map_err(|error| {
                io::Error::other(format!(
                    "stage=set_parity target_parity={parity:?} serial_error_kind={:?} error={error}",
                    error.kind()
                ))
            })?;
        }
        if !pre_write_delay.is_zero() {
            std::thread::sleep(pre_write_delay);
        }
        write_all_before_deadline(port.as_mut(), data, deadline).map_err(|error| {
            io_error_with_context(
                error,
                format!(
                    "stage=write data_len={} elapsed_us={}",
                    data.len(),
                    segment_started.elapsed().as_micros()
                ),
            )
        })?;
        if wait_for_settle {
            wait_for_output_settle(data.len(), self.serial_config.baud_rate, deadline).map_err(
                |error| {
                    io_error_with_context(
                        error,
                        format!(
                            "stage=wait_output_settle data_len={} elapsed_us={}",
                            data.len(),
                            segment_started.elapsed().as_micros()
                        ),
                    )
                },
            )?;
        }
        Ok(())
    }

    fn handle_send_transport_error(
        &mut self,
        device_id: u32,
        phase: &str,
        error: io::Error,
    ) -> bool {
        let error_kind = error.kind();
        if error_kind == ErrorKind::NotConnected {
            // 首次打开/上一次 I/O 失败已经由重连故障周期记录；冷却期间不为每台
            // 设备重复打印同一个“端口未打开”。
            self.reconnect();
            return false;
        }
        let error_text = error.to_string();
        let (port_timeout_ms, queued_rx, queued_tx, current_parity) = self
            .port
            .as_ref()
            .map(|port| {
                (
                    Some(port.timeout().as_millis()),
                    port.bytes_to_read().ok(),
                    port.bytes_to_write().ok(),
                    port.parity().ok(),
                )
            })
            .unwrap_or((None, None, None, None));
        error!(
            "[串口发送失败] port={} device_id={} index={} role={:?} phase={} error_kind={:?} error={:?} baud_rate={} configured_read_timeout_ms={} port_timeout_ms={:?} current_parity={:?} queued_rx={:?} queued_tx={:?} rx_pending_len={} action=close_publish_all_offline_reconnect",
            self.serial_config.port_name,
            device_id,
            self.index,
            self.current_run,
            phase,
            error_kind,
            error_text,
            self.serial_config.baud_rate,
            self.serial_config.read_timeout.as_millis(),
            port_timeout_ms,
            current_parity,
            queued_rx,
            queued_tx,
            self.rx_pending.len(),
        );
        self.log_record(format!(
            "串口发送失败: device_id={} phase={} error_kind={:?} error={:?}",
            device_id, phase, error_kind, error_text
        ));
        self.port = None;
        self.rx_pending.clear();
        self.reconnect();
        false
    }

    // ---- 数据接收与解析 ----

    /// 读取命令 ACK 回复。
    ///
    /// 该路径只用于客户端下发命令后的 ACK 判断，不进入采集帧解析，也不更新
    /// 设备超时或解析失败计数。普通 ACK 超时和内容不匹配不改变缓存或广播状态；
    /// 串口未打开或发生非超时 I/O 错误时会进入重连流程并发布整口离线状态。
    pub(crate) fn receive_command_ack(&mut self, expires_at: Option<Instant>) -> bool {
        if self.port.is_none() {
            warn!(
                "[串口ACK读取失败] port={} phase=before_read cause=port_not_open action=publish_all_offline_reconnect",
                self.serial_config.port_name
            );
            self.log_record("命令 ACK 读取失败：串口未打开".into());
            self.reconnect();
            return false;
        }

        let now = Instant::now();
        let read_deadline = now + self.serial_config.read_timeout;
        let deadline = match expires_at {
            Some(limit) => read_deadline.min(limit),
            None => read_deadline,
        };
        if deadline <= now {
            warn!(
                "[串口ACK超时] port={} timeout_ms=0 cause=command_expired action=stop_waiting",
                self.serial_config.port_name,
            );
            return false;
        }
        let mut received = Vec::with_capacity(self.read_buf.len());
        let read_result = loop {
            let result = {
                let port = self.port.as_mut().expect("端口已在读取前检查");
                read_before_deadline(port.as_mut(), &mut self.read_buf, deadline)
            };
            match result {
                Ok(0) => break Ok(false),
                Ok(n) => {
                    received.extend_from_slice(&self.read_buf[..n]);
                    if contains_command_ack(&received) {
                        break Ok(true);
                    }
                    if received.len() >= self.read_buf.len() {
                        break Ok(false);
                    }
                }
                Err(error) if error.kind() == ErrorKind::TimedOut => break Ok(false),
                Err(error) => break Err(error),
            }
        };

        match read_result {
            Ok(true) => {
                if logging::serial_frame_logs_enabled() {
                    info!(
                        "串口 {} 命令 ACK: {}",
                        self.serial_config.port_name,
                        format_hex(&received)
                    );
                }
                return true;
            }
            Ok(false) => {}
            Err(error) => {
                let error_kind = error.kind();
                let error_text = error.to_string();
                error!(
                    "[串口ACK读取错误] port={} phase=read_ack error_kind={:?} error={:?} action=close_publish_all_offline_reconnect",
                    self.serial_config.port_name,
                    error_kind,
                    error_text,
                );
                self.log_record(format!(
                    "读取命令 ACK 错误: error_kind={:?} error={:?}",
                    error_kind, error_text
                ));
                self.port = None;
                self.rx_pending.clear();
                self.reconnect();
                return false;
            }
        }

        if received.is_empty() {
            warn!(
                "[串口ACK超时] port={} timeout_ms={} received_len=0 action=retry_command_if_configured",
                self.serial_config.port_name,
                self.serial_config.read_timeout.as_millis(),
            );
        } else {
            warn!(
                "[串口ACK不匹配] port={} timeout_ms={} received_len={} received_hex={:?} action=retry_command_if_configured",
                self.serial_config.port_name,
                self.serial_config.read_timeout.as_millis(),
                received.len(),
                format_hex(&received),
            );
        }
        false
    }

    /// 从串口读取并解析一帧数据；超时或坏帧立即按原有语义提交故障。
    pub(crate) fn receive_data(&mut self) {
        if let ReceiveDataOutcome::Retryable(failure) = self.receive_data_attempt(1) {
            self.commit_query_failure(failure, None);
        }
    }

    /// 消费 `rx_pending` 中已经完整的备机转发帧（不触发新的串口读取）。
    ///
    /// 备机被动监听一次 `read()` 可能收到多帧转发数据并暂存在 `rx_pending`；
    /// 在执行会清理 RX 的 ACK 命令前先消费这些已就绪的完整转发帧，避免丢失已收到的状态数据。
    pub(crate) fn drain_buffered_forwarded_frames(&mut self) -> usize {
        let mut drained = 0usize;
        while self.current_run == RunLocation::Secondary {
            resync_secondary_rx_pending(&mut self.rx_pending, &self.port_config);
            if validated_forward_data_start(&self.rx_pending).is_none() {
                break;
            }
            let configured_min = configured_response_frame_len(
                &self.rx_pending,
                &self.port_config,
                self.index,
                &self.current_run,
                &self.run_on,
            );
            if complete_frame_len(
                &self.rx_pending,
                &self.current_run,
                &self.run_on,
                configured_min,
            )
            .is_none()
            {
                break;
            }
            let before = self.rx_pending.len();
            self.receive_data();
            if self.current_run != RunLocation::Secondary || self.rx_pending.len() >= before {
                break;
            }
            drained += 1;
        }
        drained
    }

    /// 接收主机自动查询响应，首轮读取超时或协议解析失败时向同一设备补发一次。
    pub(crate) fn receive_query_with_retry(&mut self, query: SendData) {
        let query_index = self.index;
        let Some(device) = self.port_config.devices.get(query_index) else {
            return;
        };
        let device_id = device.config.device_id;
        let started_at = Instant::now();

        let first_failure = match self.receive_data_attempt(1) {
            ReceiveDataOutcome::Success => return,
            ReceiveDataOutcome::Retryable(failure) => failure,
            ReceiveDataOutcome::TransportHandled
            | ReceiveDataOutcome::UnattributedHandled
            | ReceiveDataOutcome::DisabledDeviceIgnored => return,
        };

        // 临时主机在接收期间可能因检测到有效转发头切回备机，此时禁止主动补发。
        if self.current_run != RunLocation::Primary || self.index != query_index {
            self.commit_query_failure(first_failure, None);
            return;
        }

        let frame_diagnostics = logging::serial_frame_logs_enabled();
        let (pending_hex, pending_truncated) =
            format_hex_preview(&self.rx_pending, BAD_FRAME_LOG_MAX_BYTES);
        if let Some(port) = self.port.as_ref() {
            let queued_before = frame_diagnostics
                .then(|| port.bytes_to_read().ok())
                .flatten();
            let clear_result = port.clear(ClearBuffer::Input);
            let queued_after = frame_diagnostics
                .then(|| port.bytes_to_read().ok())
                .flatten();
            if let Err(error) = &clear_result {
                warn!(
                    "[串口查询补发清理失败] port={} device_id={} index={} error={:?} action=continue_resend",
                    self.serial_config.port_name,
                    device_id,
                    query_index,
                    error,
                );
            }
            if frame_diagnostics {
                info!(
                    "[串口补发清理诊断] port={} device_id={} index={} first_receive_seq={} retry_receive_seq={} result={} kernel_bytes_before={:?} kernel_bytes_after={:?} pending_len={} pending_hex={:?} pending_truncated={} action=clear_kernel_and_memory_before_retry",
                    self.serial_config.port_name,
                    device_id,
                    query_index,
                    self.receive_sequence,
                    self.receive_sequence.wrapping_add(1),
                    if clear_result.is_ok() { "success" } else { "failed" },
                    queued_before,
                    queued_after,
                    self.rx_pending.len(),
                    pending_hex,
                    pending_truncated,
                );
            }
        }
        // 首次失败后内存缓冲中可能还留有该次响应的尾部或粘连帧。补发前必须和
        // 内核输入队列一起清掉，避免把旧响应当成补发响应。
        self.rx_pending.clear();

        if !self.send_command(query) {
            let context = QueryFailureContext {
                attempts: 2,
                first_failure: first_failure.clone(),
            };
            // send_command 在写失败时可能已将端口置空或完成重连；
            // 提交首次接收故障时必须保留当前真实的串口在线状态。
            let com_status = self.port.is_some();
            self.commit_query_failure_with_com_status(first_failure, Some(&context), com_status);
            return;
        }

        match self.receive_data_attempt(2) {
            ReceiveDataOutcome::Success => {
                if self.current_run == RunLocation::Primary && self.index == query_index {
                    self.log_query_retry_success(
                        query_index,
                        &first_failure,
                        started_at.elapsed(),
                        Instant::now(),
                    );
                }
            }
            ReceiveDataOutcome::Retryable(final_failure) => {
                let context = QueryFailureContext {
                    attempts: 2,
                    first_failure,
                };
                self.commit_query_failure(final_failure, Some(&context));
            }
            ReceiveDataOutcome::TransportHandled => {
                // 非超时 I/O 错误已在读取路径中完成重连和离线广播，不重复提交设备故障。
            }
            ReceiveDataOutcome::UnattributedHandled | ReceiveDataOutcome::DisabledDeviceIgnored => {
            }
        }
    }

    /// 只读取、校验并处理一帧；超时和坏帧返回给调用方决定是否提交故障。
    fn receive_data_attempt(&mut self, attempt: u8) -> ReceiveDataOutcome {
        self.receive_sequence = self.receive_sequence.wrapping_add(1);
        let sequence = self.receive_sequence;
        let receive_started = Instant::now();
        let frame_diagnostics = logging::serial_frame_logs_enabled();
        let device_id = self
            .port_config
            .devices
            .get(self.index)
            .map(|device| device.config.device_id)
            .unwrap_or_default();
        let configured_frame_len_range = self.port_config.devices.get(self.index).map(|device| {
            (
                device.config.data_len as usize + RESPONSE_FRAME_OVERHEAD_WITH_STATUS_LEN,
                device.config.data_len as usize + RESPONSE_FRAME_OVERHEAD,
            )
        });
        let (pending_hex, pending_truncated) =
            format_hex_preview(&self.rx_pending, BAD_FRAME_LOG_MAX_BYTES);
        let kernel_bytes_at_start = frame_diagnostics
            .then(|| {
                self.port
                    .as_ref()
                    .and_then(|port| port.bytes_to_read().ok())
            })
            .flatten();
        if frame_diagnostics {
            info!(
                "[串口接收诊断开始] port={} seq={} attempt={} device_id={} index={} role={:?} timeout_ms={} rx_parity={} configured_frame_len_range={:?} kernel_bytes={:?} pending_len={} pending_hex={:?} pending_truncated={}",
                self.serial_config.port_name,
                sequence,
                attempt,
                device_id,
                self.index,
                self.current_run,
                self.serial_config.read_timeout.as_millis(),
                if self.port_config.is_special { format!("{:?}", self.serial_config.parity) } else { "Space".to_string() },
                configured_frame_len_range,
                kernel_bytes_at_start,
                self.rx_pending.len(),
                pending_hex,
                pending_truncated,
            );
        }
        if self.port.is_none() {
            self.reconnect();
            return ReceiveDataOutcome::TransportHandled;
        }

        // `SerialPort::read` 的 timeout 是单次 read 超时。这里另设整帧截止时间，
        // 防止设备持续零星发送字节时每次 read 都重新获得一个完整超时窗口。
        let deadline = Instant::now() + self.serial_config.read_timeout;
        let mut read_call = 0u32;
        let mut discarded_secondary_noise = 0usize;
        let raw_frame = loop {
            if self.current_run == RunLocation::Secondary {
                discarded_secondary_noise = discarded_secondary_noise.saturating_add(
                    resync_secondary_rx_pending(&mut self.rx_pending, &self.port_config),
                );
                if discarded_secondary_noise >= self.read_buf.len() {
                    break std::mem::take(&mut self.rx_pending);
                }
            }

            if let Some(frame_len) = complete_frame_len(
                &self.rx_pending,
                &self.current_run,
                &self.run_on,
                configured_response_frame_len(
                    &self.rx_pending,
                    &self.port_config,
                    self.index,
                    &self.current_run,
                    &self.run_on,
                ),
            ) {
                break self.rx_pending.drain(..frame_len).collect::<Vec<_>>();
            }

            let direct_configured_min = self.port_config.devices.get(self.index).map(|device| {
                configured_protocol_frame_len(&self.rx_pending, 0, device.config.data_len as usize)
            });
            if is_complete_short_direct_candidate(
                &self.rx_pending,
                &self.current_run,
                &self.run_on,
                direct_configured_min,
            ) {
                // 临时主机的短直连帧或巧合命中转发前缀的直连帧，只在驱动队列确实为空时
                // 提前结束，否则继续读取完整转发帧。
                std::thread::sleep(FORWARD_PREFIX_GRACE);
                let no_more_bytes = self
                    .port
                    .as_ref()
                    .is_some_and(|port| matches!(port.bytes_to_read(), Ok(0)));
                if no_more_bytes {
                    let frame_len = self.rx_pending[2] as usize + 5;
                    break self.rx_pending.drain(..frame_len).collect::<Vec<_>>();
                }
            }

            if self.rx_pending.len() >= self.read_buf.len() {
                break std::mem::take(&mut self.rx_pending);
            }

            read_call = read_call.saturating_add(1);
            let pending_before = self.rx_pending.len();
            let kernel_bytes_before = frame_diagnostics
                .then(|| {
                    self.port
                        .as_ref()
                        .and_then(|port| port.bytes_to_read().ok())
                })
                .flatten();
            let read_started = Instant::now();
            let read_result = {
                let port = self.port.as_mut().expect("端口已在读取前检查");
                read_before_deadline(port.as_mut(), &mut self.read_buf, deadline)
            };
            let read_elapsed = read_started.elapsed();
            let kernel_bytes_after = frame_diagnostics
                .then(|| {
                    self.port
                        .as_ref()
                        .and_then(|port| port.bytes_to_read().ok())
                })
                .flatten();
            match read_result {
                Ok(0) => {
                    if frame_diagnostics {
                        info!(
                            "[串口读取块诊断] port={} seq={} attempt={} read_call={} result=empty read_len=0 elapsed_us={} kernel_bytes_before={:?} kernel_bytes_after={:?} pending_before={} pending_after={} deadline_remaining_ms={}",
                            self.serial_config.port_name,
                            sequence,
                            attempt,
                            read_call,
                            read_elapsed.as_micros(),
                            kernel_bytes_before,
                            kernel_bytes_after,
                            pending_before,
                            self.rx_pending.len(),
                            deadline.saturating_duration_since(Instant::now()).as_millis(),
                        );
                    }
                    if self.rx_pending.is_empty() {
                        if frame_diagnostics {
                            info!(
                                "[串口接收诊断结束] port={} seq={} attempt={} device_id={} index={} result=read_timeout read_calls={} elapsed_ms={} pending_len=0 kernel_bytes_after={:?}",
                                self.serial_config.port_name,
                                sequence,
                                attempt,
                                device_id,
                                self.index,
                                read_call,
                                receive_started.elapsed().as_millis(),
                                kernel_bytes_after,
                            );
                        }
                        return ReceiveDataOutcome::Retryable(QueryFailure::ReadTimeout);
                    }
                    break std::mem::take(&mut self.rx_pending);
                }
                Ok(n) => {
                    self.rx_pending.extend_from_slice(&self.read_buf[..n]);
                    if frame_diagnostics {
                        let (chunk_hex, chunk_truncated) =
                            format_hex_preview(&self.read_buf[..n], BAD_FRAME_LOG_MAX_BYTES);
                        info!(
                            "[串口读取块诊断] port={} seq={} attempt={} read_call={} result=data read_len={} elapsed_us={} kernel_bytes_before={:?} kernel_bytes_after={:?} pending_before={} pending_after={} chunk_zero_bytes={} chunk_all_zero={} chunk_hex={:?} chunk_truncated={} deadline_remaining_ms={}",
                            self.serial_config.port_name,
                            sequence,
                            attempt,
                            read_call,
                            n,
                            read_elapsed.as_micros(),
                            kernel_bytes_before,
                            kernel_bytes_after,
                            pending_before,
                            self.rx_pending.len(),
                            self.read_buf[..n].iter().filter(|byte| **byte == 0).count(),
                            self.read_buf[..n].iter().all(|byte| *byte == 0),
                            chunk_hex,
                            chunk_truncated,
                            deadline.saturating_duration_since(Instant::now()).as_millis(),
                        );
                    }
                }
                Err(error) if error.kind() == ErrorKind::TimedOut => {
                    if frame_diagnostics {
                        info!(
                            "[串口读取块诊断] port={} seq={} attempt={} read_call={} result=timeout read_len=0 elapsed_us={} kernel_bytes_before={:?} kernel_bytes_after={:?} pending_before={} pending_after={} deadline_remaining_ms={}",
                            self.serial_config.port_name,
                            sequence,
                            attempt,
                            read_call,
                            read_elapsed.as_micros(),
                            kernel_bytes_before,
                            kernel_bytes_after,
                            pending_before,
                            self.rx_pending.len(),
                            deadline.saturating_duration_since(Instant::now()).as_millis(),
                        );
                    }
                    if self.rx_pending.is_empty() {
                        if frame_diagnostics {
                            info!(
                                "[串口接收诊断结束] port={} seq={} attempt={} device_id={} index={} result=read_timeout read_calls={} elapsed_ms={} pending_len=0 kernel_bytes_after={:?}",
                                self.serial_config.port_name,
                                sequence,
                                attempt,
                                device_id,
                                self.index,
                                read_call,
                                receive_started.elapsed().as_millis(),
                                kernel_bytes_after,
                            );
                        }
                        return ReceiveDataOutcome::Retryable(QueryFailure::ReadTimeout);
                    }
                    break std::mem::take(&mut self.rx_pending);
                }
                Err(error) => {
                    let error_kind = error.kind();
                    let error_text = error.to_string();
                    error!(
                        "[串口读取错误] port={} seq={} attempt={} device_id={} index={} role={:?} phase=read_frame read_call={} elapsed_ms={} pending_len={} error_kind={:?} error={:?} action=close_publish_all_offline_reconnect",
                        self.serial_config.port_name,
                        sequence,
                        attempt,
                        device_id,
                        self.index,
                        self.current_run,
                        read_call,
                        receive_started.elapsed().as_millis(),
                        self.rx_pending.len(),
                        error_kind,
                        error_text,
                    );
                    self.log_record(format!(
                        "串口读取错误: index={} error_kind={:?} error={:?}",
                        self.index, error_kind, error_text
                    ));
                    self.port = None;
                    self.rx_pending.clear();
                    self.reconnect();
                    return ReceiveDataOutcome::TransportHandled;
                }
            }
        };

        if raw_frame.is_empty() {
            if frame_diagnostics {
                info!(
                    "[串口接收诊断结束] port={} seq={} attempt={} device_id={} index={} result=read_timeout reason=empty_raw_frame read_calls={} elapsed_ms={}",
                    self.serial_config.port_name,
                    sequence,
                    attempt,
                    device_id,
                    self.index,
                    read_call,
                    receive_started.elapsed().as_millis(),
                );
            }
            return ReceiveDataOutcome::Retryable(QueryFailure::ReadTimeout);
        }

        // ---- 提取有效数据切片 ----
        let (frame, device_attributed) = self.extract_frame(&raw_frame);
        let discarded_tail_len = self.rx_pending.len();
        let (discarded_tail_hex, discarded_tail_truncated) =
            format_hex_preview(&self.rx_pending, BAD_FRAME_LOG_MAX_BYTES);
        // 主机发送查询时只接受本轮的一帧响应。任何粘连尾部都属于迟到/重复数据，
        // 必须丢弃，防止下一台设备的轮询错误消费；备机被动监听则保留后续帧。
        if self.current_run == RunLocation::Primary {
            self.rx_pending.clear();
        }
        if frame_diagnostics {
            let (raw_hex, raw_truncated) = format_hex_preview(&raw_frame, BAD_FRAME_LOG_MAX_BYTES);
            let (frame_hex, frame_truncated) = format_hex_preview(&frame, BAD_FRAME_LOG_MAX_BYTES);
            let leading_zero_bytes = frame.iter().take_while(|byte| **byte == 0).count();
            let zero_bytes = frame.iter().filter(|byte| **byte == 0).count();
            info!(
                "[串口组帧诊断] port={} seq={} attempt={} device_id={} index={} read_calls={} raw_len={} raw_hex={:?} raw_truncated={} frame_len={} frame_hex={:?} frame_truncated={} declared_len={:?} expected_from_header={:?} configured_frame_len_range={:?} attributed={} zero_bytes={} all_zero={} leading_zero_bytes={} discarded_tail_len={} discarded_tail_hex={:?} discarded_tail_truncated={} elapsed_ms={}",
                self.serial_config.port_name,
                sequence,
                attempt,
                device_id,
                self.index,
                read_call,
                raw_frame.len(),
                raw_hex,
                raw_truncated,
                frame.len(),
                frame_hex,
                frame_truncated,
                frame.get(2),
                frame.get(2).map(|len| *len as usize + 5),
                configured_frame_len_range,
                device_attributed,
                zero_bytes,
                !frame.is_empty() && zero_bytes == frame.len(),
                leading_zero_bytes,
                discarded_tail_len,
                discarded_tail_hex,
                discarded_tail_truncated,
                receive_started.elapsed().as_millis(),
            );
        }

        // 备机监听到的无有效转发头数据无法归属到具体设备，不能沿用旧 index。
        if !device_attributed {
            if frame_diagnostics {
                info!(
                    "[串口接收诊断结束] port={} seq={} attempt={} device_id={} index={} result=unattributed_frame frame_len={} read_calls={} elapsed_ms={}",
                    self.serial_config.port_name,
                    sequence,
                    attempt,
                    device_id,
                    self.index,
                    frame.len(),
                    read_call,
                    receive_started.elapsed().as_millis(),
                );
            }
            self.handle_unattributed_frame(&frame);
            return ReceiveDataOutcome::UnattributedHandled;
        }

        // 备机模式下已禁用设备的转发帧直接忽略，不广播也不将其标记在线（P3-4）。
        if self.current_run == RunLocation::Secondary
            && self
                .device_states
                .get(self.index)
                .is_some_and(|state| !state.is_enabled)
        {
            let configured_data_len = self
                .port_config
                .devices
                .get(self.index)
                .map(|dev| dev.config.data_len as usize);
            let frame_valid = configured_data_len
                .map(|data_len| is_valid_direct_frame_for_data_len(&frame, data_len))
                .unwrap_or_else(|| {
                    !is_all_zero(&frame) && protocol::parse_data_packet(&frame).is_ok()
                });
            if frame_valid {
                let now = Instant::now();
                self.log_unattributed_recovery(now, frame.len());
                self.time_out_count = 0;
                self.parse_fail_count = 0;
                self.check_secondary_device_staleness(now);
            }
            return ReceiveDataOutcome::DisabledDeviceIgnored;
        }

        // ---- 解析并校验数据帧（拒绝全零帧和短于配置长度的直连帧）----
        let parse_result = protocol::parse_data_packet(&frame).and_then(|packet| {
            if is_all_zero(&frame) {
                return Err("全零无效帧");
            }
            if let Some(dev) = self.port_config.devices.get(self.index) {
                let min_len =
                    configured_protocol_frame_len(&frame, 0, dev.config.data_len as usize);
                if frame.len() < min_len {
                    return Err("数据帧短于配置长度");
                }
            }
            Ok(packet)
        });
        match parse_result {
            Ok(packet) => {
                if frame_diagnostics {
                    info!(
                        "[串口接收诊断结束] port={} seq={} attempt={} device_id={} index={} result=success frame_len={} response_addr={:?} response_cmd={:?} read_calls={} elapsed_ms={} action=publish_good_value",
                        self.serial_config.port_name,
                        sequence,
                        attempt,
                        device_id,
                        self.index,
                        frame.len(),
                        frame.first(),
                        frame.get(1),
                        read_call,
                        receive_started.elapsed().as_millis(),
                    );
                }
                self.handle_valid_packet(packet, frame);
                ReceiveDataOutcome::Success
            }
            Err(reason) => {
                if frame_diagnostics {
                    info!(
                        "[串口接收诊断结束] port={} seq={} attempt={} device_id={} index={} result=bad_frame reason={:?} frame_len={} response_addr={:?} response_cmd={:?} read_calls={} elapsed_ms={}",
                        self.serial_config.port_name,
                        sequence,
                        attempt,
                        device_id,
                        self.index,
                        reason,
                        frame.len(),
                        frame.first(),
                        frame.get(1),
                        read_call,
                        receive_started.elapsed().as_millis(),
                    );
                }
                ReceiveDataOutcome::Retryable(QueryFailure::BadFrame {
                    reason: reason.to_string(),
                    frame,
                })
            }
        }
    }

    fn handle_valid_packet(&mut self, packet: protocol::DataPacket, frame: Vec<u8>) {
        // 只有长度与校验和均有效的完整帧才能证明通信恢复。
        let now = Instant::now();
        self.log_device_recovery(now, frame.len());
        self.log_unattributed_recovery(now, frame.len());
        self.device_states[self.index].timeout_count = 0;
        self.time_out_count = 0;
        self.device_states[self.index].parse_fail_count = 0;
        self.parse_fail_count = 0;
        self.device_states[self.index].last_valid_at = Some(now);
        self.device_states[self.index].secondary_stale_offline = false;

        let dev = &self.port_config.devices[self.index];
        let parsed = protocol::parse_status(&packet.status, &dev.records);
        if logging::serial_frame_logs_enabled() {
            info!(
                "串口 {} 解析数据: {:?}",
                self.serial_config.port_name, parsed
            );
        }
        let status = DeviceStatus {
            id: dev.config.com_index as u64,
            device_id: dev.config.device_id,
            com: self.port_config.port_number.clone(),
            com_status: true,
            device_status: true,
            value: parsed,
            raw_data: frame,
        };
        let seq = self.latest_status_cache.update(status.clone());

        if self.device_states[self.index].should_broadcast(&packet.status, true, true) {
            self.broadcaster.broadcast_sequenced(seq, status);
        }

        if self.current_run == RunLocation::Secondary {
            self.check_secondary_device_staleness(now);
        }
    }

    /// 从一段完整原始帧中提取协议数据帧。
    ///
    /// 备机模式下会解析转发头以更新 `index`，并剥离前缀。
    /// 如果当前由备机临时升级为主机，仅当原始帧本身不是合法直连帧、且剥离 9 字节转发前缀后
    /// 匹配已配置设备并能通过完整数据包校验时，才判定真正主机已恢复并切回备机。
    fn extract_frame(&mut self, raw_frame: &[u8]) -> (Vec<u8>, bool) {
        if self.current_run == RunLocation::Primary && self.run_on == RunLocation::Secondary {
            let is_valid_direct = self
                .port_config
                .devices
                .get(self.index)
                .map(|dev| {
                    is_valid_direct_frame_for_data_len(raw_frame, dev.config.data_len as usize)
                })
                .unwrap_or_else(|| {
                    !is_all_zero(raw_frame) && protocol::parse_data_packet(raw_frame).is_ok()
                });
            if is_valid_direct {
                return (raw_frame.to_vec(), true);
            }

            if let Some((data_start, device_index)) = validated_forward_data_start(raw_frame)
                .and_then(|data_start| {
                    let device_addr = raw_frame[0];
                    self.port_config
                        .devices
                        .iter()
                        .position(|dev| dev.config.device_id == device_addr)
                        .map(|device_index| (data_start, device_index))
                })
            {
                let payload = &raw_frame[data_start..];
                let forwarded_data_len =
                    self.port_config.devices[device_index].config.data_len as usize;
                if is_valid_direct_frame_for_data_len(payload, forwarded_data_len) {
                    self.switch_role(RunLocation::Secondary, "检测到主机转发帧，切回备机");
                    self.index = device_index;
                    return (payload.to_vec(), true);
                }
            }

            return (raw_frame.to_vec(), true);
        }

        if self.current_run == RunLocation::Secondary {
            let forwarded = validated_forward_data_start(raw_frame).and_then(|data_start| {
                let device_addr = raw_frame[0];
                self.port_config
                    .devices
                    .iter()
                    .position(|dev| dev.config.device_id == device_addr)
                    .map(|device_index| (data_start, device_index))
            });
            if let Some((data_start, device_index)) = forwarded {
                self.index = device_index;
                let data = &raw_frame[data_start..];
                let effective_len = if data.len() >= 4 {
                    (data[2] as usize + 5).min(data.len())
                } else {
                    data.len()
                };
                (data[..effective_len].to_vec(), true)
            } else {
                (raw_frame.to_vec(), false)
            }
        } else {
            (raw_frame.to_vec(), true)
        }
    }

    /// 备机收到无法通过转发头归属到设备的数据时，只累计端口级故障。
    fn handle_unattributed_frame(&mut self, frame: &[u8]) {
        self.parse_fail_count += 1;
        self.time_out_count += 1;

        let now = Instant::now();
        let action = self
            .unattributed_failure_log
            .record_failure(DeviceFailureKind::BadFrame, now);
        let (frame_hex, truncated) = format_hex_preview(frame, BAD_FRAME_LOG_MAX_BYTES);
        match action {
            FailureLogAction::Immediate(stats) => {
                warn!(
                    "[串口无法归属帧] port={} role={:?} reason={:?} frame_len={} frame_hex={:?} truncated={} duration_ms={} bad_frames={} action=port_failure_count_incremented",
                    self.serial_config.port_name,
                    self.current_run,
                    "无有效转发头或设备地址未知",
                    frame.len(),
                    frame_hex,
                    truncated,
                    stats.duration.as_millis(),
                    stats.bad_frames,
                );
                if stats.total_failures() == 1 {
                    self.log_record(format!(
                        "收到无法归属帧: reason={:?} frame_len={}",
                        "无有效转发头或设备地址未知",
                        frame.len()
                    ));
                }
            }
            FailureLogAction::Summary(stats) => warn!(
                "[串口无法归属帧持续] port={} role={:?} duration_s={} bad_frames={} suppressed={} last_frame_len={} last_frame_hex={:?} truncated={}",
                self.serial_config.port_name,
                self.current_run,
                stats.duration.as_secs(),
                stats.bad_frames,
                stats.suppressed,
                frame.len(),
                frame_hex,
                truncated,
            ),
            FailureLogAction::Suppressed => {}
        }

        if self.current_run == RunLocation::Secondary {
            self.check_secondary_device_staleness(now);
        }

        if self.time_out_count > threshold::PORT_FAILOVER_TIMEOUT
            && self.current_run == RunLocation::Secondary
            && self.run_on == RunLocation::Secondary
        {
            self.switch_role(RunLocation::Primary, "无法归属的坏帧过多，备机升级为主机");
        }
    }

    fn handle_invalid_frame_with_context(
        &mut self,
        reason: &str,
        frame: &[u8],
        context: Option<&QueryFailureContext>,
        com_status: bool,
    ) {
        self.device_states[self.index].parse_fail_count += 1;
        self.parse_fail_count += 1;

        // 坏帧不能证明设备在线；复用超时路径更新离线状态和故障计数。
        self.handle_device_failure(
            DeviceFailureKind::BadFrame,
            Some(reason),
            Some(frame),
            Instant::now(),
            context,
            com_status,
        );

        // 连续解析失败过多时尝试主备切换。
        if self.parse_fail_count > threshold::PARSE_FAIL_FAILOVER
            && self.current_run == RunLocation::Primary
            && self.run_on == RunLocation::Secondary
        {
            self.switch_role(RunLocation::Secondary, "解析失败过多，切换为备机");
        }
    }

    fn handle_timeout_with_context(
        &mut self,
        context: Option<&QueryFailureContext>,
        com_status: bool,
    ) {
        if self.current_run == RunLocation::Secondary {
            self.handle_secondary_read_timeout(Instant::now());
            return;
        }
        self.handle_device_failure(
            DeviceFailureKind::ReadTimeout,
            None,
            None,
            Instant::now(),
            context,
            com_status,
        );
    }

    /// 备机模式下读取超时只累加端口级超时计数用于主机失联切换，绝不误归因到 `self.index`。
    fn handle_secondary_read_timeout(&mut self, now: Instant) {
        self.time_out_count += 1;
        self.check_secondary_device_staleness(now);

        if self.time_out_count > threshold::PORT_FAILOVER_TIMEOUT
            && self.current_run == RunLocation::Secondary
            && self.run_on == RunLocation::Secondary
        {
            self.switch_role(RunLocation::Primary, "超时过多，备机升级为主机");
        }
    }

    /// 备机模式下单台设备静默离线判定阈值。
    pub(crate) fn secondary_device_stale_threshold(&self) -> Duration {
        let enabled_devices = self
            .device_states
            .iter()
            .filter(|state| state.is_enabled)
            .count()
            .max(1) as u32;
        let per_device_budget = self
            .serial_config
            .read_timeout
            .saturating_mul(2)
            .saturating_add(SECONDARY_PER_DEVICE_POLL_OVERHEAD);
        let full_scan = per_device_budget.saturating_mul(enabled_devices);
        full_scan
            .saturating_mul(SECONDARY_STALE_SCAN_CYCLES)
            .min(SECONDARY_MAX_STALE_THRESHOLD)
    }

    /// 备机模式下周期性检查启用设备的静默时长，仅将真正超过扫描阈值的静默设备标为离线。
    pub(crate) fn check_secondary_device_staleness(&mut self, now: Instant) {
        if self.current_run != RunLocation::Secondary
            || !self.port_config.status
            || self.port.is_none()
        {
            return;
        }
        let threshold = self.secondary_device_stale_threshold();
        let com_status = self.port.is_some();

        for index in 0..self.device_states.len() {
            if !self.device_states[index].is_enabled
                || self.device_states[index].secondary_stale_offline
            {
                continue;
            }
            let tracking_since = self.device_states[index].secondary_tracking_since;
            let reference = self.device_states[index]
                .last_valid_at
                .map_or(tracking_since, |last_valid| last_valid.max(tracking_since));
            let silence = now.saturating_duration_since(reference);
            if silence >= threshold {
                self.device_states[index].secondary_stale_offline = true;
                let device_id = self.port_config.devices[index].config.device_id;
                warn!(
                    "[备机设备静默离线] port={} device_id={} index={} silence_ms={} threshold_ms={} had_valid_frame={} action=publish_zero_bad_no_communication",
                    self.serial_config.port_name,
                    device_id,
                    index,
                    silence.as_millis(),
                    threshold.as_millis(),
                    self.device_states[index].last_valid_at.is_some(),
                );
                self.log_record(format!(
                    "备机设备静默离线: device_id={} silence_ms={} threshold_ms={}",
                    device_id,
                    silence.as_millis(),
                    threshold.as_millis(),
                ));
                self.send_zero_status_for_index(index, com_status, false);
            }
        }
    }

    fn commit_query_failure(
        &mut self,
        failure: QueryFailure,
        context: Option<&QueryFailureContext>,
    ) {
        self.commit_query_failure_with_com_status(failure, context, true);
    }

    fn commit_query_failure_with_com_status(
        &mut self,
        failure: QueryFailure,
        context: Option<&QueryFailureContext>,
        com_status: bool,
    ) {
        match failure {
            QueryFailure::ReadTimeout => self.handle_timeout_with_context(context, com_status),
            QueryFailure::BadFrame { reason, frame } => {
                self.handle_invalid_frame_with_context(&reason, &frame, context, com_status);
            }
        }
    }

    fn handle_device_failure(
        &mut self,
        kind: DeviceFailureKind,
        reason: Option<&str>,
        frame: Option<&[u8]>,
        now: Instant,
        context: Option<&QueryFailureContext>,
        com_status: bool,
    ) {
        self.device_states[self.index].timeout_count += 1;
        self.time_out_count += 1;

        self.log_device_failure(kind, reason, frame, now, context);

        self.send_zero_status(com_status, false);

        // 超时过多时尝试主备切换
        if self.time_out_count > threshold::PORT_FAILOVER_TIMEOUT
            && self.current_run == RunLocation::Secondary
            && self.run_on == RunLocation::Secondary
        {
            self.switch_role(RunLocation::Primary, "超时过多，备机升级为主机");
        }
    }

    fn log_device_failure(
        &mut self,
        kind: DeviceFailureKind,
        reason: Option<&str>,
        frame: Option<&[u8]>,
        now: Instant,
        context: Option<&QueryFailureContext>,
    ) {
        let index = self.index;
        let dev = &self.port_config.devices[index];
        let device_id = dev.config.device_id;
        let affected_points = dev.records.len();
        let consecutive = self.device_states[index].timeout_count;
        let parse_failures = self.device_states[index].parse_fail_count;
        let attempts = context.map(|value| value.attempts).unwrap_or(1);
        let first_cause = context
            .map(|value| value.first_failure.cause_name())
            .unwrap_or("-");
        let first_reason = context
            .and_then(|value| value.first_failure.reason())
            .unwrap_or("-");
        let first_frame = context
            .and_then(|value| value.first_failure.frame())
            .unwrap_or_default();
        let first_frame_len = first_frame.len();
        let (first_frame_hex, first_frame_truncated) =
            format_hex_preview(first_frame, BAD_FRAME_LOG_MAX_BYTES);
        let action = self.device_states[index]
            .failure_log
            .record_failure(kind, now);

        match action {
            FailureLogAction::Immediate(stats) => {
                match kind {
                    DeviceFailureKind::ReadTimeout => warn!(
                        "[串口通信异常] port={} device_id={} index={} role={:?} cause=read_timeout timeout_ms={} attempts={} first_cause={} first_reason={:?} first_frame_len={} first_frame_hex={:?} first_frame_truncated={} final_cause=read_timeout consecutive={} affected_points={} action=publish_zero_bad_no_communication",
                        self.serial_config.port_name,
                        device_id,
                        index,
                        self.current_run,
                        self.serial_config.read_timeout.as_millis(),
                        attempts,
                        first_cause,
                        first_reason,
                        first_frame_len,
                        first_frame_hex,
                        first_frame_truncated,
                        consecutive,
                        affected_points,
                    ),
                    DeviceFailureKind::BadFrame => {
                        let frame = frame.unwrap_or_default();
                        let details =
                            bad_frame_log_details(reason.unwrap_or("未知解析错误"), frame);
                        warn!(
                            "[串口坏帧] port={} device_id={} index={} role={:?} reason={:?} frame_len={} frame_hex={:?} truncated={} attempts={} first_cause={} first_reason={:?} first_frame_len={} first_frame_hex={:?} first_frame_truncated={} final_cause=bad_frame consecutive={} parse_failures={} affected_points={} action=publish_zero_bad_no_communication",
                            self.serial_config.port_name,
                            device_id,
                            index,
                            self.current_run,
                            details.reason,
                            details.frame_len,
                            details.frame_hex,
                            details.truncated,
                            attempts,
                            first_cause,
                            first_reason,
                            first_frame_len,
                            first_frame_hex,
                            first_frame_truncated,
                            consecutive,
                            parse_failures,
                            affected_points,
                        );
                    }
                }

                if stats.total_failures() == 1 {
                    self.log_record(format!(
                        "设备通信异常: device_id={} attempts={} first_cause={} final_cause={} action=publish_zero_bad_no_communication",
                        device_id,
                        attempts,
                        first_cause,
                        device_failure_kind_name(kind)
                    ));
                }
            }
            FailureLogAction::Summary(stats) => warn!(
                "[串口异常持续] port={} device_id={} index={} role={:?} duration_s={} timeouts={} bad_frames={} suppressed={} consecutive={} last_attempts={} last_first_cause={} current_cause={} action=publish_zero_bad_no_communication",
                self.serial_config.port_name,
                device_id,
                index,
                self.current_run,
                stats.duration.as_secs(),
                stats.timeouts,
                stats.bad_frames,
                stats.suppressed,
                consecutive,
                attempts,
                first_cause,
                device_failure_kind_name(kind),
            ),
            FailureLogAction::Suppressed => {}
        }
    }

    fn log_query_retry_success(
        &mut self,
        index: usize,
        first_failure: &QueryFailure,
        exchange_duration: Duration,
        now: Instant,
    ) {
        let action = self.device_states[index]
            .query_retry_log
            .record_retry_success(first_failure.kind(), now);
        let device_id = self.port_config.devices[index].config.device_id;

        match action {
            QueryRetryLogAction::Immediate(stats) => match first_failure {
                QueryFailure::ReadTimeout => warn!(
                    "[串口查询补发成功] port={} device_id={} index={} role={:?} cause=read_timeout attempts=2 exchange_duration_ms={} retries_succeeded={} action=keep_good_state",
                    self.serial_config.port_name,
                    device_id,
                    index,
                    self.current_run,
                    exchange_duration.as_millis(),
                    stats.retries_succeeded,
                ),
                QueryFailure::BadFrame { reason, frame } => {
                    let details = bad_frame_log_details(reason, frame);
                    warn!(
                        "[串口查询补发成功] port={} device_id={} index={} role={:?} cause=bad_frame reason={:?} frame_len={} frame_hex={:?} truncated={} attempts=2 exchange_duration_ms={} retries_succeeded={} action=keep_good_state",
                        self.serial_config.port_name,
                        device_id,
                        index,
                        self.current_run,
                        details.reason,
                        details.frame_len,
                        details.frame_hex,
                        details.truncated,
                        exchange_duration.as_millis(),
                        stats.retries_succeeded,
                    );
                }
            },
            QueryRetryLogAction::Summary(stats) => {
                let reason = first_failure.reason().unwrap_or("-");
                let frame = first_failure.frame().unwrap_or_default();
                let (frame_hex, truncated) = format_hex_preview(frame, BAD_FRAME_LOG_MAX_BYTES);
                warn!(
                    "[串口查询补发持续] port={} device_id={} index={} role={:?} duration_s={} retries_succeeded={} first_timeouts={} first_bad_frames={} suppressed={} last_cause={} last_reason={:?} last_frame_len={} last_frame_hex={:?} truncated={} attempts=2 exchange_duration_ms={} action=keep_good_state",
                    self.serial_config.port_name,
                    device_id,
                    index,
                    self.current_run,
                    stats.duration.as_secs(),
                    stats.retries_succeeded,
                    stats.first_timeouts,
                    stats.first_bad_frames,
                    stats.suppressed,
                    first_failure.cause_name(),
                    reason,
                    frame.len(),
                    frame_hex,
                    truncated,
                    exchange_duration.as_millis(),
                );
            }
            QueryRetryLogAction::Suppressed => {}
        }
    }

    fn log_device_recovery(&mut self, now: Instant, frame_len: usize) {
        let index = self.index;
        let device_id = self.port_config.devices[index].config.device_id;
        let Some(stats) = self.device_states[index].failure_log.recover(now) else {
            return;
        };

        info!(
            "[串口通信恢复] port={} device_id={} index={} role={:?} duration_ms={} timeouts={} bad_frames={} suppressed={} valid_frame_len={} action=publish_good_value",
            self.serial_config.port_name,
            device_id,
            index,
            self.current_run,
            stats.duration.as_millis(),
            stats.timeouts,
            stats.bad_frames,
            stats.suppressed,
            frame_len,
        );
        self.log_record(format!(
            "设备通信恢复: device_id={} duration_ms={} timeouts={} bad_frames={}",
            device_id,
            stats.duration.as_millis(),
            stats.timeouts,
            stats.bad_frames
        ));
    }

    fn log_unattributed_recovery(&mut self, now: Instant, frame_len: usize) {
        let Some(stats) = self.unattributed_failure_log.recover(now) else {
            return;
        };

        info!(
            "[串口转发恢复] port={} role={:?} duration_ms={} bad_frames={} suppressed={} valid_frame_len={}",
            self.serial_config.port_name,
            self.current_run,
            stats.duration.as_millis(),
            stats.bad_frames,
            stats.suppressed,
            frame_len,
        );
        self.log_record(format!(
            "串口转发恢复: duration_ms={} bad_frames={}",
            stats.duration.as_millis(),
            stats.bad_frames
        ));
    }

    /// 执行主备角色切换，重置所有故障计数器并记录日志。
    fn switch_role(&mut self, new_role: RunLocation, reason: &str) {
        let old = if self.current_run == RunLocation::Primary {
            "主机"
        } else {
            "备机"
        };
        let new = if new_role == RunLocation::Primary {
            "主机"
        } else {
            "备机"
        };
        let msg = format!("角色切换 {} → {}：{}", old, new, reason);

        warn!("{}", msg);
        self.log_record(msg);

        self.current_run = new_role;

        // 重置所有故障计数器，避免切换后立即再次触发
        let now = Instant::now();
        self.time_out_count = 0;
        self.parse_fail_count = 0;
        if self.current_run == RunLocation::Secondary {
            self.secondary_started_at = now;
        }
        for state in &mut self.device_states {
            state.timeout_count = 0;
            state.parse_fail_count = 0;
            if self.current_run == RunLocation::Secondary {
                state.secondary_tracking_since = now;
                state.secondary_stale_offline = false;
            }
        }
    }
}

pub(crate) fn contains_command_ack(data: &[u8]) -> bool {
    data.windows(COMMAND_ACK_BYTES.len())
        .any(|window| window == COMMAND_ACK_BYTES)
}

fn serial_error_to_io(error: serialport::Error) -> io::Error {
    io::Error::other(error.to_string())
}

fn io_error_with_context(error: io::Error, context: String) -> io::Error {
    let kind = error.kind();
    io::Error::new(kind, format!("{context} error={error}"))
}

/// 在统一截止时间内执行一次 read，并在结束后恢复端口原始超时配置。
fn read_before_deadline(
    port: &mut dyn SerialPort,
    buffer: &mut [u8],
    deadline: Instant,
) -> io::Result<usize> {
    let remaining = deadline.saturating_duration_since(Instant::now());
    if remaining.is_zero() {
        return Err(io::Error::new(
            ErrorKind::TimedOut,
            "frame read deadline elapsed",
        ));
    }

    let original_timeout = port.timeout();
    port.set_timeout(remaining).map_err(serial_error_to_io)?;
    let result = port.read(buffer);
    let restore_result = port
        .set_timeout(original_timeout)
        .map_err(serial_error_to_io);
    match (result, restore_result) {
        (_, Err(error)) => Err(error),
        (result, Ok(())) => result,
    }
}

/// 在统一截止时间内写完一段数据，避免 `write_all` 的逐次超时被零星写入反复续期。
fn write_all_before_deadline(
    port: &mut dyn SerialPort,
    mut data: &[u8],
    deadline: Instant,
) -> io::Result<()> {
    while !data.is_empty() {
        let remaining = deadline.saturating_duration_since(Instant::now());
        if remaining.is_zero() {
            return Err(io::Error::new(
                ErrorKind::TimedOut,
                "serial write deadline elapsed",
            ));
        }

        let original_timeout = port.timeout();
        port.set_timeout(remaining).map_err(serial_error_to_io)?;
        let result = port.write(data);
        let restore_result = port
            .set_timeout(original_timeout)
            .map_err(serial_error_to_io);
        let written = match (result, restore_result) {
            (_, Err(error)) => return Err(error),
            (result, Ok(())) => result?,
        };
        if written == 0 {
            return Err(io::Error::new(
                ErrorKind::WriteZero,
                "serial write returned zero bytes",
            ));
        }
        data = &data[written..];
    }
    Ok(())
}

fn wire_duration(byte_count: usize, baud_rate: u32) -> Duration {
    if byte_count == 0 || baud_rate == 0 {
        return Duration::ZERO;
    }
    // 起始位 + 8 数据位 + 校验位 + 最多 2 个停止位，使用 12 bit/byte 的保守值。
    let bit_count = (byte_count as u128).saturating_mul(12);
    let nanos = bit_count
        .saturating_mul(1_000_000_000)
        .div_ceil(u128::from(baud_rate))
        .min(u128::from(u64::MAX));
    Duration::from_nanos(nanos as u64)
}

fn transmit_wire_budget(byte_count: usize, baud_rate: u32) -> Duration {
    wire_duration(byte_count, baud_rate)
        .saturating_add(wire_duration(byte_count.min(16), baud_rate))
}

fn minimum_transmit_timeout(byte_count: usize, baud_rate: u32) -> Duration {
    transmit_wire_budget(byte_count, baud_rate).saturating_add(Duration::from_millis(100))
}

fn transmit_timeout(byte_count: usize, baud_rate: u32, configured: Duration) -> Duration {
    let wire_budget = transmit_wire_budget(byte_count, baud_rate);
    // 读取超时只是一个可复用的 I/O 余量，不得因为它大于发送保护上限就把所有
    // 短命令误判为“帧过长”。余量限制在剩余的 5 秒总预算内。
    let remaining_budget = MAX_TRANSMIT_TIMEOUT.saturating_sub(wire_budget);
    let io_slack = configured
        .max(Duration::from_millis(100))
        .min(remaining_budget);
    wire_budget.saturating_add(io_slack)
}

/// 等待驱动缓冲中的数据按线速发送完成。固定余量覆盖 XR17/USB 串口从驱动队列
/// 到 UART 的调度延迟，同时由调用方截止时间限制最长等待时间。
fn wait_for_output_settle(byte_count: usize, baud_rate: u32, deadline: Instant) -> io::Result<()> {
    let settle = wire_duration(byte_count, baud_rate).saturating_add(TRANSMIT_SETTLE_MARGIN);
    let remaining = deadline.saturating_duration_since(Instant::now());
    if settle > remaining {
        return Err(io::Error::new(
            ErrorKind::TimedOut,
            "serial output settle deadline elapsed",
        ));
    }
    if !settle.is_zero() {
        std::thread::sleep(settle);
    }
    Ok(())
}

// ============================================================
//  帧长度计算
// ============================================================

fn complete_frame_len(
    buf: &[u8],
    current_run: &RunLocation,
    run_on: &RunLocation,
    configured_minimum: Option<usize>,
) -> Option<usize> {
    if buf.len() < 3 {
        return None;
    }
    let expected = expected_frame_len(buf, current_run, run_on)?;
    let target = configured_minimum
        .map(|minimum| expected.max(minimum))
        .unwrap_or(expected);
    (buf.len() >= target).then_some(target)
}

fn configured_response_frame_len(
    buf: &[u8],
    port_config: &SerialPortConfig,
    current_index: usize,
    current_run: &RunLocation,
    run_on: &RunLocation,
) -> Option<usize> {
    let accepts_forwarded_frame =
        *current_run == RunLocation::Secondary || *run_on == RunLocation::Secondary;
    if accepts_forwarded_frame {
        let Some(data_start) = validated_forward_data_start(buf) else {
            return (*current_run == RunLocation::Primary)
                .then(|| {
                    port_config.devices.get(current_index).map(|device| {
                        configured_protocol_frame_len(buf, 0, device.config.data_len as usize)
                    })
                })
                .flatten();
        };
        let device_id = *buf.first()?;
        return port_config
            .devices
            .iter()
            .find(|device| device.config.device_id == device_id)
            .map(|device| {
                data_start
                    + configured_protocol_frame_len(
                        buf,
                        data_start,
                        device.config.data_len as usize,
                    )
            });
    }

    (*current_run == RunLocation::Primary)
        .then(|| {
            port_config.devices.get(current_index).map(|device| {
                configured_protocol_frame_len(buf, 0, device.config.data_len as usize)
            })
        })
        .flatten()
}

/// 同时兼容两种已投入使用的 `data_len` 含义：
/// - 等于协议 Len 字段：总长为 `data_len + 5`；
/// - 等于实际状态区长度（Len + 1）：总长为 `data_len + 4`。
fn configured_protocol_frame_len(
    buf: &[u8],
    data_start: usize,
    configured_data_len: usize,
) -> usize {
    let overhead = match buf.get(data_start + 2) {
        Some(declared_len) if *declared_len as usize + 1 == configured_data_len => {
            RESPONSE_FRAME_OVERHEAD_WITH_STATUS_LEN
        }
        _ => RESPONSE_FRAME_OVERHEAD,
    };
    configured_data_len + overhead
}

/// 根据已读数据估算期望的完整帧长度。
///
/// 帧格式 `[Addr][CMD][Len][Status×(Len+1)][CRC]`，总长 = Len + 5。
/// 备机模式下仅认可有效转发前缀，绝不回退到直连帧 `buf[2] + 5` 切片。
fn expected_frame_len(
    buf: &[u8],
    current_run: &RunLocation,
    run_on: &RunLocation,
) -> Option<usize> {
    let total = buf.len();
    let accepts_forwarded_frame =
        *current_run == RunLocation::Secondary || *run_on == RunLocation::Secondary;

    if accepts_forwarded_frame {
        if let Some(data_start) = validated_forward_data_start(buf) {
            if data_start + 3 <= total {
                let len_byte = buf[data_start + 2] as usize;
                return Some(data_start + len_byte + 5);
            }
            return None;
        }

        // 备机模式绝不回退到直连帧 `buf[2] + 5` 切片。
        if *current_run == RunLocation::Secondary {
            return None;
        }

        // 临时主机在收齐固定长度的转发头前不能把头部第 3 字节误当成数据帧长度。
        if total < FORWARD_PREFIX_LEN {
            return None;
        }
    }

    // 普通直连帧：直接取 buf[2] 作为 Len。
    let len_byte = buf[2] as usize;
    Some(len_byte + 5)
}

fn is_all_zero(data: &[u8]) -> bool {
    data.iter().all(|&byte| byte == 0)
}

fn is_valid_direct_frame_for_data_len(frame: &[u8], configured_data_len: usize) -> bool {
    if frame.len() < 4 || is_all_zero(frame) {
        return false;
    }
    let min_len = configured_protocol_frame_len(frame, 0, configured_data_len);
    frame.len() >= min_len && protocol::parse_data_packet(frame).is_ok()
}

fn is_complete_short_direct_candidate(
    buf: &[u8],
    current_run: &RunLocation,
    run_on: &RunLocation,
    configured_minimum: Option<usize>,
) -> bool {
    if *current_run != RunLocation::Primary || *run_on != RunLocation::Secondary || buf.len() < 3 {
        return false;
    }

    let expected = buf[2] as usize + 5;
    if buf.len() != expected {
        return false;
    }
    let needs_direct_disambiguation =
        expected < FORWARD_PREFIX_LEN || validated_forward_data_start(buf).is_some();
    if !needs_direct_disambiguation {
        return false;
    }
    if configured_minimum.is_some_and(|min_len| expected < min_len) {
        return false;
    }
    let candidate = &buf[..expected];
    !is_all_zero(candidate) && protocol::parse_data_packet(candidate).is_ok()
}

/// 仅接受固定的 `[7字节非全零有效校验头][00 00]` 转发前缀。
fn validated_forward_data_start(buf: &[u8]) -> Option<usize> {
    if buf.len() < FORWARD_PREFIX_LEN
        || is_all_zero(&buf[..FORWARD_HEADER_LEN])
        || buf[FORWARD_HEADER_LEN..FORWARD_PREFIX_LEN] != [0, 0]
        || !protocol::verify_checksum(&buf[..FORWARD_HEADER_LEN])
    {
        return None;
    }
    Some(FORWARD_PREFIX_LEN)
}

fn matches_configured_forward_header(slice: &[u8], port_config: &SerialPortConfig) -> bool {
    validated_forward_data_start(slice).is_some()
        && port_config
            .devices
            .iter()
            .any(|dev| dev.config.device_id == slice[0])
}

/// 备机模式下对 `rx_pending` 执行转发前缀重同步。
///
/// 若偏移 0 不是已配置设备的有效转发前缀，则向后扫描最早的有效转发前缀并丢弃前导噪声；
/// 若缓冲区内不存在任何有效转发前缀，则最多保留尾部 `FORWARD_PREFIX_LEN - 1` 字节
/// 以承接跨两次 `read()` 到达的半截前缀，丢弃更早的噪声字节。
fn resync_secondary_rx_pending(rx_pending: &mut Vec<u8>, port_config: &SerialPortConfig) -> usize {
    if rx_pending.len() < FORWARD_PREFIX_LEN {
        return 0;
    }
    let max_offset = rx_pending.len() - FORWARD_PREFIX_LEN;
    for offset in 0..=max_offset {
        if matches_configured_forward_header(&rx_pending[offset..], port_config) {
            if offset > 0 {
                rx_pending.drain(..offset);
            }
            return offset;
        }
    }
    let keep = FORWARD_PREFIX_LEN - 1;
    let discard = rx_pending.len().saturating_sub(keep);
    if discard > 0 {
        rx_pending.drain(..discard);
    }
    discard
}

// ============================================================
//  日志辅助
// ============================================================

/// 将字节序列格式化为十六进制字符串（空格分隔）。
fn format_hex(data: &[u8]) -> String {
    data.iter()
        .map(|b| format!("{:02X}", b))
        .collect::<Vec<_>>()
        .join(" ")
}

fn format_hex_preview(data: &[u8], max_bytes: usize) -> (String, bool) {
    let preview_len = data.len().min(max_bytes);
    (format_hex(&data[..preview_len]), data.len() > preview_len)
}

#[derive(Debug, PartialEq, Eq)]
struct BadFrameLogDetails {
    reason: String,
    frame_len: usize,
    frame_hex: String,
    truncated: bool,
}

fn bad_frame_log_details(reason: &str, frame: &[u8]) -> BadFrameLogDetails {
    let (frame_hex, truncated) = format_hex_preview(frame, BAD_FRAME_LOG_MAX_BYTES);
    BadFrameLogDetails {
        reason: reason.to_string(),
        frame_len: frame.len(),
        frame_hex,
        truncated,
    }
}

fn device_failure_kind_name(kind: DeviceFailureKind) -> &'static str {
    match kind {
        DeviceFailureKind::ReadTimeout => "read_timeout",
        DeviceFailureKind::BadFrame => "bad_frame",
    }
}

// ============================================================
//  串口打开
// ============================================================

/// 尝试打开串口。
pub(crate) fn open_serial_port(
    port_name: &str,
    baud_rate: u32,
    data_bits: DataBits,
    stop_bits: StopBits,
    parity: Parity,
    read_timeout: Duration,
) -> Result<Box<dyn SerialPort>, serialport::Error> {
    serialport::new(port_name, baud_rate)
        .data_bits(data_bits)
        .stop_bits(stop_bits)
        .parity(parity)
        .timeout(read_timeout)
        .open()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::protocol::cmd;
    use std::collections::HashMap;
    use std::io::Read;

    use crate::csv_parser::{BitIndex, Config as CsvConfig, DeviceConfig, Record};
    use crate::model::Value;
    use serialport::FlowControl;

    fn test_device(device_id: u8) -> DeviceConfig {
        DeviceConfig {
            config: CsvConfig {
                com: "COM1".to_string(),
                baud_rate: 9_600,
                is_special: true,
                com_index: device_id,
                device_id,
                data_len: 3,
                kks_prefix: String::new(),
            },
            records: vec![Record {
                kks: format!("POINT_{device_id}"),
                type_: "uint".to_string(),
                _f_type: String::new(),
                byte_index: 1,
                bit_index: BitIndex::Range(0..=7),
                _def: 0,
                _max: 0,
                _min: 0,
                byte_order: 0,
            }],
        }
    }

    pub(super) fn test_manager(run_on: RunLocation, current_run: RunLocation) -> SerialManager {
        let device = test_device(1);

        SerialManager {
            port: None,
            command_queue: Arc::new(Mutex::new(VecDeque::new())),
            serial_config: SerialConfig::new(
                "COM1".to_string(),
                9_600,
                DataBits::Eight,
                StopBits::One,
                Parity::None,
                Duration::from_millis(100),
            ),
            port_config: SerialPortConfig::new("COM1".to_string(), 9_600, true, vec![device]),
            broadcaster: Broadcaster::new(),
            latest_status_cache: LatestStatusCache::new(),
            device_states: vec![DeviceRuntimeState::new()],
            index: 0,
            run_on,
            current_run,
            time_out_count: 0,
            parse_fail_count: 0,
            system_record: Arc::new(Mutex::new(BoundedVecDeque::new(10))),
            read_buf: vec![0u8; 1024],
            rx_pending: Vec::new(),
            last_reconnect: Instant::now(),
            port_offline_published: false,
            reconnect_failure_log: ReconnectFailureLogState::default(),
            unattributed_failure_log: DeviceFailureLogState::default(),
            receive_sequence: 0,
            secondary_started_at: Instant::now(),
        }
    }

    fn test_manager_with_devices(device_count: u8) -> SerialManager {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        manager.port_config.devices = (1..=device_count).map(test_device).collect();
        manager.device_states = (0..device_count)
            .map(|_| DeviceRuntimeState::new())
            .collect();
        manager
    }

    fn with_checksum(mut bytes: Vec<u8>) -> Vec<u8> {
        let checksum = crate::model::get_sum(&bytes);
        bytes.push(checksum);
        bytes
    }

    #[derive(Debug)]
    enum ReadStep {
        Data(Vec<u8>),
        DelayedData(Duration, Vec<u8>),
        Timeout,
        IoError,
    }

    #[derive(Debug, Default)]
    struct SerialObservations {
        write_attempts: usize,
        writes: Vec<Vec<u8>>,
        input_clears: usize,
        flush_attempts: usize,
    }

    struct ScriptedSerialPort {
        reads: VecDeque<ReadStep>,
        write_results: VecDeque<bool>,
        observations: Arc<Mutex<SerialObservations>>,
        timeout: Duration,
    }

    impl Read for ScriptedSerialPort {
        fn read(&mut self, buffer: &mut [u8]) -> std::io::Result<usize> {
            match self.reads.pop_front().unwrap_or(ReadStep::Timeout) {
                ReadStep::Data(mut data) => {
                    let count = data.len().min(buffer.len());
                    buffer[..count].copy_from_slice(&data[..count]);
                    if count < data.len() {
                        let remaining = data.split_off(count);
                        self.reads.push_front(ReadStep::Data(remaining));
                    }
                    Ok(count)
                }
                ReadStep::DelayedData(delay, mut data) => {
                    if delay > self.timeout {
                        std::thread::sleep(self.timeout);
                        self.reads
                            .push_front(ReadStep::DelayedData(delay - self.timeout, data));
                        return Err(std::io::Error::new(
                            std::io::ErrorKind::TimedOut,
                            "scripted delayed timeout",
                        ));
                    }
                    std::thread::sleep(delay);
                    let count = data.len().min(buffer.len());
                    buffer[..count].copy_from_slice(&data[..count]);
                    if count < data.len() {
                        let remaining = data.split_off(count);
                        self.reads.push_front(ReadStep::Data(remaining));
                    }
                    Ok(count)
                }
                ReadStep::Timeout => Err(std::io::Error::new(
                    std::io::ErrorKind::TimedOut,
                    "scripted timeout",
                )),
                ReadStep::IoError => Err(std::io::Error::new(
                    std::io::ErrorKind::BrokenPipe,
                    "scripted I/O error",
                )),
            }
        }
    }

    impl std::io::Write for ScriptedSerialPort {
        fn write(&mut self, buffer: &[u8]) -> std::io::Result<usize> {
            let succeeds = self.write_results.pop_front().unwrap_or(true);
            let mut observations = self.observations.lock().unwrap();
            observations.write_attempts += 1;
            observations.writes.push(buffer.to_vec());
            if succeeds {
                Ok(buffer.len())
            } else {
                Err(std::io::Error::new(
                    std::io::ErrorKind::BrokenPipe,
                    "scripted write failure",
                ))
            }
        }

        fn flush(&mut self) -> std::io::Result<()> {
            self.observations.lock().unwrap().flush_attempts += 1;
            Ok(())
        }
    }

    impl SerialPort for ScriptedSerialPort {
        fn name(&self) -> Option<String> {
            Some("scripted".to_string())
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
            self.timeout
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
            self.timeout = timeout;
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
            Ok(0)
        }

        fn bytes_to_write(&self) -> serialport::Result<u32> {
            Ok(0)
        }

        fn clear(&self, buffer_to_clear: ClearBuffer) -> serialport::Result<()> {
            if matches!(buffer_to_clear, ClearBuffer::Input | ClearBuffer::All) {
                self.observations.lock().unwrap().input_clears += 1;
            }
            Ok(())
        }

        fn try_clone(&self) -> serialport::Result<Box<dyn SerialPort>> {
            Err(serialport::Error::new(
                serialport::ErrorKind::Unknown,
                "scripted port cannot be cloned",
            ))
        }

        fn set_break(&self) -> serialport::Result<()> {
            Ok(())
        }

        fn clear_break(&self) -> serialport::Result<()> {
            Ok(())
        }
    }

    fn install_scripted_port(
        manager: &mut SerialManager,
        reads: Vec<ReadStep>,
        write_results: Vec<bool>,
    ) -> Arc<Mutex<SerialObservations>> {
        let observations = Arc::new(Mutex::new(SerialObservations::default()));
        manager.port = Some(Box::new(ScriptedSerialPort {
            reads: reads.into(),
            write_results: write_results.into(),
            observations: observations.clone(),
            timeout: manager.serial_config.read_timeout,
        }));
        observations
    }

    fn status_query() -> SendData {
        let mut command = vec![
            1,
            cmd::READ_STATUS,
            cmd::READ_SUBCMD,
            cmd::STATUS_PAGE,
            cmd::STATUS_OFFSET,
            3,
        ];
        command.push(crate::model::get_sum(&command));
        SendData {
            device_id: 1,
            command,
        }
    }

    fn valid_status_frame(device_id: u8, command: u8) -> Vec<u8> {
        with_checksum(vec![device_id, command, 2, 7, 8, 9])
    }

    fn forwarded_status_frame(device_id: u8) -> Vec<u8> {
        let mut frame = with_checksum(vec![device_id, 2, 3, 4, 5, 6]);
        frame.extend_from_slice(&[0, 0]);
        frame.extend_from_slice(&valid_status_frame(device_id, cmd::READ_STATUS));
        frame
    }

    fn run_auto_query(manager: &mut SerialManager) {
        let query = status_query();
        manager.prepare_automatic_query(query.device_id as u8, manager.index);
        assert!(manager.send_command(query.clone()));
        manager.receive_query_with_retry(query);
    }

    #[test]
    fn configured_response_length_supports_both_data_len_meanings_and_modes() {
        let direct_manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        assert_eq!(
            configured_response_frame_len(
                &[0, 0, 3],
                &direct_manager.port_config,
                0,
                &direct_manager.current_run,
                &direct_manager.run_on,
            ),
            Some(3 + RESPONSE_FRAME_OVERHEAD)
        );
        assert_eq!(
            configured_response_frame_len(
                &[0, 0, 2],
                &direct_manager.port_config,
                0,
                &direct_manager.current_run,
                &direct_manager.run_on,
            ),
            Some(3 + RESPONSE_FRAME_OVERHEAD_WITH_STATUS_LEN)
        );

        let forwarded_manager = test_manager(RunLocation::Secondary, RunLocation::Secondary);
        let mut forwarded = forwarded_status_frame(1);
        assert_eq!(
            configured_response_frame_len(
                &forwarded,
                &forwarded_manager.port_config,
                0,
                &forwarded_manager.current_run,
                &forwarded_manager.run_on,
            ),
            Some(FORWARD_PREFIX_LEN + 3 + RESPONSE_FRAME_OVERHEAD_WITH_STATUS_LEN)
        );

        forwarded[FORWARD_PREFIX_LEN + 2] = 3;
        assert_eq!(
            configured_response_frame_len(
                &forwarded,
                &forwarded_manager.port_config,
                0,
                &forwarded_manager.current_run,
                &forwarded_manager.run_on,
            ),
            Some(FORWARD_PREFIX_LEN + 3 + RESPONSE_FRAME_OVERHEAD)
        );

        // 配置在备机、当前临时切为主机时仍可能接收转发帧。
        let temporary_primary = test_manager(RunLocation::Secondary, RunLocation::Primary);
        assert_eq!(
            configured_response_frame_len(
                &forwarded,
                &temporary_primary.port_config,
                0,
                &temporary_primary.current_run,
                &temporary_primary.run_on,
            ),
            Some(FORWARD_PREFIX_LEN + 3 + RESPONSE_FRAME_OVERHEAD)
        );
    }

    #[test]
    fn command_ack_detects_exact_reply() {
        assert!(contains_command_ack(&[0x00, 0x50, 0x50]));
    }

    #[test]
    fn command_ack_detects_embedded_reply() {
        assert!(contains_command_ack(&[0xAA, 0x00, 0x50, 0x50, 0xBB]));
    }

    #[test]
    fn command_ack_rejects_partial_or_reordered_reply() {
        assert!(!contains_command_ack(&[]));
        assert!(!contains_command_ack(&[0x00, 0x50]));
        assert!(!contains_command_ack(&[0x50, 0x50, 0x00]));
    }

    #[test]
    fn device_failure_log_records_first_event_suppresses_and_summarizes() {
        let mut state = DeviceFailureLogState::default();
        let started = Instant::now();

        assert!(matches!(
            state.record_failure(DeviceFailureKind::ReadTimeout, started),
            FailureLogAction::Immediate(FailureEpisodeStats {
                timeouts: 1,
                bad_frames: 0,
                ..
            })
        ));
        assert_eq!(
            state.record_failure(
                DeviceFailureKind::ReadTimeout,
                started + Duration::from_secs(1)
            ),
            FailureLogAction::Suppressed
        );

        let FailureLogAction::Summary(stats) = state.record_failure(
            DeviceFailureKind::ReadTimeout,
            started + FAILURE_LOG_SUMMARY_INTERVAL,
        ) else {
            panic!("60 秒后应生成持续异常汇总");
        };
        assert_eq!(stats.timeouts, 3);
        assert_eq!(stats.bad_frames, 0);
        assert_eq!(stats.suppressed, 1);
    }

    #[test]
    fn device_failure_log_records_first_bad_frame_during_timeout_episode() {
        let mut state = DeviceFailureLogState::default();
        let started = Instant::now();
        state.record_failure(DeviceFailureKind::ReadTimeout, started);

        let FailureLogAction::Immediate(stats) = state.record_failure(
            DeviceFailureKind::BadFrame,
            started + Duration::from_secs(1),
        ) else {
            panic!("同一故障周期内的首次坏帧应立即记录");
        };
        assert_eq!(stats.timeouts, 1);
        assert_eq!(stats.bad_frames, 1);
    }

    #[test]
    fn device_failure_log_recovery_returns_totals_and_resets_episode() {
        let mut state = DeviceFailureLogState::default();
        let started = Instant::now();
        state.record_failure(DeviceFailureKind::ReadTimeout, started);
        state.record_failure(
            DeviceFailureKind::BadFrame,
            started + Duration::from_secs(1),
        );

        let stats = state
            .recover(started + Duration::from_secs(5))
            .expect("故障后应生成恢复统计");
        assert_eq!(stats.duration, Duration::from_secs(5));
        assert_eq!(stats.timeouts, 1);
        assert_eq!(stats.bad_frames, 1);
        assert!(state.recover(started + Duration::from_secs(6)).is_none());
        assert!(matches!(
            state.record_failure(
                DeviceFailureKind::ReadTimeout,
                started + Duration::from_secs(7)
            ),
            FailureLogAction::Immediate(_)
        ));
    }

    #[test]
    fn query_retry_log_limits_intermittent_successes_until_quiet_period() {
        let mut state = QueryRetryLogState::default();
        let started = Instant::now();

        assert!(matches!(
            state.record_retry_success(DeviceFailureKind::ReadTimeout, started),
            QueryRetryLogAction::Immediate(QueryRetryEpisodeStats {
                retries_succeeded: 1,
                first_timeouts: 1,
                first_bad_frames: 0,
                ..
            })
        ));
        assert_eq!(
            state.record_retry_success(
                DeviceFailureKind::ReadTimeout,
                started + Duration::from_secs(1)
            ),
            QueryRetryLogAction::Suppressed
        );
        assert!(matches!(
            state.record_retry_success(
                DeviceFailureKind::BadFrame,
                started + Duration::from_secs(2)
            ),
            QueryRetryLogAction::Immediate(QueryRetryEpisodeStats {
                retries_succeeded: 3,
                first_timeouts: 2,
                first_bad_frames: 1,
                ..
            })
        ));

        assert_eq!(
            state.record_retry_success(
                DeviceFailureKind::ReadTimeout,
                started + Duration::from_secs(30)
            ),
            QueryRetryLogAction::Suppressed
        );

        let QueryRetryLogAction::Summary(summary) = state.record_retry_success(
            DeviceFailureKind::BadFrame,
            started + Duration::from_secs(62),
        ) else {
            panic!("60 秒后应生成查询补发持续汇总");
        };
        assert_eq!(summary.retries_succeeded, 5);
        assert_eq!(summary.first_timeouts, 3);
        assert_eq!(summary.first_bad_frames, 2);
        assert_eq!(summary.suppressed, 2);

        // 距离上次补发满 60 秒后，新的补发应开始全新的周期并立即记录。
        assert!(matches!(
            state.record_retry_success(
                DeviceFailureKind::ReadTimeout,
                started + Duration::from_secs(122)
            ),
            QueryRetryLogAction::Immediate(QueryRetryEpisodeStats {
                retries_succeeded: 1,
                first_timeouts: 1,
                first_bad_frames: 0,
                suppressed: 0,
                ..
            })
        ));
    }

    #[test]
    fn reconnect_log_reports_error_changes_summaries_and_recovery() {
        let mut state = ReconnectFailureLogState::default();
        let started = Instant::now();

        assert!(matches!(
            state.record_failure("not found", started),
            ReconnectLogAction::Immediate(_)
        ));
        assert_eq!(
            state.record_failure("not found", started + Duration::from_secs(10)),
            ReconnectLogAction::Suppressed
        );
        assert!(matches!(
            state.record_failure("permission denied", started + Duration::from_secs(20)),
            ReconnectLogAction::Immediate(ReconnectEpisodeStats { attempts: 3, .. })
        ));

        let ReconnectLogAction::Summary(stats) =
            state.record_failure("permission denied", started + Duration::from_secs(80))
        else {
            panic!("错误类型不变且超过 60 秒后应生成汇总");
        };
        assert_eq!(stats.attempts, 4);
        assert_eq!(stats.suppressed, 1);
        assert_eq!(stats.last_error, "permission denied");

        let recovered = state
            .recover(started + Duration::from_secs(90))
            .expect("重连成功应返回故障周期统计");
        assert_eq!(recovered.attempts, 4);
        assert_eq!(recovered.duration, Duration::from_secs(90));
        assert!(state.recover(started + Duration::from_secs(91)).is_none());
    }

    #[test]
    fn bad_frame_details_preserve_reason_and_truncate_to_64_bytes() {
        let frame: Vec<u8> = (0..100).collect();
        let details = bad_frame_log_details("校验和不匹配", &frame);

        assert_eq!(details.reason, "校验和不匹配");
        assert_eq!(details.frame_len, 100);
        assert!(details.truncated);
        assert_eq!(details.frame_hex.split_whitespace().count(), 64);
        assert_eq!(details.frame_hex, format_hex(&frame[..64]));

        let short = bad_frame_log_details("数据帧过短", &[1, 2, 3]);
        assert!(!short.truncated);
        assert_eq!(short.frame_hex, "01 02 03");
    }

    #[test]
    fn should_broadcast_data_changed() {
        let mut state = DeviceRuntimeState::new();
        assert!(state.should_broadcast(&[1, 2, 3], true, true));
    }

    #[test]
    fn should_broadcast_same_data_below_threshold() {
        let mut state = DeviceRuntimeState::new();
        state.should_broadcast(&[1, 2, 3], true, true); // 第一次, 更新 last_data
                                                        // 连续发送相同数据, 次数不到阈值, 不推送
        for _ in 0..threshold::SAME_DATA_BROADCAST - 1 {
            assert!(!state.should_broadcast(&[1, 2, 3], true, true));
        }
    }

    #[test]
    fn should_broadcast_same_data_at_threshold() {
        let mut state = DeviceRuntimeState::new();
        state.should_broadcast(&[1, 2, 3], true, true); // 第一次
                                                        // 到达阈值时推送
        for _ in 0..threshold::SAME_DATA_BROADCAST - 1 {
            state.should_broadcast(&[1, 2, 3], true, true);
        }
        assert!(state.should_broadcast(&[1, 2, 3], true, true)); // 第 SAME_DATA_BROADCAST 次
    }

    #[test]
    fn should_broadcast_reset_on_change() {
        let mut state = DeviceRuntimeState::new();
        state.should_broadcast(&[1, 2, 3], true, true);
        // 发几次相同数据
        state.should_broadcast(&[1, 2, 3], true, true);
        state.should_broadcast(&[1, 2, 3], true, true);
        // 新数据 → 立即推送, 且计数器重置
        assert!(state.should_broadcast(&[4, 5, 6], true, true));
        // 再次发相同数据, 重新计数
        assert!(!state.should_broadcast(&[4, 5, 6], true, true));
    }

    #[test]
    fn cache_updates_even_when_same_data_is_not_broadcast() {
        let cache = LatestStatusCache::new();
        let mut state = DeviceRuntimeState::new();

        let first = DeviceStatus {
            id: 1,
            device_id: 1,
            com: "COM1".to_string(),
            com_status: true,
            device_status: true,
            value: HashMap::from([("a".to_string(), Value::UInt(1))]),
            raw_data: vec![1, 2, 3],
        };
        cache.update(first);
        assert!(state.should_broadcast(&[1, 2, 3], true, true));

        let second = DeviceStatus {
            id: 1,
            device_id: 1,
            com: "COM1".to_string(),
            com_status: true,
            device_status: true,
            value: HashMap::from([("a".to_string(), Value::UInt(2))]),
            raw_data: vec![1, 2, 3],
        };
        cache.update(second);
        assert!(!state.should_broadcast(&[1, 2, 3], true, true));

        let snapshot = cache.snapshot_statuses();
        assert_eq!(snapshot.len(), 1);
        assert_eq!(snapshot[0].value.get("a"), Some(&Value::UInt(2)));
    }

    #[test]
    fn status_change_broadcasts_even_when_payload_is_unchanged() {
        let mut state = DeviceRuntimeState::new();
        assert!(state.should_broadcast(&[0, 0, 0], true, true));
        assert!(!state.should_broadcast(&[0, 0, 0], true, true));
        assert!(state.should_broadcast(&[0, 0, 0], true, false));
    }

    #[test]
    fn direct_frame_with_double_zero_does_not_trigger_failback() {
        let mut manager = test_manager(RunLocation::Secondary, RunLocation::Primary);
        let frame = with_checksum(vec![1, 0x08, 2, 0, 0, 0]);

        let (extracted, attributed) = manager.extract_frame(&frame);

        assert_eq!(extracted, frame);
        assert!(attributed);
        assert_eq!(manager.current_run, RunLocation::Primary);
    }

    #[test]
    fn short_direct_frame_uses_fast_completion_only_for_temporary_primary() {
        let frame = with_checksum(vec![1, 0x08, 2, 0, 0, 0]);

        assert!(is_complete_short_direct_candidate(
            &frame,
            &RunLocation::Primary,
            &RunLocation::Secondary,
            Some(7),
        ));
        assert!(!is_complete_short_direct_candidate(
            &frame,
            &RunLocation::Secondary,
            &RunLocation::Secondary,
            Some(7),
        ));
        assert!(!is_complete_short_direct_candidate(
            &frame,
            &RunLocation::Primary,
            &RunLocation::Primary,
            Some(7),
        ));
    }

    #[test]
    fn valid_forward_header_triggers_failback_and_is_removed() {
        let mut manager = test_manager(RunLocation::Secondary, RunLocation::Primary);
        let header = with_checksum(vec![1, 2, 3, 4, 5, 6]);
        let payload = with_checksum(vec![1, 0x08, 2, 7, 8, 9]);
        let mut frame = header;
        frame.extend_from_slice(&[0, 0]);
        frame.extend_from_slice(&payload);

        let (extracted, attributed) = manager.extract_frame(&frame);

        assert_eq!(extracted, payload);
        assert!(attributed);
        assert_eq!(manager.current_run, RunLocation::Secondary);
    }

    #[test]
    fn secondary_preserves_and_processes_two_forwarded_frames_from_one_read() {
        let mut manager = test_manager_with_devices(2);
        manager.run_on = RunLocation::Secondary;
        manager.current_run = RunLocation::Secondary;
        let mut combined = forwarded_status_frame(1);
        combined.extend_from_slice(&forwarded_status_frame(2));
        install_scripted_port(&mut manager, vec![ReadStep::Data(combined)], vec![]);
        let mut rx = manager.broadcaster.subscribe();

        manager.receive_data();
        manager.receive_data();

        let first = rx.try_recv().expect("第一帧应广播").status;
        let second = rx.try_recv().expect("粘连的第二帧应在下一轮广播").status;
        assert_eq!((first.device_id, second.device_id), (1, 2));
        assert!(first.device_status && second.device_status);
        assert!(manager.rx_pending.is_empty());
    }

    #[test]
    fn primary_consumes_only_one_frame_and_discards_stale_tail() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let first = valid_status_frame(1, cmd::READ_STATUS);
        let mut combined = first.clone();
        combined.extend_from_slice(&valid_status_frame(1, cmd::READ_STATUS));
        let observations =
            install_scripted_port(&mut manager, vec![ReadStep::Data(combined)], vec![true]);

        run_auto_query(&mut manager);

        assert_eq!(observations.lock().unwrap().write_attempts, 1);
        assert!(manager.rx_pending.is_empty());
        let cached = manager.latest_status_cache.snapshot_statuses();
        assert_eq!(cached.len(), 1);
        assert_eq!(cached[0].raw_data, first);
        assert!(cached[0].device_status);
    }

    #[test]
    fn frame_read_uses_one_total_deadline_across_trickled_bytes() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        manager.serial_config.read_timeout = Duration::from_millis(50);
        let frame = valid_status_frame(1, cmd::READ_STATUS);
        let reads = frame
            .into_iter()
            .map(|byte| ReadStep::DelayedData(Duration::from_millis(20), vec![byte]))
            .collect();
        install_scripted_port(&mut manager, reads, vec![]);

        let started = Instant::now();
        let outcome = manager.receive_data_attempt(1);

        assert!(started.elapsed() < Duration::from_millis(120));
        assert!(matches!(
            outcome,
            ReceiveDataOutcome::Retryable(QueryFailure::BadFrame { .. })
        ));
    }

    #[test]
    fn normal_send_uses_bounded_settle_without_flush() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        manager.port_config.is_special = false;
        let observations = install_scripted_port(&mut manager, vec![], vec![true, true]);

        assert!(manager.send_command(status_query()));

        let observations = observations.lock().unwrap();
        assert_eq!(observations.write_attempts, 2);
        assert_eq!(observations.flush_attempts, 0);
        assert_eq!(observations.writes[0], vec![1]);
        assert_eq!(observations.writes[1].len(), 6);
    }

    #[test]
    fn send_diagnostic_context_preserves_io_error_kind() {
        let error = io_error_with_context(
            io::Error::new(ErrorKind::TimedOut, "driver write timed out"),
            "stage=write data_len=7 elapsed_us=123".to_string(),
        );

        assert_eq!(error.kind(), ErrorKind::TimedOut);
        assert_eq!(
            error.to_string(),
            "stage=write data_len=7 elapsed_us=123 error=driver write timed out"
        );
    }

    #[test]
    fn long_read_timeout_does_not_reject_a_short_transmit() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        manager.serial_config.read_timeout = Duration::from_secs(10);
        let observations = install_scripted_port(&mut manager, vec![], vec![true]);

        assert!(manager.send_command(status_query()));

        let observations = observations.lock().unwrap();
        assert_eq!(observations.write_attempts, 1);
        assert_eq!(observations.writes[0].len(), 7);
    }

    #[test]
    fn configured_length_prevents_zero_noise_from_becoming_a_valid_short_frame() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        install_scripted_port(&mut manager, vec![ReadStep::Data(vec![0; 7])], vec![]);

        let outcome = manager.receive_data_attempt(1);

        match outcome {
            ReceiveDataOutcome::Retryable(QueryFailure::BadFrame { reason, frame }) => {
                assert_eq!(reason, "数据帧长度不匹配");
                assert_eq!(frame, vec![0; 7]);
            }
            _ => panic!("零噪声必须作为坏帧返回"),
        }
        assert!(manager.latest_status_cache.is_empty());
    }

    #[test]
    fn unattributed_secondary_frame_does_not_mark_previous_device_offline() {
        let mut manager = test_manager(RunLocation::Secondary, RunLocation::Secondary);
        let mut rx = manager.broadcaster.subscribe();
        let noise = vec![0xAA, 0xBB, 0xCC, 0xDD];

        let (_, attributed) = manager.extract_frame(&noise);
        assert!(!attributed);
        manager.handle_unattributed_frame(&noise);

        assert_eq!(manager.time_out_count, 1);
        assert_eq!(manager.device_states[0].timeout_count, 0);
        assert!(manager.latest_status_cache.is_empty());
        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
    }

    #[test]
    fn invalid_frame_marks_device_offline() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let mut rx = manager.broadcaster.subscribe();

        manager.handle_invalid_frame_with_context("校验和不匹配", &[1, 2, 3, 4], None, true);

        assert_eq!(manager.time_out_count, 1);
        assert_eq!(manager.device_states[0].timeout_count, 1);
        let status = rx.try_recv().expect("离线状态应立即广播").status;
        assert!(!status.device_status);
        assert!(!manager.latest_status_cache.snapshot_statuses()[0].device_status);
    }

    #[test]
    fn first_timeout_still_marks_device_offline_immediately() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let mut rx = manager.broadcaster.subscribe();

        manager.handle_timeout_with_context(None, true);

        assert_eq!(manager.time_out_count, 1);
        assert_eq!(manager.device_states[0].timeout_count, 1);
        let status = rx.try_recv().expect("首次超时仍应立即广播离线状态").status;
        assert!(status.com_status);
        assert!(!status.device_status);
        assert!(!manager.latest_status_cache.snapshot_statuses()[0].device_status);
    }

    #[test]
    fn read_io_error_marks_every_device_offline_once_during_reconnect_cooldown() {
        let mut manager = test_manager_with_devices(3);
        let mut rx = manager.broadcaster.subscribe();

        // 先为每台设备发布非零有效值，模拟运行中整口掉线。
        for index in 0..manager.port_config.devices.len() {
            manager.index = index;
            let device_id = manager.port_config.devices[index].config.device_id;
            let frame = valid_status_frame(device_id, cmd::READ_STATUS);
            let packet = protocol::parse_data_packet(&frame).expect("测试有效帧应能解析");
            manager.handle_valid_packet(packet, frame);
        }
        while rx.try_recv().is_ok() {}

        manager.index = 1;
        manager.last_reconnect = Instant::now();
        install_scripted_port(&mut manager, vec![ReadStep::IoError], vec![]);

        manager.receive_data();

        assert!(manager.port.is_none(), "读取错误后应先释放失效句柄");
        assert!(manager.port_offline_published);
        assert_eq!(manager.index, 1, "整口置零不应改变当前轮询索引");
        assert!(manager
            .device_states
            .iter()
            .all(|state| state.timeout_count == 0 && state.parse_fail_count == 0));

        let mut offline = Vec::new();
        while let Ok(entry) = rx.try_recv() {
            offline.push(entry.status);
        }
        offline.sort_by_key(|status| status.device_id);
        assert_eq!(offline.len(), 3);
        for status in &offline {
            assert!(!status.com_status);
            assert!(!status.device_status);
            assert_eq!(
                status.value.get(&format!("POINT_{}", status.device_id)),
                Some(&Value::UInt(0))
            );
        }

        let cached = manager.latest_status_cache.snapshot_statuses();
        assert_eq!(cached.len(), 3);
        assert!(cached
            .iter()
            .all(|status| !status.com_status && !status.device_status));

        // 冷却期再次进入重连路径，不应重复广播整口离线。
        manager.receive_data();
        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
    }

    #[test]
    fn initial_query_write_failure_marks_every_device_offline() {
        let mut manager = test_manager_with_devices(3);
        let mut rx = manager.broadcaster.subscribe();
        manager.last_reconnect = Instant::now();
        install_scripted_port(&mut manager, vec![], vec![false]);

        assert!(!manager.send_command(status_query()));

        let mut device_ids = Vec::new();
        while let Ok(entry) = rx.try_recv() {
            assert!(!entry.status.com_status);
            assert!(!entry.status.device_status);
            device_ids.push(entry.status.device_id);
        }
        device_ids.sort_unstable();
        assert_eq!(device_ids, vec![1, 2, 3]);
    }

    #[test]
    fn command_ack_io_error_releases_port_and_marks_every_device_offline() {
        let mut manager = test_manager_with_devices(2);
        let mut rx = manager.broadcaster.subscribe();
        manager.last_reconnect = Instant::now();
        install_scripted_port(&mut manager, vec![ReadStep::IoError], vec![]);

        assert!(!manager.receive_command_ack(None));
        assert!(manager.port.is_none());

        let mut device_ids = Vec::new();
        while let Ok(entry) = rx.try_recv() {
            assert!(!entry.status.com_status);
            assert!(!entry.status.device_status);
            device_ids.push(entry.status.device_id);
        }
        device_ids.sort_unstable();
        assert_eq!(device_ids, vec![1, 2]);
    }

    #[test]
    fn valid_frame_recovers_only_the_responding_device_after_port_offline() {
        let mut manager = test_manager_with_devices(2);
        manager.publish_port_offline_once();
        manager.port_offline_published = false; // 模拟串口已经重新打开

        manager.index = 0;
        let frame = valid_status_frame(1, cmd::READ_STATUS);
        let packet = protocol::parse_data_packet(&frame).expect("测试有效帧应能解析");
        manager.handle_valid_packet(packet, frame);

        let cached = manager.latest_status_cache.snapshot_statuses();
        let device_1 = cached
            .iter()
            .find(|status| status.device_id == 1)
            .expect("设备1应存在缓存");
        let device_2 = cached
            .iter()
            .find(|status| status.device_id == 2)
            .expect("设备2应存在缓存");
        assert!(device_1.com_status && device_1.device_status);
        assert!(!device_2.com_status && !device_2.device_status);
    }

    #[test]
    fn active_port_disable_publishes_every_device_offline() {
        let mut manager = test_manager_with_devices(2);
        let mut rx = manager.broadcaster.subscribe();
        for index in 0..2 {
            manager.index = index;
            let frame = valid_status_frame((index + 1) as u8, cmd::READ_STATUS);
            let packet = protocol::parse_data_packet(&frame).unwrap();
            manager.handle_valid_packet(packet, frame);
        }
        while rx.try_recv().is_ok() {}

        manager.publish_port_disabled();

        let statuses: Vec<_> = std::iter::from_fn(|| rx.try_recv().ok())
            .map(|entry| entry.status)
            .collect();
        assert_eq!(statuses.len(), 2);
        assert!(statuses
            .iter()
            .all(|status| !status.com_status && !status.device_status));
        assert!(manager
            .latest_status_cache
            .snapshot_statuses()
            .iter()
            .all(|status| !status.com_status && !status.device_status));
    }

    #[test]
    fn active_device_disable_only_invalidates_selected_device() {
        let mut manager = test_manager_with_devices(2);
        install_scripted_port(&mut manager, vec![], vec![]);
        for index in 0..2 {
            manager.index = index;
            let frame = valid_status_frame((index + 1) as u8, cmd::READ_STATUS);
            let packet = protocol::parse_data_packet(&frame).unwrap();
            manager.handle_valid_packet(packet, frame);
        }

        manager.publish_device_disabled(0);

        let cached = manager.latest_status_cache.snapshot_statuses();
        let first = cached.iter().find(|status| status.device_id == 1).unwrap();
        let second = cached.iter().find(|status| status.device_id == 2).unwrap();
        assert!(first.com_status);
        assert!(!first.device_status);
        assert!(second.com_status && second.device_status);
    }

    #[test]
    fn automatic_query_timeout_then_retry_success_keeps_device_online() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let observations = install_scripted_port(
            &mut manager,
            vec![
                ReadStep::Timeout,
                ReadStep::Data(valid_status_frame(1, cmd::READ_STATUS)),
            ],
            vec![true, true],
        );
        let mut rx = manager.broadcaster.subscribe();

        run_auto_query(&mut manager);

        let observations = observations.lock().unwrap();
        assert_eq!(observations.write_attempts, 2);
        assert_eq!(observations.writes[0], observations.writes[1]);
        assert_eq!(observations.input_clears, 2);
        drop(observations);
        assert_eq!(manager.time_out_count, 0);
        assert_eq!(manager.parse_fail_count, 0);
        assert_eq!(manager.device_states[0].timeout_count, 0);
        assert_eq!(manager.device_states[0].parse_fail_count, 0);
        assert!(manager.system_record.lock().unwrap().is_empty());

        let status = rx.try_recv().expect("补发成功应广播有效值").status;
        assert!(status.com_status);
        assert!(status.device_status);
        assert_eq!(status.raw_data, valid_status_frame(1, cmd::READ_STATUS));
        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
        assert!(manager.latest_status_cache.snapshot_statuses()[0].device_status);
        assert_eq!(
            manager.device_states[0]
                .query_retry_log
                .stats(Instant::now())
                .first_timeouts,
            1
        );
    }

    #[test]
    fn automatic_query_bad_frame_then_retry_success_does_not_commit_failure() {
        let mut bad_frame = valid_status_frame(1, cmd::READ_STATUS);
        *bad_frame.last_mut().unwrap() ^= 0xFF;
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let observations = install_scripted_port(
            &mut manager,
            vec![
                ReadStep::Data(bad_frame),
                ReadStep::Data(valid_status_frame(1, cmd::READ_STATUS)),
            ],
            vec![true, true],
        );

        run_auto_query(&mut manager);

        assert_eq!(observations.lock().unwrap().write_attempts, 2);
        assert_eq!(manager.time_out_count, 0);
        assert_eq!(manager.parse_fail_count, 0);
        assert_eq!(manager.device_states[0].timeout_count, 0);
        assert_eq!(manager.device_states[0].parse_fail_count, 0);
        assert!(manager.system_record.lock().unwrap().is_empty());
        let retry_stats = manager.device_states[0]
            .query_retry_log
            .stats(Instant::now());
        assert_eq!(retry_stats.retries_succeeded, 1);
        assert_eq!(retry_stats.first_bad_frames, 1);
    }

    #[test]
    fn automatic_query_two_timeouts_commit_one_offline_failure() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let observations = install_scripted_port(
            &mut manager,
            vec![ReadStep::Timeout, ReadStep::Timeout],
            vec![true, true],
        );
        let mut rx = manager.broadcaster.subscribe();

        run_auto_query(&mut manager);

        assert_eq!(observations.lock().unwrap().write_attempts, 2);
        assert_eq!(manager.time_out_count, 1);
        assert_eq!(manager.parse_fail_count, 0);
        assert_eq!(manager.device_states[0].timeout_count, 1);
        assert_eq!(manager.device_states[0].failure_log.timeouts, 1);
        assert_eq!(manager.device_states[0].failure_log.bad_frames, 0);
        assert_eq!(manager.system_record.lock().unwrap().len(), 1);
        let status = rx.try_recv().expect("两次超时后应只广播一次离线").status;
        assert!(status.com_status);
        assert!(!status.device_status);
        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
    }

    #[test]
    fn automatic_query_two_bad_frames_commit_one_parse_failure() {
        let mut bad_frame = valid_status_frame(1, cmd::READ_STATUS);
        *bad_frame.last_mut().unwrap() ^= 0xFF;
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let observations = install_scripted_port(
            &mut manager,
            vec![ReadStep::Data(bad_frame.clone()), ReadStep::Data(bad_frame)],
            vec![true, true],
        );
        let mut rx = manager.broadcaster.subscribe();

        run_auto_query(&mut manager);

        assert_eq!(observations.lock().unwrap().write_attempts, 2);
        assert_eq!(manager.time_out_count, 1);
        assert_eq!(manager.parse_fail_count, 1);
        assert_eq!(manager.device_states[0].timeout_count, 1);
        assert_eq!(manager.device_states[0].parse_fail_count, 1);
        assert_eq!(manager.device_states[0].failure_log.timeouts, 0);
        assert_eq!(manager.device_states[0].failure_log.bad_frames, 1);
        assert!(
            !rx.try_recv()
                .expect("两次坏帧后应广播离线")
                .status
                .device_status
        );
        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
    }

    #[test]
    fn automatic_query_final_attempt_determines_failure_counters() {
        let mut bad_frame = valid_status_frame(1, cmd::READ_STATUS);
        *bad_frame.last_mut().unwrap() ^= 0xFF;

        let mut timeout_then_bad = test_manager(RunLocation::Primary, RunLocation::Primary);
        install_scripted_port(
            &mut timeout_then_bad,
            vec![ReadStep::Timeout, ReadStep::Data(bad_frame.clone())],
            vec![true, true],
        );
        run_auto_query(&mut timeout_then_bad);
        assert_eq!(timeout_then_bad.time_out_count, 1);
        assert_eq!(timeout_then_bad.parse_fail_count, 1);
        assert_eq!(timeout_then_bad.device_states[0].failure_log.timeouts, 0);
        assert_eq!(timeout_then_bad.device_states[0].failure_log.bad_frames, 1);

        let mut bad_then_timeout = test_manager(RunLocation::Primary, RunLocation::Primary);
        install_scripted_port(
            &mut bad_then_timeout,
            vec![ReadStep::Data(bad_frame), ReadStep::Timeout],
            vec![true, true],
        );
        run_auto_query(&mut bad_then_timeout);
        assert_eq!(bad_then_timeout.time_out_count, 1);
        assert_eq!(bad_then_timeout.parse_fail_count, 0);
        assert_eq!(bad_then_timeout.device_states[0].failure_log.timeouts, 1);
        assert_eq!(bad_then_timeout.device_states[0].failure_log.bad_frames, 0);
    }

    #[test]
    fn automatic_query_retry_send_failure_commits_first_receive_failure() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let observations =
            install_scripted_port(&mut manager, vec![ReadStep::Timeout], vec![true, false]);
        let mut rx = manager.broadcaster.subscribe();

        run_auto_query(&mut manager);

        assert_eq!(observations.lock().unwrap().write_attempts, 2);
        assert_eq!(manager.time_out_count, 1);
        assert_eq!(manager.parse_fail_count, 0);
        assert_eq!(manager.device_states[0].failure_log.timeouts, 1);
        let status = rx.try_recv().expect("补发写入失败不能丢失离线通知").status;
        assert!(!status.com_status);
        assert!(!status.device_status);
        let cached = manager.latest_status_cache.snapshot_statuses();
        assert_eq!(cached.len(), 1);
        assert!(!cached[0].com_status);
        assert!(!cached[0].device_status);
        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
    }

    #[test]
    fn automatic_query_first_attempt_success_sends_only_once() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let observations = install_scripted_port(
            &mut manager,
            vec![ReadStep::Data(valid_status_frame(1, cmd::READ_STATUS))],
            vec![true],
        );

        run_auto_query(&mut manager);

        let observations = observations.lock().unwrap();
        assert_eq!(observations.write_attempts, 1);
        assert_eq!(observations.input_clears, 1);
        drop(observations);
        assert_eq!(manager.time_out_count, 0);
        assert_eq!(manager.parse_fail_count, 0);
        assert!(manager.device_states[0]
            .query_retry_log
            .started_at
            .is_none());
    }

    #[test]
    fn automatic_query_io_error_does_not_trigger_active_retry() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        let observations = install_scripted_port(&mut manager, vec![ReadStep::IoError], vec![true]);

        run_auto_query(&mut manager);

        assert_eq!(observations.lock().unwrap().write_attempts, 1);
        assert_eq!(manager.time_out_count, 0);
        assert_eq!(manager.parse_fail_count, 0);
        assert_eq!(manager.device_states[0].timeout_count, 0);
        assert!(manager.device_states[0]
            .query_retry_log
            .started_at
            .is_none());
    }

    #[test]
    fn automatic_query_preserves_existing_frame_validation_rules() {
        for accepted_frame in [
            valid_status_frame(0, cmd::READ_STATUS),
            valid_status_frame(2, cmd::READ_STATUS),
            valid_status_frame(1, 0x09),
        ] {
            let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
            let observations = install_scripted_port(
                &mut manager,
                vec![ReadStep::Data(accepted_frame.clone())],
                vec![true],
            );

            run_auto_query(&mut manager);

            assert_eq!(observations.lock().unwrap().write_attempts, 1);
            assert_eq!(manager.time_out_count, 0);
            assert_eq!(manager.parse_fail_count, 0);
            let statuses = manager.latest_status_cache.snapshot_statuses();
            assert_eq!(statuses.len(), 1);
            assert_eq!(statuses[0].device_id, 1);
            assert!(statuses[0].device_status);
            assert_eq!(statuses[0].raw_data, accepted_frame);
        }
    }

    #[test]
    fn missing_port_during_reconnect_cooldown_does_not_spam_system_record() {
        let mut manager = test_manager(RunLocation::Secondary, RunLocation::Secondary);
        let mut rx = manager.broadcaster.subscribe();

        manager.receive_data();
        manager.receive_data();

        assert!(manager.system_record.lock().unwrap().is_empty());
        let offline = rx.try_recv().expect("缺失串口应立即发布离线状态").status;
        assert!(!offline.com_status);
        assert!(!offline.device_status);
        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
    }

    // ---- P1-6: 临时主机回切防护 ----

    #[test]
    fn temporary_primary_stays_primary_on_valid_direct_frame_matching_forward_prefix() {
        // 构造 data_len=9（帧长 14）的合法直连响应，使其字节 [0..9] 巧合满足：
        // raw[6] == sum(raw[0..6]) 且 raw[7..9] == [0, 0]。
        let mut manager = test_manager(RunLocation::Secondary, RunLocation::Primary);
        manager.port_config.devices[0].config.data_len = 9;

        let prefix6 = vec![1u8, cmd::READ_STATUS, 9, 0x10, 0x20, 0x30];
        let sum6 = crate::model::get_sum(&prefix6);
        let mut raw_body = prefix6;
        raw_body.push(sum6); // raw[6] == sum(raw[0..6])
        raw_body.extend_from_slice(&[0x00, 0x00]); // raw[7..9] == [0, 0]
        raw_body.extend_from_slice(&[0x40, 0x50, 0x60, 0x70]);
        let direct_frame = with_checksum(raw_body);
        assert_eq!(direct_frame.len(), 14);
        assert_eq!(validated_forward_data_start(&direct_frame), Some(9));
        assert!(protocol::parse_data_packet(&direct_frame).is_ok());

        // 直接调用 extract_frame 不得回切备机
        let (extracted, attributed) = manager.extract_frame(&direct_frame);
        assert_eq!(extracted, direct_frame);
        assert!(attributed);
        assert_eq!(manager.current_run, RunLocation::Primary);

        // 完整走 receive_data_attempt 也应保持 Primary 并发布 Good
        install_scripted_port(
            &mut manager,
            vec![ReadStep::Data(direct_frame.clone())],
            vec![],
        );
        let outcome = manager.receive_data_attempt(1);
        assert_eq!(outcome, ReceiveDataOutcome::Success);
        assert_eq!(manager.current_run, RunLocation::Primary);
        let cached = manager.latest_status_cache.snapshot_statuses();
        assert_eq!(cached.len(), 1);
        assert!(cached[0].device_status);
        assert_eq!(cached[0].raw_data, direct_frame);
    }

    #[test]
    fn temporary_primary_does_not_failback_on_corrupted_forwarded_payload() {
        let mut manager = test_manager(RunLocation::Secondary, RunLocation::Primary);
        let header = with_checksum(vec![1, 2, 3, 4, 5, 6]);
        let mut bad_payload = valid_status_frame(1, cmd::READ_STATUS);
        *bad_payload.last_mut().unwrap() ^= 0xFF;
        let mut frame = header;
        frame.extend_from_slice(&[0, 0]);
        frame.extend_from_slice(&bad_payload);

        let (_extracted, attributed) = manager.extract_frame(&frame);
        assert!(attributed);
        assert_eq!(
            manager.current_run,
            RunLocation::Primary,
            "剥离转发头后负载未通过校验，临时主机不得误切回备机"
        );
    }

    // ---- P1-7 & P3-3 & P3-4: 备机超时归属、静默设备离线、禁用忽略与排空守卫 ----

    #[test]
    fn secondary_read_timeout_does_not_mark_last_active_device_offline() {
        let mut manager = test_manager_with_devices(2);
        manager.run_on = RunLocation::Secondary;
        manager.current_run = RunLocation::Secondary;
        install_scripted_port(
            &mut manager,
            vec![ReadStep::Data(forwarded_status_frame(1)), ReadStep::Timeout],
            vec![],
        );

        // 先收到设备 1 的有效转发帧，此时 self.index == 0
        manager.receive_data();
        assert_eq!(manager.index, 0);
        assert!(manager.device_states[0].last_valid_at.is_some());

        // 随后发生一次串口读取超时：绝不能把超时归咎于设备 1 或将其标离线
        manager.receive_data();
        assert_eq!(manager.time_out_count, 1);
        assert_eq!(manager.device_states[0].timeout_count, 0);
        assert_eq!(manager.device_states[1].timeout_count, 0);
        let cached = manager.latest_status_cache.snapshot_statuses();
        let dev1 = cached.iter().find(|s| s.device_id == 1).unwrap();
        assert!(dev1.com_status && dev1.device_status);
    }

    #[test]
    fn secondary_marks_only_truly_silent_device_offline_after_stale_threshold() {
        let mut manager = test_manager_with_devices(2);
        manager.run_on = RunLocation::Secondary;
        manager.current_run = RunLocation::Secondary;
        install_scripted_port(
            &mut manager,
            vec![
                ReadStep::Data(forwarded_status_frame(1)),
                ReadStep::Data(forwarded_status_frame(2)),
            ],
            vec![],
        );

        manager.receive_data();
        manager.receive_data();
        let threshold = manager.secondary_device_stale_threshold();
        let now = Instant::now();

        // 启动刚满半个阈值时，两台设备均不应被过早标离线
        manager.check_secondary_device_staleness(now + threshold / 2);
        let cached = manager.latest_status_cache.snapshot_statuses();
        assert!(cached.iter().all(|s| s.device_status));

        // 模拟设备 1 持续活跃（刚刚刷新），设备 2 静默超过阈值
        let later = now + threshold + Duration::from_millis(10);
        manager.device_states[0].last_valid_at = Some(later);
        manager.check_secondary_device_staleness(later);

        let cached = manager.latest_status_cache.snapshot_statuses();
        let dev1 = cached.iter().find(|s| s.device_id == 1).unwrap();
        let dev2 = cached.iter().find(|s| s.device_id == 2).unwrap();
        assert!(dev1.device_status, "活跃同口设备必须保持在线");
        assert!(dev2.com_status, "端口仍在线");
        assert!(!dev2.device_status, "静默超过阈值的设备必须转离线");
    }

    #[test]
    fn secondary_ignores_forwarded_frames_for_disabled_devices() {
        let mut manager = test_manager_with_devices(2);
        manager.run_on = RunLocation::Secondary;
        manager.current_run = RunLocation::Secondary;
        manager.device_states[0].is_enabled = false;
        manager.time_out_count = 5;
        install_scripted_port(
            &mut manager,
            vec![ReadStep::Data(forwarded_status_frame(1))],
            vec![],
        );
        let mut rx = manager.broadcaster.subscribe();

        manager.receive_data();

        assert!(
            manager.latest_status_cache.is_empty(),
            "备机不得为已禁用设备写入在线缓存"
        );
        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
        assert_eq!(
            manager.time_out_count, 0,
            "主机仍在正常转发有效帧，应重置端口级失联超时计数"
        );
    }

    #[test]
    fn drain_buffered_forwarded_frames_stops_immediately_when_role_leaves_secondary() {
        let mut manager = test_manager_with_devices(2);
        manager.run_on = RunLocation::Secondary;
        manager.current_run = RunLocation::Primary;
        let mut combined = forwarded_status_frame(1);
        combined.extend_from_slice(&forwarded_status_frame(2));
        manager.rx_pending = combined.clone();

        let drained = manager.drain_buffered_forwarded_frames();

        assert_eq!(drained, 0);
        assert_eq!(manager.rx_pending, combined);
    }

    // ---- P1-8: 备机 rx_pending 帧头重同步 ----

    #[test]
    fn secondary_resyncs_leading_noise_without_direct_len_slicing_or_failover() {
        let mut manager = test_manager_with_devices(2);
        manager.run_on = RunLocation::Secondary;
        manager.current_run = RunLocation::Secondary;
        let mut rx = manager.broadcaster.subscribe();

        // 单字节噪声 + 合法转发帧 + 多字节噪声 + 第二台设备的合法转发帧
        let mut noisy = vec![0xFF];
        noisy.extend_from_slice(&forwarded_status_frame(1));
        noisy.extend_from_slice(&[0xDE, 0xAD, 0xBE, 0xEF, 0x05]);
        noisy.extend_from_slice(&forwarded_status_frame(2));
        install_scripted_port(&mut manager, vec![ReadStep::Data(noisy)], vec![]);

        manager.receive_data();
        manager.receive_data();

        let first = rx.try_recv().expect("重同步后第一帧应成功解析").status;
        let second = rx.try_recv().expect("重同步后第二帧应成功解析").status;
        assert_eq!((first.device_id, second.device_id), (1, 2));
        assert!(first.device_status && second.device_status);
        assert_eq!(manager.time_out_count, 0);
        assert_eq!(manager.parse_fail_count, 0);
        assert!(manager.rx_pending.is_empty());
    }

    #[test]
    fn secondary_resync_retains_trailing_partial_forward_prefix_across_reads() {
        let mut manager = test_manager(RunLocation::Secondary, RunLocation::Secondary);
        let full = forwarded_status_frame(1);
        // 第一次 read：12 字节噪声 + 转发前缀的前 4 字节；第二次 read：剩余字节
        let mut chunk1 = vec![0xAA; 12];
        chunk1.extend_from_slice(&full[..4]);
        let chunk2 = full[4..].to_vec();
        install_scripted_port(
            &mut manager,
            vec![ReadStep::Data(chunk1), ReadStep::Data(chunk2)],
            vec![],
        );

        manager.receive_data();

        assert_eq!(manager.time_out_count, 0);
        assert_eq!(manager.parse_fail_count, 0);
        let cached = manager.latest_status_cache.snapshot_statuses();
        assert_eq!(cached.len(), 1);
        assert_eq!(cached[0].device_id, 1);
        assert!(cached[0].device_status);
    }

    #[test]
    fn secondary_expected_frame_len_never_falls_back_to_direct_slicing() {
        // 长度 >= 9 但不是有效转发头的数据，在备机模式下绝不能按 buf[2] + 5 切片
        let noise = vec![0xAA, 0xBB, 0x04, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77];
        assert_eq!(
            expected_frame_len(&noise, &RunLocation::Secondary, &RunLocation::Secondary),
            None
        );
        assert_eq!(
            complete_frame_len(
                &noise,
                &RunLocation::Secondary,
                &RunLocation::Secondary,
                None
            ),
            None
        );
    }

    // ---- P1-9: 拒绝全零帧与短于配置长度的直连帧 ----

    #[test]
    fn all_zero_five_byte_frame_is_rejected_as_bad_frame_and_never_publishes_good() {
        let zero_five = vec![0u8; 5];
        assert!(!is_complete_short_direct_candidate(
            &zero_five,
            &RunLocation::Primary,
            &RunLocation::Secondary,
            Some(5),
        ));

        for run_on in [RunLocation::Primary, RunLocation::Secondary] {
            let mut manager = test_manager(run_on, RunLocation::Primary);
            install_scripted_port(
                &mut manager,
                vec![ReadStep::Data(zero_five.clone()), ReadStep::Timeout],
                vec![],
            );

            let outcome = manager.receive_data_attempt(1);
            assert!(
                matches!(
                    outcome,
                    ReceiveDataOutcome::Retryable(QueryFailure::BadFrame { .. })
                ),
                "[0, 0, 0, 0, 0] 必须被拒收为 BadFrame，实际为 {:?}",
                outcome
            );
            assert!(
                manager.latest_status_cache.is_empty(),
                "全零 5 字节帧绝不能发布 Good 状态"
            );
        }
    }

    #[test]
    fn under_length_nonzero_direct_frame_is_rejected_as_bad_frame() {
        let short_frame = with_checksum(vec![1, cmd::READ_STATUS, 0, 0x11]);
        assert_eq!(short_frame.len(), 5);
        assert!(protocol::parse_data_packet(&short_frame).is_ok());

        // device data_len=3（要求至少 7 或 8 字节），5 字节直连帧应被拒收
        assert!(!is_complete_short_direct_candidate(
            &short_frame,
            &RunLocation::Primary,
            &RunLocation::Secondary,
            Some(8),
        ));

        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        install_scripted_port(
            &mut manager,
            vec![ReadStep::Data(short_frame), ReadStep::Timeout],
            vec![],
        );

        let outcome = manager.receive_data_attempt(1);
        assert!(matches!(
            outcome,
            ReceiveDataOutcome::Retryable(QueryFailure::BadFrame { .. })
        ));
        assert!(manager.latest_status_cache.is_empty());
    }

    // ---- P1-10: 按记录生成离线零值（覆盖 byte_index == data_len + 1） ----

    #[test]
    fn offline_zero_status_includes_record_on_last_status_byte_when_data_len_equals_protocol_len() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        // data_len == 3（协议 Len 约定），实际状态区为 4 字节，最后一条记录位于 byte_index = 4
        manager.port_config.devices[0].records.push(Record {
            kks: "POINT_LAST_BYTE".to_string(),
            type_: "bool".to_string(),
            _f_type: String::new(),
            byte_index: 4,
            bit_index: BitIndex::Single(0),
            _def: 0,
            _max: 0,
            _min: 0,
            byte_order: 0,
        });

        manager.send_zero_status(true, false);

        let cached = manager.latest_status_cache.snapshot_statuses();
        assert_eq!(cached.len(), 1);
        assert!(!cached[0].device_status);
        assert_eq!(cached[0].value.get("POINT_1"), Some(&Value::UInt(0)));
        assert_eq!(
            cached[0].value.get("POINT_LAST_BYTE"),
            Some(&Value::Bool(false)),
            "byte_index == data_len + 1 的点位在离线置零时绝不能被静默丢弃"
        );
    }

    // ---- ACK 截止时间截断 & 启动等待可取消 ----

    #[test]
    fn receive_command_ack_clamps_wait_deadline_to_command_expires_at() {
        let mut manager = test_manager(RunLocation::Primary, RunLocation::Primary);
        manager.serial_config.read_timeout = Duration::from_secs(5);
        install_scripted_port(
            &mut manager,
            vec![ReadStep::DelayedData(
                Duration::from_secs(2),
                vec![0x00, 0x50, 0x50],
            )],
            vec![],
        );

        let started = Instant::now();
        let expires_at = started + Duration::from_millis(40);
        assert!(!manager.receive_command_ack(Some(expires_at)));
        assert!(
            started.elapsed() < Duration::from_millis(500),
            "receive_command_ack 必须受 expires_at 截断，不应等待完整 5s read_timeout"
        );
    }

    #[test]
    fn serial_manager_new_startup_sleep_is_cancellable() {
        let cancel = CancellationToken::new();
        let trigger = cancel.clone();
        let handle = std::thread::spawn(move || {
            std::thread::sleep(Duration::from_millis(30));
            trigger.cancel();
        });

        let started = Instant::now();
        let manager = SerialManager::new(
            SerialConfig::new(
                "NON_EXISTENT_COM_FOR_CANCEL_TEST".to_string(),
                9_600,
                DataBits::Eight,
                StopBits::One,
                Parity::None,
                Duration::from_millis(100),
            ),
            SerialPortConfig::new(
                "NON_EXISTENT_COM_FOR_CANCEL_TEST".to_string(),
                9_600,
                true,
                vec![test_device(1)],
            ),
            Broadcaster::new(),
            LatestStatusCache::new(),
            RunLocation::Primary,
            RunLocation::Primary,
            Arc::new(Mutex::new(BoundedVecDeque::new(10))),
            &cancel,
        );
        handle.join().unwrap();

        assert!(started.elapsed() < Duration::from_secs(1));
        assert!(manager.port.is_none());
        assert!(manager.system_record.lock().unwrap().is_empty());
    }
}
