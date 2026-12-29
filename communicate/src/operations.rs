//! Operations v1 configuration and Agent-coordinated maintenance. Writes are
//! CAS, validated across both bound files,
//! backed up and atomic. They never change the running serial/OPC state.
use crate::config::{self, LoadedConfig};
mod config_set;
mod profiles;
use serde::Serialize;
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    fs::{self, File, OpenOptions},
    io::{self, Read, Write},
    path::{Path, PathBuf},
    sync::{Arc, Mutex},
};

const MAX_BYTES: usize = 2 * 1024 * 1024;
const MAX_CONFIG_FILE_BYTES: usize = config::MAX_CONFIG_BYTES as usize;
const MAX_POINTS_FILE_BYTES: usize = config::MAX_POINTS_BYTES as usize;
const MAX_BACKUPS_PER_FILE: usize = 30;
pub const URI: &str = "urn:SerialServer:operations";

#[derive(Debug, Serialize, thiserror::Error)]
#[error("{message}")]
pub struct Error {
    pub code: &'static str,
    pub message: String,
}
impl Error {
    fn new(code: &'static str, message: impl Into<String>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }
}
impl From<io::Error> for Error {
    fn from(error: io::Error) -> Self {
        Self::new(
            if error.kind() == io::ErrorKind::NotFound {
                "not_found"
            } else {
                "io_error"
            },
            error.to_string(),
        )
    }
}
impl From<crate::maintenance::MaintenanceError> for Error {
    fn from(error: crate::maintenance::MaintenanceError) -> Self {
        Self::new(error.code, error.message)
    }
}
type Result<T> = std::result::Result<T, Error>;

#[derive(Clone)]
pub struct Operations(
    Arc<Mutex<Repository>>,
    crate::maintenance::Gate,
    Option<(Arc<config::Config>, Arc<crate::points::PointStore>)>,
);
struct Repository {
    files: BTreeMap<&'static str, PathBuf>,
    active: BTreeMap<&'static str, String>,
    backups: PathBuf,
    instance_id: String,
    points_file: PathBuf,
    opc: config::OpcConfig,
}
fn digest(bytes: &[u8]) -> String {
    format!("{:x}", Sha256::digest(bytes))
}
fn text<'a>(request: &'a Value, key: &str) -> Result<&'a str> {
    request
        .get(key)
        .and_then(Value::as_str)
        .ok_or_else(|| Error::new("invalid_request", format!("缺少 {key}")))
}
fn regular(path: &Path) -> Result<()> {
    if !fs::symlink_metadata(path)?.file_type().is_file() {
        return Err(Error::new(
            "invalid_request",
            "配置必须为普通文件，不能为链接",
        ));
    }
    Ok(())
}
fn read_bounded(path: &Path, max_bytes: usize, limit_message: &str) -> Result<String> {
    regular(path)?;
    if path.canonicalize()?.parent() != path.parent() {
        return Err(Error::new("invalid_request", "配置目录发生替换"));
    }
    let before = fs::symlink_metadata(path)?;
    let file = File::open(path)?;
    let opened = file.metadata()?;
    let mut value = String::new();
    file.take(max_bytes as u64 + 1).read_to_string(&mut value)?;
    regular(path)?;
    let after = fs::symlink_metadata(path)?;
    if value.len() > max_bytes {
        return Err(Error::new("too_large", limit_message));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::MetadataExt;
        if (before.dev(), before.ino()) != (opened.dev(), opened.ino())
            || (opened.dev(), opened.ino()) != (after.dev(), after.ino())
        {
            return Err(Error::new("conflict", "配置文件在打开期间被替换"));
        }
    }
    if !opened.is_file()
        || path.canonicalize()?.parent() != path.parent()
        || before.len() != after.len()
        || before.modified()? != after.modified()?
        || after.len() != value.len() as u64
    {
        return Err(Error::new("conflict", "读取期间配置已变化"));
    }
    Ok(value)
}
fn read_web(path: &Path) -> Result<String> {
    read_bounded(path, MAX_BYTES, "配置文件最大 2 MiB")
}
fn directory(path: &Path) -> Result<PathBuf> {
    fs::create_dir_all(path)?;
    if !fs::symlink_metadata(path)?.file_type().is_dir() {
        return Err(Error::new("invalid_request", "配置备份目录不能为链接"));
    }
    Ok(path.canonicalize()?)
}
fn sync_dir(path: &Path) -> Result<()> {
    #[cfg(unix)]
    File::open(path)?.sync_all()?;
    #[cfg(not(unix))]
    let _ = path;
    Ok(())
}

fn write_lock(backups: &Path) -> Result<File> {
    let path = backups.join("write.lock");
    if path.exists() {
        regular(&path)?;
    }
    let file = OpenOptions::new()
        .create(true)
        .truncate(false)
        .read(true)
        .write(true)
        .open(path)?;
    fs2::FileExt::try_lock_exclusive(&file)
        .map_err(|_| Error::new("conflict", "另一个配置保存正在进行"))?;
    Ok(file)
}

/// Recover a previously accepted configuration set before loading either file.
/// The caller must hold the instance runtime lock.
pub fn recover_configuration(path: &Path, state: &Path) -> Result<()> {
    config_set::recover(path, state)
}

pub fn ensure_configuration_complete(path: &Path) -> Result<()> {
    if config_set::pending(path) {
        return Err(Error::new(
            "conflict",
            "成套配置保存尚未完成，需启动程序恢复；禁止读取混合配置",
        ));
    }
    Ok(())
}

impl Operations {
    pub fn open(path: &Path, state: &Path, loaded: &LoadedConfig) -> Result<Self> {
        regular(path)?;
        let path = path.canonicalize()?;
        let point_path = if loaded.config.points_file.is_absolute() {
            loaded.config.points_file.clone()
        } else {
            path.parent()
                .ok_or_else(|| Error::new("invalid_request", "配置目录无效"))?
                .join(&loaded.config.points_file)
        };
        regular(&point_path)?;
        let point_path = point_path.canonicalize()?;
        if path == point_path {
            return Err(Error::new("invalid_request", "主配置和点表必须不同"));
        }
        let files = BTreeMap::from([("config.toml", path), ("points.csv", point_path)]);
        let mut active = BTreeMap::from([
            ("config.toml", digest(loaded.config_text.as_bytes())),
            ("points.csv", digest(loaded.points_text.as_bytes())),
        ]);
        let set = config_set::Contents {
            config_toml: loaded.config_text.clone(),
            points_csv: loaded.points_text.clone(),
        }
        .render()?;
        active.insert(config_set::NAME, digest(set.as_bytes()));
        let backups = directory(&state.join("config-backups"))?;
        let gate = crate::maintenance::Gate::open(
            state.join("maintenance.json"),
            &loaded.config.instance_id,
        )
        .map_err(|e| Error::new("unavailable", e))?;
        Ok(Self(
            Arc::new(Mutex::new(Repository {
                files,
                active,
                backups,
                instance_id: loaded.config.instance_id.clone(),
                points_file: loaded.config.points_file.clone(),
                opc: loaded.config.opc.clone(),
            })),
            gate,
            None,
        ))
    }
    pub fn capabilities() -> Value {
        json!({"schema_version":1,"features":["configuration","configuration_forms","configuration_set","communication_profiles","maintenance_gate_v1","maintenance_config_guard_v1","maintenance_identity_v1"],"max_config_bytes":MAX_BYTES,"max_log_bytes":0,"configuration_apply":"restart"})
    }
    pub fn with_diagnostics(
        mut self,
        config: config::Config,
        store: Arc<crate::points::PointStore>,
    ) -> Self {
        self.2 = Some((Arc::new(config), store));
        self
    }
    pub fn published_capabilities(&self) -> Value {
        let mut value = Self::capabilities();
        if self.2.is_some() {
            if let Some(features) = value["features"].as_array_mut() {
                features.push(json!("communication_diagnostics"));
            }
        }
        value
    }
    pub fn execute_json(&self, input: &str) -> String {
        let result = if input.len() > 13 * 1024 * 1024 {
            Err(Error::new("too_large", "请求过大"))
        } else {
            serde_json::from_str(input)
                .map_err(|_| Error::new("invalid_request", "无效 JSON"))
                .and_then(|value| self.execute(&value))
        };
        match result {
            Ok(value) => json!({"ok":true,"result":value}),
            Err(error) => json!({"ok":false,"error":error}),
        }
        .to_string()
    }
    pub fn execute(&self, request: &Value) -> Result<Value> {
        if matches!(
            request["action"].as_str(),
            Some("communication_status" | "communication_points" | "communication_frames")
        ) {
            return self.communication(request);
        }
        match request["action"].as_str() {
            Some("maintenance_identity") => return Ok(self.1.identity()),
            Some("maintenance_status") => return Ok(self.1.snapshot()),
            Some("enter_maintenance") => return self.1.change(request, true).map_err(Into::into),
            Some("leave_maintenance") => return self.1.change(request, false).map_err(Into::into),
            Some("validate_maintenance_configs") => {
                self.1.check_owner(request)?;
                let expected = request["expected_config_revisions"]
                    .as_object()
                    .filter(|v| !v.is_empty() && v.len() <= 3)
                    .ok_or_else(|| Error::new("invalid_request", "需要保存后的配置版本"))?;
                {
                    let repo = self
                        .0
                        .lock()
                        .map_err(|_| Error::new("unavailable", "配置锁不可用"))?;
                    // A durable pending intent can change the files during startup.
                    // Never approve today's hash while recovery will load another set.
                    ensure_configuration_complete(&repo.files["config.toml"])?;
                    let contents = repo.contents()?;
                    for (name, revision) in expected {
                        let actual = match name.as_str() {
                            "config.toml" => digest(contents.config_toml.as_bytes()),
                            "points.csv" => digest(contents.points_csv.as_bytes()),
                            config_set::NAME => digest(contents.render()?.as_bytes()),
                            _ => return Err(Error::new("invalid_request", "未公布的配置文件")),
                        };
                        if revision.as_str() != Some(actual.as_str()) {
                            return Err(Error::new("conflict", "保存后配置已变化，未重启程序"));
                        }
                    }
                    config::parse(&contents.config_toml, &contents.points_csv)
                        .and_then(|c| repo.validate_bindings(&c.config))
                        .map_err(|e| Error::new("invalid_request", e.to_string()))?;
                }
                self.1.check_owner(request)?;
                return Ok(self.1.snapshot());
            }
            _ => {}
        }
        let _admission = if request["action"] == "write_config" {
            Some(self.1.admit(false).map_err(|e| Error::new("busy", e))?)
        } else {
            None
        };
        self.0
            .lock()
            .map_err(|_| Error::new("unavailable", "配置锁不可用"))?
            .execute(request)
    }
    pub fn maintenance(&self) -> crate::maintenance::Gate {
        self.1.clone()
    }
    fn communication(&self, request: &Value) -> Result<Value> {
        let (config, store) = self
            .2
            .as_ref()
            .ok_or_else(|| Error::new("unsupported", "此进程未接入通信诊断"))?;
        if request["action"] == "communication_status" {
            return crate::diagnostics::status(config, store)
                .map_err(|e| Error::new("unavailable", e));
        }
        let port = text(request, "port_id")?;
        if !config.ports.iter().any(|p| p.id == port) {
            return Err(Error::new("not_found", "未知通信串口"));
        }
        let direction = request
            .get("direction")
            .and_then(Value::as_str)
            .unwrap_or("");
        if !matches!(direction, "" | "rx" | "tx") {
            return Err(Error::new("invalid_request", "方向必须为rx或tx"));
        }
        let number = |name: &str, default: u64, max: u64| -> Result<usize> {
            let value = request
                .get(name)
                .map(|v| {
                    v.as_u64()
                        .ok_or_else(|| Error::new("invalid_request", "分页参数必须为非负整数"))
                })
                .transpose()?
                .unwrap_or(default);
            if value > max {
                return Err(Error::new("invalid_request", "分页参数超限"));
            }
            Ok(value as usize)
        };
        let offset = number("offset", 0, 25_000)?;
        let limit = number(
            "limit",
            25,
            if request["action"] == "communication_frames" {
                50
            } else {
                200
            },
        )?;
        if limit == 0 {
            return Err(Error::new("invalid_request", "每页数量必须大于0"));
        }
        if request["action"] == "communication_points" {
            if request
                .get("generation")
                .and_then(Value::as_str)
                .is_some_and(|v| !v.is_empty() && v != store.diagnostics.generation)
            {
                return Err(Error::new("conflict", "通信程序已重启，请刷新状态"));
            }
            let query = request.get("query").and_then(Value::as_str).unwrap_or("");
            if query.len() > 256 {
                return Err(Error::new("too_large", "搜索条件超限"));
            }
            return crate::diagnostics::points(
                config, store, port, direction, query, offset, limit,
            )
            .map_err(|e| Error::new("unavailable", e));
        }
        let before = request
            .get("before_sequence")
            .map(|v| {
                v.as_str()
                    .and_then(|s| s.parse::<u64>().ok().filter(|n| n.to_string() == s))
                    .ok_or_else(|| Error::new("invalid_request", "无效报文快照编号"))
            })
            .transpose()?
            .unwrap_or(0);
        let generation = request
            .get("generation")
            .and_then(Value::as_str)
            .unwrap_or("");
        if generation.len() > 128 {
            return Err(Error::new("invalid_request", "无效进程代次"));
        }
        store
            .diagnostics
            .frames(port, direction, offset, limit, before, generation)
            .map_err(|e| Error::new("conflict", e))
    }
}

impl Repository {
    fn read_internal_file(&self, name: &str) -> Result<String> {
        let path = self
            .files
            .get(name)
            .ok_or_else(|| Error::new("not_found", "只能访问公布的配置文件"))?;
        match name {
            "config.toml" => read_bounded(path, MAX_CONFIG_FILE_BYTES, "主配置最大 1 MiB"),
            "points.csv" => read_bounded(path, MAX_POINTS_FILE_BYTES, "点表最大 8 MiB"),
            _ => read_web(path),
        }
    }
    fn contents(&self) -> Result<config_set::Contents> {
        Ok(config_set::Contents {
            config_toml: self.read_internal_file("config.toml")?,
            points_csv: self.read_internal_file("points.csv")?,
        })
    }
    fn current(&self, name: &str) -> Result<String> {
        if name == config_set::NAME {
            let rendered = self.contents()?.render()?;
            if rendered.len() > MAX_BYTES {
                return Err(Error::new("too_large", "成套配置最大 2 MiB"));
            }
            Ok(rendered)
        } else {
            let path = self
                .files
                .get(name)
                .ok_or_else(|| Error::new("not_found", "只能访问公布的配置文件"))?;
            read_web(path)
        }
    }
    fn metadata(&self, name: &str, content: &str) -> Value {
        let revision = digest(content.as_bytes());
        let active = &self.active[name];
        json!({"name":name,"kind":if name==config_set::NAME {"成套配置（主配置＋点表）"} else if name=="config.toml" {"application"} else {"point_csv"},"size_bytes":content.len(),"revision":revision,"active_revision":active,"restart_required":revision!=*active})
    }
    fn backup_dir(&self, name: &str) -> Result<PathBuf> {
        directory(&self.backups.join(name))
    }
    fn prune_backups(&self, name: &str, keep: usize, protect_id: &str) {
        let Ok(dir) = self.backup_dir(name) else {
            return;
        };
        let Ok(entries) = fs::read_dir(&dir) else {
            return;
        };
        let mut candidates: Vec<(std::time::SystemTime, String, PathBuf)> = Vec::new();
        for entry in entries.flatten() {
            let id = entry.file_name().to_string_lossy().into_owned();
            if id.len() != 64 || !id.bytes().all(|b| b.is_ascii_hexdigit()) {
                continue;
            }
            if !entry.file_type().is_ok_and(|ft| ft.is_file()) {
                continue;
            }
            if id == protect_id {
                continue;
            }
            let modified = entry
                .metadata()
                .and_then(|m| m.modified())
                .unwrap_or(std::time::UNIX_EPOCH);
            candidates.push((modified, id, entry.path()));
        }
        let protected_present = !protect_id.is_empty()
            && fs::symlink_metadata(dir.join(protect_id)).is_ok_and(|m| m.file_type().is_file());
        let keep_others = if protected_present {
            keep.saturating_sub(1)
        } else {
            keep
        };
        if candidates.len() <= keep_others {
            return;
        }
        candidates.sort_by(|a, b| b.0.cmp(&a.0).then_with(|| b.1.cmp(&a.1)));
        let mut removed = false;
        for (_, _, path) in candidates.into_iter().skip(keep_others) {
            match fs::remove_file(&path) {
                Ok(()) => removed = true,
                Err(error) => {
                    log::warn!("failed to prune old config backup {}: {error}", path.display());
                }
            }
        }
        if !removed {
            return;
        }
        if let Err(error) = sync_dir(&dir) {
            log::warn!(
                "failed to sync backup directory {}: {error}",
                dir.display()
            );
        }
    }
    fn document(&self, name: &str, backup: Option<&str>) -> Result<Value> {
        let current = self.current(name)?;
        let mut result = self.metadata(name, &current);
        let dir = self.backup_dir(name)?;
        let content = if let Some(id) = backup {
            if id.len() != 64 || !id.bytes().all(|b| b.is_ascii_hexdigit()) {
                return Err(Error::new("invalid_request", "无效备份编号"));
            }
            let bytes = read_web(&dir.join(id))?;
            if digest(bytes.as_bytes()) != id {
                return Err(Error::new("invalid_request", "备份摘要不符"));
            }
            result["viewing_backup_id"] = json!(id);
            result["backup_revision"] = json!(id);
            bytes
        } else {
            current
        };
        let mut backups = Vec::new();
        for entry in fs::read_dir(dir)? {
            let entry = entry?;
            let id = entry.file_name().to_string_lossy().into_owned();
            if id.len() != 64
                || !id.bytes().all(|b| b.is_ascii_hexdigit())
                || !entry.file_type()?.is_file()
            {
                continue;
            }
            let meta = entry.metadata()?;
            let date: chrono::DateTime<chrono::Utc> = meta.modified()?.into();
            backups.push(json!({"id":id,"created_at":date.to_rfc3339(),"size_bytes":meta.len()}));
        }
        backups.sort_by(|a, b| b["created_at"].as_str().cmp(&a["created_at"].as_str()));
        result["backups_truncated"] = json!(backups.len() > 200);
        backups.truncate(200);
        result["backups"] = json!(backups);
        result["content"] = json!(content);
        Ok(result)
    }
    fn validate(&self, name: &str, content: &str) -> Result<Value> {
        if content.len() > MAX_BYTES || content.contains('\0') {
            return Err(Error::new("too_large", "配置超限或包含 NUL"));
        }
        if name == config_set::NAME {
            let contents = config_set::Contents::parse(content)?;
            return self.validate_pair(&contents.config_toml, &contents.points_csv);
        }
        let other_name = if name == "config.toml" {
            "points.csv"
        } else {
            "config.toml"
        };
        let other = self.read_internal_file(other_name)?;
        let (config_text, points_text) = if name == "config.toml" {
            (content, other.as_str())
        } else {
            (other.as_str(), content)
        };
        self.validate_pair(config_text, points_text)
    }
    fn validate_pair(&self, config_text: &str, points_text: &str) -> Result<Value> {
        let result = config::parse(config_text, points_text)
            .and_then(|loaded| self.validate_bindings(&loaded.config));
        let errors = result
            .err()
            .map(|error| error.to_string().chars().take(1024).collect::<String>())
            .into_iter()
            .collect::<Vec<_>>();
        Ok(json!({"valid":errors.is_empty(),"errors":errors,"warnings":[],"restart_required":true}))
    }
    fn validate_bindings(
        &self,
        candidate: &config::Config,
    ) -> std::result::Result<(), config::ConfigError> {
        if candidate.instance_id != self.instance_id || candidate.points_file != self.points_file {
            return Err(config::ConfigError::Invalid(
                "远程修改不得改变 instance_id 或 points_file 文件绑定".into(),
            ));
        }
        if candidate.opc != self.opc {
            return Err(config::ConfigError::Invalid(
                "OPC监听、广告地址、端口及安全配置属于固定运维连接，不能通过网页保存或安全重启更改；需维护人员成套调整来源与Agent绑定".into(),
            ));
        }
        config::validate_adapters(candidate)
    }
    fn execute(&mut self, request: &Value) -> Result<Value> {
        ensure_configuration_complete(&self.files["config.toml"])?;
        let action = text(request, "action")?;
        if action == "list_configs" {
            let contents = self.contents()?;
            let mut items = Vec::new();
            let mut readonly_items = Vec::new();
            for (name, content) in [
                ("config.toml", contents.config_toml.as_str()),
                ("points.csv", contents.points_csv.as_str()),
            ] {
                let mut entry = self.metadata(name, content);
                if content.len() <= MAX_BYTES {
                    items.push(entry);
                } else {
                    entry["readonly"] = json!(true);
                    entry["reason"] = json!("exceeds_web_limit");
                    readonly_items.push(entry);
                }
            }
            if contents.config_toml.len() <= MAX_BYTES && contents.points_csv.len() <= MAX_BYTES {
                let set = contents.render()?;
                if set.len() <= MAX_BYTES {
                    items.push(self.metadata(config_set::NAME, &set));
                }
            }
            let mut response = json!({"items": items});
            if !readonly_items.is_empty() {
                response["readonly_items"] = json!(readonly_items);
            }
            return Ok(response);
        }
        let name = text(request, "name")?;
        if name == config_set::NAME {
            return match action {
                "read_config" => {
                    self.document(name, request.get("backup_id").and_then(Value::as_str))
                }
                "validate_config" => self.validate(name, text(request, "content")?),
                "write_config" => self.write_set(
                    text(request, "content")?,
                    text(request, "expected_revision")?,
                ),
                "prepare_config" => {
                    let edits: Vec<rcd_config_form::Edit> =
                        serde_json::from_value(request.get("edits").cloned().unwrap_or(json!([])))
                            .map_err(|_| Error::new("invalid_request", "参数格式无效"))?;
                    profiles::prepare(text(request, "content")?, edits)
                }
                _ => Err(Error::new("unsupported", "成套配置请编辑原文、校验后保存")),
            };
        }
        let path = self
            .files
            .get(name)
            .ok_or_else(|| Error::new("not_found", "只能访问公布的配置文件"))?
            .clone();
        match action {
            "read_config" => self.document(name, request.get("backup_id").and_then(Value::as_str)),
            "validate_config" => self.validate(name, text(request, "content")?),
            "prepare_config" => {
                if name != "config.toml" {
                    return Err(Error::new("unsupported", "点表请使用 CSV 原文编辑"));
                }
                let edits: Vec<rcd_config_form::Edit> =
                    serde_json::from_value(request.get("edits").cloned().unwrap_or(json!([])))
                        .map_err(|_| Error::new("invalid_request", "参数格式无效"))?;
                let form = rcd_config_form::prepare(
                    text(request, "content")?,
                    &edits,
                    rcd_config_form::Profile::Communicate,
                )
                .map_err(|e| Error::new("invalid_request", e))?;
                serde_json::to_value(form)
                    .map_err(|_| Error::new("operation_failed", "草稿编码失败"))
            }
            "write_config" => {
                let content = text(request, "content")?;
                let expected = text(request, "expected_revision")?;
                let parent = path
                    .parent()
                    .ok_or_else(|| Error::new("invalid_request", "配置路径无效"))?;
                let _lock = write_lock(&self.backups)?;
                let old = read_web(&path)?;
                if digest(old.as_bytes()) != expected {
                    return Err(Error::new("conflict", "配置版本已变化，请核对最新文件"));
                }
                let sibling = if name == "config.toml" {
                    "points.csv"
                } else {
                    "config.toml"
                };
                let sibling_before = self.read_internal_file(sibling)?;
                if self.validate(name, content)?["valid"] != true {
                    return Err(Error::new(
                        "invalid_request",
                        "配置校验失败，请先校验草稿查看详情",
                    ));
                }
                if content == old {
                    return self.document(name, None);
                }
                let backup_path = self.backup_dir(name)?.join(expected);
                if backup_path.exists() {
                    if read_web(&backup_path)? != old {
                        return Err(Error::new("conflict", "已有备份内容不符"));
                    }
                } else {
                    let mut backup =
                        tempfile::NamedTempFile::new_in(backup_path.parent().unwrap())?;
                    backup.write_all(old.as_bytes())?;
                    backup.as_file().sync_all()?;
                    backup
                        .persist_noclobber(&backup_path)
                        .map_err(|e| Error::from(e.error))?;
                    sync_dir(backup_path.parent().unwrap())?;
                }
                let mut temporary = tempfile::NamedTempFile::new_in(parent)?;
                temporary
                    .as_file()
                    .set_permissions(fs::metadata(&path)?.permissions())?;
                temporary.write_all(content.as_bytes())?;
                temporary.as_file().sync_all()?;
                if read_web(&path)? != old || self.read_internal_file(sibling)? != sibling_before {
                    return Err(Error::new("conflict", "保存期间配置集被外部修改"));
                }
                temporary.persist(&path).map_err(|e| Error::from(e.error))?;
                sync_dir(parent)?;
                self.prune_backups(name, MAX_BACKUPS_PER_FILE, expected);
                self.document(name, None)
            }
            _ => Err(Error::new("unsupported", "未提供此运维功能")),
        }
    }
    fn write_set(&self, content: &str, expected: &str) -> Result<Value> {
        let _lock = write_lock(&self.backups)?;
        ensure_configuration_complete(&self.files["config.toml"])?;
        let before = self.contents()?;
        let old = before.render()?;
        if old.len() > MAX_BYTES {
            return Err(Error::new("too_large", "成套配置最大 2 MiB"));
        }
        if digest(old.as_bytes()) != expected {
            return Err(Error::new(
                "conflict",
                "主配置或点表已变化，请重新读取成套配置",
            ));
        }
        let after = config_set::Contents::parse(content)?;
        if self.validate_pair(&after.config_toml, &after.points_csv)?["valid"] != true {
            return Err(Error::new(
                "invalid_request",
                "成套配置校验失败，请先校验草稿查看详情",
            ));
        }
        if after.render()?.len() > MAX_BYTES {
            return Err(Error::new("too_large", "成套配置最大 2 MiB"));
        }
        if before == after {
            return self.set_receipt(content);
        }
        let backup = self.backup_dir(config_set::NAME)?.join(expected);
        if backup.exists() {
            if read_web(&backup)? != old {
                return Err(Error::new("conflict", "已有成套备份内容不符"));
            }
        } else {
            let mut tmp = tempfile::NamedTempFile::new_in(backup.parent().unwrap())?;
            tmp.write_all(old.as_bytes())?;
            tmp.as_file().sync_all()?;
            tmp.persist_noclobber(&backup)
                .map_err(|e| Error::from(e.error))?;
            sync_dir(backup.parent().unwrap())?;
        }
        if self.contents()? != before {
            return Err(Error::new("conflict", "保存期间配置集被外部修改"));
        }
        config_set::commit(
            &self.files["config.toml"],
            &self.files["points.csv"],
            before,
            after,
        )?;
        self.prune_backups(config_set::NAME, MAX_BACKUPS_PER_FILE, expected);
        self.set_receipt(content)
    }
    fn set_receipt(&self, submitted: &str) -> Result<Value> {
        let mut result = self.document(config_set::NAME, None)?;
        // Operations v1 requires exact submitted text in a write receipt.
        // The opaque revision identifies the pair, not wrapper formatting.
        result["content"] = json!(submitted);
        result["size_bytes"] = json!(submitted.len());
        Ok(result)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn configuration_set_changes_role_without_invalid_intermediate_configuration() {
        let dir = tempfile::tempdir().unwrap();
        let config = include_str!("../examples/unit1-receiver.toml")
            .replace("unit1-receiver.csv", "points.csv");
        fs::write(dir.path().join("config.toml"), &config).unwrap();
        fs::write(
            dir.path().join("points.csv"),
            include_str!("../examples/unit1-receiver.csv"),
        )
        .unwrap();
        let loaded = config::load(&dir.path().join("config.toml")).unwrap();
        let ops = Operations::open(
            &dir.path().join("config.toml"),
            &dir.path().join("state"),
            &loaded,
        )
        .unwrap();
        let initial = ops
            .execute(&json!({"action":"read_config", "name":config_set::NAME}))
            .unwrap();
        let next = config_set::Contents {
            config_toml: include_str!("../examples/unit9-receiver.toml")
                .replace("unit9-receiver.csv", "points.csv")
                .replace(
                    "instance_id = \"unit9-receiver\"",
                    "instance_id = \"unit1-receiver\"",
                ),
            points_csv: include_str!("../examples/unit9-receiver.csv").into(),
        };
        assert_eq!(
            ops.execute(
                &json!({"action":"validate_config","name":"config.toml","content":next.config_toml})
            )
            .unwrap()["valid"],
            false
        );
        assert_eq!(
            ops.execute(
                &json!({"action":"validate_config","name":"points.csv","content":next.points_csv})
            )
            .unwrap()["valid"],
            false
        );
        let content = next.render().unwrap();
        assert_eq!(
            ops.execute(
                &json!({"action":"validate_config","name":config_set::NAME,"content":content})
            )
            .unwrap()["valid"],
            true
        );
        let request = json!({"action":"write_config","name":config_set::NAME,"content":content,"expected_revision":initial["revision"]});
        let saved = ops.execute(&request).unwrap();
        assert_eq!(saved["restart_required"], true);
        assert_eq!(saved["active_revision"], initial["active_revision"]);
        assert_eq!(
            fs::read_to_string(dir.path().join("config.toml")).unwrap(),
            next.config_toml
        );
        assert_eq!(
            fs::read_to_string(dir.path().join("points.csv")).unwrap(),
            next.points_csv
        );
        config::load(&dir.path().join("config.toml")).unwrap();
        assert_eq!(ops.execute(&request).unwrap_err().code, "conflict");
        let backup = ops.execute(&json!({"action":"read_config","name":config_set::NAME,"backup_id":initial["revision"]})).unwrap();
        assert_eq!(backup["content"], initial["content"]);
        let restored = ops.execute(&json!({"action":"write_config","name":config_set::NAME,"content":backup["content"],"expected_revision":saved["revision"]})).unwrap();
        assert_eq!(restored["restart_required"], false);
    }

    #[test]
    fn configuration_set_checks_both_revisions_and_rejects_invalid_pair() {
        let (_dir, ops) = fixture();
        let initial = ops
            .execute(&json!({"action":"read_config","name":config_set::NAME}))
            .unwrap();
        let wrapper_only = format!(
            "# caller formatting\n{}",
            initial["content"].as_str().unwrap()
        );
        let echoed = ops.execute(&json!({"action":"write_config","name":config_set::NAME,"content":wrapper_only,"expected_revision":initial["revision"]})).unwrap();
        assert_eq!(echoed["content"], wrapper_only);
        assert_eq!(echoed["size_bytes"], wrapper_only.len());
        assert_eq!(echoed["revision"], initial["revision"]);
        let mut set = config_set::Contents::parse(initial["content"].as_str().unwrap()).unwrap();
        set.points_csv = "bad".into();
        assert!(ops.execute(&json!({"action":"write_config","name":config_set::NAME,"content":set.render().unwrap(),"expected_revision":initial["revision"]})).is_err());
        assert_eq!(
            ops.execute(&json!({"action":"read_config","name":config_set::NAME}))
                .unwrap()["revision"],
            initial["revision"]
        );
        let single = ops
            .execute(&json!({"action":"read_config","name":"points.csv"}))
            .unwrap();
        ops.execute(&json!({"action":"write_config","name":"points.csv","content":format!("{}\n",single["content"].as_str().unwrap()),"expected_revision":single["revision"]})).unwrap();
        assert_eq!(ops.execute(&json!({"action":"write_config","name":config_set::NAME,"content":initial["content"],"expected_revision":initial["revision"]})).unwrap_err().code,"conflict");
    }
    pub(super) fn fixture() -> (tempfile::TempDir, Operations) {
        let dir = tempfile::tempdir().unwrap();
        fs::write(
            dir.path().join("config.toml"),
            include_str!("../examples/config.toml"),
        )
        .unwrap();
        fs::write(
            dir.path().join("points.csv"),
            include_str!("../examples/points.csv"),
        )
        .unwrap();
        let loaded = config::load(&dir.path().join("config.toml")).unwrap();
        let ops = Operations::open(
            &dir.path().join("config.toml"),
            &dir.path().join("state"),
            &loaded,
        )
        .unwrap();
        (dir, ops)
    }
    #[test]
    fn save_is_cas_backed_up_and_restart_only() {
        let (_dir, ops) = fixture();
        let initial = ops
            .execute(&json!({"action":"read_config","name":"config.toml"}))
            .unwrap();
        let draft = format!("{}\n# changed\n", initial["content"].as_str().unwrap());
        let req = json!({"action":"write_config","name":"config.toml","content":draft,"expected_revision":initial["revision"]});
        let result = ops.execute(&req).unwrap();
        assert_eq!(result["restart_required"], true);
        assert_eq!(result["active_revision"], initial["revision"]);
        assert_eq!(result["backups"].as_array().unwrap().len(), 1);
        assert_eq!(ops.execute(&req).unwrap_err().code, "conflict");
        let backup=ops.execute(&json!({"action":"read_config","name":"config.toml","backup_id":initial["revision"]})).unwrap();
        assert_eq!(backup["content"], initial["content"]);
        assert_eq!(backup["revision"], result["revision"]);
    }
    #[test]
    fn rejects_paths_identity_changes_and_unimplemented_protocol() {
        let (_dir, ops) = fixture();
        assert!(ops
            .execute(&json!({"action":"read_config","name":"../config.toml"}))
            .is_err());
        let initial = ops
            .execute(&json!({"action":"read_config","name":"config.toml"}))
            .unwrap();
        for content in [
            initial["content"]
                .as_str()
                .unwrap()
                .replace("communicate-example", "other"),
            initial["content"]
                .as_str()
                .unwrap()
                .replace("enabled = false", "enabled = true"),
        ] {
            let result = ops
                .execute(
                    &json!({"action":"validate_config","name":"config.toml","content":content}),
                )
                .unwrap();
            assert_eq!(result["valid"], false);
        }
    }
    #[test]
    fn rejects_bad_points_without_replacing_file() {
        let (_dir, ops) = fixture();
        let initial = ops
            .execute(&json!({"action":"read_config","name":"points.csv"}))
            .unwrap();
        let error=ops.execute(&json!({"action":"write_config","name":"points.csv","content":"bad","expected_revision":initial["revision"]})).unwrap_err();
        assert_eq!(error.code, "invalid_request");
        assert_eq!(
            ops.execute(&json!({"action":"read_config","name":"points.csv"}))
                .unwrap()["content"],
            initial["content"]
        );
    }

    #[test]
    fn refuses_toml_exceeding_startup_limit_before_save() {
        let (_dir, ops) = fixture();
        let initial = ops
            .execute(&json!({"action":"read_config","name":"config.toml"}))
            .unwrap();
        let content = format!(
            "{}\n#{}\n",
            initial["content"].as_str().unwrap(),
            "x".repeat(1024 * 1024)
        );
        let validation = ops
            .execute(&json!({"action":"validate_config","name":"config.toml","content":content}))
            .unwrap();
        assert_eq!(validation["valid"], false);
        let error = ops.execute(&json!({"action":"write_config","name":"config.toml","content":content,"expected_revision":initial["revision"]})).unwrap_err();
        assert_eq!(error.code, "invalid_request");
        assert_eq!(
            ops.execute(&json!({"action":"read_config","name":"config.toml"}))
                .unwrap()["revision"],
            initial["revision"]
        );
    }
    #[test]
    #[cfg(unix)]
    fn rejects_replaced_config_symlinks() {
        let (dir, ops) = fixture();
        let path = dir.path().join("config.toml");
        let moved = dir.path().join("other.toml");
        fs::rename(&path, &moved).unwrap();
        std::os::unix::fs::symlink(&moved, &path).unwrap();
        assert!(ops
            .execute(&json!({"action":"read_config","name":"config.toml"}))
            .is_err());
    }

    fn large_points_csv(rows: usize) -> String {
        use std::fmt::Write as _;
        let desc = "d".repeat(900);
        let mut csv = String::from("name,task_id,data_type,description\n");
        for i in 0..rows {
            let _ = writeln!(csv, "P_{i:05},example-task,UInt32,{desc}");
        }
        csv
    }

    #[test]
    fn large_points_csv_allows_listing_config_editing_and_maintenance_validation() {
        let dir = tempfile::tempdir().unwrap();
        let config_text = include_str!("../examples/config.toml");
        let points_text = large_points_csv(2500);
        assert!(points_text.len() > MAX_BYTES);
        assert!(points_text.len() <= MAX_POINTS_FILE_BYTES);
        fs::write(dir.path().join("config.toml"), config_text).unwrap();
        fs::write(dir.path().join("points.csv"), &points_text).unwrap();
        let loaded = config::load(&dir.path().join("config.toml")).unwrap();
        let ops = Operations::open(
            &dir.path().join("config.toml"),
            &dir.path().join("state"),
            &loaded,
        )
        .unwrap();

        let listed = ops.execute(&json!({"action":"list_configs"})).unwrap();
        let items = listed["items"].as_array().unwrap();
        assert_eq!(items.len(), 1);
        assert_eq!(items[0]["name"], "config.toml");
        let readonly = listed["readonly_items"].as_array().unwrap();
        assert_eq!(readonly.len(), 1);
        assert_eq!(readonly[0]["name"], "points.csv");
        assert_eq!(readonly[0]["readonly"], true);

        assert_eq!(
            ops.execute(&json!({"action":"read_config","name":"points.csv"}))
                .unwrap_err()
                .code,
            "too_large"
        );
        assert_eq!(
            ops.execute(&json!({"action":"read_config","name":config_set::NAME}))
                .unwrap_err()
                .code,
            "too_large"
        );

        let initial = ops
            .execute(&json!({"action":"read_config","name":"config.toml"}))
            .unwrap();
        let updated = format!("{}\n# edited with large points\n", initial["content"].as_str().unwrap());
        assert_eq!(
            ops.execute(&json!({"action":"validate_config","name":"config.toml","content":updated}))
                .unwrap()["valid"],
            true
        );
        let saved = ops
            .execute(&json!({"action":"write_config","name":"config.toml","content":updated,"expected_revision":initial["revision"]}))
            .unwrap();
        assert_eq!(saved["restart_required"], true);

        let identity = ops
            .execute(&json!({"action":"maintenance_identity"}))
            .unwrap();
        let mut req = json!({
            "schema_version": 1,
            "action": "enter_maintenance",
            "expected_gateway_instance_id": identity["gateway_instance_id"],
            "expected_boot_id": identity["boot_id"],
            "deployment_id": "large-points-test",
            "fencing_token": "1"
        });
        ops.execute(&req).unwrap();
        req["action"] = json!("validate_maintenance_configs");
        req["expected_config_revisions"] = json!({"config.toml": saved["revision"]});
        ops.execute(&req).unwrap();
    }

    #[test]
    fn combined_configs_over_web_limit_still_pass_maintenance_validation() {
        let dir = tempfile::tempdir().unwrap();
        let config_text = format!(
            "{}\n#{}\n",
            include_str!("../examples/config.toml"),
            "c".repeat(200_000)
        );
        let points_text = large_points_csv(2100);
        assert!(config_text.len() <= MAX_CONFIG_FILE_BYTES);
        assert!(points_text.len() <= MAX_BYTES);
        assert!(config_text.len() + points_text.len() > MAX_BYTES);
        fs::write(dir.path().join("config.toml"), &config_text).unwrap();
        fs::write(dir.path().join("points.csv"), &points_text).unwrap();
        let loaded = config::load(&dir.path().join("config.toml")).unwrap();
        let ops = Operations::open(
            &dir.path().join("config.toml"),
            &dir.path().join("state"),
            &loaded,
        )
        .unwrap();

        let listed = ops.execute(&json!({"action":"list_configs"})).unwrap();
        let names: Vec<_> = listed["items"]
            .as_array()
            .unwrap()
            .iter()
            .map(|item| item["name"].as_str().unwrap())
            .collect();
        assert_eq!(names, vec!["config.toml", "points.csv"]);
        assert_eq!(
            ops.execute(&json!({"action":"read_config","name":config_set::NAME}))
                .unwrap_err()
                .code,
            "too_large"
        );

        let identity = ops
            .execute(&json!({"action":"maintenance_identity"}))
            .unwrap();
        let mut req = json!({
            "schema_version": 1,
            "action": "enter_maintenance",
            "expected_gateway_instance_id": identity["gateway_instance_id"],
            "expected_boot_id": identity["boot_id"],
            "deployment_id": "combined-limit-test",
            "fencing_token": "1"
        });
        ops.execute(&req).unwrap();
        req["action"] = json!("validate_maintenance_configs");
        req["expected_config_revisions"] = json!({
            "config.toml": digest(config_text.as_bytes()),
            "points.csv": digest(points_text.as_bytes())
        });
        ops.execute(&req).unwrap();
    }

    #[test]
    fn operations_maps_maintenance_error_codes_accurately() {
        let (dir, ops) = fixture();
        let identity = ops
            .execute(&json!({"action":"maintenance_identity"}))
            .unwrap();
        let unsupported_schema = json!({
            "schema_version": 2,
            "action": "enter_maintenance",
            "expected_gateway_instance_id": identity["gateway_instance_id"],
            "expected_boot_id": identity["boot_id"],
            "deployment_id": "op-test",
            "fencing_token": "1"
        });
        assert_eq!(
            ops.execute(&unsupported_schema).unwrap_err().code,
            "invalid_request"
        );

        let state_file = dir.path().join("state").join("maintenance.json");
        fs::remove_file(&state_file).unwrap();
        fs::create_dir(&state_file).unwrap();
        let enter = json!({
            "schema_version": 1,
            "action": "enter_maintenance",
            "expected_gateway_instance_id": identity["gateway_instance_id"],
            "expected_boot_id": identity["boot_id"],
            "deployment_id": "op-test",
            "fencing_token": "1"
        });
        assert_eq!(
            ops.execute(&enter).unwrap_err().code,
            "persistence_failed"
        );
        let mut other_owner = enter.clone();
        other_owner["deployment_id"] = json!("other-owner");
        assert_eq!(ops.execute(&other_owner).unwrap_err().code, "conflict");

        fs::remove_dir(&state_file).unwrap();
        ops.execute(&enter).unwrap();
        let mut leave = enter.clone();
        leave["action"] = json!("leave_maintenance");
        ops.execute(&leave).unwrap();
    }

    #[test]
    fn backup_retention_prunes_old_files_after_save() {
        let (dir, ops) = fixture();
        let mut current = ops
            .execute(&json!({"action":"read_config","name":"config.toml"}))
            .unwrap();
        let base = current["content"].as_str().unwrap().to_owned();
        let mut last_expected = String::new();
        for i in 0..(MAX_BACKUPS_PER_FILE + 5) {
            let expected = current["revision"].as_str().unwrap().to_owned();
            let draft = format!("{base}\n# save-{i}\n");
            current = ops
                .execute(&json!({
                    "action": "write_config",
                    "name": "config.toml",
                    "content": draft,
                    "expected_revision": expected
                }))
                .unwrap();
            last_expected = expected;
        }
        let backup_dir = dir
            .path()
            .join("state")
            .join("config-backups")
            .join("config.toml");
        let count = fs::read_dir(&backup_dir)
            .unwrap()
            .flatten()
            .filter(|e| e.file_type().is_ok_and(|ft| ft.is_file()))
            .count();
        assert_eq!(count, MAX_BACKUPS_PER_FILE);
        assert!(ops
            .execute(&json!({
                "action": "read_config",
                "name": "config.toml",
                "backup_id": last_expected
            }))
            .is_ok());
    }
}
