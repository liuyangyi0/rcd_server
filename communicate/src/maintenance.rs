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
fn valid_id(v: &str) -> bool {
    !v.is_empty()
        && v.len() <= 256
        && v.bytes()
            .all(|c| c.is_ascii_alphanumeric() || b"._-".contains(&c))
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
                    || (r.fencing_token > 0 && !valid_id(&r.deployment_id))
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
    pub fn authorize(&self, request: &Value) -> Result<(), String> {
        let s = self
            .0
            .state
            .lock()
            .map_err(|_| "maintenance lock poisoned")?;
        if request["expected_gateway_instance_id"].as_str() != Some(&s.record.gateway_instance_id)
            || request["expected_boot_id"].as_str() != Some(&self.0.boot)
        {
            return Err("maintenance target/boot changed".into());
        }
        Ok(())
    }
    pub fn check_owner(&self, request: &Value) -> Result<(), String> {
        self.authorize(request)?;
        let s = self
            .0
            .state
            .lock()
            .map_err(|_| "maintenance lock poisoned")?;
        if !s.durable
            || !s.record.active
            || s.pending != 0
            || s.ports != 0
            || request["deployment_id"].as_str() != Some(&s.record.deployment_id)
            || request["fencing_token"].as_str() != Some(&s.record.fencing_token.to_string())
        {
            return Err("maintenance owner/token is not drained".into());
        }
        Ok(())
    }
    pub fn change(&self, request: &Value, enter: bool) -> Result<Value, String> {
        self.authorize(request)?;
        let _transition = self
            .0
            .transition
            .try_lock()
            .map_err(|_| "maintenance transition busy")?;
        let deployment = request["deployment_id"]
            .as_str()
            .filter(|s| valid_id(s))
            .ok_or("invalid maintenance operation")?;
        let token = request["fencing_token"]
            .as_str()
            .ok_or("missing maintenance token")?;
        let next = {
            let mut s = self
                .0
                .state
                .lock()
                .map_err(|_| "maintenance lock poisoned")?;
            if !s.durable {
                return Err("maintenance storage not reconciled".into());
            }
            if s.record.active {
                if s.record.deployment_id != deployment
                    || s.record.fencing_token.to_string() != token
                {
                    return Err("maintenance operation occupied".into());
                }
                if enter {
                    return Ok(self.snapshot_unlocked(&s));
                }
                if s.pending != 0 || s.ports != 0 {
                    return Err("maintenance not drained".into());
                }
            } else if !enter {
                if s.record.deployment_id == deployment
                    && s.record.fencing_token.to_string() == token
                {
                    return Ok(self.snapshot_unlocked(&s));
                }
                return Err("stale maintenance release".into());
            } else if token
                != s.record
                    .fencing_token
                    .checked_add(1)
                    .ok_or("maintenance generation exhausted")?
                    .to_string()
            {
                return Err("maintenance generation changed".into());
            }
            let mut next = s.record.clone();
            if enter {
                next.fencing_token = next
                    .fencing_token
                    .checked_add(1)
                    .ok_or("maintenance generation exhausted")?;
                next.deployment_id = deployment.into();
            }
            next.active = enter;
            s.durable = false; // Blocks admissions until persistence has completed.
            next
        };
        let result = self.persist(&next);
        let mut s = self
            .0
            .state
            .lock()
            .map_err(|_| "maintenance lock poisoned")?;
        if let Err(e) = result {
            s.error = e.clone();
            return Err(e);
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
