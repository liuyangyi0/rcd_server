//! Lossless, read-only draft preparation shared by both lower programs.
//! No filesystem access: saving and full cross-file validation remain the
//! responsibility of the owning program. Unknown TOML/comments survive edits.
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use std::collections::HashSet;
use toml_edit::{DocumentMut, Item, Table};

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Profile {
    Acquisition,
    Communicate,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq, Hash)]
#[serde(untagged)]
pub enum Segment {
    Key(String),
    Index(usize),
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Edit {
    pub path: Vec<Segment>,
    pub value: Value,
}

#[derive(Serialize)]
pub struct Field {
    path: Vec<Segment>,
    key: String,
    label: String,
    hint: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    section: Option<&'static str>,
    kind: &'static str,
    value: Value,
    options: Vec<Value>,
    inherited: bool,
    readonly: bool,
}

#[derive(Serialize)]
pub struct Form {
    pub content: String,
    fields: Vec<Field>,
}

fn scalar(item: &Item) -> Option<(&'static str, Value)> {
    if let Some(v) = item.as_integer() {
        Some(("integer", json!(v)))
    } else if let Some(v) = item.as_bool() {
        Some(("boolean", json!(v)))
    } else {
        item.as_str().map(|v| ("string", json!(v)))
    }
}

fn section_for(profile: Profile, key: &str) -> Option<&'static str> {
    if profile != Profile::Acquisition {
        return None;
    }
    if key.starts_with("server.") {
        Some("主备与网络")
    } else if matches!(
        key,
        "settings.command_retry_count" | "settings.command_interval_ms"
    ) {
        Some("控制命令")
    } else if key.starts_with("settings.") {
        Some("采集轮询")
    } else if key.starts_with("serial.") {
        Some("串口与通信")
    } else if key.starts_with("logging.") {
        Some("日志")
    } else if key.starts_with("calculation.") {
        Some("计算")
    } else {
        None
    }
}

fn metadata(profile: Profile, key: &str) -> (&str, &str, Vec<Value>, bool) {
    let leaf = key.rsplit('.').next().unwrap_or(key);
    let options = |values: &[&str]| values.iter().map(|v| json!(v)).collect();
    match key {
        "settings.command_retry_count" => (
            "命令最大下发次数（含首次）",
            "范围 1–20；3 表示最多发送 3 次，不是额外重试 3 次。收到有效 ACK 后立即停止。保存后重启生效。",
            vec![],
            false,
        ),
        "settings.command_interval_ms" => (
            "控制命令最小间隔（ms）",
            "0 关闭，范围 0–60000。从各串口上一事务结束算起，不改变普通轮询和重试。排队、间隔和执行共用管理端总期限（默认 30 秒）。60 秒间隔需显式调大 --command-pending-timeout，例如 70s，连续多条需另计排队。保存后重启下级生效。",
            vec![],
            false,
        ),
        "settings.query_retry_count" => (
            "轮询失败补发次数",
            "0 不补发；1 失败后最多补发一次。",
            vec![json!(0), json!(1)],
            false,
        ),
        "settings.timeout" => (
            "串口读取超时（ms）",
            "范围 1–60000；增大后设备无响应时等待更久。保存后重启生效。",
            vec![],
            false,
        ),
        "settings.poll_interval_ms" => (
            "轮询间隔（ms）",
            "范围 1–3600000；不会改变命令 ACK 规则。保存后重启生效。",
            vec![],
            false,
        ),
        "settings.parity_switch_delay_ms" => (
            "校验位切换保护（ms）",
            "范围 0–100；影响串口设备时序，请按设备要求设置。",
            vec![],
            false,
        ),
        "settings.transmit_settle_guard_ms" => (
            "发送完成保护（ms）",
            "范围 0–100；线速发送完成后追加等待。",
            vec![],
            false,
        ),
        "server.primary_ip" => (
            "主机地址（OPC UA 广告 IP）",
            "作为 run_on=primary 时的 OPC UA 广告主机地址（可写 IP 或 IP:端口，解析时自动忽略端口；禁止使用 0.0.0.0 或 ::）。保存后重启生效，更改错误地址可能导致管理端断连。",
            vec![],
            false,
        ),
        "server.secondary_ip" => (
            "备机地址（OPC UA 广告 IP）",
            "作为 run_on=secondary 时的 OPC UA 广告主机地址（可写 IP 或 IP:端口，解析时自动忽略端口；禁止使用 0.0.0.0 或 ::）。保存后重启生效。",
            vec![],
            false,
        ),
        "server.run_on" => (
            "本机部署角色",
            "决定本机为主机还是备机，影响 OPC UA 广告 IP 与转发帧解析；保存后重启生效。",
            options(&["primary", "secondary"]),
            false,
        ),
        "server.current_run" => (
            "串口轮询主备角色",
            "primary=主动轮询串口，secondary=被动监听模式；保存后重启生效。",
            options(&["primary", "secondary"]),
            false,
        ),
        "serial.baud_rate" => (
            "全局默认波特率（兼容字段，未生效）",
            "运行期始终使用各串口 rcd*.csv 中的 baud_rate；config.toml 中此项仅作历史兼容保留，修改不会生效。",
            vec![],
            false,
        ),
        "serial.data_bits" => (
            "数据位",
            "全局串口参数。",
            options(&["Five", "Six", "Seven", "Eight"]),
            false,
        ),
        "serial.stop_bits" => ("停止位", "全局串口参数。", options(&["One", "Two"]), false),
        "serial.parity" => (
            "校验位",
            "轮询协议的 Mark/Space 切换行为仍由协议决定。",
            options(&["None", "Odd", "Even", "Mark", "Space"]),
            false,
        ),
        "serial.flow_control" => (
            "流控（预留，未生效）",
            "程序目前未使用此字段，不将它显示为可生效参数。",
            vec![],
            true,
        ),
        "calculation.mode" => (
            "计算执行位置",
            "local 下级计算；manager 由管理端计算。需重启。",
            options(&["local", "manager"]),
            false,
        ),
        "logging.level" => (
            "日志等级",
            "修改文件后需重启生效；默认保留依赖库 warn 级别避免刷屏，自定义模块级过滤表达式可在原文中编辑。",
            if profile == Profile::Acquisition {
                options(&[
                    "error",
                    "warn",
                    "warn,rcd_server=info",
                    "warn,rcd_server=debug",
                    "warn,rcd_server=trace",
                ])
            } else {
                options(&["error", "warn", "info", "debug", "trace"])
            },
            false,
        ),
        "logging.duplicate_to_stderr" => (
            "控制台输出等级",
            "复制到标准错误输出的最低日志级别（未配置时默认 warn，设置 RUST_LOG 时为 all）。保存后重启生效。",
            options(&["none", "error", "warn", "info", "debug", "trace", "all"]),
            false,
        ),
        "logging.rotate_age" => (
            "日志按时间轮转",
            "与大小轮转条件共同生效。",
            options(&["day", "hour", "minute", "second", "none"]),
            false,
        ),
        "logging.write_mode" => (
            "日志写入方式",
            "direct 直接写；buffer_and_flush 缓冲并刷新。",
            options(&["direct", "buffer_dont_flush", "buffer_and_flush"]),
            false,
        ),
        "logging.directory" => (
            "日志目录",
            "相对路径按下级可执行文件目录解析，不是管理端目录。",
            vec![],
            false,
        ),
        "logging.basename" => (
            "日志文件名前缀",
            "只能为单个文件名，不含目录。",
            vec![],
            false,
        ),
        "logging.keep_files" => (
            "日志保留文件数",
            "0 表示不自动清理，请关注磁盘空间。",
            vec![],
            false,
        ),
        "logging.rotate_size_bytes" => (
            "日志轮转大小（字节）",
            "正整数；未配置时仅按时间轮转。",
            vec![],
            false,
        ),
        "logging.serial_frame_logs" => (
            "记录串口原始帧",
            "会显著增加日志量。保存后重启生效。",
            vec![],
            false,
        ),
        "logging.opcua_transport_errors" => {
            ("记录 OPC 传输错误", "用于排查客户端断连。", vec![], false)
        }
        "logging.http_push.enabled" => (
            "启用 HTTP 日志推送",
            "将下级日志异步批量推送到管理端，不阻塞串口采集；启用前须配置有效的 url 与 source_id。保存后重启生效。",
            vec![],
            false,
        ),
        "logging.http_push.url" => (
            "日志接收地址",
            "管理端日志接收接口地址，例如 http://192.168.10.46:8087/api/v1/lower-ingest/logs（当前仅支持 http://）。保存后重启生效。",
            vec![],
            false,
        ),
        "logging.http_push.source_id" => (
            "日志来源标识",
            "1–128 字符，须与管理端已登记的物理来源 ID 一致。保存后重启生效。",
            vec![],
            false,
        ),
        "logging.http_push.batch_interval_ms" => (
            "日志批量上传间隔（ms）",
            "范围 50–60000；常规日志合并等待间隔，WARN/ERROR 会立即唤醒。保存后重启生效。",
            vec![],
            false,
        ),
        "logging.http_push.batch_size" => (
            "每批日志条数",
            "范围 1–500；每次 HTTP 请求最多上传的日志条数。保存后重启生效。",
            vec![],
            false,
        ),
        "logging.http_push.queue_capacity" => (
            "日志内存队列容量（条）",
            "范围 100–100000；等待上传的日志条数上限，队列满时不阻塞串口。保存后重启生效。",
            vec![],
            false,
        ),
        "logging.http_push.spool_directory" => (
            "日志补传缓存目录",
            "断网补传缓存目录（相对路径按日志目录解析，默认 push-spool）。保存后重启生效。",
            vec![],
            false,
        ),
        "logging.http_push.spool_max_bytes" => (
            "日志补传缓存上限（字节）",
            "范围 1048576–536870912（1 MiB–512 MiB）；默认 16777216（16 MiB）。保存后重启生效。",
            vec![],
            false,
        ),
        "logging.http_push.request_timeout_ms" => (
            "日志上传请求超时（ms）",
            "范围 250–30000；单次 HTTP 日志上传允许等待的时间。保存后重启生效。",
            vec![],
            false,
        ),
        _ if profile == Profile::Communicate && key.starts_with("opc.") => (
            key,
            "固定OPC运维连接，只读；更改需同步来源与Agent绑定，不能通过网页保存或安全重启更改。",
            vec![],
            true,
        ),
        "schema_version" | "instance_id" | "points_file" if profile == Profile::Communicate => {
            (key, "实例身份和配置文件绑定不允许远程更换。", vec![], true)
        }
        _ if profile == Profile::Communicate => match leaf {
            "enabled" => (
                "启用",
                "尚未实现的协议不能启用；保存时由下级再次校验。",
                vec![],
                false,
            ),
            "device" => (
                "串口设备路径",
                "请使用该来源机器的设备路径，勿与其它程序争用串口。",
                vec![],
                false,
            ),
            "baud_rate" => ("波特率", "范围 300–4000000。", vec![], false),
            "parity" => ("校验位", "N=无；O=奇；E=偶；M=Mark固定1；S=Space固定0。按对方串口设置选择，不自动尝试切换。", options(&["none", "odd", "even", "mark", "space"]), false),
            "data_bits" => (
                "数据位",
                "",
                vec![json!(5), json!(6), json!(7), json!(8)],
                false,
            ),
            "stop_bits" => ("停止位", "", vec![json!(1), json!(2)], false),
            "first_byte_timeout_ms" => ("首字节超时（ms）", "1–60000。", vec![], false),
            "first_byte_gap_ms" => ("首字节发送间隔（ms）", "默认50，范围5–500。首字节使用Mark，确认发送队列排空并等待单字节线速时间及本间隔后，切Space发送包身；不同于接收超时或整包发送周期。保存后重启生效。", vec![], false),
            "frame_timeout_ms" => ("帧等待／重同步周期（ms）", "不得小于首字节超时。机组同步到期先查找后续有效包，无有效包则保留分片至对方数据过期时间；查询型任务仍为严格完整帧截止时间。", vec![], false),
            "write_timeout_ms" => ("发送超时（ms）", "1–60000。", vec![], false),
            "late_frame_guard_ms" => (
                "迟到帧隔离（ms）",
                "1–60000；不把旧响应计入下一次采集。",
                vec![],
                false,
            ),
            "interval_ms" => (
                "任务轮询间隔（ms）",
                "10–3600000；查询型任务生效，机组同步使用独立发送周期。",
                vec![],
                false,
            ),
            "reconnect_min_ms" => ("重连最短间隔（ms）", "不小于 100。", vec![], false),
            "reconnect_max_ms" => (
                "重连最长间隔（ms）",
                "不超过 60000，且不小于最短间隔。",
                vec![],
                false,
            ),
            "max_frame_bytes" => ("最大帧字节数", "18–65535。", vec![], false),
            "max_payload_bytes" => ("最大载荷字节数", "1–65535。", vec![], false),
            "protocol" => (
                "协议适配器",
                "同步协议按对方发送方向选择；不能把数据同步当作查询。",
                options(&["pending", "unit1-to9-v1", "unit9-to1-v1"]),
                false,
            ),
            "transmit_protocol" => (
                "本方发送布局",
                "须与接收方向相反。",
                options(&["unit1-to9-v1", "unit9-to1-v1"]),
                false,
            ),
            "transmit_enabled" => (
                "启用同步发送",
                "总开关；关闭后周期和值变化均不发送。已写入的值持续发送，其余点按缺项策略处理。保存后重启生效。",
                vec![],
                false,
            ),
            "send_on_change" => (
                "值变化触发发送",
                "启用后输入值变化将尽快发送最新整包，并保留周期发送；仍等待接收完成和串口静默，连续变化可合并。保存后重启生效。",
                vec![],
                false,
            ),
            "missing_input_policy" => (
                "未写入点的处理",
                "必须齐全：任一点尚未写入则暂停整包；补齐：1→9使用历史接收样本（包含故障及未知编码），9→1楼宇状态用1、其余补零。这是发送默认值，不是设备真实观测；补齐不改OPC输入缓存。保存后重启生效。",
                options(&["require_complete", "fill_normal"]),
                false,
            ),
            "send_interval_ms" => (
                "同步发送周期（ms）",
                "文档示例5秒；不补发积压周期。",
                vec![],
                false,
            ),
            "initial_delay_ms" => (
                "启动错峰延时（ms）",
                "双方应错开配置，且小于发送周期。",
                vec![],
                false,
            ),
            "idle_gap_ms" => (
                "发送前静默间隔（ms）",
                "接收中让路，串口持续有数据时不强行发送。",
                vec![],
                false,
            ),
            "receive_timeout_ms" => (
                "对方数据过期时间（ms）",
                "没有有效完整包达到此时间，接收点清零并标记通信中断；恢复后解除当前超时提示。机组同步的残片也最多从首字节保留此时长，零散字节不续期。",
                vec![],
                false,
            ),
            _ => (
                key,
                "保存后重启生效；网络参数变化可能使当前连接中断。",
                vec![],
                false,
            ),
        },
        _ => (
            key,
            "保存后重启生效；完整校验以下级返回为准。",
            vec![],
            false,
        ),
    }
}

fn walk(
    table: &Table,
    path: &mut Vec<Segment>,
    fields: &mut Vec<Field>,
    profile: Profile,
) -> Result<(), String> {
    if path.len() > 24 {
        return Err("参数嵌套过深，请使用配置原文编辑".into());
    }
    for (name, item) in table.iter() {
        // These keys remain valid in legacy TOML but no longer control sending.
        if profile == Profile::Communicate
            && matches!(path.as_slice(), [Segment::Key(ports), Segment::Index(_), Segment::Key(sync)] if ports == "ports" && sync == "synchronization")
            && matches!(
                name,
                "input_expiry_enabled" | "snapshot_max_age_ms" | "input_refresh_interval_ms"
            )
        {
            continue;
        }
        path.push(Segment::Key(name.into()));
        if let Some((kind, value)) = scalar(item) {
            let key = path
                .iter()
                .map(|part| match part {
                    Segment::Key(k) => k.clone(),
                    Segment::Index(i) => (i + 1).to_string(),
                })
                .collect::<Vec<_>>()
                .join(".");
            // Secrets remain in the existing advanced file editor; do not copy
            // them into a second form representation or metadata payload.
            let sensitive = ["password", "secret", "token", "private_key"]
                .iter()
                .any(|v| name.to_ascii_lowercase().contains(v));
            if !sensitive {
                let (label, hint, options, readonly) = metadata(profile, &key);
                let section = section_for(profile, &key);
                fields.push(Field {
                    path: path.clone(),
                    label: label.into(),
                    hint: hint.into(),
                    section,
                    key,
                    kind,
                    value,
                    options,
                    inherited: false,
                    readonly,
                });
            }
        } else if let Some(child) = item.as_table() {
            walk(child, path, fields, profile)?;
        } else if let Some(array) = item.as_array_of_tables() {
            for (index, child) in array.iter().enumerate() {
                path.push(Segment::Index(index));
                walk(child, path, fields, profile)?;
                path.pop();
            }
        }
        path.pop();
        if fields.len() > 4096 {
            return Err("参数过多，请使用配置原文编辑".into());
        }
    }
    Ok(())
}

fn can_synthesize_in_table(table: &Table, parents: &[&str]) -> bool {
    let Some((first, rest)) = parents.split_first() else {
        return true;
    };
    match table.get(first) {
        None => true,
        Some(item) => item
            .as_table()
            .is_some_and(|child| can_synthesize_in_table(child, rest)),
    }
}

fn push_synthesized(
    fields: &mut Vec<Field>,
    profile: Profile,
    parents: &[&str],
    name: &str,
    kind: &'static str,
    value: Value,
) {
    let mut path: Vec<Segment> = parents.iter().map(|p| Segment::Key((*p).into())).collect();
    path.push(Segment::Key(name.into()));
    let key = if parents.is_empty() {
        name.to_string()
    } else {
        format!("{}.{name}", parents.join("."))
    };
    if fields.iter().any(|f| f.key == key) {
        return;
    }
    let (label, hint, options, readonly) = metadata(profile, &key);
    let section = section_for(profile, &key);
    fields.push(Field {
        path,
        label: label.into(),
        hint: hint.into(),
        section,
        key,
        kind,
        value,
        options,
        inherited: true,
        readonly,
    });
}

fn fields(doc: &DocumentMut, profile: Profile) -> Result<Vec<Field>, String> {
    let mut fields = Vec::new();
    walk(doc.as_table(), &mut Vec::new(), &mut fields, profile)?;
    let mut keys = HashSet::new();
    if fields.iter().any(|field| !keys.insert(field.key.clone())) {
        return Err("参数显示路径重名，请使用配置原文编辑".into());
    }
    if profile == Profile::Acquisition {
        if can_synthesize_in_table(doc.as_table(), &["settings"]) {
            for (name, value) in [
                ("poll_interval_ms", 1),
                ("command_retry_count", 3),
                ("command_interval_ms", 0),
                ("query_retry_count", 0),
                ("parity_switch_delay_ms", 1),
                ("transmit_settle_guard_ms", 1),
            ] {
                push_synthesized(
                    &mut fields,
                    profile,
                    &["settings"],
                    name,
                    "integer",
                    json!(value),
                );
            }
        }
        if can_synthesize_in_table(doc.as_table(), &["calculation"]) {
            push_synthesized(
                &mut fields,
                profile,
                &["calculation"],
                "mode",
                "string",
                json!("local"),
            );
        }
        if can_synthesize_in_table(doc.as_table(), &["logging"]) {
            for (name, kind, value) in [
                ("level", "string", json!("warn,rcd_server=info")),
                ("directory", "string", json!("logs")),
                ("basename", "string", json!("rcd_server")),
                ("duplicate_to_stderr", "string", json!("warn")),
                ("rotate_age", "string", json!("day")),
                ("keep_files", "integer", json!(30)),
                ("write_mode", "string", json!("buffer_and_flush")),
                ("serial_frame_logs", "boolean", json!(false)),
                ("opcua_transport_errors", "boolean", json!(false)),
            ] {
                push_synthesized(&mut fields, profile, &["logging"], name, kind, value);
            }
        }
        if can_synthesize_in_table(doc.as_table(), &["logging", "http_push"]) {
            for (name, kind, value) in [
                ("enabled", "boolean", json!(false)),
                ("url", "string", json!("")),
                ("source_id", "string", json!("")),
                ("batch_interval_ms", "integer", json!(500)),
                ("batch_size", "integer", json!(100)),
                ("queue_capacity", "integer", json!(10_000)),
                ("spool_directory", "string", json!("push-spool")),
                ("spool_max_bytes", "integer", json!(16 * 1024 * 1024)),
                ("request_timeout_ms", "integer", json!(3_000)),
            ] {
                push_synthesized(
                    &mut fields,
                    profile,
                    &["logging", "http_push"],
                    name,
                    kind,
                    value,
                );
            }
        }
    }
    if profile == Profile::Communicate {
        if let Some(ports) = doc.get("ports").and_then(Item::as_array_of_tables) {
            for (index, port) in ports.iter().enumerate() {
                let Some(sync) = port.get("synchronization").and_then(Item::as_table) else {
                    continue;
                };
                for (name, kind, value) in [
                    ("first_byte_gap_ms", "integer", json!(50)),
                    ("send_on_change", "boolean", json!(false)),
                    ("missing_input_policy", "string", json!("fill_normal")),
                ] {
                    if sync.contains_key(name) {
                        continue;
                    }
                    let key = format!("ports.{}.synchronization.{name}", index + 1);
                    let (label, hint, options, readonly) = metadata(profile, &key);
                    fields.push(Field {
                        path: vec![
                            Segment::Key("ports".into()),
                            Segment::Index(index),
                            Segment::Key("synchronization".into()),
                            Segment::Key(name.into()),
                        ],
                        label: label.into(),
                        hint: hint.into(),
                        section: None,
                        key,
                        kind,
                        value,
                        options,
                        inherited: true,
                        readonly,
                    });
                }
            }
        }
    }
    if fields.len() > 4096 {
        return Err("参数过多，请使用配置原文编辑".into());
    }
    Ok(fields)
}

fn target<'a>(table: &'a mut Table, path: &[Segment]) -> Result<&'a mut Item, String> {
    let Some(Segment::Key(key)) = path.first() else {
        return Err("无效参数路径".into());
    };
    if path.len() == 1 {
        return Ok(table.entry(key).or_insert(Item::None));
    }
    if let Some(Segment::Index(index)) = path.get(1) {
        let item = table.get_mut(key).ok_or("参数表不存在")?;
        let child = item
            .as_array_of_tables_mut()
            .and_then(|v| v.get_mut(*index))
            .ok_or("参数索引无效")?;
        target(child, &path[2..])
    } else {
        let item = table.entry(key).or_insert_with(|| {
            let mut child = Table::new();
            if path.len() > 2 {
                child.set_implicit(true);
            }
            Item::Table(child)
        });
        let child = item.as_table_mut().ok_or("参数不是表")?;
        if path.len() == 2 {
            child.set_implicit(false);
        }
        target(child, &path[1..])
    }
}

fn line_col_at_byte(content: &str, byte_offset: usize) -> (usize, usize) {
    let mut safe = byte_offset.min(content.len());
    while safe > 0 && !content.is_char_boundary(safe) {
        safe -= 1;
    }
    let prefix = &content[..safe];
    let line = prefix.bytes().filter(|&b| b == b'\n').count() + 1;
    let line_start = prefix.rfind('\n').map_or(0, |pos| pos + 1);
    let col = prefix[line_start..].chars().count() + 1;
    (line, col)
}

fn format_toml_parse_error(content: &str, err: &toml_edit::TomlError) -> String {
    let detail = err.message().lines().next().unwrap_or("").trim();
    match err.span() {
        Some(span) => {
            let (line, col) = line_col_at_byte(content, span.start);
            if detail.is_empty() {
                format!("TOML 语法无效（第 {line} 行第 {col} 列），请先在配置原文中修正")
            } else {
                format!(
                    "TOML 语法无效（第 {line} 行第 {col} 列：{detail}），请先在配置原文中修正"
                )
            }
        }
        None if !detail.is_empty() => {
            format!("TOML 语法无效（{detail}），请先在配置原文中修正")
        }
        None => "TOML 语法无效，请先在配置原文中修正".into(),
    }
}

fn is_valid_log_level_token(level: &str) -> bool {
    matches!(
        level.to_ascii_lowercase().as_str(),
        "off" | "error" | "warn" | "warning" | "info" | "debug" | "trace"
    )
}

fn is_valid_log_spec(spec: &str) -> bool {
    let trimmed = spec.trim();
    if trimmed.is_empty() || trimmed.chars().any(char::is_control) {
        return false;
    }
    let directives = match trimmed.split_once('/') {
        Some((directives, filter)) => {
            if filter.trim().is_empty() {
                return false;
            }
            directives.trim()
        }
        None => trimmed,
    };
    if directives.is_empty() {
        return false;
    }
    directives.split(',').all(|part| {
        let part = part.trim();
        if part.is_empty() {
            return false;
        }
        match part.split_once('=') {
            Some((target, level)) => {
                let target = target.trim();
                !target.is_empty()
                    && target
                        .chars()
                        .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | ':' | '-'))
                    && is_valid_log_level_token(level.trim())
            }
            None => is_valid_log_level_token(part),
        }
    })
}

fn normalize_acquisition_log_spec(raw: &str) -> Option<String> {
    let trimmed = raw.trim();
    if trimmed.eq_ignore_ascii_case("warning") {
        return Some("warn".to_string());
    }
    is_valid_log_spec(trimmed).then(|| trimmed.to_string())
}

fn normalize_duplicate_to_stderr(raw: &str) -> Option<&'static str> {
    match raw.trim().to_ascii_lowercase().as_str() {
        "none" | "off" => Some("none"),
        "error" => Some("error"),
        "warn" | "warning" => Some("warn"),
        "info" => Some("info"),
        "debug" => Some("debug"),
        "trace" => Some("trace"),
        "all" => Some("all"),
        _ => None,
    }
}

pub fn prepare(content: &str, edits: &[Edit], profile: Profile) -> Result<Form, String> {
    if content.len() > 2 * 1024 * 1024 || edits.len() > 4096 {
        return Err("配置草稿超限".into());
    }
    let mut doc: DocumentMut = content
        .parse()
        .map_err(|err| format_toml_parse_error(content, &err))?;
    let available = fields(&doc, profile)?;
    let mut seen = HashSet::new();
    for edit in edits {
        if !seen.insert(&edit.path) {
            return Err("重复的参数修改".into());
        }
        let field = available
            .iter()
            .find(|field| field.path == edit.path)
            .ok_or("不支持的参数路径")?;
        if field.readonly {
            return Err(format!("{} 不允许修改", field.label));
        }
        if profile == Profile::Acquisition
            && field.key == "settings.command_interval_ms"
            && !edit.value.as_u64().is_some_and(|value| value <= 60_000)
        {
            return Err("控制命令最小间隔必须为 0–60000 毫秒的整数".into());
        }
        let mut value = if profile == Profile::Acquisition && field.key == "logging.level" {
            let raw = edit
                .value
                .as_str()
                .filter(|s| s.len() <= 8192 && !s.contains('\0'))
                .ok_or("需要有界字符串")?;
            let normalized = normalize_acquisition_log_spec(raw)
                .ok_or_else(|| format!("{} 选项无效", field.label))?;
            toml_edit::Value::from(normalized)
        } else if profile == Profile::Acquisition && field.key == "logging.duplicate_to_stderr" {
            let raw = edit
                .value
                .as_str()
                .filter(|s| s.len() <= 8192 && !s.contains('\0'))
                .ok_or("需要有界字符串")?;
            let normalized = normalize_duplicate_to_stderr(raw)
                .ok_or_else(|| format!("{} 选项无效", field.label))?;
            toml_edit::Value::from(normalized)
        } else {
            let v = match field.kind {
                "integer" => toml_edit::Value::from(edit.value.as_i64().ok_or("需要整数")?),
                "boolean" => toml_edit::Value::from(edit.value.as_bool().ok_or("需要布尔值")?),
                _ => toml_edit::Value::from(
                    edit.value
                        .as_str()
                        .filter(|s| s.len() <= 8192 && !s.contains('\0'))
                        .ok_or("需要有界字符串")?,
                ),
            };
            if !field.options.is_empty() && !field.options.contains(&edit.value) {
                return Err(format!("{} 选项无效", field.label));
            }
            v
        };
        let item = target(doc.as_table_mut(), &edit.path)?;
        if let Some(old) = item.as_value() {
            *value.decor_mut() = old.decor().clone();
        }
        *item = Item::Value(value);
    }
    let fields = fields(&doc, profile)?;
    let content = if edits.is_empty() {
        content.into()
    } else {
        doc.to_string()
    };
    if content.len() > 2 * 1024 * 1024 {
        return Err("生成的配置草稿超限，参数未保存".into());
    }
    Ok(Form { content, fields })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn acquisition_command_interval_default_is_visible_and_edits_preserve_comments() {
        let text = "# current configuration\n[settings]\ntimeout=50 # preserve\n";
        let initial = prepare(text, &[], Profile::Acquisition).unwrap();
        assert_eq!(initial.content, text);
        let interval = initial
            .fields
            .iter()
            .find(|f| f.key == "settings.command_interval_ms")
            .unwrap();
        assert_eq!(interval.value, json!(0));
        assert!(interval.inherited);
        assert!(interval.hint.contains("不改变普通轮询"));
        for value in [0, 500, 60_000] {
            let edit = serde_json::from_value(
                json!({"path":["settings","command_interval_ms"],"value":value}),
            )
            .unwrap();
            let changed = prepare(text, &[edit], Profile::Acquisition).unwrap();
            assert!(changed.content.contains("# preserve"));
            assert!(changed
                .content
                .contains(&format!("command_interval_ms = {value}")));
        }
        let other = prepare("[settings]\ntimeout=50\n", &[], Profile::Communicate).unwrap();
        assert!(!other
            .fields
            .iter()
            .any(|f| f.key == "settings.command_interval_ms"));
    }

    #[test]
    fn acquisition_command_interval_prepare_rejects_invalid_values() {
        for value in [
            json!(-1),
            json!(60_001),
            json!(1.5),
            json!("500"),
            json!(true),
        ] {
            let edit = serde_json::from_value(
                json!({"path":["settings","command_interval_ms"],"value":value}),
            )
            .unwrap();
            assert!(prepare("[settings]\ntimeout=50\n", &[edit], Profile::Acquisition).is_err());
        }
    }

    #[test]
    fn communicate_legacy_deadlines_are_preserved_in_text_but_not_editable() {
        let text = "[[ports]]\nid='sync'\n[ports.synchronization]\ninput_expiry_enabled=true\nsnapshot_max_age_ms=15000\ninput_refresh_interval_ms=5000\n";
        let form = prepare(text, &[], Profile::Communicate).unwrap();
        assert_eq!(form.content, text);
        for key in [
            "input_expiry_enabled",
            "snapshot_max_age_ms",
            "input_refresh_interval_ms",
        ] {
            assert!(!form.fields.iter().any(|f| f.key.ends_with(key)));
            let edit = serde_json::from_value(
                json!({"path":["ports",0,"synchronization",key],"value":false}),
            )
            .unwrap();
            assert!(prepare(text, &[edit], Profile::Communicate).is_err());
        }
    }

    #[test]
    fn communicate_send_policy_defaults_are_typed_and_do_not_rewrite_config_on_read() {
        let text = "[[ports]]\nid='sync'\n[ports.synchronization]\ntransmit_enabled=false # keep\n";
        let form = prepare(text, &[], Profile::Communicate).unwrap();
        assert_eq!(form.content, text);
        for (name, kind, expected) in [
            ("send_on_change", "boolean", json!(false)),
            ("missing_input_policy", "string", json!("fill_normal")),
        ] {
            let field = form.fields.iter().find(|f| f.key.ends_with(name)).unwrap();
            assert!(field.inherited);
            assert_eq!(field.kind, kind);
            assert_eq!(field.value, expected);
            assert!(!field.label.contains("ports."));
        }
        let edits: Vec<Edit> = serde_json::from_value(json!([
            {"path":["ports",0,"synchronization","send_on_change"],"value":true},
            {"path":["ports",0,"synchronization","missing_input_policy"],"value":"require_complete"}
        ]))
        .unwrap();
        let changed = prepare(text, &edits, Profile::Communicate).unwrap();
        assert!(changed.content.contains("send_on_change = true"));
        assert!(changed
            .content
            .contains("missing_input_policy = \"require_complete\""));
        assert!(changed.content.contains("# keep"));
        assert!(!changed.content.contains("snapshot_max_age_ms ="));
        assert_eq!(
            changed
                .fields
                .iter()
                .filter(|f| f.key.ends_with("send_on_change"))
                .count(),
            1
        );
        assert!(!prepare(text, &[], Profile::Acquisition)
            .unwrap()
            .fields
            .iter()
            .any(|f| f.key.ends_with("send_on_change")));
    }

    #[test]
    fn communicate_send_policy_rejects_unsupported_modes_and_wrong_types() {
        let text = "[[ports]]\nid='sync'\n[ports.synchronization]\ntransmit_enabled=false\n";
        for (name, value) in [
            ("send_on_change", json!("true")),
            ("input_expiry_enabled", json!(1)),
            ("missing_input_policy", json!("guess_normal")),
        ] {
            let edit = serde_json::from_value(json!({
                "path":["ports",0,"synchronization",name],"value":value
            }))
            .unwrap();
            assert!(prepare(text, &[edit], Profile::Communicate).is_err());
        }
    }
    #[test]
    fn communicate_receive_help_distinguishes_partial_retention_from_data_liveness() {
        let text =
            "[[ports]]\nframe_timeout_ms=1500\n[ports.synchronization]\nreceive_timeout_ms=15000\n";
        let form = prepare(text, &[], Profile::Communicate).unwrap();
        assert_eq!(form.content, text);
        let frame = form
            .fields
            .iter()
            .find(|f| f.key.ends_with("frame_timeout_ms"))
            .unwrap();
        assert!(frame.label.contains("重同步"));
        assert!(frame.hint.contains("查询型任务仍为严格"));
        let receive = form
            .fields
            .iter()
            .find(|f| f.key.ends_with("receive_timeout_ms"))
            .unwrap();
        assert!(receive.hint.contains("零散字节不续期"));
    }
    #[test]
    fn preserves_comments_and_does_not_materialize_defaults_on_read() {
        let text = "# 现场配置\n[settings]\ntimeout = 50 # 保留\n";
        let initial = prepare(text, &[], Profile::Acquisition).unwrap();
        assert_eq!(initial.content, text);
        let edit: Edit =
            serde_json::from_value(json!({"path":["settings","command_retry_count"],"value":5}))
                .unwrap();
        let result = prepare(text, &[edit], Profile::Acquisition).unwrap();
        assert!(result.content.contains("timeout = 50 # 保留"));
        assert!(result.content.contains("command_retry_count = 5"));
        assert!(!result.content.contains("query_retry_count ="));
    }
    #[test]
    fn array_edits_target_one_port_and_keep_inline_comments() {
        let text = "[[ports]]\nparity='even' # A\n[[ports]]\nparity='odd' # B\n";
        let edit: Edit =
            serde_json::from_value(json!({"path":["ports",1,"parity"],"value":"none"})).unwrap();
        let result = prepare(text, &[edit], Profile::Communicate).unwrap();
        assert!(result.content.contains("parity='even' # A"));
        assert!(result.content.contains("\"none\" # B"));
    }
    #[test]
    fn rejects_unknown_readonly_and_wrong_typed_edits() {
        for (path, value) in [
            (json!(["instance_id"]), json!("other")),
            (json!(["unknown"]), json!(1)),
            (json!(["port"]), json!("wrong")),
        ] {
            let edit = serde_json::from_value(json!({"path":path,"value":value})).unwrap();
            assert!(prepare("instance_id='x'\nport=42\n", &[edit], Profile::Communicate).is_err());
        }
    }

    #[test]
    fn rejects_expanded_draft_over_transport_limit() {
        let text = format!("#{}\nname='x'\n", "x".repeat(2 * 1024 * 1024 - 32));
        let edit =
            serde_json::from_value(json!({"path":["name"],"value":"x".repeat(8192)})).unwrap();
        assert!(prepare(&text, &[edit], Profile::Communicate).is_err());
    }

    #[test]
    fn acquisition_logging_level_aligns_with_compound_spec_and_accepts_valid_custom_specs() {
        let text = "[logging]\nlevel = \"warn,rcd_server=info\"\n";
        let initial = prepare(text, &[], Profile::Acquisition).unwrap();
        let field = initial
            .fields
            .iter()
            .find(|f| f.key == "logging.level")
            .unwrap();
        assert!(field.options.contains(&json!("warn,rcd_server=info")));
        assert!(field.options.contains(&json!("warn,rcd_server=debug")));
        assert!(field.options.contains(&json!("warn,rcd_server=trace")));
        assert!(field.options.contains(&json!("warn")));
        assert!(field.options.contains(&json!("error")));

        // Bare level names, compound specs, and optional /<filter> regex suffixes are all preserved.
        for (input, expected) in [
            ("info", "info"),
            ("debug", "debug"),
            ("trace", "trace"),
            ("warn", "warn"),
            ("warning", "warn"),
            ("error", "error"),
            ("warn,rcd_server=info", "warn,rcd_server=info"),
            ("warn,rcd_server=debug", "warn,rcd_server=debug"),
            ("warn,rcd_server=trace", "warn,rcd_server=trace"),
            (
                "warn,rcd_server=debug,async_opcua=error",
                "warn,rcd_server=debug,async_opcua=error",
            ),
            ("info/serial", "info/serial"),
            (
                "warn,rcd_server=debug/port=COM[0-9]+",
                "warn,rcd_server=debug/port=COM[0-9]+",
            ),
        ] {
            let edit: Edit =
                serde_json::from_value(json!({"path":["logging","level"],"value":input})).unwrap();
            let updated = prepare(text, &[edit], Profile::Acquisition).unwrap();
            assert!(
                updated.content.contains(&format!("level = \"{expected}\"")),
                "input={input} expected={expected} got={}",
                updated.content
            );
        }

        for invalid in [
            "",
            "verbose",
            "rcd_server=nope",
            "warn,\ninfo",
            "bad target=info",
            "/onlyfilter",
            "info/",
            "info/   ",
        ] {
            let edit: Edit =
                serde_json::from_value(json!({"path":["logging","level"],"value":invalid}))
                    .unwrap();
            assert!(
                prepare(text, &[edit], Profile::Acquisition).is_err(),
                "invalid spec {invalid:?} should be rejected"
            );
        }
    }

    #[test]
    fn acquisition_server_serial_and_logging_metadata_match_runtime_contract() {
        let text = r#"
[server]
primary_ip = "192.168.10.40:11001"
secondary_ip = "192.168.10.41:11002"
run_on = "primary"
current_run = "secondary"

[serial]
baud_rate = 28800
data_bits = "Eight"
parity = "None"
stop_bits = "One"
flow_control = "none"

[settings]
timeout = 50
"#;
        let form = prepare(text, &[], Profile::Acquisition).unwrap();
        assert_eq!(form.content, text);

        let by_key = |key: &str| {
            form.fields
                .iter()
                .find(|f| f.key == key)
                .unwrap_or_else(|| panic!("missing field {key}"))
        };

        let baud = by_key("serial.baud_rate");
        assert!(!baud.readonly);
        assert!(baud.hint.contains("rcd*.csv"));
        let baud_edit: Edit =
            serde_json::from_value(json!({"path":["serial","baud_rate"],"value":9600})).unwrap();
        let baud_updated = prepare(text, &[baud_edit], Profile::Acquisition).unwrap();
        assert!(baud_updated.content.contains("baud_rate = 9600"));

        let run_on = by_key("server.run_on");
        let current_run = by_key("server.current_run");
        assert_eq!(run_on.label, "本机部署角色");
        assert!(run_on.hint.contains("OPC UA 广告 IP"));
        assert_eq!(current_run.label, "串口轮询主备角色");
        assert!(current_run.hint.contains("primary=主动轮询串口"));
        assert_eq!(run_on.section, Some("主备与网络"));
        assert_eq!(current_run.section, Some("主备与网络"));

        for key in ["server.primary_ip", "server.secondary_ip"] {
            let field = by_key(key);
            assert_eq!(field.section, Some("主备与网络"));
            assert!(field.hint.contains("OPC UA 广告主机地址"));
            assert!(field.hint.contains("0.0.0.0"));
        }

        let dup = by_key("logging.duplicate_to_stderr");
        assert_eq!(dup.kind, "string");
        assert!(dup.inherited);
        assert_eq!(dup.value, json!("warn"));
        assert_eq!(dup.section, Some("日志"));
        assert!(dup.options.contains(&json!("none")));
        assert!(dup.options.contains(&json!("all")));
        for (alias, expected) in [("off", "none"), ("warning", "warn"), ("WARNING", "warn")] {
            let dup_edit: Edit = serde_json::from_value(
                json!({"path":["logging","duplicate_to_stderr"],"value":alias}),
            )
            .unwrap();
            let dup_updated = prepare(text, &[dup_edit], Profile::Acquisition).unwrap();
            assert!(
                dup_updated
                    .content
                    .contains(&format!("duplicate_to_stderr = \"{expected}\"")),
                "alias={alias} expected={expected} got={}",
                dup_updated.content
            );
        }
        let invalid_dup: Edit = serde_json::from_value(
            json!({"path":["logging","duplicate_to_stderr"],"value":"verbose"}),
        )
        .unwrap();
        assert!(prepare(text, &[invalid_dup], Profile::Acquisition).is_err());

        let batch_interval = by_key("logging.http_push.batch_interval_ms");
        assert_eq!(batch_interval.kind, "integer");
        assert!(batch_interval.inherited);
        assert_eq!(batch_interval.value, json!(500));
        assert_eq!(batch_interval.section, Some("日志"));
        assert_ne!(batch_interval.label, batch_interval.key);

        let calc_mode = by_key("calculation.mode");
        assert_eq!(calc_mode.kind, "string");
        assert!(calc_mode.inherited);
        assert_eq!(calc_mode.value, json!("local"));
        assert_eq!(calc_mode.section, Some("计算"));

        // opc.* entries must not expose Communicate-specific metadata in Acquisition profile.
        let with_opc = format!("{text}\n[opc]\nport = 4842\n");
        let opc_form = prepare(&with_opc, &[], Profile::Acquisition).unwrap();
        let opc_port = opc_form
            .fields
            .iter()
            .find(|f| f.key == "opc.port")
            .unwrap();
        assert_eq!(opc_port.label, "opc.port");
        assert_eq!(opc_port.section, None);
    }

    #[test]
    fn acquisition_synthesized_optional_tables_are_created_losslessly_on_edit() {
        let text = "# 注释保留\n[settings]\ntimeout = 50 # 内联注释\n";
        let initial = prepare(text, &[], Profile::Acquisition).unwrap();
        assert_eq!(initial.content, text);

        // Editing nested [logging.http_push] when [logging] is absent creates only [logging.http_push].
        let push_edits: Vec<Edit> = serde_json::from_value(json!([
            {"path":["logging","http_push","enabled"],"value":true},
            {"path":["logging","http_push","batch_interval_ms"],"value":1000}
        ]))
        .unwrap();
        let with_push = prepare(text, &push_edits, Profile::Acquisition).unwrap();
        assert!(with_push.content.contains("# 注释保留"));
        assert!(with_push.content.contains("timeout = 50 # 内联注释"));
        assert!(with_push.content.contains("[logging.http_push]"));
        assert!(with_push.content.contains("enabled = true"));
        assert!(with_push.content.contains("batch_interval_ms = 1000"));
        assert!(!with_push.content.contains("\n[logging]\n"));
        assert!(!with_push.content.contains("[calculation]"));

        // Subsequent edit to [logging] materializes [logging] cleanly alongside [logging.http_push].
        let logging_and_calc: Vec<Edit> = serde_json::from_value(json!([
            {"path":["logging","duplicate_to_stderr"],"value":"info"},
            {"path":["calculation","mode"],"value":"manager"}
        ]))
        .unwrap();
        let combined = prepare(&with_push.content, &logging_and_calc, Profile::Acquisition).unwrap();
        assert!(combined.content.contains("[logging]"));
        assert!(combined.content.contains("duplicate_to_stderr = \"info\""));
        assert!(combined.content.contains("[logging.http_push]"));
        assert!(combined.content.contains("[calculation]"));
        assert!(combined.content.contains("mode = \"manager\""));
        let reparsed: DocumentMut = combined.content.parse().unwrap();
        assert_eq!(reparsed["logging"]["duplicate_to_stderr"].as_str(), Some("info"));
        assert_eq!(reparsed["logging"]["http_push"]["enabled"].as_bool(), Some(true));
        assert_eq!(
            reparsed["logging"]["http_push"]["batch_interval_ms"].as_integer(),
            Some(1000)
        );
        assert_eq!(reparsed["calculation"]["mode"].as_str(), Some("manager"));
    }

    #[test]
    fn toml_parse_error_preserves_line_and_column() {
        let broken = "[settings]\ntimeout = 50\nbroken = ==\n";
        let err = match prepare(broken, &[], Profile::Acquisition) {
            Ok(_) => panic!("expected TOML parse error"),
            Err(err) => err,
        };
        assert!(err.contains("第 3 行"), "missing line in error: {err}");
        assert!(err.contains("第 10 列"), "missing column in error: {err}");
    }
}
