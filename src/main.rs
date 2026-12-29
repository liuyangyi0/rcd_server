//! RCD Server  串口采集 OPC UA 网关。
//!
//! 主要流程：
//! 1. 加载 `config/config.toml` 全局配置。
//! 2. 扫描 `config/rcd*.csv` 文件，解析设备通信参数与数据点定义。
//! 3. 为每个串口启动独立的通信线程（轮询采集 + 命令下发）。
//! 4. 启动 OPC UA 服务器，将采集数据发布为变量节点。

use std::collections::{BTreeMap, HashMap, HashSet};
use std::fs::{File, OpenOptions};
use std::io::{self, Write};
use std::path::{Path, PathBuf};
use std::sync::{mpsc, Arc, Mutex};
use std::time::Duration;

use bounded_vec_deque::BoundedVecDeque;
use fs2::FileExt;
use tokio::task::JoinHandle;
use tokio_util::sync::CancellationToken;

use log::{error, info, warn};
use rcd_server::broadcast::Broadcaster;
use rcd_server::calc_engine::config::load_calc_config;
use rcd_server::calc_engine::engine::CalcEngine;
use rcd_server::config;
use rcd_server::csv_parser::{self, DeviceConfig};
use rcd_server::file_scanner;
use rcd_server::logging;
use rcd_server::model::{Command, CommandAckUpdate, SystemState};
use rcd_server::operations::{CalculationStatus, Operations};
use rcd_server::runtime_cache::LatestStatusCache;
use rcd_server::serial::manager::SerialConfig;
use rcd_server::serial::port_config::SerialPortConfig;
use rcd_server::serial::worker::spawn_serial_worker;
use rcd_server::server::opcua::{command_pending_timeout, run_opcua_server};
use sha2::{Digest, Sha256};

// ============================================================
//  程序入口
// ============================================================

fn main() -> tokio::io::Result<()> {
    let args: Vec<_> = std::env::args_os().skip(1).collect();
    if matches!(
        args.first().and_then(|v| v.to_str()),
        Some("version" | "--version" | "-V")
    ) {
        let info = rcd_server::build_info::current();
        match args.get(1).and_then(|v| v.to_str()) {
            None if args.len() == 1 => println!(
                "RCD Lower {} ({}, {})",
                info.version, info.commit, info.built_at
            ),
            Some("--json") if args.len() == 2 => println!(
                "{}",
                serde_json::to_string(&info).map_err(io::Error::other)?
            ),
            _ => {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidInput,
                    "usage: rcd_server version [--json]",
                ))
            }
        }
        return Ok(());
    }
    if args.len() == 1 && matches!(args[0].to_str(), Some("--help" | "-h" | "help")) {
        println!("rcd_server [--config-dir PATH] [--state-dir PATH] [--pki-dir PATH] [--log-dir PATH]\nrcd_server version [--json]");
        return Ok(());
    }
    rcd_server::runtime_paths::initialize(rcd_server::runtime_paths::Overrides::parse(args)?)?;
    // 必须在初始化文件 logger 和打开串口之前加锁，避免第二个实例扰乱
    // rCURRENT 日志、抢占串口或短暂创建一套重复 worker。
    let _instance_lock = match InstanceLock::acquire() {
        Ok(lock) => lock,
        Err(error) => {
            let message = format_instance_lock_error(std::process::id(), &error);
            logging::write_startup_failure(&message);
            eprintln!("[程序启动失败] {message}");
            return Err(error);
        }
    };

    let _logger = logging::init();
    install_panic_hook();
    info!(
        "[程序启动] pid={} version={} exe={:?}",
        std::process::id(),
        rcd_server::build_info::current().version,
        std::env::current_exe().ok(),
    );

    let runtime = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()?;

    let result = runtime.block_on(run_server());
    runtime.shutdown_timeout(Duration::from_secs(3));

    match &result {
        Ok(()) => info!("[程序退出] pid={} reason=normal", std::process::id()),
        Err(error) => error!(
            "[程序退出] pid={} reason=error error={:?}",
            std::process::id(),
            error
        ),
    }
    log::logger().flush();
    drop(_logger);
    drop(_instance_lock);
    result
}

async fn run_server() -> tokio::io::Result<()> {
    // 全局取消信号：Ctrl+C / SIGTERM / 服务器异常退出时通知所有子任务。
    // 启动阶段提前返回也必须取消信号监听任务。
    let cancel = CancellationToken::new();
    let _cancel_on_return = cancel.clone().drop_guard();
    let _signal_listener = spawn_shutdown_listener(cancel.clone())?;

    // 全局广播器：串口数据会广播到所有订阅者（OPC UA / TCP 客户端）
    let broadcaster = Broadcaster::new();
    let latest_status_cache = LatestStatusCache::new();

    // 加载配置
    let software_config = config::init_config().map_err(|e| {
        io::Error::new(io::ErrorKind::InvalidData, format!("加载配置文件失败: {e}"))
    })?;
    let opcua_advertised_host = software_config
        .server
        .opcua_advertised_host()
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))?;

    // 系统状态 & 操作记录
    let system_state = SystemState::new();
    let system_record = Arc::new(Mutex::new(BoundedVecDeque::<String>::new(20000)));

    // manager 模式只保留文件元数据供集中迁移和回滚，不在下级编译或发布计算点。
    let (calc_engine, calculation_status) = {
        let config_dir = config::config_dir().expect("获取配置目录失败");
        let calc_path = config_dir.join("calc.toml");
        let mode = software_config.calculation.mode;
        let (config_hash, backup_rule_count, backup_error) = inspect_calc_backup(&calc_path);
        if mode == config::CalculationMode::Manager {
            info!(
                "[CalcEngine] manager 模式：下级不执行 {} 条计算规则",
                backup_rule_count
            );
            (
                Arc::new(CalcEngine::new(vec![]).unwrap()),
                CalculationStatus {
                    active_mode: mode.as_str().into(),
                    configured_mode: mode.as_str().into(),
                    rule_count: backup_rule_count,
                    config_hash,
                    restart_required: false,
                    config_error: backup_error,
                },
            )
        } else {
            let (calc_config, mut config_error) = match load_calc_config(&calc_path) {
                Ok(value) => (value, None),
                Err(e) => {
                    error!("[CalcEngine] 加载计算规则失败: {}，以空规则启动", e);
                    (
                        rcd_server::calc_engine::config::CalcConfig { rules: Vec::new() },
                        Some(e),
                    )
                }
            };
            let rule_count = calc_config.rules.len();
            let engine = if calc_config.rules.is_empty() {
                info!("[CalcEngine] 无计算规则，引擎未启用");
                Arc::new(CalcEngine::new(vec![]).unwrap())
            } else {
                match CalcEngine::new(calc_config.rules) {
                    Ok(engine) => {
                        info!(
                            "[CalcEngine] 初始化成功，共 {} 条规则",
                            engine.output_names().len()
                        );
                        Arc::new(engine)
                    }
                    Err(e) => {
                        error!("[CalcEngine] 构建引擎失败: {}，以空引擎启动", e);
                        config_error = Some(e);
                        Arc::new(CalcEngine::new(vec![]).unwrap())
                    }
                }
            };
            (
                engine,
                CalculationStatus {
                    active_mode: mode.as_str().into(),
                    configured_mode: mode.as_str().into(),
                    rule_count,
                    config_hash,
                    restart_required: false,
                    config_error,
                },
            )
        }
    };

    // Load once: operations identities and worker configurations must refer to
    // the same validated CSV snapshot, including a persisted closed port.
    let serial_configs = load_and_group_csv_configs()?;
    let (log_dir, log_basename) = logging::startup_log_location()?;
    let operations = Operations::new_with_directories(
        config::config_dir().map_err(|e| io::Error::other(e.to_string()))?,
        rcd_server::runtime_paths::current()?.state,
        log_dir,
        log_basename,
        &serial_configs,
        cancel.clone(),
    )?;
    operations.set_command_interval_ms(software_config.settings.command_interval_ms)?;
    operations.set_calculation_status(calculation_status);
    if cancel.is_cancelled() {
        return Ok(());
    }
    let (ack_status_tx, ack_status_rx) = mpsc::channel::<CommandAckUpdate>();

    // 初始化串口并启动通信线程
    let result = match init_serial_ports(
        broadcaster.clone(),
        &software_config,
        system_state.clone(),
        system_record.clone(),
        latest_status_cache.clone(),
        ack_status_tx,
        cancel.clone(),
        serial_configs,
        operations.clone(),
    )
    .await
    {
        Ok((configs, txs, worker_handles)) => {
            if cancel.is_cancelled() {
                shutdown_workers(worker_handles).await;
                return Ok(());
            }
            // ---- 计算引擎基础变量是否在 CSV 数据点中定义 ----
            let mut all_kks: HashSet<String> = HashSet::new();
            for port in &configs {
                for dev in &port.devices {
                    for rec in &dev.records {
                        all_kks.insert(rec.kks.clone());
                    }
                }
            }

            if !calc_engine.is_empty() {
                let required = calc_engine.required_base_variables();
                let missing: Vec<&String> = required
                    .iter()
                    .filter(|v| !all_kks.contains(v.as_str()))
                    .collect();

                if !missing.is_empty() {
                    warn!(
                        "[CalcEngine] {} 个公式基础变量未在 CSV 数据点中定义，运行时将使用默认值。前 20 条: {:?}",
                        missing.len(),
                        missing.iter().take(20).collect::<Vec<_>>(),
                    );
                }
            }

            // 启动 OPC UA 服务器（阻塞直到退出或收到取消信号）
            let opcua_command_pending_timeout = command_pending_timeout(
                software_config.settings.timeout,
                software_config.settings.command_retry_count,
            );
            let server_result = run_opcua_server(
                configs,
                broadcaster,
                system_state,
                system_record,
                txs,
                ack_status_rx,
                opcua_command_pending_timeout,
                opcua_advertised_host,
                calc_engine,
                latest_status_cache,
                cancel.clone(),
                operations,
            )
            .await;
            match &server_result {
                Ok(_) => info!("OPC UA 服务器已正常退出"),
                Err(e) => error!("OPC UA 服务器运行失败: {}", e),
            }

            // 服务器退出后，确保取消信号已触发（可能是内部异常而非 Ctrl+C）
            cancel.cancel();

            // 等待串口 worker 结束，带 3 秒超时
            shutdown_workers(worker_handles).await;

            server_result
        }
        Err(e) => {
            error!("初始化失败: {}", e);
            cancel.cancel();
            Err(e)
        }
    };

    result
}

/// Read only rollback-file metadata for manager mode. Counting explicit TOML
/// array headers avoids tokenizing, parsing or compiling the local formulas.
fn inspect_calc_backup(path: &Path) -> (String, usize, Option<String>) {
    let bytes = match std::fs::read(path) {
        Ok(bytes) => bytes,
        Err(error) if error.kind() == io::ErrorKind::NotFound => return (String::new(), 0, None),
        Err(error) => return (String::new(), 0, Some(error.to_string())),
    };
    let hash = format!("{:x}", Sha256::digest(&bytes));
    match std::str::from_utf8(&bytes) {
        Ok(content) => (
            hash,
            content
                .lines()
                .filter(|line| line.trim() == "[[rules]]")
                .count(),
            None,
        ),
        Err(error) => (hash, 0, Some(format!("calc.toml 不是 UTF-8: {error}"))),
    }
}

fn spawn_shutdown_listener(cancel: CancellationToken) -> io::Result<JoinHandle<()>> {
    // Register Unix handlers before loading configuration or starting workers.
    // A service supervisor sends SIGTERM; it must use the same cleanup path as
    // an interactive SIGINT, rather than the OS's immediate termination path.
    #[cfg(unix)]
    let signal = {
        use tokio::signal::unix::{signal, SignalKind};
        let mut interrupt = signal(SignalKind::interrupt())?;
        let mut terminate = signal(SignalKind::terminate())?;
        async move {
            let (received, name) = tokio::select! {
                received = interrupt.recv() => (received, "SIGINT"),
                received = terminate.recv() => (received, "SIGTERM"),
            };
            received.map(|()| name).ok_or_else(|| {
                io::Error::new(io::ErrorKind::BrokenPipe, "shutdown signal stream closed")
            })
        }
    };
    #[cfg(not(unix))]
    let signal = async {
        tokio::signal::ctrl_c().await?;
        Ok("Ctrl+C")
    };

    Ok(tokio::spawn(shutdown_on_signal(cancel, signal)))
}

async fn shutdown_on_signal(
    cancel: CancellationToken,
    signal: impl std::future::Future<Output = io::Result<&'static str>>,
) {
    tokio::select! {
        biased;
        _ = cancel.cancelled() => {}
        result = signal => {
            match result {
                Ok(name) => info!("收到 {}，开始优雅退出", name),
                Err(error) => error!("退出信号监听失败，开始关闭服务: {}", error),
            }
            cancel.cancel();
        }
    }
}

/// 持有操作系统级独占文件锁；进程正常退出、panic 展开或被系统终止时，
/// 文件句柄关闭会自动释放锁。锁文件本身保留，不能删除，否则可能产生 inode 竞争。
#[derive(Debug)]
struct InstanceLock {
    _files: Vec<File>,
}

impl InstanceLock {
    fn acquire() -> io::Result<Self> {
        Self::acquire_paths(rcd_server::runtime_paths::current()?.lock_paths())
    }

    fn acquire_paths(paths: Vec<std::path::PathBuf>) -> io::Result<Self> {
        let mut files = Vec::new();
        let mut seen = HashSet::new();
        for path in paths {
            let canonical =
                std::fs::canonicalize(path.parent().unwrap())?.join(path.file_name().unwrap());
            if seen.insert(canonical.clone()) {
                files.extend(Self::acquire_at(&canonical)?._files);
            }
        }
        Ok(Self { _files: files })
    }

    fn acquire_at(path: &Path) -> io::Result<Self> {
        let mut file = OpenOptions::new()
            .create(true)
            .truncate(false)
            .read(true)
            .write(true)
            .open(path)?;

        // Windows 的 LockFileEx 锁冲突在部分 Rust 版本中仍映射为
        // Uncategorized，Linux 则通常是 WouldBlock。文件已经成功打开后，
        // try_lock_exclusive 失败在这里统一视为存在锁持有者。
        FileExt::try_lock_exclusive(&file).map_err(|error| {
            io::Error::new(
                io::ErrorKind::AlreadyExists,
                format!("另一个 rcd_server 实例持有锁文件 {path:?}: {error}"),
            )
        })?;

        file.set_len(0)?;
        writeln!(file, "{}", std::process::id())?;
        file.flush()?;
        Ok(Self { _files: vec![file] })
    }
}

fn format_instance_lock_error(pid: u32, error: &io::Error) -> String {
    if error.kind() == io::ErrorKind::AlreadyExists {
        format!("无法获取单实例锁，程序可能已在运行: pid={pid} error={error}")
    } else {
        format!(
            "无法获取单实例锁（I/O 错误）: pid={pid} kind={:?} error={error}",
            error.kind()
        )
    }
}

fn run_with_panic_reentrancy_guard(
    in_hook: &std::cell::Cell<bool>,
    primary: impl FnOnce(),
    fallback: impl FnOnce(),
) {
    if in_hook.replace(true) {
        fallback();
        return;
    }

    struct ResetGuard<'a>(&'a std::cell::Cell<bool>);
    impl Drop for ResetGuard<'_> {
        fn drop(&mut self) {
            self.0.set(false);
        }
    }

    let _guard = ResetGuard(in_hook);
    primary();
}

fn install_panic_hook() {
    use std::cell::Cell;

    thread_local! {
        static IN_PANIC_HOOK: Cell<bool> = const { Cell::new(false) };
    }

    let default_hook = std::panic::take_hook();
    std::panic::set_hook(Box::new(move |panic_info| {
        let thread = std::thread::current();
        let thread_name = thread.name().unwrap_or("unnamed");
        let message = panic_info
            .payload()
            .downcast_ref::<&str>()
            .copied()
            .or_else(|| {
                panic_info
                    .payload()
                    .downcast_ref::<String>()
                    .map(String::as_str)
            })
            .unwrap_or("non-string panic payload");
        let (file, line, column) = panic_info
            .location()
            .map(|location| (location.file(), location.line(), location.column()))
            .unwrap_or(("unknown", 0, 0));

        IN_PANIC_HOOK.with(|in_hook| {
            run_with_panic_reentrancy_guard(
                in_hook,
                || {
                    let backtrace = std::backtrace::Backtrace::force_capture();
                    error!(
                        "[程序Panic] pid={} thread={:?} location={}:{}:{} message={:?} backtrace={}",
                        std::process::id(),
                        thread_name,
                        file,
                        line,
                        column,
                        message,
                        backtrace,
                    );
                    // BufferAndFlush 模式下显式刷新，尽量在进程结束前落盘。
                    log::logger().flush();
                },
                || {
                    let _ = writeln!(
                        std::io::stderr(),
                        "[程序Panic重入] pid={} thread={:?} location={}:{}:{} message={:?}",
                        std::process::id(),
                        thread_name,
                        file,
                        line,
                        column,
                        message,
                    );
                },
            );
        });
        default_hook(panic_info);
    }));
}

/// 等待所有串口 worker 自然结束。这里的超时只限制 join 等待；
/// 已开始的 spawn_blocking I/O 不能通过丢弃 JoinHandle 强制中断。
/// 外部守护进程应以真实进程退出为准，并单独记录超时强制结束。
async fn shutdown_workers(handles: Vec<JoinHandle<()>>) {
    if handles.is_empty() {
        return;
    }
    info!("等待 {} 个串口线程退出…", handles.len());
    let join_all = async {
        for h in handles {
            let _ = h.await;
        }
    };
    match tokio::time::timeout(Duration::from_secs(3), join_all).await {
        Ok(_) => info!("串口线程全部退出完毕"),
        Err(_) => warn!("串口线程 3s 内未退出，跳过等待"),
    }
}

// ============================================================
//  初始化
// ============================================================

/// 扫描 CSV 配置文件、聚合串口设备、启动通信线程。
///
/// 返回 `(串口配置列表, 命令发送器列表)` 供服务器使用。
/// 这是启动边界；显式传入各个共享资源，避免把可变全局状态隐藏在聚合对象中。
#[allow(clippy::too_many_arguments)]
async fn init_serial_ports(
    broadcaster: Broadcaster,
    software_config: &config::Config,
    system_state: SystemState,
    system_record: Arc<Mutex<BoundedVecDeque<String>>>,
    latest_status_cache: LatestStatusCache,
    ack_status_tx: mpsc::Sender<CommandAckUpdate>,
    cancel: CancellationToken,
    serial_port_configs: Vec<SerialPortConfig>,
    operations: Operations,
) -> io::Result<(
    Vec<SerialPortConfig>,
    Vec<mpsc::Sender<Command>>,
    Vec<JoinHandle<()>>,
)> {
    if serial_port_configs.is_empty() {
        warn!("未找到任何有效的设备配置文件");
    } else {
        info!(
            "已加载 {} 个串口, 共 {} 个设备",
            serial_port_configs.len(),
            serial_port_configs
                .iter()
                .map(|c| c.devices.len())
                .sum::<usize>(),
        );
    }

    // 2. 为每个串口启动通信线程
    let mut txs = Vec::with_capacity(serial_port_configs.len());
    let mut handles = Vec::with_capacity(serial_port_configs.len());

    for port_config in &serial_port_configs {
        if cancel.is_cancelled() {
            break;
        }
        let (tx, rx) = mpsc::channel();
        txs.push(tx);
        operations.register_worker(&port_config.port_number, txs.last().unwrap().clone());

        let mut initial_state = port_config.to_runtime_state();
        initial_state.status = operations.initial_port_enabled(&port_config.port_number);
        system_state.add_port(initial_state);

        let handle = spawn_serial_worker(
            broadcaster.clone(),
            SerialConfig::new(
                port_config.port_number.clone(),
                port_config.baud_rate,
                software_config.serial.data_bits,
                software_config.serial.stop_bits,
                software_config.serial.parity,
                Duration::from_millis(software_config.settings.timeout),
            )
            .with_transmit_timing(
                Duration::from_millis(software_config.settings.parity_switch_delay_ms),
                Duration::from_millis(software_config.settings.transmit_settle_guard_ms),
            ),
            port_config.clone(),
            rx,
            ack_status_tx.clone(),
            software_config.clone(),
            system_state.clone(),
            system_record.clone(),
            latest_status_cache.clone(),
            cancel.clone(),
            operations.clone(),
        );
        handles.push(handle);
    }

    Ok((serial_port_configs, txs, handles))
}

/// 从 config 目录加载所有 `rcd*.csv` 文件并按串口号聚合。
fn load_and_group_csv_configs() -> io::Result<Vec<SerialPortConfig>> {
    let config_dir =
        config::config_dir().map_err(|e| io::Error::new(io::ErrorKind::NotFound, e.to_string()))?;
    load_and_group_csv_configs_from_dir(&config_dir)
}

fn load_and_group_csv_configs_from_dir(config_dir: &Path) -> io::Result<Vec<SerialPortConfig>> {
    let mut csv_files = file_scanner::read_and_process_files(config_dir, r"^rcd.*\.csv$")?;
    csv_files.sort();

    let mut entries = Vec::new();

    for file in &csv_files {
        // 不允许跳过坏文件后发布一份看似成功但实际漏设备的拓扑。
        // 该阶段尚未打开串口；先校验全部 CSV，再启动采集。
        let (conf, recs) = csv_parser::parse_csv(file).map_err(|error| {
            io::Error::new(
                io::ErrorKind::InvalidData,
                format!("解析设备配置 CSV {file:?} 失败，拒绝启动: {error}"),
            )
        })?;
        entries.push((file.clone(), conf, recs));
    }
    group_and_validate_csv_configs(entries)
}

fn group_and_validate_csv_configs(
    mut entries: Vec<(PathBuf, csv_parser::Config, Vec<csv_parser::Record>)>,
) -> io::Result<Vec<SerialPortConfig>> {
    entries.sort_by(|a, b| a.0.cmp(&b.0));

    let mut configs: BTreeMap<String, SerialPortConfig> = BTreeMap::new();
    let mut port_sources: HashMap<String, PathBuf> = HashMap::new();
    let mut device_sources: HashMap<(String, u8), PathBuf> = HashMap::new();

    for (file, conf, recs) in entries {
        if let Some(existing) = configs.get(&conf.com) {
            let first_file = &port_sources[&conf.com];
            if existing.baud_rate != conf.baud_rate {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    format!(
                        "串口 {} 配置冲突：波特率不一致 (baud_rate)（{} 来自 {:?}，{} 来自 {:?}）",
                        conf.com, existing.baud_rate, first_file, conf.baud_rate, file
                    ),
                ));
            }
            if existing.is_special != conf.is_special {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    format!(
                        "串口 {} 配置冲突：is_special 模式不一致（{} 来自 {:?}，{} 来自 {:?}）",
                        conf.com, existing.is_special, first_file, conf.is_special, file
                    ),
                ));
            }
        } else {
            port_sources.insert(conf.com.clone(), file.clone());
            configs.insert(conf.com.clone(), SerialPortConfig::from_csv_config(&conf));
        }

        let dev_key = (conf.com.clone(), conf.device_id);
        if let Some(prev_file) = device_sources.insert(dev_key, file.clone()) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!(
                    "串口 {} 存在重复 device_id={}（{:?} 与 {:?}）",
                    conf.com, conf.device_id, prev_file, file
                ),
            ));
        }

        let device = DeviceConfig::new(conf.clone(), recs);
        configs
            .get_mut(&conf.com)
            .expect("串口条目已在前面创建")
            .devices
            .push(device);
    }

    // Preserve the CSV file order used by the standby station index.
    let result: Vec<SerialPortConfig> = configs.into_values().collect();
    Ok(result)
}

#[cfg(test)]
mod startup_tests {
    use super::*;

    #[test]
    fn manager_backup_metadata_does_not_parse_or_compile_rules() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("calc.toml");
        let content = b"[[rules]]\nkks_calc = 'BROKEN'\nexpression = 'A +'\n\n [[rules]] \n";
        std::fs::write(&path, content).unwrap();
        let (hash, count, error) = inspect_calc_backup(&path);
        assert_eq!(hash, format!("{:x}", Sha256::digest(content)));
        assert_eq!(count, 2);
        assert!(error.is_none());
    }

    #[tokio::test]
    async fn shutdown_signal_delivery_cancels_workers_and_admission_token() {
        for name in ["SIGINT", "SIGTERM", "Ctrl+C"] {
            let cancel = CancellationToken::new();
            let worker = cancel.child_token();
            let admission = cancel.clone();
            shutdown_on_signal(cancel.clone(), std::future::ready(Ok(name))).await;
            assert!(cancel.is_cancelled(), "{name}");
            assert!(worker.is_cancelled(), "{name}");
            assert!(admission.is_cancelled(), "{name}");
        }
    }

    #[tokio::test]
    async fn shutdown_signal_waiter_ends_on_internal_cancellation() {
        let cancel = CancellationToken::new();
        let listener = tokio::spawn(shutdown_on_signal(cancel.clone(), std::future::pending()));
        cancel.cancel();
        tokio::time::timeout(Duration::from_secs(1), listener)
            .await
            .expect("internal failure must not leave a signal waiter alive")
            .unwrap();
    }

    #[tokio::test]
    async fn shutdown_signal_failure_closes_admission_instead_of_ignoring_error() {
        let cancel = CancellationToken::new();
        shutdown_on_signal(
            cancel.clone(),
            std::future::ready(Err(io::Error::new(io::ErrorKind::BrokenPipe, "test error"))),
        )
        .await;
        assert!(cancel.is_cancelled());
    }

    fn device_csv(address: &str) -> String {
        format!(
            "com,COM1,,,,,,,\n\
             baud_rate,115200,,,,,,,\n\
             is_special,false,,,,,,,\n\
             com_index,1,,,,,,,\n\
             device_id,{address},,,,,,,\n\
             data_len,8,,,,,,,\n\
             kks_prefix,DEV{address}_,,,,,,,\n\
             kks,type_,f_type,byte_index,bit_index,def,max,min,lh\n\
             TEMP,uint,status,1,0,0,255,0,0\n"
        )
    }

    #[test]
    fn csv_loading_rejects_invalid_device_address_instead_of_omitting_device() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::write(dir.path().join("rcd_a.csv"), device_csv("1")).unwrap();
        std::fs::write(dir.path().join("rcd_b.csv"), device_csv("256")).unwrap();
        let error = load_and_group_csv_configs_from_dir(dir.path()).unwrap_err();
        assert_eq!(error.kind(), io::ErrorKind::InvalidData);
        assert!(error.to_string().contains("rcd_b.csv"));
        assert!(error.to_string().contains("device_id"));
    }

    #[test]
    fn csv_loading_groups_all_valid_devices_and_preserves_rcd_address_range() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::write(dir.path().join("rcd_a.csv"), device_csv("0")).unwrap();
        std::fs::write(dir.path().join("rcd_b.csv"), device_csv("255")).unwrap();
        let ports = load_and_group_csv_configs_from_dir(dir.path()).unwrap();
        assert_eq!(ports.len(), 1);
        assert_eq!(ports[0].devices.len(), 2);
        assert_eq!(ports[0].devices[0].config.device_id, 0);
        assert_eq!(ports[0].devices[1].config.device_id, 255);
    }

    #[test]
    fn csv_loading_rejects_conflicting_baud_rates_on_one_port() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::write(dir.path().join("rcd_a.csv"), device_csv("1")).unwrap();
        std::fs::write(
            dir.path().join("rcd_b.csv"),
            device_csv("2").replace("baud_rate,115200", "baud_rate,9600"),
        )
        .unwrap();

        let error = load_and_group_csv_configs_from_dir(dir.path()).unwrap_err();
        assert_eq!(error.kind(), io::ErrorKind::InvalidData);
        for expected in ["rcd_b.csv", "COM1", "baud_rate", "115200", "9600"] {
            assert!(error.to_string().contains(expected), "{error}");
        }
    }

    #[test]
    fn csv_loading_rejects_conflicting_protocol_modes_on_one_port() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::write(dir.path().join("rcd_a.csv"), device_csv("1")).unwrap();
        std::fs::write(
            dir.path().join("rcd_b.csv"),
            device_csv("2").replace("is_special,false", "is_special,true"),
        )
        .unwrap();

        let error = load_and_group_csv_configs_from_dir(dir.path()).unwrap_err();
        assert_eq!(error.kind(), io::ErrorKind::InvalidData);
        for expected in ["rcd_b.csv", "COM1", "is_special", "false", "true"] {
            assert!(error.to_string().contains(expected), "{error}");
        }
    }

    #[test]
    fn csv_loading_allows_different_settings_on_different_ports() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::write(dir.path().join("rcd_a.csv"), device_csv("1")).unwrap();
        std::fs::write(
            dir.path().join("rcd_b.csv"),
            device_csv("2")
                .replace("com,COM1", "com,COM2")
                .replace("baud_rate,115200", "baud_rate,9600")
                .replace("is_special,false", "is_special,true"),
        )
        .unwrap();

        let ports = load_and_group_csv_configs_from_dir(dir.path()).unwrap();
        assert_eq!(ports.len(), 2);
        assert_eq!(ports[0].port_number, "COM1");
        assert_eq!(ports[0].baud_rate, 115200);
        assert!(!ports[0].is_special);
        assert_eq!(ports[1].port_number, "COM2");
        assert_eq!(ports[1].baud_rate, 9600);
        assert!(ports[1].is_special);
        assert_eq!(ports[1].devices[0].config.device_id, 2);
    }

    #[test]
    fn instance_lock_set_deduplicates_and_releases_partial_acquisition() {
        let dir = tempfile::tempdir().unwrap();
        let config_lock = dir.path().join("config.lock");
        let legacy_lock = dir.path().join("legacy.lock");
        let old = InstanceLock::acquire_at(&legacy_lock).unwrap();
        assert!(InstanceLock::acquire_paths(vec![
            config_lock.clone(),
            config_lock.clone(),
            legacy_lock.clone()
        ])
        .is_err());
        // A failed upgrade/start attempt must not leave the config lock held.
        drop(InstanceLock::acquire_at(&config_lock).unwrap());
        drop(old);
        let locks = InstanceLock::acquire_paths(vec![
            config_lock.clone(),
            config_lock.clone(),
            legacy_lock,
        ])
        .unwrap();
        assert_eq!(locks._files.len(), 2);
        assert!(InstanceLock::acquire_at(&config_lock).is_err());
    }

    #[test]
    fn instance_lock_rejects_a_second_holder_and_releases_on_drop() {
        let dir = tempfile::tempdir().expect("创建单实例锁测试目录");
        let path = dir.path().join("rcd_server.lock");

        let first = InstanceLock::acquire_at(&path).expect("首次获取单实例锁应成功");
        let second = InstanceLock::acquire_at(&path).expect_err("第二个实例必须被拒绝");
        assert_eq!(second.kind(), io::ErrorKind::AlreadyExists);

        drop(first);
        InstanceLock::acquire_at(&path).expect("持有者退出后必须能重新获取锁");
    }

    #[test]
    fn instance_lock_error_distinguishes_already_running_from_io_error() {
        let already = io::Error::new(io::ErrorKind::AlreadyExists, "lock held");
        let msg = format_instance_lock_error(1234, &already);
        assert!(msg.contains("程序可能已在运行"));

        let denied = io::Error::new(io::ErrorKind::PermissionDenied, "access denied");
        let msg = format_instance_lock_error(1234, &denied);
        assert!(!msg.contains("程序可能已在运行"));
        assert!(msg.contains("PermissionDenied"));
        assert!(msg.contains("access denied"));
    }

    #[test]
    fn panic_reentrancy_guard_uses_fallback_on_nested_entry_and_resets_after_unwind() {
        let flag = std::cell::Cell::new(false);
        let primary_runs = std::cell::Cell::new(0usize);
        let fallback_runs = std::cell::Cell::new(0usize);

        let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            run_with_panic_reentrancy_guard(
                &flag,
                || {
                    primary_runs.set(primary_runs.get() + 1);
                    // 模拟 logger 内部再次触发 panic hook。
                    run_with_panic_reentrancy_guard(
                        &flag,
                        || {
                            primary_runs.set(primary_runs.get() + 1);
                        },
                        || {
                            fallback_runs.set(fallback_runs.get() + 1);
                        },
                    );
                    panic!("logger panicked");
                },
                || {
                    fallback_runs.set(fallback_runs.get() + 1);
                },
            );
        }));

        assert!(result.is_err());
        assert_eq!(primary_runs.get(), 1);
        assert_eq!(fallback_runs.get(), 1);
        assert!(
            !flag.get(),
            "展开后应重置重入标记，允许后续独立 panic 正常记录"
        );
    }

    fn make_csv_header(
        com: &str,
        baud_rate: u32,
        is_special: bool,
        com_index: u8,
        device_id: u8,
    ) -> csv_parser::Config {
        csv_parser::Config {
            com: com.to_string(),
            baud_rate,
            is_special,
            com_index,
            device_id,
            data_len: 8,
            kks_prefix: String::new(),
        }
    }

    #[test]
    fn group_and_validate_csv_configs_sorts_ports_and_devices_deterministically() {
        let entries = vec![
            (
                PathBuf::from("rcd_z.csv"),
                make_csv_header("COM2", 9_600, false, 2, 12),
                vec![],
            ),
            (
                PathBuf::from("rcd_b.csv"),
                make_csv_header("COM1", 19_200, true, 2, 20),
                vec![],
            ),
            (
                PathBuf::from("rcd_a.csv"),
                make_csv_header("COM1", 19_200, true, 1, 10),
                vec![],
            ),
            (
                PathBuf::from("rcd_y.csv"),
                make_csv_header("COM2", 9_600, false, 3, 11),
                vec![],
            ),
        ];

        let grouped = group_and_validate_csv_configs(entries).expect("合法配置应聚合成功");
        let port_names: Vec<&str> = grouped.iter().map(|p| p.port_number.as_str()).collect();
        assert_eq!(port_names, vec!["COM1", "COM2"]);

        let com1_ids: Vec<u8> = grouped[0]
            .devices
            .iter()
            .map(|d| d.config.device_id)
            .collect();
        let com2_ids: Vec<u8> = grouped[1]
            .devices
            .iter()
            .map(|d| d.config.device_id)
            .collect();
        assert_eq!(com1_ids, vec![10, 20]);
        assert_eq!(com2_ids, vec![11, 12]);
    }

    #[test]
    fn group_and_validate_csv_configs_rejects_conflicting_port_params_and_duplicate_device_id() {
        // 1. 同串口波特率冲突
        let baud_conflict = vec![
            (
                PathBuf::from("rcd_1.csv"),
                make_csv_header("COM1", 9_600, false, 1, 1),
                vec![],
            ),
            (
                PathBuf::from("rcd_2.csv"),
                make_csv_header("COM1", 19_200, false, 2, 2),
                vec![],
            ),
        ];
        let err = group_and_validate_csv_configs(baud_conflict).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err.to_string().contains("波特率不一致"));

        // 2. 同串口 is_special 冲突
        let special_conflict = vec![
            (
                PathBuf::from("rcd_1.csv"),
                make_csv_header("COM1", 9_600, false, 1, 1),
                vec![],
            ),
            (
                PathBuf::from("rcd_2.csv"),
                make_csv_header("COM1", 9_600, true, 2, 2),
                vec![],
            ),
        ];
        let err = group_and_validate_csv_configs(special_conflict).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err.to_string().contains("is_special 模式不一致"));

        // 3. 同串口重复 device_id
        let dup_device = vec![
            (
                PathBuf::from("rcd_1.csv"),
                make_csv_header("COM1", 9_600, false, 1, 5),
                vec![],
            ),
            (
                PathBuf::from("rcd_2.csv"),
                make_csv_header("COM1", 9_600, false, 2, 5),
                vec![],
            ),
        ];
        let err = group_and_validate_csv_configs(dup_device).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err.to_string().contains("重复 device_id=5"));

        // 4. 不同串口允许相同 device_id
        let different_ports_same_id = vec![
            (
                PathBuf::from("rcd_1.csv"),
                make_csv_header("COM1", 9_600, false, 1, 5),
                vec![],
            ),
            (
                PathBuf::from("rcd_2.csv"),
                make_csv_header("COM2", 19_200, true, 1, 5),
                vec![],
            ),
        ];
        assert!(group_and_validate_csv_configs(different_ports_same_id).is_ok());
    }
}
