//! Durable admission fence used by the existing RCD Agent lifecycle protocol.
//! Serial workers hold only memory reservations; persistence runs on the RPC path.
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use std::{
    fs,
    io::Write,
    path::PathBuf,
    sync::{Arc, Mutex},
};

#[derive(Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct Record {
    schema_version: u32,
    gateway_instance_id: String,
    fencing_token: u64,
    deployment_id: String,
    active: bool,
}
struct State {
    record: Record,
    durable: bool,
    pending: u64,
    ports: u64,
    error: String,
}
impl State {
    fn admission_blocked(&self) -> bool {
        self.record.active || !self.durable
    }
}
struct Inner {
    path: PathBuf,
    boot: String,
    state: Mutex<State>,
    transition: Mutex<()>,
}
#[derive(Clone)]
pub struct Gate(Arc<Inner>);
pub struct Admission {
    inner: Arc<Inner>,
    port: bool,
}
impl Drop for Admission {
    fn drop(&mut self) {
        let mut s = self.inner.state.lock().unwrap_or_else(|e| e.into_inner());
        if self.port {
            s.ports -= 1;
        } else {
            s.pending -= 1;
        }
    }
}
#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
#[error("{message}")]
pub struct MaintenanceError {
    pub code: &'static str,
    pub message: String,
}
impl MaintenanceError {
    fn new(code: &'static str, message: impl Into<String>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }
}

const MAX_ID_LEN: usize = 128;
const MAX_LEGACY_ON_DISK_ID_LEN: usize = 256;

fn valid_id_with_max(v: &str, max_len: usize) -> bool {
    !v.is_empty()
        && v.len() <= max_len
        && v.bytes()
            .all(|c| c.is_ascii_alphanumeric() || b"._-".contains(&c))
}

fn valid_legacy_id(v: &str) -> bool {
    valid_id_with_max(v, MAX_LEGACY_ON_DISK_ID_LEN)
}

fn parse_owner_request(request: &Value, max_id_len: usize) -> Result<(&str, u64), MaintenanceError> {
    let schema_version = match request.get("schema_version") {
        None | Some(Value::Null) => 1,
        Some(value) => match value.as_u64() {
            Some(0) => 1,
            Some(version) => version,
            None => {
                return Err(MaintenanceError::new(
                    "invalid_request",
                    "unsupported maintenance schema_version",
                ));
            }
        },
    };
    if schema_version != 1 {
        return Err(MaintenanceError::new(
            "invalid_request",
            "unsupported maintenance schema_version",
        ));
    }
    let deployment = request["deployment_id"]
        .as_str()
        .filter(|s| valid_id_with_max(s, max_id_len))
        .ok_or_else(|| {
            MaintenanceError::new("invalid_request", "invalid maintenance deployment_id")
        })?;
    let token_text = request["fencing_token"]
        .as_str()
        .ok_or_else(|| MaintenanceError::new("invalid_request", "missing maintenance token"))?;
    let token = token_text
        .parse::<u64>()
        .ok()
        .filter(|&v| v > 0 && v.to_string() == token_text)
        .ok_or_else(|| {
            MaintenanceError::new(
                "invalid_request",
                "fencing_token must be positive canonical decimal",
            )
        })?;
    Ok((deployment, token))
}
impl Gate {
    pub fn open(path: PathBuf, gateway: &str) -> Result<Self, String> {
        let record = match fs::symlink_metadata(&path) {
            Ok(meta) if meta.is_file() && meta.len() <= 16384 => {
                let r: Record =
                    serde_json::from_slice(&fs::read(&path).map_err(|e| e.to_string())?)
                        .map_err(|e| e.to_string())?;
                if r.schema_version != 1
                    || r.gateway_instance_id != gateway
                    || (r.fencing_token == 0 && (r.active || !r.deployment_id.is_empty()))
                    || (r.fencing_token > 0 && !valid_legacy_id(&r.deployment_id))
                {
                    return Err("invalid communication maintenance identity/state".into());
                }
                r
            }
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => Record {
                schema_version: 1,
                gateway_instance_id: gateway.into(),
                fencing_token: 0,
                deployment_id: String::new(),
                active: false,
            },
            _ => {
                return Err(
                    "maintenance file is unavailable or is not a regular bounded file".into(),
                )
            }
        };
        use sha2::{Digest, Sha256};
        let boot = format!(
            "{:x}",
            Sha256::digest(
                format!(
                    "{gateway}:{}:{}",
                    std::process::id(),
                    chrono::Utc::now().timestamp_nanos_opt().unwrap_or_default()
                )
                .as_bytes()
            )
        );
        let gate = Self(Arc::new(Inner {
            path,
            boot,
            state: Mutex::new(State {
                record: record.clone(),
                durable: false,
                pending: 0,
                ports: 0,
                error: String::new(),
            }),
            transition: Mutex::new(()),
        }));
        gate.persist(&record)?;
        gate.0
            .state
            .lock()
            .map_err(|_| "maintenance lock poisoned")?
            .durable = true;
        Ok(gate)
    }
    fn persist(&self, record: &Record) -> Result<(), String> {
        let parent = self
            .0
            .path
            .parent()
            .ok_or("maintenance directory missing")?;
        let mut file = tempfile::NamedTempFile::new_in(parent).map_err(|e| e.to_string())?;
        file.write_all(&serde_json::to_vec(record).map_err(|e| e.to_string())?)
            .map_err(|e| e.to_string())?;
        file.as_file().sync_all().map_err(|e| e.to_string())?;
        file.persist(&self.0.path).map_err(|e| e.to_string())?;
        #[cfg(unix)]
        fs::File::open(parent)
            .and_then(|f| f.sync_all())
            .map_err(|e| e.to_string())?;
        Ok(())
    }
    pub fn identity(&self) -> Value {
        let s = self.0.state.lock().unwrap_or_else(|e| e.into_inner());
        json!({"gateway_instance_id":s.record.gateway_instance_id,"boot_id":self.0.boot})
    }
    pub fn snapshot(&self) -> Value {
        let s = self.0.state.lock().unwrap_or_else(|e| e.into_inner());
        self.snapshot_unlocked(&s)
    }
    // No reservation or wait for persistence. During a transition durable is false.
    pub(crate) fn admission_blocked(&self) -> bool {
        self.0.state.lock().map_or(true, |s| s.admission_blocked())
    }
    pub fn admit(&self, port: bool) -> Result<Admission, String> {
        let mut s = self
            .0
            .state
            .lock()
            .map_err(|_| "maintenance lock poisoned")?;
        if s.admission_blocked() {
            return Err("maintenance in progress".into());
        }
        if port {
            s.ports += 1;
        } else {
            s.pending += 1;
        }
        Ok(Admission {
            inner: self.0.clone(),
            port,
        })
    }
    pub fn authorize(&self, request: &Value) -> Result<(), MaintenanceError> {
        let expected_gateway = request["expected_gateway_instance_id"]
            .as_str()
            .ok_or_else(|| {
                MaintenanceError::new("invalid_request", "missing expected_gateway_instance_id")
            })?;
        let expected_boot = request["expected_boot_id"].as_str().ok_or_else(|| {
            MaintenanceError::new("invalid_request", "missing expected_boot_id")
        })?;
        let s = self
            .0
            .state
            .lock()
            .map_err(|_| MaintenanceError::new("unavailable", "maintenance lock poisoned"))?;
        if expected_gateway != s.record.gateway_instance_id || expected_boot != self.0.boot {
            return Err(MaintenanceError::new(
                "conflict",
                "maintenance target/boot changed",
            ));
        }
        Ok(())
    }
    pub fn check_owner(&self, request: &Value) -> Result<(), MaintenanceError> {
        let (deployment, token) = parse_owner_request(request, MAX_LEGACY_ON_DISK_ID_LEN)?;
        self.authorize(request)?;
        let s = self
            .0
            .state
            .lock()
            .map_err(|_| MaintenanceError::new("unavailable", "maintenance lock poisoned"))?;
        if !s.durable {
            return Err(MaintenanceError::new(
                "persistence_failed",
                "maintenance state is not durable",
            ));
        }
        if !s.record.active
            || s.record.deployment_id != deployment
            || s.record.fencing_token != token
        {
            return Err(MaintenanceError::new(
                "conflict",
                "maintenance fence owner does not match",
            ));
        }
        if s.pending != 0 || s.ports != 0 {
            return Err(MaintenanceError::new(
                "busy",
                "accepted operations have not drained",
            ));
        }
        Ok(())
    }
    pub fn change(&self, request: &Value, enter: bool) -> Result<Value, MaintenanceError> {
        let (deployment, token) = parse_owner_request(request, MAX_LEGACY_ON_DISK_ID_LEN)?;
        self.authorize(request)?;
        let _transition = self
            .0
            .transition
            .try_lock()
            .map_err(|_| MaintenanceError::new("busy", "maintenance transition busy"))?;
        let next = {
            let mut s = self
                .0
                .state
                .lock()
                .map_err(|_| MaintenanceError::new("unavailable", "maintenance lock poisoned"))?;
            if enter {
                let same_active_owner = s.record.active
                    && s.record.deployment_id == deployment
                    && s.record.fencing_token == token;
                if deployment.len() > MAX_ID_LEN && !same_active_owner {
                    return Err(MaintenanceError::new(
                        "invalid_request",
                        "invalid maintenance deployment_id",
                    ));
                }
                if !s.durable && !s.record.active {
                    return Err(MaintenanceError::new(
                        "persistence_failed",
                        "unknown maintenance state; reconcile storage before restarting",
                    ));
                }
                if s.record.active {
                    if s.record.deployment_id != deployment || s.record.fencing_token != token {
                        return Err(MaintenanceError::new(
                            "conflict",
                            "another maintenance fence owns this gateway",
                        ));
                    }
                    if s.durable {
                        return Ok(self.snapshot_unlocked(&s));
                    }
                } else if s.record.fencing_token.checked_add(1) != Some(token) {
                    return Err(MaintenanceError::new(
                        "conflict",
                        "fencing token must be the next generation",
                    ));
                }
                let mut next = s.record.clone();
                next.active = true;
                next.deployment_id = deployment.into();
                next.fencing_token = token;
                // Block atomically with admission and record in-memory owner before
                // persistence so the same owner can retry and recover from a
                // transient persistence failure.
                s.record = next.clone();
                s.durable = false;
                next
            } else {
                if s.record.deployment_id != deployment || s.record.fencing_token != token {
                    return Err(MaintenanceError::new(
                        "conflict",
                        "maintenance fence owner changed",
                    ));
                }
                if !s.durable {
                    return Err(MaintenanceError::new(
                        "persistence_failed",
                        "maintenance state is not durable",
                    ));
                }
                if !s.record.active {
                    return Ok(self.snapshot_unlocked(&s));
                }
                if s.pending != 0 || s.ports != 0 {
                    return Err(MaintenanceError::new(
                        "busy",
                        "accepted operations have not drained",
                    ));
                }
                let mut next = s.record.clone();
                next.active = false;
                // Admission remains blocked (active stays true) until release commits.
                s.durable = false;
                next
            }
        };
        let result = self.persist(&next);
        let mut s = self
            .0
            .state
            .lock()
            .map_err(|_| MaintenanceError::new("unavailable", "maintenance lock poisoned"))?;
        if let Err(e) = result {
            s.durable = false;
            s.error = e.clone();
            return Err(MaintenanceError::new("persistence_failed", e));
        }
        s.record = next;
        s.durable = true;
        s.error.clear();
        Ok(self.snapshot_unlocked(&s))
    }
    fn snapshot_unlocked(&self, s: &State) -> Value {
        json!({"schema_version":1,"gateway_instance_id":s.record.gateway_instance_id,"boot_id":self.0.boot,
            "deployment_id":s.record.deployment_id,"fencing_token":s.record.fencing_token.to_string(),
            "active":s.record.active,"admission_blocked":s.admission_blocked(),"durable":s.durable,
            "pending_admissions":s.pending,"pending_port_operations":s.ports,"drained":s.record.active && s.durable && s.pending==0 && s.ports==0,"error":s.error})
    }
}
