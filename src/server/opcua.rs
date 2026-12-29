//! OPC UA 服务器模块。
//!
//! 将串口采集到的设备数据发布为 OPC UA 变量节点，支持客户端写命令下发。

mod tracked_commands;
use tracked_commands::register_tracked_command_submit;

/// OPC UA 默认监听地址。
pub const OPCUA_BIND_HOST: &str = "0.0.0.0";
/// OPC UA 默认监听端口。
/// 4840 专用于上级 RCD Manager；下级网关默认使用 4841。
pub const OPCUA_BIND_PORT: u16 = 4841;
/// 同一主机部署多个下级时，为每个实例显式分配唯一端口。
pub const OPCUA_PORT_ENV: &str = "RCD_OPCUA_PORT";
/// 命令 ACK 状态回写检查间隔。
pub const ACK_STATUS_DRAIN_INTERVAL_MS: u64 = 50;
/// OPC UA 大批量 Browse / 订阅的变量数余量。
pub const OPCUA_LIMIT_MARGIN: usize = 512;
/// OPC UA 大批量响应的最小消息上限。
pub const OPCUA_MIN_MAX_MESSAGE_SIZE: usize = 16 * 1024 * 1024;
/// OPC UA 大批量响应的最小分片数上限。
pub const OPCUA_MIN_MAX_CHUNK_COUNT: usize = 256;
/// 串口事件已经完成采样，允许客户端请求零采样间隔。
const OPCUA_MIN_SAMPLING_INTERVAL_MS: f64 = 0.0;
/// 下级 OPC 最快发布周期；与订阅调度时钟保持一致。
const OPCUA_MIN_PUBLISHING_INTERVAL_MS: f64 = 50.0;
const OPCUA_SUBSCRIPTION_POLL_INTERVAL_MS: u64 = 50;
/// OPC 写命令日志最多展示的字符数，避免异常大输入阻塞控制台和日志文件。
const OPC_WRITE_LOG_PREVIEW_CHARS: usize = 256;
/// `_Send` 节点启动时的非空字符串值，兼容按当前值推断点类型的 OPC 客户端。
const SEND_NODE_IDLE_VALUE: &str = "IDLE";
/// 每个串口命令通道的最大排队深度，防止高频 `_SendCommand` 无界堆积。
const OPCUA_MAX_LIFETIME_COUNT: u32 = 10000;
const OPCUA_MAX_KEEP_ALIVE_COUNT: u32 = 3000;
/// 串口轮询在最坏情况下正在进行的单设备请求+一次补发尝试次数。
const IN_FLIGHT_POLL_ATTEMPTS: u64 = 2;
/// OPC UA 服务器优雅关闭等待上限（略大于 async-opcua-server 5 秒连接收尾宽限期）。
const OPCUA_SERVER_SHUTDOWN_TIMEOUT: Duration = Duration::from_secs(6);
/// 十六进制命令原始字符串字符数硬上限（在分配前快速拒绝超大输入）。
const MAX_HEX_INPUT_CHARS: usize = MAX_CUSTOM_COMMAND_LEN * 4;

use std::collections::hash_map::Entry;
use std::collections::{HashMap, HashSet};
use std::io;
#[cfg(test)]
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{mpsc, Arc, Mutex};
use std::time::{Duration, Instant};

use bounded_vec_deque::BoundedVecDeque;
use log::{debug, info, warn};
use tokio::net::TcpListener;
use tokio_util::sync::CancellationToken;

use super::operations::{operations_version_updates, publish_operations, OPERATIONS_NAMESPACE_URI};
use super::topology::{
    publish_topology, station_version_updates, TopologyManifest, TOPOLOGY_NAMESPACE_URI,
};
use crate::broadcast::Broadcaster;
use crate::calc_engine::config::{normalize_data_type, CalcDataType};
use crate::calc_engine::engine::CalcEngine;
use crate::calc_engine::runner::{CalcQuality, CalcRunner};
use crate::model::command::CommandDeadline;
use crate::model::{
    get_sum, Command, CommandAckStatus, CommandAckUpdate, CommandType, DeviceStatus, SendData,
    SystemState, Value,
};
use crate::operations::{Operations, MAX_REQUEST_BYTES};
use crate::protocol::hex_str_to_bytes;
use crate::runtime_cache::{LatestStatusCache, SequencedStatus};
use crate::serial::manager::MAX_CUSTOM_COMMAND_LEN;
use crate::serial::port_config::{zero_values_for_records, SerialPortConfig};

// OPC UA 相关导入
use opcua::nodes::AccessLevel;
use opcua::server::address_space::{
    AddressSpace, EventNotifier, MethodBuilder, NodeType, ObjectBuilder, ReferenceDirection,
    Variable,
};
use opcua::server::diagnostics::NamespaceMetadata;
use opcua::server::node_manager::memory::{simple_node_manager, SimpleNodeManager};
use opcua::server::{
    ServerBuilder, ServerEndpoint, ServerUserToken, SubscriptionCache, ANONYMOUS_USER_TOKEN_ID,
};
use opcua::types::{
    BuildInfo, DataTypeId, DataValue, DateTime as UaDateTime, NodeId, NumericRange, ObjectId,
    ObjectTypeId, QualifiedName, ReferenceTypeId, StatusCode, UAString, VariableTypeId, Variant,
};

// ============================================================
//  OPC UA 辅助类型与函数
// ============================================================

/// OPC UA 节点期望的数据类型。
#[derive(Clone, Copy, Debug)]
enum ExpectedType {
    UInt32,
    Bool,
    Float32,
    Float64,
}

/// 从类型字符串映射到 [`ExpectedType`]。
fn expected_type_from_str(s: &str) -> ExpectedType {
    match normalize_data_type(s) {
        Some(CalcDataType::UInt) => ExpectedType::UInt32,
        Some(CalcDataType::Bool) => ExpectedType::Bool,
        Some(CalcDataType::Float) => ExpectedType::Float32,
        Some(CalcDataType::Double) => ExpectedType::Float64,
        None => ExpectedType::Float32,
    }
}

/// 根据期望类型返回 OPC UA 数据类型 NodeId。
fn datatype_node_id(expected: ExpectedType) -> NodeId {
    match expected {
        ExpectedType::UInt32 => NodeId::from(DataTypeId::UInt32),
        ExpectedType::Bool => NodeId::from(DataTypeId::Boolean),
        ExpectedType::Float32 => NodeId::from(DataTypeId::Float),
        ExpectedType::Float64 => NodeId::from(DataTypeId::Double),
    }
}

/// 创建初始状态直接为 `BadWaitingForInitialData` 的设备/计算变量节点，
/// 避免客户端在启动预热完成前读到伪造的 `0 + Good`。
fn new_waiting_variable(
    node_id: &NodeId,
    ns: u16,
    browse_name: &str,
    expected: ExpectedType,
) -> Variable {
    let mut variable = Variable::new_data_value(
        node_id,
        QualifiedName::new(ns, browse_name),
        browse_name,
        datatype_node_id(expected),
        Some(-1),
        None,
        Variant::Empty,
    );
    variable.set_data_value(pushed_data_value(
        Variant::Empty,
        StatusCode::BadWaitingForInitialData,
    ));
    variable
}

/// 将 `model::Value` 映射为 OPC UA `Variant`。
fn value_to_variant(v: &Value) -> Variant {
    match v {
        Value::UInt(n) => Variant::UInt32(*n),
        Value::Bool(b) => Variant::Boolean(*b),
        Value::Float(f) => Variant::Float(*f),
        Value::Double(f) => Variant::Double(*f),
    }
}

/// 根据业务值类型生成对应的 OPC UA 零值。
fn zero_variant_for_value(v: &Value) -> Variant {
    match v {
        Value::UInt(_) => Variant::UInt32(0),
        Value::Bool(_) => Variant::Boolean(false),
        Value::Float(_) => Variant::Float(0.0),
        Value::Double(_) => Variant::Double(0.0),
    }
}

type OpcuaValueUpdate<'a> = (&'a NodeId, Option<&'a NumericRange>, DataValue);

/// 构造由网关主动推送的 OPC UA 数据值。
///
/// `async-opcua` 0.19 会对带 SourceTimestamp 的推送值再次应用客户端请求的
/// SamplingInterval；其延迟通知调度可能使非零采样周期的客户端一直保留旧值。
/// 串口数据已经由网关完成采样，因此不再提供源时间戳，只保留服务器时间戳，
/// 让依赖库把更新作为已采样的事件立即放入订阅队列。
fn pushed_data_value(value: Variant, status: StatusCode) -> DataValue {
    DataValue {
        // async-opcua 的 Variable::value 仅在 value 为 Some 时复制 StatusCode；
        // 启动等待数据时使用 Empty，运行中通信异常时使用类型匹配的零值。
        value: Some(value),
        status: Some(status),
        source_timestamp: None,
        source_picoseconds: None,
        server_timestamp: Some(UaDateTime::now()),
        server_picoseconds: Some(0),
    }
}

pub fn command_pending_timeout(timeout_ms: u64, command_retry_count: u32) -> Duration {
    // 除命令自身重试窗口外，额外计入串口线程正在执行的单设备轮询及其一次补发开销（2 * timeout_ms）。
    let attempts = u64::from(command_retry_count.max(1)).saturating_add(IN_FLIGHT_POLL_ATTEMPTS);
    let timeout = timeout_ms.saturating_mul(attempts).saturating_add(2_000);
    Duration::from_millis(timeout.max(5_000))
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct PendingCommand {
    ack_id: u64,
    deadline: Instant,
}

#[derive(Clone)]
struct SendNodeWriteContext {
    system_record: Arc<Mutex<BoundedVecDeque<String>>>,
    pending_commands: Arc<Mutex<HashMap<String, PendingCommand>>>,
    local_ack_status_tx: mpsc::Sender<CommandAckUpdate>,
    command_pending_timeout: Duration,
    operations: Option<Operations>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct OpcuaVariableCounts {
    device_variables: usize,
    send_variables: usize,
    calc_variables: usize,
}

impl OpcuaVariableCounts {
    fn total(self) -> usize {
        self.device_variables + self.send_variables + self.calc_variables
    }
}

fn count_opcua_variables(
    serial_ports: &[SerialPortConfig],
    calc_engine: &CalcEngine,
) -> OpcuaVariableCounts {
    let device_variables = serial_ports
        .iter()
        .map(|port| {
            port.devices
                .iter()
                .map(|device| device.records.len())
                .sum::<usize>()
        })
        .sum();
    OpcuaVariableCounts {
        device_variables,
        send_variables: serial_ports.len(),
        calc_variables: calc_engine.output_names().len(),
    }
}

fn opcua_limit_target(total_variables: usize) -> usize {
    total_variables.saturating_add(OPCUA_LIMIT_MARGIN).max(1000)
}

fn configure_opcua_limits(builder: &mut ServerBuilder, total_variables: usize) -> usize {
    let limit_target = opcua_limit_target(total_variables);
    let message_size = OPCUA_MIN_MAX_MESSAGE_SIZE.max(limit_target.saturating_mul(2048));

    let limits = builder.limits_mut();
    limits.operational.max_references_per_browse_node = limit_target;
    limits.operational.max_monitored_items_per_call = limit_target;
    limits.subscriptions.max_monitored_items_per_sub = limit_target;
    limits.subscriptions.max_lifetime_count = OPCUA_MAX_LIFETIME_COUNT;
    limits.subscriptions.max_keep_alive_count = OPCUA_MAX_KEEP_ALIVE_COUNT;
    // 串口采集已经决定了数据产生频率；不再由 OPC UA 层追加二次采样延迟。
    limits.subscriptions.min_sampling_interval_ms = OPCUA_MIN_SAMPLING_INTERVAL_MS;
    limits.subscriptions.min_publishing_interval_ms = OPCUA_MIN_PUBLISHING_INTERVAL_MS;
    limits.max_message_size = message_size;
    limits.max_chunk_count = OPCUA_MIN_MAX_CHUNK_COUNT;

    limit_target
}

fn collect_device_updates<'a>(
    status: &DeviceStatus,
    kks_node_map: &'a HashMap<String, NodeId>,
    updates: &mut Vec<OpcuaValueUpdate<'a>>,
    unavailable_status: StatusCode,
) {
    for (kks, val) in &status.value {
        if let Some(node_id) = kks_node_map.get(kks.as_str()) {
            let data_value = if status.com_status && status.device_status {
                pushed_data_value(value_to_variant(val), StatusCode::Good)
            } else {
                let unavailable_value = if unavailable_status == StatusCode::BadNoCommunication {
                    zero_variant_for_value(val)
                } else {
                    Variant::Empty
                };
                pushed_data_value(unavailable_value, unavailable_status)
            };
            updates.push((node_id, None, data_value));
        }
    }
}

fn calc_quality_status(quality: CalcQuality) -> StatusCode {
    match quality {
        CalcQuality::Good => StatusCode::Good,
        CalcQuality::WaitingForInitialData => StatusCode::BadWaitingForInitialData,
        CalcQuality::NoCommunication => StatusCode::BadNoCommunication,
    }
}

fn collect_calc_updates<'a>(
    calc_results: Vec<(String, Value, CalcQuality)>,
    kks_node_map: &'a HashMap<String, NodeId>,
    updates: &mut Vec<OpcuaValueUpdate<'a>>,
) {
    for (kks_calc, val, quality) in calc_results {
        if let Some(node_id) = kks_node_map.get(&kks_calc) {
            updates.push((
                node_id,
                None,
                pushed_data_value(value_to_variant(&val), calc_quality_status(quality)),
            ));
        }
    }
}

fn build_incremental_updates<'a>(
    status: &DeviceStatus,
    kks_node_map: &'a HashMap<String, NodeId>,
    calc_runner: &mut CalcRunner,
) -> Vec<OpcuaValueUpdate<'a>> {
    let mut updates = Vec::with_capacity(status.value.len());
    collect_device_updates(
        status,
        kks_node_map,
        &mut updates,
        StatusCode::BadNoCommunication,
    );
    collect_calc_updates(calc_runner.on_update_delta(status), kks_node_map, &mut updates);
    updates
}

type DeviceStatusKey = (String, u8);

/// 解析 PKI 目录路径：默认位于可执行文件同级的 `pki` 目录。
#[cfg(test)]
fn pki_dir_for_exe(exe: &std::path::Path) -> PathBuf {
    exe.parent()
        .map(|p| p.join("pki"))
        .unwrap_or_else(|| PathBuf::from("./pki"))
}

/// 以配置中的全部设备为基线，再覆盖已有缓存，保证部分缓存不会让其余节点继续
/// 保持构造时的 `0 + Good`。
fn merge_initial_statuses(
    serial_ports: &[SerialPortConfig],
    cached_statuses: Vec<DeviceStatus>,
) -> (Vec<DeviceStatus>, HashSet<DeviceStatusKey>) {
    let mut cached_by_key: HashMap<DeviceStatusKey, DeviceStatus> = cached_statuses
        .into_iter()
        .map(|status| ((status.com.clone(), status.device_id), status))
        .collect();
    let mut cached_keys = HashSet::new();
    let mut merged = Vec::new();

    for baseline in build_config_zero_statuses(serial_ports) {
        let key = (baseline.com.clone(), baseline.device_id);
        if let Some(cached) = cached_by_key.remove(&key) {
            cached_keys.insert(key);
            merged.push(cached);
        } else {
            merged.push(baseline);
        }
    }
    (merged, cached_keys)
}

fn build_initial_sync_updates<'a>(
    statuses: &[DeviceStatus],
    cached_keys: &HashSet<DeviceStatusKey>,
    kks_node_map: &'a HashMap<String, NodeId>,
    calc_runner: &mut CalcRunner,
) -> Vec<OpcuaValueUpdate<'a>> {
    if statuses.is_empty() {
        return Vec::new();
    }

    let value_count = statuses.iter().map(|status| status.value.len()).sum();
    let mut updates = Vec::with_capacity(value_count);
    for status in statuses {
        let key = (status.com.clone(), status.device_id);
        let unavailable_status = if cached_keys.contains(&key) {
            StatusCode::BadNoCommunication
        } else {
            StatusCode::BadWaitingForInitialData
        };
        collect_device_updates(status, kks_node_map, &mut updates, unavailable_status);
    }

    collect_calc_updates(
        calc_runner.rebuild_from_initial_statuses(statuses, cached_keys),
        kks_node_map,
        &mut updates,
    );
    updates
}

/// 将广播接收器移动到当前通道尾部，丢弃快照之前已经排队的旧状态。
///
/// 状态生产者始终先更新 [`LatestStatusCache`]、再广播，因此重置接收游标后读取缓存快照
/// 不会漏掉并发更新：快照之前的更新由缓存覆盖，快照之后的更新由新接收器继续消费。
fn discard_pending_broadcasts<T: Clone>(receiver: &mut tokio::sync::broadcast::Receiver<T>) {
    *receiver = receiver.resubscribe();
}

/// 记录快照中每台设备已应用的最新序号，用于过滤快照之后才从广播通道到达的更旧状态。
fn record_snapshot_seqs(
    last_applied_seq: &mut HashMap<DeviceStatusKey, u64>,
    entries: &[SequencedStatus],
) {
    for entry in entries {
        if entry.seq == 0 {
            continue;
        }
        let key = (entry.status.com.clone(), entry.status.device_id);
        last_applied_seq
            .entry(key)
            .and_modify(|prev| *prev = (*prev).max(entry.seq))
            .or_insert(entry.seq);
    }
}

/// 判断一条广播状态是否比已应用状态更新；若序号不大于已应用序号则忽略，避免 `V2 -> V1 -> V2` 抖动。
fn accept_broadcast_status(
    last_applied_seq: &mut HashMap<DeviceStatusKey, u64>,
    entry: &SequencedStatus,
) -> bool {
    if entry.seq == 0 {
        return true;
    }
    let key = (entry.status.com.clone(), entry.status.device_id);
    if let Some(&last_seq) = last_applied_seq.get(&key) {
        if entry.seq <= last_seq {
            return false;
        }
    }
    last_applied_seq.insert(key, entry.seq);
    true
}

fn build_config_zero_statuses(serial_ports: &[SerialPortConfig]) -> Vec<DeviceStatus> {
    let mut statuses = Vec::new();
    for port in serial_ports {
        for device in &port.devices {
            let zero_data = vec![0u8; device.config.data_len as usize];
            statuses.push(DeviceStatus {
                id: device.config.com_index as u64,
                device_id: device.config.device_id,
                com: port.port_number.clone(),
                com_status: false,
                device_status: false,
                value: zero_values_for_records(&device.records),
                raw_data: zero_data,
            });
        }
    }
    statuses
}

// ============================================================
//  OPC UA 服务器
// ============================================================

/// 运行 OPC UA 服务器，将串口数据发布为独立变量节点。
///
/// 节点命名约定：
/// - 设备数据节点（只读）：纯 KKS 名，如 `9CYE91GH201_READY`。
///   要求 KKS 在所有串口/设备间全局唯一（在 CSV 的 `kks_prefix` 中保证）。
/// - 计算衍生节点（只读）：纯 `kks_calc`，如 `91UGM91110_Fire`。
/// - 写命令节点（可写）：`<串口名>_Send`，如 `/dev/ttyAP0` 对应 `ttyAP0_Send`，
///   客户端可通过写入十六进制字符串向设备下发命令。
#[allow(clippy::too_many_arguments)]
pub async fn run_opcua_server(
    serial_ports: Vec<SerialPortConfig>,
    broadcaster: Broadcaster,
    _system_state: SystemState,
    system_record: Arc<Mutex<BoundedVecDeque<String>>>,
    txs: Vec<mpsc::Sender<Command>>,
    ack_status_rx: mpsc::Receiver<CommandAckUpdate>,
    command_pending_timeout: Duration,
    advertised_host: String,
    calc_engine: Arc<CalcEngine>,
    latest_status_cache: LatestStatusCache,
    cancel: CancellationToken,
    operations: Operations,
) -> io::Result<()> {
    validate_opcua_kks_namespace(&serial_ports, &calc_engine)?;
    let topology = TopologyManifest::build(&serial_ports, &calc_engine)?;
    let topology_json = topology.to_json()?;
    let variable_counts = count_opcua_variables(&serial_ports, &calc_engine);

    let port = parse_opcua_bind_port(std::env::var_os(OPCUA_PORT_ENV).as_deref())?;
    let base = format!("opc.tcp://{}:{}/", advertised_host, port);

    // ---- 构建 OPC UA 服务器 ----
    let mut builder = ServerBuilder::new()
        .host(&advertised_host)
        .port(port)
        .discovery_urls(vec![base.clone()])
        .application_name("Serial OPC UA Server")
        .application_uri("urn:SerialServer:rcd_server")
        .product_uri("urn:SerialServer")
        .pki_dir(crate::runtime_paths::current()?.pki)
        .create_sample_keypair(true)
        .add_user_token("user1", ServerUserToken::user_pass("user1", "pwd"))
        .add_endpoint(
            "none",
            ServerEndpoint::new_none("/", &[ANONYMOUS_USER_TOKEN_ID.to_string()]),
        )
        .add_endpoint(
            "basic256sha256_signenc",
            ServerEndpoint::new_basic256sha256_sign_encrypt(
                "/",
                &[ANONYMOUS_USER_TOKEN_ID.to_string(), "user1".to_string()],
            ),
        )
        .default_endpoint("basic256sha256_signenc")
        .subscription_poll_interval_ms(OPCUA_SUBSCRIPTION_POLL_INTERVAL_MS)
        .build_info(BuildInfo {
            product_uri: "urn:SerialServer".into(),
            manufacturer_name: "Rust Serial OPC UA Server".into(),
            product_name: "Serial OPC UA Server".into(),
            software_version: crate::operations::software_version().into(),
            build_number: crate::operations::build_commit().into(),
            build_date: UaDateTime::now(),
        })
        .with_node_manager(simple_node_manager(
            NamespaceMetadata {
                namespace_uri: "urn:SerialServer".to_owned(),
                ..Default::default()
            },
            "simple",
        ))
        // 追加注册，保持原 ns=0/1/2 的顺序和所有业务 NodeId 不变。
        .with_node_manager(simple_node_manager(
            NamespaceMetadata {
                namespace_uri: TOPOLOGY_NAMESPACE_URI.to_owned(),
                namespace_version: Some("1".into()),
                ..Default::default()
            },
            "topology",
        ))
        .with_node_manager(simple_node_manager(
            NamespaceMetadata {
                namespace_uri: OPERATIONS_NAMESPACE_URI.to_owned(),
                namespace_version: Some("1".into()),
                ..Default::default()
            },
            "operations",
        ))
        .trust_client_certs(true)
        .diagnostics_enabled(true);

    let limit_target = configure_opcua_limits(
        &mut builder,
        variable_counts
            .total()
            .saturating_add(topology.metadata_variable_count())
            .saturating_add(3),
    );
    // Manifest 是一个原子 JSON String，正常的大点表可能超过库默认的 64 KiB。
    let limits = builder.limits_mut();
    limits.max_string_length = limits
        .max_string_length
        .max(topology_json.len())
        .max(MAX_REQUEST_BYTES);
    info!(
        "[OPC UA] 变量规划: 设备变量={}, 写命令变量={}, 计算变量={}, 总变量={}, 动态限制={}, min_sampling_interval_ms={}, min_publishing_interval_ms={}, subscription_poll_interval_ms={}",
        variable_counts.device_variables,
        variable_counts.send_variables,
        variable_counts.calc_variables,
        variable_counts.total(),
        limit_target,
        OPCUA_MIN_SAMPLING_INTERVAL_MS,
        OPCUA_MIN_PUBLISHING_INTERVAL_MS,
        OPCUA_SUBSCRIPTION_POLL_INTERVAL_MS,
    );

    let (server, handle) = builder
        .build()
        .map_err(|e| io::Error::other(format!("构建 OPC UA 服务器失败: {e}")))?;
    let listener = TcpListener::bind((OPCUA_BIND_HOST, port))
        .await
        .map_err(|e| {
            io::Error::new(
                io::ErrorKind::AddrNotAvailable,
                format!("OPC UA 监听 {}:{} 失败: {e}", OPCUA_BIND_HOST, port),
            )
        })?;
    info!(
        "[OPC UA] 监听地址={}:{}, 广告地址={}",
        OPCUA_BIND_HOST, port, base
    );

    let node_manager: Arc<SimpleNodeManager> = handle
        .node_managers()
        .get_by_name::<SimpleNodeManager>("simple")
        .expect("获取节点管理器失败");
    let topology_manager: Arc<SimpleNodeManager> = handle
        .node_managers()
        .get_by_name::<SimpleNodeManager>("topology")
        .expect("获取拓扑节点管理器失败");
    let operations_manager: Arc<SimpleNodeManager> = handle
        .node_managers()
        .get_by_name::<SimpleNodeManager>("operations")
        .expect("获取运维节点管理器失败");
    let subscriptions: Arc<SubscriptionCache> = handle.subscriptions().clone();
    let ns = handle
        .get_namespace_index("urn:SerialServer")
        .expect("自定义命名空间未注册");
    let topology_ns = handle
        .get_namespace_index(TOPOLOGY_NAMESPACE_URI)
        .expect("拓扑命名空间未注册");
    let operations_ns = handle
        .get_namespace_index(OPERATIONS_NAMESPACE_URI)
        .expect("运维命名空间未注册");

    // 先建立广播接收器，再创建节点。节点创建期间的状态由最新值缓存承接；
    // 节点就绪后会把接收游标切到通道尾部，再用缓存快照完成一致的初始同步。
    let mut rx_opcua = broadcaster.subscribe();

    // ---- 创建 OPC UA 节点（变量 + Method）----
    let opcua_nodes = create_opcua_nodes(&node_manager, ns, &serial_ports, &calc_engine)?;
    info!(
        "[OPC UA] 节点创建完成: 设备变量={}, 写命令变量={}, 计算变量={}, 总变量={}, 成功插入={}, kks_map={}",
        opcua_nodes.counts.device_variables,
        opcua_nodes.counts.send_variables,
        opcua_nodes.counts.calc_variables,
        opcua_nodes.counts.total(),
        opcua_nodes.inserted_variable_count,
        opcua_nodes.kks_node_map.len(),
    );
    let send_node_ids = opcua_nodes.send_node_ids;
    let kks_node_map = opcua_nodes.kks_node_map;
    let pending_commands = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
    let next_ack_id = Arc::new(AtomicU64::new(1));
    let (local_ack_status_tx, local_ack_status_rx) = mpsc::channel::<CommandAckUpdate>();
    let send_write_context = SendNodeWriteContext {
        system_record: system_record.clone(),
        pending_commands: pending_commands.clone(),
        local_ack_status_tx,
        command_pending_timeout,
        operations: Some(operations.clone()),
    };
    let tx_by_com: HashMap<String, mpsc::Sender<Command>> = serial_ports
        .iter()
        .zip(txs.iter())
        .map(|(port, tx)| (port.port_number.clone(), tx.clone()))
        .collect();

    // ---- 注册 Method 回调 ----
    register_send_methods(&node_manager, ns, &serial_ports, &txs, operations.clone())?;
    publish_operations(&operations_manager, operations_ns, operations.clone())?;
    publish_topology(
        &topology_manager,
        &node_manager,
        topology_ns,
        ns,
        &topology,
        &topology_json,
    )?;
    info!(
        "[OPC UA] 拓扑发布完成: namespace={} ports={} devices={} calculations={} manifest_bytes={}",
        TOPOLOGY_NAMESPACE_URI,
        topology.ports.len(),
        topology.device_count(),
        topology.calculations.len(),
        topology_json.len(),
    );
    let initial_station_snapshot = operations.station_versions_snapshot();
    apply_station_metadata_updates(
        &topology_manager,
        &operations_manager,
        &subscriptions,
        topology_ns,
        operations_ns,
        &initial_station_snapshot,
    )?;
    register_send_node_write_callbacks(
        &node_manager,
        &send_node_ids,
        &tx_by_com,
        send_write_context.clone(),
        next_ack_id.clone(),
    );
    register_tracked_command_submit(&operations, &tx_by_com, send_write_context, next_ack_id);

    let mut calc_runner = CalcRunner::new(calc_engine.clone());
    let mut last_applied_seq = HashMap::<DeviceStatusKey, u64>::new();
    // 节点创建期间的状态已经进入最新值缓存。先丢弃这段时间排队的广播，再读取快照，
    // 并记录每台设备已应用的最大序号，避免快照之后再消费更旧的并发广播造成状态回滚。
    discard_pending_broadcasts(&mut rx_opcua);
    let cached_entries = latest_status_cache.snapshot_sequenced_statuses();
    record_snapshot_seqs(&mut last_applied_seq, &cached_entries);
    let cached_statuses: Vec<DeviceStatus> = cached_entries.into_iter().map(|e| e.status).collect();
    let cached_status_count = cached_statuses.len();
    let (initial_statuses, cached_initial_keys) =
        merge_initial_statuses(&serial_ports, cached_statuses);
    let initial_updates = build_initial_sync_updates(
        &initial_statuses,
        &cached_initial_keys,
        &kks_node_map,
        &mut calc_runner,
    );
    if !initial_updates.is_empty() {
        node_manager
            .set_values(&subscriptions, initial_updates.into_iter())
            .map_err(|e| io::Error::other(format!("OPC UA 缓存预热失败: {e:?}")))?;
        info!(
            "[OPC UA] 启动预热完成: configured_devices={} cached_devices={} waiting_devices={}",
            initial_statuses.len(),
            cached_status_count,
            initial_statuses
                .len()
                .saturating_sub(cached_initial_keys.len()),
        );
    } else {
        info!("[OPC UA] 无设备变量需要启动预热");
    }

    // ---- 任务 1: 串口数据 -> OPC UA 节点更新 ----
    let nm_update = node_manager.clone();
    let subs_update = subscriptions.clone();
    let kks_node_map = Arc::new(kks_node_map);
    let kks_map = kks_node_map.clone();
    let latest_cache_update = latest_status_cache.clone();
    let cancel_update = cancel.clone();
    let task_update = tokio::spawn(async move {
        loop {
            let entry = tokio::select! {
                biased;
                _ = cancel_update.cancelled() => return Ok::<(), String>(()),
                res = rx_opcua.recv() => match res {
                    Ok(s) => s,
                    Err(tokio::sync::broadcast::error::RecvError::Lagged(n)) => {
                        warn!("[OPC UA] 广播订阅落后 {} 条，已丢帧", n);
                        // Lagged 会把游标留在通道中仍保留的最旧消息处。先切到尾部，
                        // 再以配置基线 + 缓存快照恢复，并刷新已应用序号防止并发旧帧回滚。
                        discard_pending_broadcasts(&mut rx_opcua);
                        let cached_entries = latest_cache_update.snapshot_sequenced_statuses();
                        record_snapshot_seqs(&mut last_applied_seq, &cached_entries);
                        let cached_statuses: Vec<DeviceStatus> =
                            cached_entries.into_iter().map(|e| e.status).collect();
                        let cached_status_count = cached_statuses.len();
                        let (merged_statuses, cached_keys) =
                            merge_initial_statuses(&serial_ports, cached_statuses);
                        let updates = build_initial_sync_updates(
                            &merged_statuses,
                            &cached_keys,
                            &kks_map,
                            &mut calc_runner,
                        );
                        if !updates.is_empty() {
                            if let Err(e) = nm_update.set_values(&subs_update, updates.into_iter()) {
                                return Err(format!("OPC UA 全量重同步失败: {e:?}"));
                            } else {
                                info!(
                                    "[OPC UA] 已从最新值缓存完成全量重同步: configured_devices={} cached_devices={} waiting_devices={}",
                                    merged_statuses.len(),
                                    cached_status_count,
                                    merged_statuses.len().saturating_sub(cached_keys.len()),
                                );
                            }
                        }
                        continue;
                    }
                    Err(tokio::sync::broadcast::error::RecvError::Closed) => {
                        return Err("串口状态广播通道已关闭".to_string());
                    }
                }
            };

            if !accept_broadcast_status(&mut last_applied_seq, &entry) {
                continue;
            }

            let updates = build_incremental_updates(&entry.status, &kks_map, &mut calc_runner);

            // 批量写入所有变量（设备 + 计算），只获取一次写锁。
            if !updates.is_empty() {
                if let Err(e) = nm_update.set_values(&subs_update, updates.into_iter()) {
                    return Err(format!("批量更新 OPC UA 变量失败: {e:?}"));
                }
            }
        }
    });

    // ---- 任务 2: 串口命令 ACK -> OPC UA 写命令节点状态回写 ----
    let nm_ack = node_manager.clone();
    let subs_ack = subscriptions.clone();
    let pending_ack = pending_commands.clone();
    let cancel_ack = cancel.clone();
    let command_tracker = operations.command_tracker();
    let nm_command_operations = operations_manager.clone();

    let command_revision_id = NodeId::new(operations_ns, "Operations/CommandRevision");
    let mut last_command_revision = command_tracker.revision();
    let task_ack = tokio::spawn(async move {
        loop {
            tokio::select! {
                biased;
                _ = cancel_ack.cancelled() => return Ok::<(), String>(()),
                _ = tokio::time::sleep(Duration::from_millis(ACK_STATUS_DRAIN_INTERVAL_MS)) => {}
            }

            drain_command_ack_updates(
                &ack_status_rx,
                &local_ack_status_rx,
                &pending_ack,
                &nm_ack,
                &subs_ack,
                &send_node_ids,
            );
            for update in collect_expired_pending_commands(&pending_ack, Instant::now()) {
                command_tracker.update(&update.com, update.ack_id, |v| {
                    if !v.terminal() {
                        v.phase = "Expired".into();
                        v.error = "command deadline expired".into();
                    }
                });
                process_command_ack_update(
                    update,
                    &pending_ack,
                    &nm_ack,
                    &subs_ack,
                    &send_node_ids,
                );
            }
            let current_command_revision = command_tracker.revision();
            if current_command_revision != last_command_revision
                && nm_command_operations
                    .set_values(
                        &subs_ack,
                        std::iter::once((
                            &command_revision_id,
                            None,
                            pushed_data_value(
                                Variant::String(current_command_revision.clone().into()),
                                StatusCode::Good,
                            ),
                        )),
                    )
                    .is_ok()
            {
                last_command_revision = current_command_revision;
            }
        }
    });

    // ---- 任务 3: station_versions.json/runtime -> 只读版本元数据 ----
    let nm_station_topology = topology_manager.clone();
    let nm_station_operations = operations_manager.clone();
    let subs_station = subscriptions.clone();
    let operations_station = operations.clone();
    let cancel_station = cancel.clone();
    let mut previous_station_key = station_snapshot_update_key(&initial_station_snapshot);
    let task_station = tokio::spawn(async move {
        loop {
            tokio::select! {
                biased;
                _ = cancel_station.cancelled() => return Ok::<(), String>(()),
                _ = tokio::time::sleep(Duration::from_millis(100)) => {}
            }
            let snapshot = operations_station.station_versions_snapshot();
            let key = station_snapshot_update_key(&snapshot);
            if key == previous_station_key {
                continue;
            }
            apply_station_metadata_updates(
                &nm_station_topology,
                &nm_station_operations,
                &subs_station,
                topology_ns,
                operations_ns,
                &snapshot,
            )
            .map_err(|error| error.to_string())?;
            previous_station_key = key;
        }
    });

    drive_opcua_tasks(
        server.run_with(listener),
        task_update,
        task_ack,
        task_station,
        &cancel,
        || handle.cancel(),
        OPCUA_SERVER_SHUTDOWN_TIMEOUT,
    )
    .await
}

/// 协调 OPC UA 主服务器 future 与后台任务的运行及优雅关闭。
///
/// 当收到外部 `cancel` 信号时，即使 `task_update` / `task_ack` 立即返回 `Ok(())`，
/// 也不会提前 drop `server_fut`，而是触发 `on_cancel_server()` 并等待服务器在有限宽限期内
/// 完成客户端连接收尾，避免粗暴断开已连接客户端。
async fn drive_opcua_tasks<F>(
    server_fut: F,
    mut task_update: tokio::task::JoinHandle<Result<(), String>>,
    mut task_ack: tokio::task::JoinHandle<Result<(), String>>,
    mut task_station: tokio::task::JoinHandle<Result<(), String>>,
    cancel: &CancellationToken,
    on_cancel_server: impl Fn(),
    shutdown_timeout: Duration,
) -> io::Result<()>
where
    F: std::future::Future<Output = Result<(), String>>,
{
    tokio::pin!(server_fut);
    let shutdown_sleep = tokio::time::sleep(Duration::ZERO);
    tokio::pin!(shutdown_sleep);

    let mut shutting_down = false;
    let mut server_result: Option<io::Result<()>> = None;
    let mut task_error: Option<io::Error> = None;
    let mut update_task_completed = false;
    let mut ack_task_completed = false;
    let mut station_task_completed = false;
    if cancel.is_cancelled() {
        shutting_down = true;
        on_cancel_server();
        shutdown_sleep
            .as_mut()
            .reset(tokio::time::Instant::now() + shutdown_timeout);
    }

    loop {
        tokio::select! {
                    res = &mut server_fut => {
                        server_result = Some(res.map_err(|e| io::Error::other(format!("OPC UA 服务器错误: {e}"))));
                        break;
                    }
                    _ = cancel.cancelled(), if !shutting_down => {
                        shutting_down = true;
                        on_cancel_server();
                        shutdown_sleep
                            .as_mut()
                            .reset(tokio::time::Instant::now() + shutdown_timeout);
                    }
                    _ = &mut shutdown_sleep, if shutting_down => {
                        warn!(
                            "[OPC UA] 服务器优雅关闭超过 {:?}，结束等待",
                            shutdown_timeout
                        );
                        break;
                    }
                    update_result = &mut task_update, if !update_task_completed => {
                        update_task_completed = true;
                        if !(cancel.is_cancelled() && matches!(&update_result, Ok(Ok(())))) {
                            task_error
                                .get_or_insert_with(|| background_task_error("value_update", update_result));
                            cancel.cancel();
                        }
                        if cancel.is_cancelled() && !shutting_down {
                            shutting_down = true;
                            on_cancel_server();
                            shutdown_sleep
                                .as_mut()
                                .reset(tokio::time::Instant::now() + shutdown_timeout);
                        }
                    }
                    ack_result = &mut task_ack, if !ack_task_completed => {
                        ack_task_completed = true;
                        if !(cancel.is_cancelled() && matches!(&ack_result, Ok(Ok(())))) {
                            task_error
                                .get_or_insert_with(|| background_task_error("command_ack", ack_result));
                            cancel.cancel();
                        }
                        if cancel.is_cancelled() && !shutting_down {
                            shutting_down = true;
                            on_cancel_server();
                            shutdown_sleep
                                .as_mut()
                                .reset(tokio::time::Instant::now() + shutdown_timeout);
                        }
                    }
        station_result = &mut task_station, if !station_task_completed => {
                        station_task_completed = true;
                        if !(cancel.is_cancelled() && matches!(&station_result, Ok(Ok(())))) {
                            task_error
                                .get_or_insert_with(|| background_task_error("station_versions", station_result));
                            cancel.cancel();
                        }
                        if cancel.is_cancelled() && !shutting_down {
                            shutting_down = true;
                            on_cancel_server();
                            shutdown_sleep
                                .as_mut()
                                .reset(tokio::time::Instant::now() + shutdown_timeout);
                        }
                    }
                }
    }

    // 服务器退出后，确保取消信号触发 + 等待尚未结束的后台子任务收尾
    cancel.cancel();
    on_cancel_server();
    if !update_task_completed {
        log_background_task_shutdown("value_update", task_update.await);
    }
    if !ack_task_completed {
        log_background_task_shutdown("command_ack", task_ack.await);
    }
    if !station_task_completed {
        log_background_task_shutdown("station_versions", task_station.await);
    }

    if let Some(err) = task_error {
        Err(err)
    } else {
        server_result.unwrap_or(Ok(()))
    }
}

fn station_snapshot_update_key(snapshot: &crate::operations::StationVersionsSnapshot) -> String {
    let mut key = snapshot.station_revision.clone();
    for port in &snapshot.ports {
        key.push('|');
        key.push_str(&port.port_id);
        key.push(if port.open { '+' } else { '-' });
        for device in &port.devices {
            key.push(',');
            key.push_str(&device.device_id);
            key.push(if device.communication_ok { '+' } else { '-' });
        }
    }
    key
}

fn apply_station_metadata_updates(
    topology_manager: &Arc<SimpleNodeManager>,
    operations_manager: &Arc<SimpleNodeManager>,
    subscriptions: &Arc<SubscriptionCache>,
    topology_ns: u16,
    operations_ns: u16,
    snapshot: &crate::operations::StationVersionsSnapshot,
) -> io::Result<()> {
    let topology_updates = station_version_updates(topology_ns, snapshot);
    topology_manager
        .set_values(
            subscriptions,
            topology_updates
                .iter()
                .map(|(node_id, value)| (node_id, None::<&NumericRange>, value.clone())),
        )
        .map_err(|error| {
            io::Error::other(format!("update station topology metadata: {error:?}"))
        })?;
    let operation_updates = operations_version_updates(operations_ns, snapshot);
    operations_manager
        .set_values(
            subscriptions,
            operation_updates
                .iter()
                .map(|(node_id, value)| (node_id, None::<&NumericRange>, value.clone())),
        )
        .map_err(|error| {
            io::Error::other(format!("update station operation metadata: {error:?}"))
        })?;
    Ok(())
}

fn log_background_task_shutdown(
    name: &str,
    result: Result<Result<(), String>, tokio::task::JoinError>,
) {
    match result {
        Ok(Ok(())) => {}
        Ok(Err(error)) => warn!("[OPC UA] 后台任务收尾失败: task={} error={}", name, error),
        Err(error) => warn!("[OPC UA] 后台任务收尾崩溃: task={} error={:?}", name, error),
    }
}

fn background_task_error(
    name: &str,
    result: Result<Result<(), String>, tokio::task::JoinError>,
) -> io::Error {
    match result {
        Ok(Ok(())) => io::Error::other(format!(
            "OPC UA 后台任务意外退出: task={name} result=completed"
        )),
        Ok(Err(error)) => {
            io::Error::other(format!("OPC UA 后台任务失败: task={name} error={error}"))
        }
        Err(error) => io::Error::other(format!("OPC UA 后台任务崩溃: task={name} error={error}")),
    }
}

/// 初始化后的 OPC UA 节点信息。
struct OpcuaNodes {
    /// 写命令节点：(COM, NodeId)。
    send_node_ids: Vec<(String, NodeId)>,
    /// KKS browse_name → 预构建的 NodeId，避免运行时重复分配。
    kks_node_map: HashMap<String, NodeId>,
    /// 变量数量规划。
    counts: OpcuaVariableCounts,
    /// 成功插入地址空间的变量节点数量。
    inserted_variable_count: usize,
}

/// 校验扁平化 OPC UA 命名空间不会出现 NodeId/BrowseName 冲突。
fn validate_opcua_kks_namespace(
    serial_ports: &[SerialPortConfig],
    calc_engine: &CalcEngine,
) -> io::Result<()> {
    let mut device_kks_owners: HashMap<String, (String, u8)> = HashMap::new();
    let mut duplicate_device_kks: Vec<String> = Vec::new();

    for port in serial_ports {
        for dev in &port.devices {
            for rec in &dev.records {
                let owner = (port.port_number.clone(), dev.config.device_id);
                match device_kks_owners.entry(rec.kks.clone()) {
                    Entry::Vacant(entry) => {
                        entry.insert(owner);
                    }
                    Entry::Occupied(entry) => {
                        let prev = entry.get();
                        duplicate_device_kks.push(format!(
                            "{}: {}:{} conflicts with {}:{}",
                            rec.kks, owner.0, owner.1, prev.0, prev.1
                        ));
                    }
                }
            }
        }
    }

    let mut send_node_owners: HashMap<String, String> = HashMap::new();
    let mut duplicate_send_nodes = Vec::new();
    let mut send_device_collisions = Vec::new();
    for port in serial_ports {
        let send_name = opc_send_node_name(&port.port_number);
        if let Some(previous_port) =
            send_node_owners.insert(send_name.clone(), port.port_number.clone())
        {
            duplicate_send_nodes.push(format!(
                "{}: {} conflicts with {}",
                send_name, port.port_number, previous_port
            ));
        }
        if let Some((device_port, device_id)) = device_kks_owners.get(&send_name) {
            send_device_collisions.push(format!(
                "{}: 写命令节点 {} conflicts with 设备 KKS {}:{}",
                send_name, port.port_number, device_port, device_id
            ));
        }
    }

    let mut infrastructure_node_owners: HashMap<String, String> = HashMap::new();
    let mut duplicate_infrastructure_nodes = Vec::new();
    let mut infrastructure_device_collisions = Vec::new();
    let mut planned_infrastructure_nodes = vec![
        ("Devices".to_string(), "系统 Devices 对象".to_string()),
        ("Methods".to_string(), "系统 Methods 对象".to_string()),
    ];
    for port in serial_ports {
        let method_name = opc_send_method_name(&port.port_number);
        planned_infrastructure_nodes.extend([
            (
                method_name.clone(),
                format!("串口 {} Method", port.port_number),
            ),
            (
                format!("{method_name}_Input"),
                format!("串口 {} Method 输入参数", port.port_number),
            ),
            (
                format!("{method_name}_Output"),
                format!("串口 {} Method 输出参数", port.port_number),
            ),
        ]);
    }
    for (node_name, owner) in planned_infrastructure_nodes {
        if let Some(previous_owner) =
            infrastructure_node_owners.insert(node_name.clone(), owner.clone())
        {
            duplicate_infrastructure_nodes.push(format!(
                "{node_name}: {owner} conflicts with {previous_owner}"
            ));
        }
        if let Some((device_port, device_id)) = device_kks_owners.get(&node_name) {
            infrastructure_device_collisions.push(format!(
                "{node_name}: {owner} conflicts with 设备 KKS {device_port}:{device_id}"
            ));
        }
    }

    let calc_output_names = calc_engine.output_names();
    let calc_collisions: Vec<String> = calc_output_names
        .iter()
        .copied()
        .filter(|name| device_kks_owners.contains_key(*name))
        .map(str::to_string)
        .collect();
    let send_calc_collisions: Vec<String> = send_node_owners
        .keys()
        .filter(|send_name| calc_output_names.contains(&send_name.as_str()))
        .cloned()
        .collect();
    let infrastructure_calc_collisions: Vec<String> = infrastructure_node_owners
        .iter()
        .filter(|(node_name, _)| calc_output_names.contains(&node_name.as_str()))
        .map(|(node_name, owner)| format!("{node_name}: {owner}"))
        .collect();

    if duplicate_device_kks.is_empty()
        && calc_collisions.is_empty()
        && duplicate_send_nodes.is_empty()
        && send_device_collisions.is_empty()
        && send_calc_collisions.is_empty()
        && duplicate_infrastructure_nodes.is_empty()
        && infrastructure_device_collisions.is_empty()
        && infrastructure_calc_collisions.is_empty()
    {
        return Ok(());
    }

    let mut parts = Vec::new();
    if !duplicate_device_kks.is_empty() {
        parts.push(format!(
            "设备 KKS 重复 {} 个，前 5 条: [{}]",
            duplicate_device_kks.len(),
            duplicate_device_kks
                .iter()
                .take(5)
                .cloned()
                .collect::<Vec<_>>()
                .join("; ")
        ));
    }
    if !calc_collisions.is_empty() {
        parts.push(format!(
            "计算输出与设备 KKS 重名 {} 个，前 20 条: [{}]",
            calc_collisions.len(),
            calc_collisions
                .iter()
                .take(20)
                .cloned()
                .collect::<Vec<_>>()
                .join(", ")
        ));
    }
    if !duplicate_send_nodes.is_empty() {
        parts.push(format!(
            "串口路径归一化后写命令节点重名 {} 个，前 5 条: [{}]",
            duplicate_send_nodes.len(),
            duplicate_send_nodes
                .iter()
                .take(5)
                .cloned()
                .collect::<Vec<_>>()
                .join("; ")
        ));
    }
    if !send_device_collisions.is_empty() {
        parts.push(format!(
            "写命令节点与设备 KKS 重名 {} 个，前 5 条: [{}]",
            send_device_collisions.len(),
            send_device_collisions
                .iter()
                .take(5)
                .cloned()
                .collect::<Vec<_>>()
                .join("; ")
        ));
    }
    if !send_calc_collisions.is_empty() {
        parts.push(format!(
            "写命令节点与计算输出重名 {} 个，前 20 条: [{}]",
            send_calc_collisions.len(),
            send_calc_collisions
                .iter()
                .take(20)
                .cloned()
                .collect::<Vec<_>>()
                .join(", ")
        ));
    }
    if !duplicate_infrastructure_nodes.is_empty() {
        parts.push(format!(
            "OPC UA 系统节点重名 {} 个，前 5 条: [{}]",
            duplicate_infrastructure_nodes.len(),
            duplicate_infrastructure_nodes
                .iter()
                .take(5)
                .cloned()
                .collect::<Vec<_>>()
                .join("; ")
        ));
    }
    if !infrastructure_device_collisions.is_empty() {
        parts.push(format!(
            "OPC UA 系统节点与设备 KKS 重名 {} 个，前 5 条: [{}]",
            infrastructure_device_collisions.len(),
            infrastructure_device_collisions
                .iter()
                .take(5)
                .cloned()
                .collect::<Vec<_>>()
                .join("; ")
        ));
    }
    if !infrastructure_calc_collisions.is_empty() {
        parts.push(format!(
            "OPC UA 系统节点与计算输出重名 {} 个，前 20 条: [{}]",
            infrastructure_calc_collisions.len(),
            infrastructure_calc_collisions
                .iter()
                .take(20)
                .cloned()
                .collect::<Vec<_>>()
                .join("; ")
        ));
    }

    Err(io::Error::new(
        io::ErrorKind::InvalidData,
        format!("OPC UA 扁平化命名空间冲突，拒绝启动: {}", parts.join("; ")),
    ))
}

/// 将系统串口路径转换为稳定的 OPC 节点前缀。
///
/// Linux 的 `/dev/ttyAP0` 和 Windows 的 `\\.\COM3` 分别映射为
/// `ttyAP0`、`COM3`，避免路径分隔符被 OPC 客户端解释为额外层级。
pub(super) fn opc_port_stem(port_number: &str) -> &str {
    port_number
        .rsplit(['/', '\\'])
        .find(|segment| !segment.is_empty())
        .unwrap_or(port_number)
}

pub(super) fn opc_send_node_name(port_number: &str) -> String {
    format!("{}_Send", opc_port_stem(port_number))
}

pub(super) fn opc_send_method_name(port_number: &str) -> String {
    format!("{}_SendCommand", opc_port_stem(port_number))
}

fn parse_opcua_bind_port(value: Option<&std::ffi::OsStr>) -> io::Result<u16> {
    let Some(value) = value else {
        return Ok(OPCUA_BIND_PORT);
    };
    let parsed = value
        .to_str()
        .filter(|text| !text.is_empty() && text.bytes().all(|byte| byte.is_ascii_digit()))
        .and_then(|text| text.parse::<u16>().ok())
        .filter(|port| *port != 0);
    parsed.ok_or_else(|| {
        io::Error::new(
            io::ErrorKind::InvalidInput,
            format!("{OPCUA_PORT_ENV} 必须是 1..65535 的十进制端口，实际值: {value:?}"),
        )
    })
}

/// 计算所有 OPC UA 节点的 browse_name（纯逻辑，便于单元测试）。
///
/// 返回 `(data_browse_names, send_pairs)`：
/// - `data_browse_names`：所有只读节点（设备数据 + 计算衍生），均为纯 KKS 名。
/// - `send_pairs`：每个串口的写命令节点 `(port_number, "<port_stem>_Send")`。
#[cfg(test)]
fn plan_browse_names(
    serial_ports: &[SerialPortConfig],
    calc_engine: &CalcEngine,
) -> (Vec<String>, Vec<(String, String)>) {
    let mut data_names = Vec::new();
    let mut send_pairs = Vec::new();
    for port in serial_ports {
        for cfg in &port.devices {
            for record in &cfg.records {
                data_names.push(record.kks.clone());
            }
        }
        send_pairs.push((
            port.port_number.clone(),
            opc_send_node_name(&port.port_number),
        ));
    }
    for (kks_calc, _) in calc_engine.output_definitions() {
        data_names.push(kks_calc.to_string());
    }
    (data_names, send_pairs)
}

/// 为每个数据变量补齐 OPC UA 标准要求的类型定义引用。
fn add_base_data_variable_type_references(
    address_space: &mut AddressSpace,
    variable_node_ids: &[NodeId],
) -> io::Result<()> {
    let base_data_variable_type = NodeId::from(VariableTypeId::BaseDataVariableType);
    for node_id in variable_node_ids {
        address_space.insert_reference(
            node_id,
            &base_data_variable_type,
            ReferenceTypeId::HasTypeDefinition,
        );
        if !address_space.has_reference(
            node_id,
            &base_data_variable_type,
            ReferenceTypeId::HasTypeDefinition,
        ) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("OPC UA 变量缺少 BaseDataVariableType 类型定义: {node_id}"),
            ));
        }
    }
    Ok(())
}

/// 将一组 DataVariable 作为父对象的组成部分插入地址空间。
///
/// `AddressSpace::add_variables` 会使用 `Organizes`，但 OPC UA DataVariable 应至少通过一条
/// `HasComponent` 引用归属于 Object、ObjectType、DataVariable 或 VariableType。
fn add_data_variables(
    address_space: &mut AddressSpace,
    variables: Vec<Variable>,
    parent_node_id: &NodeId,
) -> Vec<bool> {
    variables
        .into_iter()
        .map(|variable| {
            address_space.insert(
                variable,
                Some(&[(
                    parent_node_id,
                    &ReferenceTypeId::HasComponent,
                    ReferenceDirection::Inverse,
                )]),
            )
        })
        .collect()
}

/// 在地址空间中创建所有设备变量节点、写命令节点和计算引擎衍生变量节点。
fn create_opcua_nodes(
    node_manager: &Arc<SimpleNodeManager>,
    ns: u16,
    serial_ports: &[SerialPortConfig],
    calc_engine: &CalcEngine,
) -> io::Result<OpcuaNodes> {
    let devices_folder_id = NodeId::new(ns, "Devices");
    let mut send_node_ids: Vec<(String, NodeId)> = Vec::new();
    let mut kks_node_map = HashMap::new();
    let counts = count_opcua_variables(serial_ports, calc_engine);

    let mut address_space = node_manager.address_space().write();
    if !address_space.add_folder(
        &devices_folder_id,
        QualifiedName::new(ns, "Devices"),
        "Devices",
        &NodeId::objects_folder_id(),
    ) {
        return Err(io::Error::new(
            io::ErrorKind::AlreadyExists,
            "创建 OPC UA Devices 文件夹失败",
        ));
    }

    let mut variables = Vec::new();
    let mut variable_names = Vec::with_capacity(counts.total());
    let mut variable_node_ids = Vec::with_capacity(counts.total());

    for port in serial_ports {
        // 数据变量节点：使用纯 KKS 作为 browse_name（要求 KKS 全局唯一）
        for cfg in &port.devices {
            for record in &cfg.records {
                let browse_name = record.kks.clone();
                let node_id = NodeId::new(ns, browse_name.clone());
                let expected = expected_type_from_str(&record.type_);
                variables.push(new_waiting_variable(&node_id, ns, &browse_name, expected));
                variable_names.push(browse_name.clone());
                variable_node_ids.push(node_id.clone());
                kks_node_map.insert(browse_name, node_id);
            }
        }

        // 写命令节点（可写字符串）
        let send_name = opc_send_node_name(&port.port_number);
        let send_node_id = NodeId::new(ns, send_name.clone());
        variables.push(Variable::new_data_value(
            &send_node_id,
            QualifiedName::new(ns, send_name.clone()),
            &send_name,
            NodeId::from(DataTypeId::String),
            Some(-1),
            None,
            Variant::String(UAString::from(SEND_NODE_IDLE_VALUE)),
        ));
        variable_names.push(send_name.clone());
        variable_node_ids.push(send_node_id.clone());
        send_node_ids.push((port.port_number.clone(), send_node_id));
    }

    // ---- 计算引擎衍生变量节点 ----
    for (kks_calc, data_type) in calc_engine.output_definitions() {
        let node_id = NodeId::new(ns, kks_calc.to_string());
        let expected = expected_type_from_str(data_type);
        variables.push(new_waiting_variable(&node_id, ns, kks_calc, expected));
        variable_names.push(kks_calc.to_string());
        variable_node_ids.push(node_id.clone());
        kks_node_map.insert(kks_calc.to_string(), node_id);
    }

    let inserted_results = if variables.is_empty() {
        Vec::new()
    } else {
        add_data_variables(&mut address_space, variables, &devices_folder_id)
    };
    let inserted_variable_count = inserted_results.iter().filter(|ok| **ok).count();

    if inserted_variable_count != counts.total() || inserted_results.len() != variable_names.len() {
        let failed_names: Vec<String> = variable_names
            .iter()
            .enumerate()
            .filter(|(idx, _)| !inserted_results.get(*idx).copied().unwrap_or(false))
            .map(|(_, name)| name.clone())
            .take(20)
            .collect();
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!(
                "OPC UA 变量节点创建不完整: 预期 {}, 成功 {}, 前 20 个失败节点: [{}]",
                counts.total(),
                inserted_variable_count,
                failed_names.join(", ")
            ),
        ));
    }

    add_base_data_variable_type_references(&mut address_space, &variable_node_ids)?;

    // 在同一次写锁内设置写命令节点的写权限
    for (_, node_id) in &send_node_ids {
        if let Some(NodeType::Variable(var)) = address_space.find_mut(node_id) {
            var.set_access_level(AccessLevel::CURRENT_READ | AccessLevel::CURRENT_WRITE);
            var.set_user_access_level(AccessLevel::CURRENT_READ | AccessLevel::CURRENT_WRITE);
        } else {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("未找到写命令节点: {:?}", node_id),
            ));
        }
    }

    Ok(OpcuaNodes {
        send_node_ids,
        kks_node_map,
        counts,
        inserted_variable_count,
    })
}

/// 为每个串口创建 `SendCommand` Method 节点，客户端可通过 OPC UA Call 服务直接调用。
///
/// 输入参数：`HexData`（String）——十六进制命令字符串。
/// 输出参数：`Result`（String）——执行结果描述。
fn register_send_methods(
    node_manager: &Arc<SimpleNodeManager>,
    ns: u16,
    serial_ports: &[SerialPortConfig],
    txs: &[mpsc::Sender<Command>],
    operations: Operations,
) -> io::Result<()> {
    if serial_ports.len() != txs.len() {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            format!(
                "OPC UA Method 注册参数不一致: 串口数={}, 发送队列数={}",
                serial_ports.len(),
                txs.len()
            ),
        ));
    }

    // 创建 Methods 父对象文件夹
    let methods_folder_id = NodeId::new(ns, "Methods");
    {
        let mut address_space = node_manager.address_space().write();
        let inserted = ObjectBuilder::new(
            &methods_folder_id,
            QualifiedName::new(ns, "Methods"),
            "Methods",
        )
        .event_notifier(EventNotifier::empty())
        .has_type_definition(ObjectTypeId::BaseObjectType)
        .organized_by(ObjectId::ObjectsFolder)
        .insert(&mut *address_space);
        if !inserted {
            return Err(io::Error::new(
                io::ErrorKind::AlreadyExists,
                "创建 OPC UA Methods 对象失败",
            ));
        }
    }

    for (idx, port) in serial_ports.iter().enumerate() {
        let method_name = opc_send_method_name(&port.port_number);
        let fn_node_id = NodeId::new(ns, method_name.clone());
        let input_id = NodeId::new(ns, format!("{}_Input", method_name));
        let output_id = NodeId::new(ns, format!("{}_Output", method_name));

        {
            let mut address_space = node_manager.address_space().write();
            let inserted = MethodBuilder::new(
                &fn_node_id,
                QualifiedName::new(ns, method_name.clone()),
                &method_name,
            )
            .executable(true)
            .user_executable(true)
            .component_of(methods_folder_id.clone())
            .input_args(
                &mut *address_space,
                &input_id,
                &[("HexData", DataTypeId::String).into()],
            )
            .output_args(
                &mut *address_space,
                &output_id,
                &[("Result", DataTypeId::String).into()],
            )
            .insert(&mut *address_space);
            if !inserted {
                return Err(io::Error::new(
                    io::ErrorKind::AlreadyExists,
                    format!("创建 OPC UA Method 失败: {method_name}"),
                ));
            }
            for (argument_id, argument_name) in [
                (&input_id, "InputArguments"),
                (&output_id, "OutputArguments"),
            ] {
                if !matches!(
                    address_space.find_node(argument_id),
                    Some(NodeType::Variable(_))
                ) {
                    return Err(io::Error::new(
                        io::ErrorKind::InvalidData,
                        format!("OPC UA Method {method_name} 缺少 {argument_name}"),
                    ));
                }
            }
        }

        let com = port.port_number.clone();
        let tx = txs[idx].clone();
        let operations = operations.clone();

        node_manager
            .inner()
            .add_method_callback(fn_node_id, move |args| {
                let Some(Variant::String(ref hex_ua)) = args.first() else {
                    return Err(StatusCode::BadTypeMismatch);
                };
                let hex_str = hex_ua.as_ref().trim();
                if hex_str.is_empty() {
                    return Err(StatusCode::BadInvalidArgument);
                }

                match forward_hex_command(hex_str, &com, &tx, false, &operations) {
                    Ok(msg) => Ok(vec![Variant::String(UAString::from(msg))]),
                    Err(error) if error.code == "busy" => Err(StatusCode::BadWaitingForResponse),
                    Err(msg) => {
                        warn!("Method 调用失败: {}", msg);
                        Ok(vec![Variant::String(UAString::from(msg.message))])
                    }
                }
            });
    }

    Ok(())
}

fn register_send_node_write_callbacks(
    node_manager: &Arc<SimpleNodeManager>,
    send_node_ids: &[(String, NodeId)],
    tx_by_com: &HashMap<String, mpsc::Sender<Command>>,
    context: SendNodeWriteContext,
    next_ack_id: Arc<AtomicU64>,
) {
    for (com, node_id) in send_node_ids {
        let Some(tx) = tx_by_com.get(com).cloned() else {
            warn!("写命令节点回调注册失败，未找到串口 {} 的命令通道", com);
            continue;
        };
        let com = com.clone();
        let callback_node_id = node_id.clone();
        let context = context.clone();
        let next_ack_id = next_ack_id.clone();

        debug!(
            "[OPC 写诊断] 回调已注册: 串口={}, NodeId={}, 属性=Value, 类型=String, 权限=CurrentRead|CurrentWrite",
            com, callback_node_id
        );

        node_manager
            .inner()
            .add_write_callback(node_id.clone(), move |data_value, range| {
                let ack_id = next_ack_id.fetch_add(1, Ordering::Relaxed);
                if log::log_enabled!(log::Level::Debug) {
                    let (value_type, value_summary) =
                        opc_write_value_diagnostic(data_value.value.as_ref());
                    debug!(
                        "[OPC 写诊断] 回调触发: 串口={}, NodeId={}, 属性=Value, IndexRange={:?}, Variant类型={}, DataValue状态={:?}, 值摘要={}",
                        com,
                        callback_node_id,
                        range,
                        value_type,
                        data_value.status,
                        value_summary,
                    );
                }

                let status =
                    handle_send_node_write(data_value, range, &com, &tx, &context, ack_id);
                debug!(
                    "[OPC 写诊断] 处理完成: 串口={}, NodeId={}, ack_id={}, 返回状态={:?}",
                    com, callback_node_id, ack_id, status
                );
                status
            });
    }
}

fn handle_send_node_write(
    data_value: DataValue,
    range: &NumericRange,
    com: &str,
    tx: &mpsc::Sender<Command>,
    context: &SendNodeWriteContext,
    ack_id: u64,
) -> StatusCode {
    if !matches!(range, NumericRange::None) || data_value.status.is_some_and(|s| !s.is_good()) {
        return StatusCode::BadWriteNotSupported;
    }
    handle_send_node_write_tracked(data_value, com, tx, context, ack_id, false)
}

fn handle_send_node_write_tracked(
    data_value: DataValue,
    com: &str,
    tx: &mpsc::Sender<Command>,
    context: &SendNodeWriteContext,
    ack_id: u64,
    already_tracked: bool,
) -> StatusCode {
    handle_send_node_write_tracked_deadline(
        data_value,
        com,
        tx,
        context,
        ack_id,
        already_tracked,
        None,
    )
}

fn handle_send_node_write_tracked_deadline(
    data_value: DataValue,
    com: &str,
    tx: &mpsc::Sender<Command>,
    context: &SendNodeWriteContext,
    ack_id: u64,
    already_tracked: bool,
    not_after: Option<CommandDeadline>,
) -> StatusCode {
    let Some(value) = data_value.value else {
        log_opc_write_warn(format!(
            "[OPC 写诊断] 拒绝写入: 串口={}, 原因=未携带 Value",
            com
        ));
        return StatusCode::BadTypeMismatch;
    };
    let actual_type = format!("{:?}", value.type_id());
    let Variant::String(hex_ua) = value else {
        log_opc_write_warn(format!(
            "[OPC 写诊断] 拒绝写入: 串口={}, 期望类型=String, 实际类型={}",
            com, actual_type
        ));
        return StatusCode::BadTypeMismatch;
    };
    let hex_str = hex_ua.as_ref().trim();
    if is_send_node_idle_or_status(hex_str) {
        debug!(
            "[OPC 写诊断] 忽略写入: 串口={}, 值={:?}, 原因=空闲值或内部状态值(IDLE/0/1/2/3)",
            com, hex_str
        );
        return StatusCode::Good;
    }

    let (preview, truncated) = opc_write_log_preview(hex_str);
    let suffix = if truncated { "…(已截断)" } else { "" };
    let mut cmd = match build_hex_command(hex_str, com, true, Some(ack_id)) {
        Ok(cmd) => cmd,
        Err(e) => {
            log_opc_write_warn(format!(
                "[OPC 写诊断] 拒绝写入: 串口={}, 数据长度={}, 数据预览={}{}，原因={}",
                com,
                hex_str.len(),
                preview,
                suffix,
                e
            ));
            return StatusCode::BadInvalidArgument;
        }
    };

    let mut pending = context.pending_commands.lock().unwrap_or_else(|e| {
        warn!("命令 pending 状态锁中毒，恢复: {}", e);
        e.into_inner()
    });
    // A tracked terminal result may be visible before the 50 ms ACK-node
    // drainer runs. Do not reject a completed transaction merely because its
    // old notification is still queued. The physical permit below remains the
    // authority: if the worker is still executing it will reject admission.
    let unfinished = pending.get(com).is_some_and(|previous| {
        !context.operations.as_ref().is_some_and(|operations| {
            operations
                .command_tracker()
                .is_terminal_ack(com, previous.ack_id)
        })
    });
    if unfinished {
        log_opc_write_warn(format!(
            "[OPC 写诊断] 拒绝写入: 串口={}, 原因=上一条命令仍在等待设备回复",
            com
        ));
        return StatusCode::BadWaitingForResponse;
    }

    let budget =
        not_after.unwrap_or_else(|| (Instant::now() + context.command_pending_timeout).into());
    let deadline = budget.hard_limit();
    if Instant::now() >= deadline {
        return StatusCode::BadTimeout;
    }
    cmd.expires_at = Some(budget);
    if let Some(operations) = &context.operations {
        cmd.permit = match operations.admit_command(com) {
            Ok(permit) => Some(permit),
            Err(error) => {
                log_opc_write_warn(format!("[OPC 写诊断] 拒绝写入: 串口={com}, 原因={error}"));
                return if error.code == "busy" {
                    StatusCode::BadWaitingForResponse
                } else {
                    StatusCode::BadOutOfService
                };
            }
        };
    }
    // Acquiring the physical/maintenance permit may itself wait behind a
    // concurrent operation. Keep the original absolute receipt deadline.
    if Instant::now() >= deadline {
        return StatusCode::BadTimeout;
    }
    // Reserve before the bounded journal wait, then release the shared lock.
    pending.insert(com.to_string(), PendingCommand { ack_id, deadline });
    drop(pending);
    let tracker = context.operations.as_ref().map(Operations::command_tracker);
    if let Some(tracker) = &tracker {
        if !already_tracked {
            let boot = tracker.identity()["boot_id"]
                .as_str()
                .unwrap_or_default()
                .to_owned();
            let _ = tracker.begin("legacy", &format!("{boot}-{ack_id}"), com, ack_id, hex_str);
        }
        // Mark acceptance before handing ownership to the worker: it may
        // finish before tx.send returns. Never overwrite a terminal phase.
        tracker.update(com, Some(ack_id), |v| v.accepted = true);
    }
    // The journal wait may have consumed the original budget. Recheck the
    // reservation and enqueue under the drainer lock so a worker's terminal
    // response cannot overtake Waiting, even if it completes immediately.
    let mut pending = context
        .pending_commands
        .lock()
        .unwrap_or_else(|e| e.into_inner());
    let owns_slot = pending.get(com).is_some_and(|item| item.ack_id == ack_id);
    if !owns_slot || Instant::now() >= deadline {
        if owns_slot {
            pending.remove(com);
        }
        drop(pending);
        if let Some(tracker) = &tracker {
            tracker.update(com, Some(ack_id), |v| {
                v.accepted = false;
                v.phase = "Expired".into();
                v.error = "deadline_expired_before_enqueue".into();
            });
        }
        return StatusCode::BadTimeout;
    }
    if let Err(e) = tx.send(cmd) {
        pending.remove(com);
        drop(pending);
        if let Some(tracker) = &tracker {
            tracker.update(com, Some(ack_id), |v| {
                v.accepted = false;
                v.phase = "Failed".into();
                v.error = "command channel unavailable".into();
            });
        }
        log_opc_write_warn(format!(
            "[OPC 写诊断] 拒绝写入: 串口={}, 原因=命令通道不可用, 错误={:?}",
            com, e
        ));
        return StatusCode::BadResourceUnavailable;
    }

    let _ = context.local_ack_status_tx.send(CommandAckUpdate {
        com: com.to_owned(),
        ack_id: Some(ack_id),
        status: CommandAckStatus::Waiting,
    });
    drop(pending);

    log_opc_write_info(format!(
        "收到 OPC 客户端写值并已入队: 串口={} ack_id={} 数据长度={} 数据预览={}{}",
        com,
        ack_id,
        hex_str.len(),
        preview,
        suffix,
    ));

    let local = chrono::Local::now();
    let mut record = context.system_record.lock().unwrap_or_else(|e| {
        warn!("系统操作记录锁中毒，恢复: {}", e);
        e.into_inner()
    });
    record.push_back(format!(
        "时间: {} 串口: {} 数据: {}{}",
        local.format("%Y-%m-%d %H:%M:%S"),
        com,
        preview,
        suffix,
    ));

    StatusCode::Good
}

fn log_opc_write_info(message: String) {
    info!("{message}");
}

fn log_opc_write_warn(message: String) {
    warn!("{message}");
}

fn opc_write_log_preview(value: &str) -> (String, bool) {
    let mut chars = value.chars();
    let preview: String = chars.by_ref().take(OPC_WRITE_LOG_PREVIEW_CHARS).collect();
    (preview, chars.next().is_some())
}

fn opc_write_value_diagnostic(value: Option<&Variant>) -> (String, String) {
    let Some(value) = value else {
        return ("None".to_string(), "<未携带值>".to_string());
    };

    let value_type = format!("{:?}", value.type_id());
    let summary = match value {
        Variant::Empty => "<Empty>".to_string(),
        Variant::Boolean(value) => value.to_string(),
        Variant::SByte(value) => value.to_string(),
        Variant::Byte(value) => value.to_string(),
        Variant::Int16(value) => value.to_string(),
        Variant::UInt16(value) => value.to_string(),
        Variant::Int32(value) => value.to_string(),
        Variant::UInt32(value) => value.to_string(),
        Variant::Int64(value) => value.to_string(),
        Variant::UInt64(value) => value.to_string(),
        Variant::Float(value) => value.to_string(),
        Variant::Double(value) => value.to_string(),
        Variant::String(value) => {
            let raw = value.as_ref();
            let (preview, truncated) = opc_write_log_preview(raw);
            format!(
                "长度={}, 内容={}{}",
                raw.len(),
                preview,
                if truncated { "…(已截断)" } else { "" }
            )
        }
        Variant::Array(value) => format!(
            "数组长度={}, 维度={:?}",
            value.values.len(),
            value.dimensions
        ),
        _ => "<复杂值已省略>".to_string(),
    };

    (value_type, summary)
}

fn build_hex_command(
    hex_str: &str,
    com: &str,
    with_ack: bool,
    ack_id: Option<u64>,
) -> Result<Command, String> {
    if hex_str.len() > MAX_HEX_INPUT_CHARS {
        return Err(format!(
            "十六进制输入过长（{} 字符，上限 {} 字符）",
            hex_str.len(),
            MAX_HEX_INPUT_CHARS
        ));
    }
    let cleaned: String = hex_str
        .chars()
        .filter(|c| !c.is_ascii_whitespace())
        .collect();
    let max_payload_bytes = MAX_CUSTOM_COMMAND_LEN.saturating_sub(1);
    if cleaned.len() > max_payload_bytes * 2 {
        return Err(format!(
            "十六进制命令长度超过上限（含校验最多 {} 字节）",
            MAX_CUSTOM_COMMAND_LEN
        ));
    }
    let mut bytes = hex_str_to_bytes(&cleaned).map_err(|e| format!("十六进制解析失败: {}", e))?;
    if bytes.len() < 2 {
        return Err("十六进制长度过短（至少需 2 字节）".to_string());
    }
    if bytes.len() + 1 > MAX_CUSTOM_COMMAND_LEN {
        return Err(format!(
            "十六进制命令长度超过上限（{} 字节，上限 {} 字节）",
            bytes.len() + 1,
            MAX_CUSTOM_COMMAND_LEN
        ));
    }
    bytes.push(get_sum(&bytes));
    let device_id = bytes[0] as u32;
    let send_data = SendData {
        device_id,
        command: bytes,
    };
    Ok(Command {
        com: com.to_string(),
        command: if with_ack {
            CommandType::SendDataWithAck(send_data)
        } else {
            CommandType::SendData(send_data)
        },
        ack_id: if with_ack { ack_id } else { None },
        expires_at: None,
        control_receipt: None,
        permit: None,
    })
}

fn forward_hex_command(
    hex_str: &str,
    com: &str,
    tx: &mpsc::Sender<Command>,
    with_ack: bool,
    operations: &Operations,
) -> Result<String, crate::operations::OperationError> {
    let mut cmd = build_hex_command(hex_str, com, with_ack, None)
        .map_err(|error| crate::operations::OperationError::new("invalid_request", error))?;
    cmd.permit = Some(operations.admit_command(com).map_err(|error| {
        // Preserve legacy non-busy Result text while keeping busy typed for UA.
        crate::operations::OperationError::new(&error.code, error.to_string())
    })?);
    let device_id = match &cmd.command {
        CommandType::SendData(data) | CommandType::SendDataWithAck(data) => data.device_id,
        CommandType::PortStatus(_)
        | CommandType::DeviceSetting(_)
        | CommandType::DeviceReadSetting(_)
        | CommandType::StationModuleTypeSetting(_)
        | CommandType::QueryStationVersion(_) => 0,
    };
    let tracker = operations.command_tracker();
    let ack = tracker.legacy_ack_id();
    let boot = tracker.identity()["boot_id"]
        .as_str()
        .unwrap_or_default()
        .to_owned();
    let _ = tracker.begin("legacy", &format!("method-{boot}-{ack}"), com, ack, hex_str);
    cmd.ack_id = Some(ack);
    tracker.update(com, Some(ack), |v| v.accepted = true);
    if let Err(error) = tx.send(cmd) {
        tracker.update(com, Some(ack), |v| {
            v.accepted = false;
            v.phase = "Failed".into();
            v.error = "command channel unavailable".into();
        });
        return Err(crate::operations::OperationError::new(
            "operation_failed",
            format!("转发命令到串口失败: {error:?}"),
        ));
    }
    Ok(format!("已发送到 {} 设备 {}", com, device_id))
}

fn is_send_node_idle_or_status(value: &str) -> bool {
    matches!(value, "" | "0" | "1" | "2" | "3") || value.eq_ignore_ascii_case(SEND_NODE_IDLE_VALUE)
}

fn drain_command_ack_updates(
    ack_status_rx: &mpsc::Receiver<CommandAckUpdate>,
    local_ack_status_rx: &mpsc::Receiver<CommandAckUpdate>,
    pending_commands: &Arc<Mutex<HashMap<String, PendingCommand>>>,
    node_manager: &Arc<SimpleNodeManager>,
    subscriptions: &Arc<SubscriptionCache>,
    send_node_ids: &[(String, NodeId)],
) {
    drain_command_ack_updates_with(
        ack_status_rx,
        local_ack_status_rx,
        pending_commands,
        |update| write_send_status(node_manager, subscriptions, send_node_ids, update),
    );
}

/// 先排空本地入队生成的 `Waiting` 状态，再排空串口工作线程回报的终态/进展。
///
/// 若命令在同一个 50 ms 轮询周期内迅速失败，先处理 `local_ack_status_rx` 可确保
/// 节点按 `"3" -> "2" -> "3"` 顺序变化，不会因先清除 `pending_commands` 而丢失 `"2"`
/// 导致 OPC UA 订阅对 `"3" -> "3"` 去重。
fn drain_command_ack_updates_with(
    ack_status_rx: &mpsc::Receiver<CommandAckUpdate>,
    local_ack_status_rx: &mpsc::Receiver<CommandAckUpdate>,
    pending_commands: &Arc<Mutex<HashMap<String, PendingCommand>>>,
    mut on_update: impl FnMut(&CommandAckUpdate),
) {
    // Collect accepted updates under pending_commands lock and release the lock
    // BEFORE invoking on_update (which acquires OPC UA address_space write lock),
    // preventing AB-BA deadlock with <COM>_Send write callbacks.
    let accepted: Vec<CommandAckUpdate> = {
        let mut pending = pending_commands.lock().unwrap_or_else(|e| e.into_inner());
        local_ack_status_rx
            .try_iter()
            .chain(ack_status_rx.try_iter())
            .filter(|update| apply_ack_pending_state(&mut pending, update))
            .collect()
    };
    for update in &accepted {
        on_update(update);
    }
}

fn process_command_ack_update(
    update: CommandAckUpdate,
    pending_commands: &Arc<Mutex<HashMap<String, PendingCommand>>>,
    node_manager: &Arc<SimpleNodeManager>,
    subscriptions: &Arc<SubscriptionCache>,
    send_node_ids: &[(String, NodeId)],
) {
    // Validate ACK identity and update pending_commands under lock, then release
    // pending_commands BEFORE writing to OPC UA address_space to avoid AB-BA deadlock.
    // All write_send_status calls execute serially on the single task_ack task.
    let should_write = {
        let mut pending = pending_commands.lock().unwrap_or_else(|e| {
            warn!("命令 pending 状态锁中毒，恢复: {}", e);
            e.into_inner()
        });
        apply_ack_pending_state(&mut pending, &update)
    };

    if should_write {
        write_send_status(node_manager, subscriptions, send_node_ids, &update);
    }
}

fn apply_ack_pending_state(
    pending_commands: &mut HashMap<String, PendingCommand>,
    update: &CommandAckUpdate,
) -> bool {
    let Some(update_ack_id) = update.ack_id else {
        return false;
    };
    let Some(pending) = pending_commands.get(&update.com) else {
        return false;
    };
    if pending.ack_id != update_ack_id {
        return false;
    }

    if update.status.is_terminal() {
        pending_commands.remove(&update.com);
    }
    true
}

fn collect_expired_pending_commands(
    pending_commands: &Arc<Mutex<HashMap<String, PendingCommand>>>,
    now: Instant,
) -> Vec<CommandAckUpdate> {
    let pending = pending_commands.lock().unwrap_or_else(|e| {
        warn!("命令 pending 状态锁中毒，恢复: {}", e);
        e.into_inner()
    });
    let expired: Vec<(String, u64)> = pending
        .iter()
        .filter(|(_, command)| command.deadline <= now)
        .map(|(com, command)| (com.clone(), command.ack_id))
        .collect();

    // Capture candidates only. Completion must recheck the ACK identity and
    // remove the reservation atomically with its node update. A tracked terminal
    // may allow the next command to enter between collection and processing.
    expired
        .into_iter()
        .map(|(com, ack_id)| CommandAckUpdate {
            com,
            ack_id: Some(ack_id),
            status: CommandAckStatus::Failed,
        })
        .collect()
}

fn send_status_variant(status: crate::model::CommandAckStatus) -> Variant {
    Variant::String(UAString::from(status.as_opc_value()))
}

fn send_status_data_value(status: crate::model::CommandAckStatus) -> DataValue {
    pushed_data_value(send_status_variant(status), StatusCode::Good)
}

fn send_status_value(status: crate::model::CommandAckStatus) -> &'static str {
    status.as_opc_value()
}

#[cfg(test)]
fn data_value_string(value: &str) -> DataValue {
    DataValue::new_now(Variant::String(UAString::from(value)))
}

fn write_send_status(
    node_manager: &Arc<SimpleNodeManager>,
    subscriptions: &Arc<SubscriptionCache>,
    send_node_ids: &[(String, NodeId)],
    update: &CommandAckUpdate,
) {
    let Some((_, node_id)) = send_node_ids.iter().find(|(com, _)| com == &update.com) else {
        warn!("命令 ACK 状态回写失败，未找到串口节点: {}", update.com);
        return;
    };

    let status_value = send_status_value(update.status);
    let data_value = send_status_data_value(update.status);
    let iter = vec![(node_id, None, data_value)].into_iter();
    if let Err(e) = node_manager.set_values(subscriptions, iter) {
        warn!(
            "命令 ACK 状态回写失败: 串口={}, 状态={}, 错误={:?}",
            update.com, status_value, e
        );
    }
}

// ============================================================
//  单元测试
// ============================================================

#[cfg(test)]
mod tests {
    use super::*;
    use crate::calc_engine::config::CalcRule;
    use crate::csv_parser::{BitIndex, Config, DeviceConfig, Record};
    use crate::model::CommandAckStatus;
    use opcua::server::address_space::NodeBase;
    use opcua::types::{DataEncoding, TimestampsToReturn};

    fn make_record(kks: &str) -> Record {
        Record {
            kks: kks.to_string(),
            type_: "uint".to_string(),
            _f_type: String::new(),
            byte_index: 1,
            bit_index: BitIndex::Single(0),
            _def: 0,
            _max: 0,
            _min: 0,
            byte_order: 0,
        }
    }

    fn make_device(device_id: u8, kks_list: &[&str]) -> DeviceConfig {
        DeviceConfig {
            config: Config {
                com: "ttyAP0".into(),
                baud_rate: 115200,
                is_special: false,
                com_index: 0,
                device_id,
                data_len: 8,
                kks_prefix: String::new(),
            },
            records: kks_list.iter().map(|k| make_record(k)).collect(),
        }
    }

    fn make_port(port_number: &str, devices: Vec<DeviceConfig>) -> SerialPortConfig {
        SerialPortConfig {
            port_number: port_number.to_string(),
            baud_rate: 115200,
            is_special: false,
            devices,
            status: true,
        }
    }

    fn make_calc_engine(rules: Vec<(&str, &str, &str)>) -> CalcEngine {
        let cfg_rules: Vec<CalcRule> = rules
            .into_iter()
            .map(|(kks, dt, expr)| CalcRule {
                kks_calc: kks.into(),
                data_type: dt.into(),
                expression: expr.into(),
                max_limit: f64::MAX,
                min_limit: f64::MIN,
                default_value: 0.0,
            })
            .collect();
        CalcEngine::new(cfg_rules).expect("构建测试引擎失败")
    }

    #[tokio::test]
    async fn discarding_pending_broadcasts_skips_startup_backlog() {
        let (tx, mut rx) = tokio::sync::broadcast::channel(4);
        tx.send(1u32).expect("发送旧状态");
        tx.send(2u32).expect("发送旧状态");

        discard_pending_broadcasts(&mut rx);

        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
        tx.send(3u32).expect("发送新状态");
        assert_eq!(rx.recv().await.expect("接收新状态"), 3);
    }

    #[tokio::test]
    async fn discarding_pending_broadcasts_skips_retained_items_after_lag() {
        let (tx, mut rx) = tokio::sync::broadcast::channel(2);
        tx.send(1u32).expect("发送旧状态");
        tx.send(2u32).expect("发送旧状态");
        tx.send(3u32).expect("制造接收器落后");

        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Lagged(_))
        ));
        discard_pending_broadcasts(&mut rx);

        assert!(matches!(
            rx.try_recv(),
            Err(tokio::sync::broadcast::error::TryRecvError::Empty)
        ));
        tx.send(4u32).expect("发送快照后的新状态");
        assert_eq!(rx.recv().await.expect("接收快照后的新状态"), 4);
    }

    #[test]
    fn device_data_node_uses_pure_kks() {
        let port = make_port(
            "ttyAP0",
            vec![make_device(11, &["9CYE91GH201_READY", "9CYE91GH201_SL1"])],
        );
        let engine = make_calc_engine(vec![]);
        let (data_names, _) = plan_browse_names(&[port], &engine);
        assert!(data_names.contains(&"9CYE91GH201_READY".to_string()));
        assert!(data_names.contains(&"9CYE91GH201_SL1".to_string()));
        assert!(
            !data_names.iter().any(|n| n.contains("ttyAP0")),
            "设备数据节点不应有串口前缀: {:?}",
            data_names,
        );
    }

    #[test]
    fn send_node_uses_port_stem_without_os_path() {
        let port = make_port("/dev/ttyAP0", vec![make_device(11, &["X"])]);
        let engine = make_calc_engine(vec![]);
        let (_, send_pairs) = plan_browse_names(&[port], &engine);
        assert_eq!(send_pairs.len(), 1);
        assert_eq!(send_pairs[0].0, "/dev/ttyAP0");
        assert_eq!(send_pairs[0].1, "ttyAP0_Send");
    }

    #[test]
    fn opc_port_names_normalize_linux_and_windows_paths() {
        assert_eq!(opc_port_stem("/dev/ttyAP0"), "ttyAP0");
        assert_eq!(opc_port_stem(r"\\.\COM3"), "COM3");
        assert_eq!(opc_port_stem("COM4"), "COM4");
        assert_eq!(opc_send_node_name("/dev/ttyAP0"), "ttyAP0_Send");
        assert_eq!(opc_send_method_name("/dev/ttyAP0"), "ttyAP0_SendCommand");
    }

    #[test]
    fn opcua_bind_port_override_is_strict_and_default_is_reserved_lower_port() {
        use std::ffi::OsStr;
        assert_eq!(parse_opcua_bind_port(None).unwrap(), 4841);
        for (text, expected) in [("1", 1), ("4845", 4845), ("65535", 65535)] {
            assert_eq!(
                parse_opcua_bind_port(Some(OsStr::new(text))).unwrap(),
                expected
            );
        }
        for text in ["", "0", "65536", "-1", "+4840", " 4840", "4840 ", "abc"] {
            let error = parse_opcua_bind_port(Some(OsStr::new(text))).unwrap_err();
            assert_eq!(error.kind(), io::ErrorKind::InvalidInput);
            assert!(error.to_string().contains(OPCUA_PORT_ENV));
        }
    }

    #[test]
    fn string_variable_has_data_type_and_base_variable_type_reference() {
        let mut address_space = AddressSpace::new();
        address_space.add_namespace("http://opcfoundation.org/UA/", 0);
        address_space.add_namespace("urn:test", 1);
        let devices_id = NodeId::new(1, "Devices");
        assert!(address_space.add_folder(
            &devices_id,
            QualifiedName::new(1, "Devices"),
            "Devices",
            &NodeId::objects_folder_id(),
        ));
        let node_id = NodeId::new(1, "ttyAP0_Send");
        let variable = Variable::new_data_value(
            &node_id,
            QualifiedName::new(1, "ttyAP0_Send"),
            "ttyAP0_Send",
            NodeId::from(DataTypeId::String),
            Some(-1),
            None,
            Variant::String(UAString::from(SEND_NODE_IDLE_VALUE)),
        );
        assert_eq!(
            add_data_variables(&mut address_space, vec![variable], &devices_id),
            vec![true]
        );

        add_base_data_variable_type_references(&mut address_space, std::slice::from_ref(&node_id))
            .expect("类型定义引用应添加成功");

        let Some(NodeType::Variable(variable)) = address_space.find_node(&node_id) else {
            panic!("应创建字符串 Variable");
        };
        assert_eq!(
            variable.browse_name(),
            &QualifiedName::new(1, "ttyAP0_Send")
        );
        assert_eq!(variable.data_type(), NodeId::from(DataTypeId::String));
        assert_eq!(variable.value_rank(), -1);
        assert_eq!(
            variable
                .value(
                    TimestampsToReturn::Neither,
                    &NumericRange::None,
                    &DataEncoding::Binary,
                    0.0,
                )
                .value,
            Some(Variant::String(UAString::from(SEND_NODE_IDLE_VALUE)))
        );
        assert!(address_space.has_reference(
            &node_id,
            &NodeId::from(VariableTypeId::BaseDataVariableType),
            ReferenceTypeId::HasTypeDefinition,
        ));
        assert!(address_space.has_reference(&devices_id, &node_id, ReferenceTypeId::HasComponent,));
        assert!(!address_space.has_reference(&devices_id, &node_id, ReferenceTypeId::Organizes,));
    }

    #[test]
    fn all_custom_data_variables_are_components_of_devices() {
        let mut address_space = AddressSpace::new();
        address_space.add_namespace("http://opcfoundation.org/UA/", 0);
        address_space.add_namespace("urn:test", 1);

        let devices_id = NodeId::new(1, "Devices");
        assert!(address_space.add_folder(
            &devices_id,
            QualifiedName::new(1, "Devices"),
            "Devices",
            &NodeId::objects_folder_id(),
        ));

        let definitions = [
            ("DEVICE_KKS", DataTypeId::UInt32, Variant::UInt32(0)),
            (
                "ttyAP0_Send",
                DataTypeId::String,
                Variant::String(UAString::from(SEND_NODE_IDLE_VALUE)),
            ),
            ("CALC_RESULT", DataTypeId::Float, Variant::Float(0.0)),
        ];
        let node_ids: Vec<NodeId> = definitions
            .iter()
            .map(|(name, _, _)| NodeId::new(1, *name))
            .collect();
        let variables: Vec<Variable> = definitions
            .into_iter()
            .zip(&node_ids)
            .map(|((name, data_type, initial_value), node_id)| {
                Variable::new_data_value(
                    node_id,
                    QualifiedName::new(1, name),
                    name,
                    NodeId::from(data_type),
                    Some(-1),
                    None,
                    initial_value,
                )
            })
            .collect();

        assert_eq!(
            add_data_variables(&mut address_space, variables, &devices_id),
            vec![true; node_ids.len()]
        );
        for node_id in node_ids {
            assert!(address_space.has_reference(
                &devices_id,
                &node_id,
                ReferenceTypeId::HasComponent,
            ));
            assert!(!address_space.has_reference(
                &devices_id,
                &node_id,
                ReferenceTypeId::Organizes,
            ));
        }
    }

    #[test]
    fn custom_browse_names_use_application_namespace_and_method_arguments_use_zero() {
        let mut address_space = AddressSpace::new();
        address_space.add_namespace("http://opcfoundation.org/UA/", 0);
        address_space.add_namespace("urn:test", 1);

        let folder_id = NodeId::new(1, "Devices");
        assert!(
            ObjectBuilder::new(&folder_id, QualifiedName::new(1, "Devices"), "Devices",)
                .has_type_definition(ObjectTypeId::BaseObjectType)
                .insert(&mut address_space)
        );

        let method_id = NodeId::new(1, "ttyAP0_SendCommand");
        let input_id = NodeId::new(1, "ttyAP0_SendCommand_Input");
        let output_id = NodeId::new(1, "ttyAP0_SendCommand_Output");
        assert!(MethodBuilder::new(
            &method_id,
            QualifiedName::new(1, "ttyAP0_SendCommand"),
            "ttyAP0_SendCommand",
        )
        .executable(true)
        .user_executable(true)
        .input_args(
            &mut address_space,
            &input_id,
            &[("HexData", DataTypeId::String).into()],
        )
        .output_args(
            &mut address_space,
            &output_id,
            &[("Result", DataTypeId::String).into()],
        )
        .insert(&mut address_space));

        let Some(NodeType::Object(folder)) = address_space.find_node(&folder_id) else {
            panic!("应创建自定义文件夹");
        };
        assert_eq!(folder.browse_name(), &QualifiedName::new(1, "Devices"));
        assert!(address_space.has_reference(
            &folder_id,
            &NodeId::from(ObjectTypeId::BaseObjectType),
            ReferenceTypeId::HasTypeDefinition,
        ));

        let Some(NodeType::Method(method)) = address_space.find_node(&method_id) else {
            panic!("应创建自定义 Method");
        };
        assert_eq!(
            method.browse_name(),
            &QualifiedName::new(1, "ttyAP0_SendCommand")
        );
        assert!(method.executable());
        assert!(method.user_executable());

        for (node_id, browse_name) in [
            (&input_id, "InputArguments"),
            (&output_id, "OutputArguments"),
        ] {
            let Some(NodeType::Variable(argument)) = address_space.find_node(node_id) else {
                panic!("应创建 {browse_name} Variable");
            };
            assert_eq!(
                argument.browse_name(),
                &QualifiedName::new(0, browse_name),
                "标准 Method 参数 BrowseName 必须保留在命名空间 0"
            );
        }
    }

    #[test]
    fn calc_derived_uses_pure_kks() {
        let port = make_port("ttyAP0", vec![make_device(11, &["base"])]);
        let engine = make_calc_engine(vec![("91UGM91110_Fire", "uint", "base + 1")]);
        let (data_names, _) = plan_browse_names(&[port], &engine);
        assert!(data_names.contains(&"91UGM91110_Fire".to_string()));
        assert!(
            !data_names.iter().any(|n| n.contains("ttyAP0_Fire")),
            "计算衍生节点不应有串口前缀: {:?}",
            data_names,
        );
    }

    #[test]
    fn multi_port_device_keeps_each_send() {
        let p0 = make_port("ttyAP0", vec![make_device(11, &["a"])]);
        let p1 = make_port("ttyAP1", vec![make_device(12, &["b"])]);
        let engine = make_calc_engine(vec![]);
        let (data_names, send_pairs) = plan_browse_names(&[p0, p1], &engine);
        assert_eq!(data_names, vec!["a", "b"]);
        assert_eq!(
            send_pairs,
            vec![
                ("ttyAP0".into(), "ttyAP0_Send".into()),
                ("ttyAP1".into(), "ttyAP1_Send".into()),
            ]
        );
    }

    #[test]
    fn namespace_validation_accepts_unique_device_and_calc_kks() {
        let port = make_port("ttyAP0", vec![make_device(11, &["base"])]);
        let engine = make_calc_engine(vec![("derived", "uint", "base + 1")]);

        assert!(validate_opcua_kks_namespace(&[port], &engine).is_ok());
    }

    #[test]
    fn namespace_validation_rejects_duplicate_device_kks() {
        let port = make_port(
            "ttyAP0",
            vec![
                make_device(11, &["9CYE91GH201_READY"]),
                make_device(12, &["9CYE91GH201_READY"]),
            ],
        );
        let engine = make_calc_engine(vec![]);

        let err = validate_opcua_kks_namespace(&[port], &engine).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err.to_string().contains("设备 KKS 重复"));
        assert!(err.to_string().contains("9CYE91GH201_READY"));
    }

    #[test]
    fn namespace_validation_rejects_calc_output_device_collision() {
        let port = make_port("ttyAP0", vec![make_device(11, &["base"])]);
        let engine = make_calc_engine(vec![("base", "uint", "other + 1")]);

        let err = validate_opcua_kks_namespace(&[port], &engine).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err.to_string().contains("计算输出与设备 KKS 重名"));
        assert!(err.to_string().contains("base"));
    }

    #[test]
    fn namespace_validation_rejects_normalized_send_node_collision() {
        let linux_path = make_port("/dev/ttyAP0", vec![make_device(11, &["a"])]);
        let bare_name = make_port("ttyAP0", vec![make_device(12, &["b"])]);
        let engine = make_calc_engine(vec![]);

        let err = validate_opcua_kks_namespace(&[linux_path, bare_name], &engine).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err.to_string().contains("路径归一化后写命令节点重名"));
        assert!(err.to_string().contains("ttyAP0_Send"));
    }

    #[test]
    fn namespace_validation_rejects_system_node_device_collision() {
        let port = make_port("ttyAP0", vec![make_device(11, &["Methods"])]);
        let engine = make_calc_engine(vec![]);

        let err = validate_opcua_kks_namespace(&[port], &engine).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err.to_string().contains("系统节点与设备 KKS 重名"));
        assert!(err.to_string().contains("Methods"));
    }

    #[test]
    fn namespace_validation_rejects_method_argument_calc_collision() {
        let port = make_port("ttyAP0", vec![make_device(11, &["base"])]);
        let engine = make_calc_engine(vec![("ttyAP0_SendCommand_Input", "uint", "base + 1")]);

        let err = validate_opcua_kks_namespace(&[port], &engine).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err.to_string().contains("系统节点与计算输出重名"));
        assert!(err.to_string().contains("ttyAP0_SendCommand_Input"));
    }

    #[test]
    fn variable_count_includes_device_send_and_calc_nodes() {
        let p0 = make_port("ttyAP0", vec![make_device(11, &["a", "b"])]);
        let p1 = make_port("ttyAP1", vec![make_device(12, &["c"])]);
        let engine = make_calc_engine(vec![("calc1", "uint", "a + b"), ("calc2", "uint", "c")]);

        let counts = count_opcua_variables(&[p0, p1], &engine);
        assert_eq!(
            counts,
            OpcuaVariableCounts {
                device_variables: 3,
                send_variables: 2,
                calc_variables: 2,
            }
        );
        assert_eq!(counts.total(), 7);
    }

    #[test]
    fn opcua_limit_target_covers_large_flat_namespace() {
        assert_eq!(opcua_limit_target(10), 1000);
        assert_eq!(opcua_limit_target(2099), 2099 + OPCUA_LIMIT_MARGIN);
    }

    #[test]
    fn opcua_limits_allow_zero_sampling_and_50ms_publishing() {
        let mut builder = ServerBuilder::new();

        configure_opcua_limits(&mut builder, 10);

        assert_eq!(
            builder.limits_mut().subscriptions.min_sampling_interval_ms,
            OPCUA_MIN_SAMPLING_INTERVAL_MS
        );
        assert_eq!(
            builder
                .limits_mut()
                .subscriptions
                .min_publishing_interval_ms,
            OPCUA_MIN_PUBLISHING_INTERVAL_MS
        );
    }

    #[test]
    fn large_calc_plan_keeps_flat_browse_names_and_counts_all_outputs() {
        let port = make_port("ttyAP0", vec![make_device(11, &["base"])]);
        let rules: Vec<CalcRule> = (0..2099)
            .map(|idx| CalcRule {
                kks_calc: format!("calc_{idx:04}"),
                data_type: "uint".to_string(),
                expression: "base + 1".to_string(),
                max_limit: f64::MAX,
                min_limit: f64::MIN,
                default_value: 0.0,
            })
            .collect();
        let engine = CalcEngine::new(rules).expect("构建大规模测试引擎失败");

        let (data_names, send_pairs) = plan_browse_names(std::slice::from_ref(&port), &engine);
        let counts = count_opcua_variables(&[port], &engine);

        assert_eq!(send_pairs, vec![("ttyAP0".into(), "ttyAP0_Send".into())]);
        assert_eq!(counts.device_variables, 1);
        assert_eq!(counts.send_variables, 1);
        assert_eq!(counts.calc_variables, 2099);
        assert_eq!(counts.total(), 2101);
        assert_eq!(data_names.len(), 2100);
        assert!(data_names.contains(&"base".to_string()));
        assert!(data_names.contains(&"calc_2098".to_string()));
        assert!(!data_names.iter().any(|name| name.contains("Group_")));
    }

    #[test]
    fn full_sync_with_empty_cache_does_not_evaluate_calc_rules() {
        let engine = Arc::new(make_calc_engine(vec![("always_one", "uint", "1")]));
        let mut runner = CalcRunner::new(engine);
        let mut kks_node_map = HashMap::new();
        kks_node_map.insert("always_one".to_string(), NodeId::new(1, "always_one"));

        let updates = build_initial_sync_updates(&[], &HashSet::new(), &kks_node_map, &mut runner);

        assert!(updates.is_empty());
    }

    #[test]
    fn pki_dir_is_resolved_relative_to_executable() {
        let exe = PathBuf::from("deploy").join("rcd_server.exe");
        assert_eq!(pki_dir_for_exe(&exe), PathBuf::from("deploy").join("pki"));
    }

    #[test]
    fn config_zero_statuses_seed_all_configured_variables() {
        let port = make_port(
            "ttyAP0",
            vec![make_device(11, &["9CYE91GH201_READY", "9CYE91GH201_SL1"])],
        );

        let statuses = build_config_zero_statuses(&[port]);

        assert_eq!(statuses.len(), 1);
        assert_eq!(statuses[0].com, "ttyAP0");
        assert_eq!(statuses[0].device_id, 11);
        assert_eq!(
            statuses[0].value.get("9CYE91GH201_READY"),
            Some(&Value::UInt(0))
        );
        assert_eq!(
            statuses[0].value.get("9CYE91GH201_SL1"),
            Some(&Value::UInt(0))
        );
    }

    #[test]
    fn partial_startup_cache_is_merged_with_waiting_config_baseline() {
        let port = make_port(
            "ttyAP0",
            vec![make_device(11, &["a"]), make_device(12, &["b"])],
        );
        let cached = DeviceStatus {
            id: 0,
            device_id: 11,
            com: "ttyAP0".to_string(),
            com_status: true,
            device_status: true,
            value: HashMap::from([("a".to_string(), Value::UInt(42))]),
            raw_data: vec![42],
        };
        let (statuses, cached_keys) =
            merge_initial_statuses(std::slice::from_ref(&port), vec![cached]);
        let kks_node_map = HashMap::from([
            ("a".to_string(), NodeId::new(1, "a")),
            ("b".to_string(), NodeId::new(1, "b")),
        ]);
        let mut runner = CalcRunner::new(Arc::new(make_calc_engine(vec![])));

        let updates =
            build_initial_sync_updates(&statuses, &cached_keys, &kks_node_map, &mut runner);

        assert_eq!(statuses.len(), 2);
        assert_eq!(cached_keys.len(), 1);
        let a = updates
            .iter()
            .find(|(node_id, _, _)| **node_id == NodeId::new(1, "a"))
            .unwrap();
        let b = updates
            .iter()
            .find(|(node_id, _, _)| **node_id == NodeId::new(1, "b"))
            .unwrap();
        assert_eq!(a.2.value, Some(Variant::UInt32(42)));
        assert_eq!(a.2.status, Some(StatusCode::Good));
        assert_eq!(b.2.value, Some(Variant::Empty));
        assert_eq!(b.2.status, Some(StatusCode::BadWaitingForInitialData));
    }

    #[test]
    fn calculated_point_quality_follows_input_communication_state() {
        let engine = Arc::new(make_calc_engine(vec![("out", "uint", "a + 1")]));
        let mut runner = CalcRunner::new(engine);
        let kks_node_map = HashMap::from([
            ("a".to_string(), NodeId::new(1, "a")),
            ("out".to_string(), NodeId::new(1, "out")),
        ]);
        let mut status = DeviceStatus {
            id: 0,
            device_id: 11,
            com: "ttyAP0".to_string(),
            com_status: true,
            device_status: false,
            value: HashMap::from([("a".to_string(), Value::UInt(0))]),
            raw_data: vec![0],
        };

        let offline = build_incremental_updates(&status, &kks_node_map, &mut runner);
        let offline_calc = offline
            .iter()
            .find(|(node_id, _, _)| **node_id == NodeId::new(1, "out"))
            .unwrap();
        assert_eq!(offline_calc.2.value, Some(Variant::UInt32(1)));
        assert_eq!(offline_calc.2.status, Some(StatusCode::BadNoCommunication));

        status.device_status = true;
        status.value.insert("a".to_string(), Value::UInt(5));
        let online = build_incremental_updates(&status, &kks_node_map, &mut runner);
        let online_calc = online
            .iter()
            .find(|(node_id, _, _)| **node_id == NodeId::new(1, "out"))
            .unwrap();
        assert_eq!(online_calc.2.value, Some(Variant::UInt32(6)));
        assert_eq!(online_calc.2.status, Some(StatusCode::Good));
    }

    #[test]
    fn zero_variant_for_value_preserves_opcua_types() {
        assert_eq!(zero_variant_for_value(&Value::UInt(42)), Variant::UInt32(0));
        assert_eq!(
            zero_variant_for_value(&Value::Bool(true)),
            Variant::Boolean(false)
        );
        assert_eq!(
            zero_variant_for_value(&Value::Float(42.5)),
            Variant::Float(0.0)
        );
        assert_eq!(
            zero_variant_for_value(&Value::Double(42.5)),
            Variant::Double(0.0)
        );
    }

    #[test]
    fn pushed_values_bypass_dependency_sampling_delay() {
        let data_value = pushed_data_value(Variant::UInt32(42), StatusCode::Good);

        assert_eq!(data_value.value, Some(Variant::UInt32(42)));
        assert_eq!(data_value.status, Some(StatusCode::Good));
        assert!(data_value.source_timestamp.is_none());
        assert!(data_value.source_picoseconds.is_none());
        assert!(data_value.server_timestamp.is_some());
        assert_eq!(data_value.server_picoseconds, Some(0));
    }

    #[test]
    fn device_updates_publish_zero_with_bad_quality_when_offline() {
        let port = make_port("ttyAP0", vec![make_device(11, &["READY"])]);
        let mut status = build_config_zero_statuses(&[port]).remove(0);
        let mut kks_node_map = HashMap::new();
        kks_node_map.insert("READY".to_string(), NodeId::new(1, "READY"));

        let mut updates = Vec::new();
        collect_device_updates(
            &status,
            &kks_node_map,
            &mut updates,
            StatusCode::BadWaitingForInitialData,
        );
        assert_eq!(updates.len(), 1);
        assert_eq!(updates[0].2.value, Some(Variant::Empty));
        assert_eq!(
            updates[0].2.status,
            Some(StatusCode::BadWaitingForInitialData)
        );

        status.com_status = true;
        status.device_status = false;
        status.value.insert("READY".to_string(), Value::UInt(42));
        let mut offline_updates = Vec::new();
        collect_device_updates(
            &status,
            &kks_node_map,
            &mut offline_updates,
            StatusCode::BadNoCommunication,
        );
        assert_eq!(offline_updates.len(), 1);
        assert_eq!(offline_updates[0].2.value, Some(Variant::UInt32(0)));
        assert_eq!(
            offline_updates[0].2.status,
            Some(StatusCode::BadNoCommunication)
        );

        status.device_status = true;
        let mut online_updates = Vec::new();
        collect_device_updates(
            &status,
            &kks_node_map,
            &mut online_updates,
            StatusCode::BadNoCommunication,
        );
        assert_eq!(online_updates[0].2.value, Some(Variant::UInt32(42)));
        assert_eq!(online_updates[0].2.status, Some(StatusCode::Good));
        assert!(online_updates[0].2.source_timestamp.is_none());
        assert!(online_updates[0].2.server_timestamp.is_some());
    }

    #[test]
    fn send_node_ignores_idle_and_status_values() {
        for value in [SEND_NODE_IDLE_VALUE, "", "0", "1", "2", "3"] {
            assert!(is_send_node_idle_or_status(value));
        }

        assert!(!is_send_node_idle_or_status("00 50"));
        assert!(!is_send_node_idle_or_status("005050"));
    }

    #[test]
    fn opc_write_log_preview_is_bounded() {
        let short = "0102";
        assert_eq!(opc_write_log_preview(short), (short.to_string(), false));

        let long = "A".repeat(OPC_WRITE_LOG_PREVIEW_CHARS + 10);
        let (preview, truncated) = opc_write_log_preview(&long);
        assert_eq!(preview.len(), OPC_WRITE_LOG_PREVIEW_CHARS);
        assert!(truncated);
    }

    #[test]
    fn opc_write_diagnostic_reports_client_variant_type_and_bounded_value() {
        let numeric = Variant::Double(12.5);
        let (value_type, summary) = opc_write_value_diagnostic(Some(&numeric));
        assert!(value_type.contains("Double"));
        assert_eq!(summary, "12.5");

        let long = Variant::String(UAString::from("A".repeat(OPC_WRITE_LOG_PREVIEW_CHARS + 10)));
        let (value_type, summary) = opc_write_value_diagnostic(Some(&long));
        assert!(value_type.contains("String"));
        assert!(summary.contains("已截断"));
        assert!(summary.len() < OPC_WRITE_LOG_PREVIEW_CHARS + 80);

        assert_eq!(
            opc_write_value_diagnostic(None),
            ("None".to_string(), "<未携带值>".to_string())
        );
    }

    #[test]
    fn send_node_write_enqueues_ack_command_and_checksum() {
        let (tx, rx) = mpsc::channel();
        let (local_tx, local_rx) = mpsc::channel();
        let system_record = Arc::new(Mutex::new(BoundedVecDeque::<String>::new(10)));
        let pending = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
        let context = SendNodeWriteContext {
            system_record: system_record.clone(),
            pending_commands: pending.clone(),
            local_ack_status_tx: local_tx,
            command_pending_timeout: Duration::from_secs(5),
            operations: None,
        };

        let status = handle_send_node_write(
            data_value_string("01 02"),
            &NumericRange::None,
            "COM1",
            &tx,
            &context,
            42,
        );

        assert_eq!(status, StatusCode::Good);
        let cmd = rx.try_recv().expect("命令应进入串口队列");
        assert_eq!(cmd.com, "COM1");
        assert_eq!(cmd.ack_id, Some(42));
        match cmd.command {
            CommandType::SendDataWithAck(data) => {
                assert_eq!(data.device_id, 1);
                assert_eq!(data.command, vec![0x01, 0x02, 0x03]);
            }
            other => panic!("应生成 SendDataWithAck，实际为 {:?}", other),
        }
        assert_eq!(pending.lock().unwrap().get("COM1").unwrap().ack_id, 42);
        let local_update = local_rx.try_recv().expect("应入队本地 Waiting 状态");
        assert_eq!(local_update.com, "COM1");
        assert_eq!(local_update.ack_id, Some(42));
        assert_eq!(local_update.status, CommandAckStatus::Waiting);
        assert_eq!(system_record.lock().unwrap().len(), 1);
    }

    #[test]
    fn send_node_write_ignores_idle_and_status_values() {
        let (tx, rx) = mpsc::channel();
        let (local_tx, local_rx) = mpsc::channel();
        let system_record = Arc::new(Mutex::new(BoundedVecDeque::<String>::new(10)));
        let pending = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
        let context = SendNodeWriteContext {
            system_record: system_record.clone(),
            pending_commands: pending.clone(),
            local_ack_status_tx: local_tx,
            command_pending_timeout: Duration::from_secs(5),
            operations: None,
        };

        for value in [SEND_NODE_IDLE_VALUE, "", "0", "1", "2", "3"] {
            let status = handle_send_node_write(
                data_value_string(value),
                &NumericRange::None,
                "COM1",
                &tx,
                &context,
                42,
            );
            assert_eq!(status, StatusCode::Good);
        }

        assert!(rx.try_recv().is_err());
        assert!(local_rx.try_recv().is_err());
        assert!(pending.lock().unwrap().is_empty());
        assert_eq!(system_record.lock().unwrap().len(), 0);
    }

    #[test]
    fn send_node_write_rejects_bad_values() {
        let (tx, rx) = mpsc::channel();
        let (local_tx, local_rx) = mpsc::channel();
        let system_record = Arc::new(Mutex::new(BoundedVecDeque::<String>::new(10)));
        let pending = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
        let context = SendNodeWriteContext {
            system_record: system_record.clone(),
            pending_commands: pending.clone(),
            local_ack_status_tx: local_tx,
            command_pending_timeout: Duration::from_secs(5),
            operations: None,
        };

        assert_eq!(
            handle_send_node_write(
                DataValue::new_now(Variant::UInt32(1)),
                &NumericRange::None,
                "COM1",
                &tx,
                &context,
                42,
            ),
            StatusCode::BadTypeMismatch
        );
        assert_eq!(
            handle_send_node_write(
                data_value_string("GG"),
                &NumericRange::None,
                "COM1",
                &tx,
                &context,
                42,
            ),
            StatusCode::BadInvalidArgument
        );
        assert_eq!(
            handle_send_node_write(
                data_value_string("01"),
                &NumericRange::None,
                "COM1",
                &tx,
                &context,
                42,
            ),
            StatusCode::BadInvalidArgument
        );
        assert_eq!(
            handle_send_node_write(
                data_value_string("01 02"),
                &NumericRange::Index(0),
                "COM1",
                &tx,
                &context,
                42,
            ),
            StatusCode::BadWriteNotSupported
        );
        let mut bad_status_value = data_value_string("01 02");
        bad_status_value.status = Some(StatusCode::BadSensorFailure);
        assert_eq!(
            handle_send_node_write(
                bad_status_value,
                &NumericRange::None,
                "COM1",
                &tx,
                &context,
                42,
            ),
            StatusCode::BadWriteNotSupported
        );

        assert!(rx.try_recv().is_err());
        assert!(local_rx.try_recv().is_err());
        assert!(pending.lock().unwrap().is_empty());
    }

    #[test]
    fn send_node_write_bounds_system_record_entry() {
        let (tx, _rx) = mpsc::channel();
        let (local_tx, _local_rx) = mpsc::channel();
        let system_record = Arc::new(Mutex::new(BoundedVecDeque::<String>::new(10)));
        let pending = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
        let context = SendNodeWriteContext {
            system_record: system_record.clone(),
            pending_commands: pending,
            local_ack_status_tx: local_tx,
            command_pending_timeout: Duration::from_secs(5),
            operations: None,
        };
        let huge_hex = "01".repeat(OPC_WRITE_LOG_PREVIEW_CHARS);

        let status = handle_send_node_write(
            data_value_string(&huge_hex),
            &NumericRange::None,
            "COM1",
            &tx,
            &context,
            99,
        );

        assert_eq!(status, StatusCode::Good);
        let records = system_record.lock().unwrap();
        assert_eq!(records.len(), 1);
        let entry = &records[0];
        assert!(entry.contains("…(已截断)"));
        assert!(entry.len() < huge_hex.len());
    }

    #[test]
    fn drain_command_ack_updates_emits_waiting_before_fast_failure() {
        let (worker_tx, worker_rx) = mpsc::channel();
        let (local_tx, local_rx) = mpsc::channel();
        let pending = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
        pending.lock().unwrap().insert(
            "COM1".into(),
            PendingCommand {
                ack_id: 7,
                deadline: Instant::now() + Duration::from_secs(5),
            },
        );

        // 模拟同一 50ms 周期内：OPC 写回调先入队 local Waiting("2")，
        // 串口 worker 随后立刻拒绝命令并回报 Failed("3")。
        local_tx
            .send(CommandAckUpdate {
                com: "COM1".into(),
                ack_id: Some(7),
                status: CommandAckStatus::Waiting,
            })
            .unwrap();
        worker_tx
            .send(CommandAckUpdate {
                com: "COM1".into(),
                ack_id: Some(7),
                status: CommandAckStatus::Failed,
            })
            .unwrap();

        let mut emitted = Vec::new();
        drain_command_ack_updates_with(&worker_rx, &local_rx, &pending, |update| {
            emitted.push(send_status_value(update.status));
        });

        assert_eq!(emitted, vec!["2", "3"]);
        assert!(pending.lock().unwrap().is_empty());
    }

    #[test]
    fn send_node_write_rejects_duplicate_until_terminal_ack() {
        let (tx, rx) = mpsc::channel();
        let (local_tx, _local_rx) = mpsc::channel();
        let system_record = Arc::new(Mutex::new(BoundedVecDeque::<String>::new(10)));
        let pending = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
        let context = SendNodeWriteContext {
            system_record: system_record.clone(),
            pending_commands: pending.clone(),
            local_ack_status_tx: local_tx,
            command_pending_timeout: Duration::from_secs(5),
            operations: None,
        };
        pending.lock().unwrap().insert(
            "COM1".into(),
            PendingCommand {
                ack_id: 7,
                deadline: Instant::now() + Duration::from_secs(5),
            },
        );

        assert_eq!(
            handle_send_node_write(
                data_value_string("01 02"),
                &NumericRange::None,
                "COM1",
                &tx,
                &context,
                42,
            ),
            StatusCode::BadWaitingForResponse
        );
        assert!(rx.try_recv().is_err());

        apply_ack_pending_state(
            &mut pending.lock().unwrap(),
            &CommandAckUpdate {
                com: "COM1".into(),
                ack_id: Some(7),
                status: CommandAckStatus::Received,
            },
        );

        assert_eq!(
            handle_send_node_write(
                data_value_string("01 02"),
                &NumericRange::None,
                "COM1",
                &tx,
                &context,
                42,
            ),
            StatusCode::Good
        );
        assert!(rx.try_recv().is_ok());
    }

    #[test]
    fn ack_pending_state_waiting_holds_terminal_clears() {
        let mut pending = HashMap::new();
        pending.insert(
            "COM1".into(),
            PendingCommand {
                ack_id: 9,
                deadline: Instant::now() + Duration::from_secs(5),
            },
        );

        assert!(apply_ack_pending_state(
            &mut pending,
            &CommandAckUpdate {
                com: "COM1".into(),
                ack_id: Some(9),
                status: CommandAckStatus::Waiting,
            },
        ));
        assert_eq!(pending.get("COM1").unwrap().ack_id, 9);

        assert!(!apply_ack_pending_state(
            &mut pending,
            &CommandAckUpdate {
                com: "COM1".into(),
                ack_id: Some(8),
                status: CommandAckStatus::Received,
            },
        ));
        assert!(pending.contains_key("COM1"));

        assert!(apply_ack_pending_state(
            &mut pending,
            &CommandAckUpdate {
                com: "COM1".into(),
                ack_id: Some(9),
                status: CommandAckStatus::Received,
            },
        ));
        assert!(!pending.contains_key("COM1"));

        pending.insert(
            "COM1".into(),
            PendingCommand {
                ack_id: 10,
                deadline: Instant::now() + Duration::from_secs(5),
            },
        );
        assert!(apply_ack_pending_state(
            &mut pending,
            &CommandAckUpdate {
                com: "COM1".into(),
                ack_id: Some(10),
                status: CommandAckStatus::Failed,
            },
        ));
        assert!(!pending.contains_key("COM1"));
    }

    #[test]
    fn expired_pending_commands_clear_only_when_identity_is_still_current() {
        let pending = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
        let now = Instant::now();
        pending.lock().unwrap().insert(
            "COM1".into(),
            PendingCommand {
                ack_id: 11,
                deadline: now - Duration::from_millis(1),
            },
        );
        pending.lock().unwrap().insert(
            "COM2".into(),
            PendingCommand {
                ack_id: 12,
                deadline: now + Duration::from_secs(1),
            },
        );

        let mut updates = collect_expired_pending_commands(&pending, now);
        updates.sort_by(|a, b| a.com.cmp(&b.com));

        assert_eq!(
            updates,
            vec![CommandAckUpdate {
                com: "COM1".into(),
                ack_id: Some(11),
                status: CommandAckStatus::Failed,
            }]
        );
        let mut guard = pending.lock().unwrap();
        assert_eq!(guard.get("COM1").unwrap().ack_id, 11);
        assert!(apply_ack_pending_state(&mut guard, &updates[0]));
        assert!(!guard.contains_key("COM1"));
        assert_eq!(guard.get("COM2").unwrap().ack_id, 12);

        // Admission of a new command after expiry collection must fence out
        // the old timeout just as it fences out a delayed serial ACK.
        guard.insert(
            "COM1".into(),
            PendingCommand {
                ack_id: 13,
                deadline: now + Duration::from_secs(1),
            },
        );
        assert!(!apply_ack_pending_state(&mut guard, &updates[0]));
        assert_eq!(guard.get("COM1").unwrap().ack_id, 13);
    }

    #[test]
    fn command_pending_timeout_uses_retry_window_with_floor() {
        assert_eq!(command_pending_timeout(300, 3), Duration::from_secs(5));
        // 含在途单设备轮询+一次补发（2 * 2s）+ 命令重试（3 * 2s）+ 2s 余量 = 12s
        assert_eq!(command_pending_timeout(2_000, 3), Duration::from_secs(12));
    }

    #[test]
    fn ack_status_values_are_stable_opc_strings() {
        assert_eq!(send_status_value(CommandAckStatus::Received), "1");
        assert_eq!(send_status_value(CommandAckStatus::Waiting), "2");
        assert_eq!(send_status_value(CommandAckStatus::Failed), "3");
    }

    #[test]
    fn opcua_limits_cap_subscription_lifetime_and_keep_alive() {
        let mut builder = ServerBuilder::new();
        configure_opcua_limits(&mut builder, 10);

        let subs = builder.limits_mut().subscriptions;
        assert_eq!(subs.max_lifetime_count, OPCUA_MAX_LIFETIME_COUNT);
        assert_eq!(subs.max_keep_alive_count, OPCUA_MAX_KEEP_ALIVE_COUNT);
        assert!(subs.max_keep_alive_count * 3 <= subs.max_lifetime_count);
    }

    #[test]
    fn send_node_ignores_idle_case_insensitively() {
        for value in ["IDLE", "idle", "Idle", "iDlE"] {
            assert!(is_send_node_idle_or_status(value));
        }

        let (tx, rx) = mpsc::channel();
        let (local_tx, local_rx) = mpsc::channel();
        let system_record = Arc::new(Mutex::new(BoundedVecDeque::<String>::new(10)));
        let pending = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
        let context = SendNodeWriteContext {
            system_record: system_record.clone(),
            pending_commands: pending.clone(),
            local_ack_status_tx: local_tx,
            command_pending_timeout: Duration::from_secs(5),
            operations: None,
        };

        assert_eq!(
            handle_send_node_write(
                data_value_string("idle"),
                &NumericRange::None,
                "COM1",
                &tx,
                &context,
                55,
            ),
            StatusCode::Good
        );
        assert!(rx.try_recv().is_err());
        assert!(local_rx.try_recv().is_err());
        assert!(pending.lock().unwrap().is_empty());
        assert_eq!(system_record.lock().unwrap().len(), 0);
    }

    #[test]
    fn send_node_write_cleans_pending_when_channel_closed() {
        let (tx, rx) = mpsc::channel();
        drop(rx);
        let (local_tx, local_rx) = mpsc::channel();
        let (_worker_tx, worker_rx) = mpsc::channel();
        let system_record = Arc::new(Mutex::new(BoundedVecDeque::<String>::new(10)));
        let pending = Arc::new(Mutex::new(HashMap::<String, PendingCommand>::new()));
        let context = SendNodeWriteContext {
            system_record: system_record.clone(),
            pending_commands: pending.clone(),
            local_ack_status_tx: local_tx,
            command_pending_timeout: Duration::from_secs(5),
            operations: None,
        };

        let status = handle_send_node_write(
            data_value_string("01 02"),
            &NumericRange::None,
            "COM1",
            &tx,
            &context,
            77,
        );
        assert_eq!(status, StatusCode::BadResourceUnavailable);
        assert!(pending.lock().unwrap().is_empty());
        assert_eq!(system_record.lock().unwrap().len(), 0);

        // 命令通道关闭时不能产生临时 Waiting 或滞留的 pending。
        assert!(local_rx.try_recv().is_err());
        let mut emitted = Vec::new();
        drain_command_ack_updates_with(&worker_rx, &local_rx, &pending, |u| {
            emitted.push(u.status);
        });
        assert!(emitted.is_empty());
    }

    #[test]
    fn legacy_method_enforces_shared_command_permit_and_frame_limit() {
        let dir = tempfile::tempdir().unwrap();
        let ports = vec![SerialPortConfig::new("COM1".into(), 9600, false, vec![])];
        let ops =
            Operations::new(dir.path().into(), dir.path().into(), "test".into(), &ports).unwrap();
        ops.report_runtime("COM1", true, false, []);
        let (tx, rx) = mpsc::channel();
        assert!(forward_hex_command("01 02", "COM1", &tx, false, &ops).is_ok());
        assert_eq!(
            forward_hex_command("01 02", "COM1", &tx, false, &ops)
                .unwrap_err()
                .code,
            "busy"
        );
        drop(rx.try_recv().unwrap());
        assert!(rx.try_recv().is_err());
        assert_eq!(
            forward_hex_command("xy", "COM1", &tx, false, &ops)
                .unwrap_err()
                .code,
            "invalid_request"
        );
        drop(rx);
        assert!(forward_hex_command("01 02", "COM1", &tx, false, &ops).is_err());
    }

    #[test]
    fn stale_broadcast_frames_are_dropped_after_snapshot_sync() {
        let cache = LatestStatusCache::new();
        let make_status = |device_id: u8, kks: &str, v: u32| DeviceStatus {
            id: 0,
            device_id,
            com: "COM1".into(),
            com_status: true,
            device_status: true,
            value: HashMap::from([(kks.into(), Value::UInt(v))]),
            raw_data: vec![v as u8],
        };

        let s1 = make_status(11, "a", 1);
        let seq1 = cache.update(s1.clone());
        let v1 = SequencedStatus {
            seq: seq1,
            status: s1,
        };

        let s2 = make_status(11, "a", 2);
        let seq2 = cache.update(s2.clone());
        let v2 = SequencedStatus {
            seq: seq2,
            status: s2,
        };

        // 模拟启动/Lagged 恢复：先读取缓存快照（已包含 v2），再消费通道中残留的 v1 / v2 广播。
        let mut last_applied_seq = HashMap::new();
        let snapshot = cache.snapshot_sequenced_statuses();
        record_snapshot_seqs(&mut last_applied_seq, &snapshot);

        assert!(
            !accept_broadcast_status(&mut last_applied_seq, &v1),
            "比快照更旧的广播帧 v1 必须被丢弃，禁止状态回滚"
        );
        assert!(
            !accept_broadcast_status(&mut last_applied_seq, &v2),
            "与快照序号相同的重复广播帧 v2 应被跳过"
        );

        let s3 = make_status(11, "a", 3);
        let seq3 = cache.update(s3.clone());
        let v3 = SequencedStatus {
            seq: seq3,
            status: s3,
        };
        assert!(
            accept_broadcast_status(&mut last_applied_seq, &v3),
            "严格更新的广播帧 v3 必须被接受"
        );

        let s_other = make_status(12, "b", 9);
        let seq_other = cache.update(s_other.clone());
        let other_device = SequencedStatus {
            seq: seq_other,
            status: s_other,
        };
        assert!(accept_broadcast_status(
            &mut last_applied_seq,
            &other_device
        ));
    }

    // ---- P1-10: 记录驱动基线零值与启动初始 BadWaitingForInitialData ----

    #[test]
    fn config_zero_statuses_include_record_on_data_len_plus_one_byte_and_transition_offline() {
        let mut dev = make_device(11, &["FIRST_BYTE"]);
        dev.config.data_len = 3; // data_len == protocol Len 约定，状态区共 4 字节
        dev.records.push(Record {
            kks: "LAST_BYTE_BOOL".to_string(),
            type_: "bool".to_string(),
            _f_type: String::new(),
            byte_index: 4, // data_len + 1
            bit_index: BitIndex::Single(0),
            _def: 0,
            _max: 0,
            _min: 0,
            byte_order: 0,
        });
        let port = make_port("ttyAP0", vec![dev]);

        let statuses = build_config_zero_statuses(&[port]);
        assert_eq!(statuses.len(), 1);
        assert_eq!(statuses[0].value.get("FIRST_BYTE"), Some(&Value::UInt(0)));
        assert_eq!(
            statuses[0].value.get("LAST_BYTE_BOOL"),
            Some(&Value::Bool(false)),
            "位于 data_len + 1 字节的点位必须在基线零值中保留"
        );

        let kks_node_map = HashMap::from([
            ("FIRST_BYTE".to_string(), NodeId::new(1, "FIRST_BYTE")),
            (
                "LAST_BYTE_BOOL".to_string(),
                NodeId::new(1, "LAST_BYTE_BOOL"),
            ),
        ]);
        let mut runner = CalcRunner::new(Arc::new(make_calc_engine(vec![])));
        let offline_updates = build_incremental_updates(&statuses[0], &kks_node_map, &mut runner);
        let last_update = offline_updates
            .iter()
            .find(|(node_id, _, _)| **node_id == NodeId::new(1, "LAST_BYTE_BOOL"))
            .expect("离线更新必须包含 data_len + 1 字节上的点位");
        assert_eq!(last_update.2.value, Some(Variant::Boolean(false)));
        assert_eq!(last_update.2.status, Some(StatusCode::BadNoCommunication));
    }

    #[tokio::test]
    async fn create_opcua_nodes_initializes_device_and_calc_variables_with_waiting_status() {
        let tmp = tempfile::tempdir().expect("创建临时 PKI 目录");
        let port = make_port("ttyAP0", vec![make_device(11, &["DEV_POINT"])]);
        let engine = make_calc_engine(vec![("CALC_POINT", "float", "DEV_POINT + 1")]);

        let (_server, handle) = ServerBuilder::new()
            .host("127.0.0.1")
            .port(0)
            .discovery_urls(vec!["opc.tcp://127.0.0.1:0/".to_string()])
            .add_endpoint(
                "none",
                ServerEndpoint::new_none("/", &[ANONYMOUS_USER_TOKEN_ID.to_string()]),
            )
            .default_endpoint("none")
            .pki_dir(tmp.path().to_path_buf())
            .create_sample_keypair(true)
            .with_node_manager(simple_node_manager(
                NamespaceMetadata {
                    namespace_uri: "urn:SerialServer".to_owned(),
                    ..Default::default()
                },
                "simple",
            ))
            .build()
            .expect("构建测试 OPC UA 服务器失败");

        let node_manager = handle
            .node_managers()
            .get_of_type::<SimpleNodeManager>()
            .expect("获取 SimpleNodeManager 失败");
        let ns = handle
            .get_namespace_index("urn:SerialServer")
            .expect("命名空间应已注册");

        let nodes = create_opcua_nodes(&node_manager, ns, &[port], &engine)
            .expect("创建 OPC UA 节点应成功");
        assert_eq!(nodes.inserted_variable_count, 3);

        {
            let address_space = node_manager.address_space().read();
            for name in ["DEV_POINT", "CALC_POINT"] {
                let node_id = NodeId::new(ns, name);
                let Some(NodeType::Variable(var)) = address_space.find_node(&node_id) else {
                    panic!("应存在变量节点 {name}");
                };
                let dv = var.value(
                    TimestampsToReturn::Neither,
                    &NumericRange::None,
                    &DataEncoding::Binary,
                    0.0,
                );
                assert_eq!(
                    dv.status,
                    Some(StatusCode::BadWaitingForInitialData),
                    "节点 {name} 启动初始状态必须为 BadWaitingForInitialData，禁止暴露伪造 Good"
                );
                assert_eq!(dv.value, Some(Variant::Empty));
            }

            // _Send 写命令节点仍保持 IDLE + Good
            let send_id = NodeId::new(ns, "ttyAP0_Send");
            let Some(NodeType::Variable(send_var)) = address_space.find_node(&send_id) else {
                panic!("应存在 _Send 节点");
            };
            let send_dv = send_var.value(
                TimestampsToReturn::Neither,
                &NumericRange::None,
                &DataEncoding::Binary,
                0.0,
            );
            assert_eq!(
                send_dv.value,
                Some(Variant::String(UAString::from(SEND_NODE_IDLE_VALUE)))
            );
            assert_eq!(send_dv.status, Some(StatusCode::Good));
        }

        handle.cancel();
    }

    // ---- Scope 2: OPC UA 服务器优雅关闭、队列上限与最大帧长 ----

    #[tokio::test]
    async fn drive_opcua_tasks_waits_for_server_graceful_shutdown_after_cancel() {
        let cancel = CancellationToken::new();
        let server_cancel = CancellationToken::new();
        let server_finished = Arc::new(std::sync::atomic::AtomicBool::new(false));

        let server_cancel_clone = server_cancel.clone();
        let server_finished_clone = server_finished.clone();
        let server_fut = async move {
            server_cancel_clone.cancelled().await;
            // 模拟 async-opcua-server 关闭活跃客户端连接所需的宽限耗时
            tokio::time::sleep(Duration::from_millis(50)).await;
            server_finished_clone.store(true, Ordering::SeqCst);
            Ok::<(), String>(())
        };

        let c_update = cancel.clone();
        let task_update = tokio::spawn(async move {
            c_update.cancelled().await;
            Ok::<(), String>(())
        });
        let c_ack = cancel.clone();
        let task_ack = tokio::spawn(async move {
            c_ack.cancelled().await;
            Ok::<(), String>(())
        });

        let trigger = cancel.clone();
        tokio::spawn(async move {
            tokio::time::sleep(Duration::from_millis(15)).await;
            trigger.cancel();
        });

        let result = drive_opcua_tasks(
            server_fut,
            task_update,
            task_ack,
            {
                let shutdown = cancel.clone();
                tokio::spawn(async move {
                    shutdown.cancelled().await;
                    Ok(())
                })
            },
            &cancel,
            || server_cancel.cancel(),
            Duration::from_secs(2),
        )
        .await;

        assert!(result.is_ok());
        assert!(
            server_finished.load(Ordering::SeqCst),
            "后台任务先退出时绝不能 drop server_fut，必须等待其优雅收尾完成"
        );
    }

    #[tokio::test]
    async fn drive_opcua_tasks_propagates_background_failure_and_closes_server_gracefully() {
        let cancel = CancellationToken::new();
        let server_cancel = CancellationToken::new();
        let server_finished = Arc::new(std::sync::atomic::AtomicBool::new(false));

        let server_cancel_clone = server_cancel.clone();
        let server_finished_clone = server_finished.clone();
        let server_fut = async move {
            server_cancel_clone.cancelled().await;
            tokio::time::sleep(Duration::from_millis(20)).await;
            server_finished_clone.store(true, Ordering::SeqCst);
            Ok::<(), String>(())
        };

        let task_update = tokio::spawn(async move { Err::<(), String>("broadcast closed".into()) });
        let c_ack = cancel.clone();
        let task_ack = tokio::spawn(async move {
            c_ack.cancelled().await;
            Ok::<(), String>(())
        });

        let err = drive_opcua_tasks(
            server_fut,
            task_update,
            task_ack,
            {
                let shutdown = cancel.clone();
                tokio::spawn(async move {
                    shutdown.cancelled().await;
                    Ok(())
                })
            },
            &cancel,
            || server_cancel.cancel(),
            Duration::from_secs(2),
        )
        .await
        .expect_err("后台任务失败必须向上返回错误");

        assert!(err.to_string().contains("value_update"));
        assert!(server_finished.load(Ordering::SeqCst));
    }

    #[test]
    fn command_payload_size_is_bounded() {
        let exact_max_hex = "01".repeat(MAX_CUSTOM_COMMAND_LEN - 1);
        assert!(build_hex_command(&exact_max_hex, "COM1", false, None).is_ok());

        assert!(
            build_hex_command(&"01".repeat(MAX_CUSTOM_COMMAND_LEN), "COM1", false, None).is_err()
        );
        let huge_spaces = " ".repeat(MAX_HEX_INPUT_CHARS + 16);
        assert!(build_hex_command(&huge_spaces, "COM1", false, None).is_err());
    }

    #[test]
    fn drain_command_ack_updates_releases_pending_lock_before_callback() {
        let pending_commands = Arc::new(Mutex::new(HashMap::from([(
            "COM1".to_string(),
            PendingCommand {
                ack_id: 7,
                deadline: Instant::now() + Duration::from_secs(10),
            },
        )])));
        let (ack_tx, ack_rx) = mpsc::channel();
        let (local_tx, local_rx) = mpsc::channel();
        local_tx
            .send(CommandAckUpdate {
                com: "COM1".to_string(),
                ack_id: Some(7),
                status: CommandAckStatus::Waiting,
            })
            .unwrap();
        ack_tx
            .send(CommandAckUpdate {
                com: "COM1".to_string(),
                ack_id: Some(7),
                status: CommandAckStatus::Received,
            })
            .unwrap();

        let mut seen = Vec::new();
        drain_command_ack_updates_with(&ack_rx, &local_rx, &pending_commands, |update| {
            // Must be able to acquire pending_commands without deadlocking while writing OPC values.
            assert!(
                pending_commands.try_lock().is_ok(),
                "pending_commands lock must be released before OPC UA write callback"
            );
            seen.push(update.status);
        });
        assert_eq!(seen, vec![CommandAckStatus::Waiting, CommandAckStatus::Received]);
        assert!(pending_commands.lock().unwrap().is_empty());
    }

    #[test]
    fn incremental_updates_skip_unchanged_calc_and_keep_waiting_quality_for_unpolled_deps() {
        let port = make_port(
            "ttyAP0",
            vec![make_device(11, &["a"]), make_device(12, &["b"])],
        );
        let (statuses, cached_keys) = merge_initial_statuses(std::slice::from_ref(&port), vec![]);
        let engine = Arc::new(make_calc_engine(vec![
            ("out_a", "uint", "a + 1"),
            ("out_b", "uint", "b + 1"),
        ]));
        let mut runner = CalcRunner::new(engine);
        let kks_node_map = HashMap::from([
            ("a".to_string(), NodeId::new(1, "a")),
            ("b".to_string(), NodeId::new(1, "b")),
            ("out_a".to_string(), NodeId::new(1, "out_a")),
            ("out_b".to_string(), NodeId::new(1, "out_b")),
        ]);

        let initial =
            build_initial_sync_updates(&statuses, &cached_keys, &kks_node_map, &mut runner);
        let out_a_init = initial
            .iter()
            .find(|(id, _, _)| **id == NodeId::new(1, "out_a"))
            .unwrap();
        assert_eq!(
            out_a_init.2.status,
            Some(StatusCode::BadWaitingForInitialData)
        );

        // Device 12 reports its first valid frame: out_b updates to Good, out_a is NOT rewritten as BadNoCommunication!
        let dev12_ok = DeviceStatus {
            id: 0,
            device_id: 12,
            com: "ttyAP0".to_string(),
            com_status: true,
            device_status: true,
            value: HashMap::from([("b".to_string(), Value::UInt(10))]),
            raw_data: vec![10],
        };
        let inc = build_incremental_updates(&dev12_ok, &kks_node_map, &mut runner);
        assert!(
            !inc.iter().any(|(id, _, _)| **id == NodeId::new(1, "out_a")),
            "unrelated device frame must not rewrite out_a or flip it to BadNoCommunication"
        );
        let out_b = inc
            .iter()
            .find(|(id, _, _)| **id == NodeId::new(1, "out_b"))
            .unwrap();
        assert_eq!(out_b.2.value, Some(Variant::UInt32(11)));
        assert_eq!(out_b.2.status, Some(StatusCode::Good));
    }
}
