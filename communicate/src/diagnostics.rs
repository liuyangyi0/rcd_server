//! Bounded, process-local observations. Never performs serial, file or network I/O.
use crate::{
    config::Config,
    points::{PointStore, Sample, Value as PointValue},
    unit_report::Layout,
};
use chrono::{DateTime, Utc};
use serde::Serialize;
use serde_json::{json, Value};
use std::{
    collections::{BTreeMap, VecDeque},
    sync::Mutex,
};

pub const FRAME_CAPACITY: usize = 128;
pub const CAPTURE_BYTES: usize = 4096;

#[derive(Clone, Default, Serialize)]
pub struct Traffic {
    pub received_bytes: u64,
    pub completed_transmit_bytes: u64,
    pub decoded_frames: u64,
    pub decode_errors: u64,
    pub last_byte_at: Option<DateTime<Utc>>,
    pub last_decoded_at: Option<DateTime<Utc>>,
    pub last_transmit_at: Option<DateTime<Utc>>,
}

#[derive(Clone, Serialize)]
pub struct Frame {
    pub id: String,
    pub port_id: String,
    pub direction: String,
    pub state: String,
    pub observed_at: DateTime<Utc>,
    pub finished_at: Option<DateTime<Utc>>,
    pub wire_length: usize,
    pub wire_hex: String,
    pub payload_length: usize,
    pub block_id: Option<u16>,
    pub payload_hex: String,
    pub truncated: bool,
    pub error: String,
}

struct State {
    sequence: u64,
    evicted: u64,
    frames: VecDeque<Frame>,
    ports: BTreeMap<String, Traffic>,
    active_tx: BTreeMap<String, (String, usize)>,
}

pub struct Diagnostics {
    pub(crate) generation: String,
    state: Mutex<State>,
}

impl Diagnostics {
    pub fn new(config: &Config) -> Self {
        Self {
            generation: format!(
                "{}-{}",
                std::process::id(),
                Utc::now().timestamp_nanos_opt().unwrap_or_default()
            ),
            state: Mutex::new(State {
                sequence: 0,
                evicted: 0,
                frames: VecDeque::new(),
                active_tx: BTreeMap::new(),
                ports: config
                    .ports
                    .iter()
                    .map(|p| (p.id.clone(), Traffic::default()))
                    .collect(),
            }),
        }
    }

    pub fn received(&self, port: &str, bytes: usize) {
        if let Ok(mut state) = self.state.lock() {
            if let Some(p) = state.ports.get_mut(port) {
                p.received_bytes = p.received_bytes.saturating_add(bytes as u64);
                p.last_byte_at = Some(Utc::now());
            }
        }
    }

    pub fn record(
        &self,
        port: &str,
        direction: &str,
        stage: &str,
        wire: &[u8],
        payload: &[u8],
        error: &str,
    ) -> String {
        let mut entry = Frame {
            id: String::new(),
            port_id: port.into(),
            direction: direction.into(),
            state: stage.into(),
            observed_at: Utc::now(),
            finished_at: None,
            wire_length: wire.len(),
            wire_hex: crate::unit_report::hex(&wire[..wire.len().min(CAPTURE_BYTES)]),
            payload_length: payload.len(),
            block_id: payload.get(..2).map(|b| u16::from_le_bytes([b[0], b[1]])),
            payload_hex: crate::unit_report::hex(&payload[..payload.len().min(CAPTURE_BYTES)]),
            truncated: wire.len() > CAPTURE_BYTES || payload.len() > CAPTURE_BYTES,
            error: error.chars().take(1024).collect(),
        };
        let Ok(mut state) = self.state.lock() else {
            return String::new();
        };
        let Some(p) = state.ports.get_mut(port) else {
            return String::new();
        };
        if direction == "rx" && stage == "decoded" {
            p.decoded_frames = p.decoded_frames.saturating_add(1);
            p.last_decoded_at = Some(entry.observed_at);
        } else if direction == "rx" && !matches!(stage, "fragment" | "ignored") {
            p.decode_errors = p.decode_errors.saturating_add(1);
        }
        state.sequence = state.sequence.saturating_add(1);
        entry.id = state.sequence.to_string();
        let id = entry.id.clone();
        if direction == "tx" && stage == "writing" {
            state
                .active_tx
                .insert(port.into(), (id.clone(), wire.len()));
        }
        if state.frames.len() == FRAME_CAPACITY {
            state.frames.pop_front();
            state.evicted = state.evicted.saturating_add(1);
        }
        state.frames.push_back(entry);
        id
    }

    pub fn finish_tx(&self, id: &str, port: &str, stage: &str, error: &str) {
        if let Ok(mut state) = self.state.lock() {
            let Some((active_id, length)) = state.active_tx.get(port).cloned() else {
                return;
            };
            if active_id != id {
                return;
            }
            if let Some(frame) = state
                .frames
                .iter_mut()
                .find(|f| f.id == id && f.port_id == port && f.direction == "tx")
            {
                // Terminal observations are immutable; repeated cleanup cannot count twice.
                if matches!(frame.state.as_str(), "complete" | "uncertain" | "not_sent") {
                    return;
                }
                frame.state = stage.into();
                frame.error = error.chars().take(1024).collect();
                if matches!(stage, "complete" | "uncertain" | "not_sent") {
                    frame.finished_at = Some(Utc::now());
                }
            }
            if matches!(stage, "complete" | "uncertain" | "not_sent") {
                state.active_tx.remove(port);
            }
            if stage == "complete" {
                if let Some(p) = state.ports.get_mut(port) {
                    p.completed_transmit_bytes =
                        p.completed_transmit_bytes.saturating_add(length as u64);
                    p.last_transmit_at = Some(Utc::now());
                }
            }
        }
    }

    pub fn traffic(&self, port: &str) -> Traffic {
        self.state
            .lock()
            .ok()
            .and_then(|s| s.ports.get(port).cloned())
            .unwrap_or_default()
    }

    pub fn frames(
        &self,
        port: &str,
        direction: &str,
        offset: usize,
        limit: usize,
        before: u64,
        generation: &str,
    ) -> Result<Value, String> {
        if !matches!(direction, "" | "rx" | "tx") || limit == 0 {
            return Err("无效报文筛选或分页".into());
        }
        let limit = limit.min(50);
        if !generation.is_empty() && generation != self.generation {
            return Err("通信进程已重启，请刷新报文窗口".into());
        }
        let s = self.state.lock().map_err(|_| "诊断缓存不可用")?;
        if !s.ports.contains_key(port) {
            return Err("未知通信串口".into());
        }
        let upper = if before == 0 {
            s.sequence
        } else {
            before.min(s.sequence)
        };
        let selected: Vec<_> = s
            .frames
            .iter()
            .rev()
            .filter(|f| {
                f.port_id == port
                    && (direction.is_empty() || f.direction == direction)
                    && f.id.parse::<u64>().is_ok_and(|id| id <= upper)
            })
            .collect();
        let items: Vec<_> = selected
            .iter()
            .skip(offset)
            .take(limit)
            .map(|f| (*f).clone())
            .collect();
        Ok(
            json!({"generation":self.generation,"snapshot_sequence":upper.to_string(),"capacity":FRAME_CAPACITY,
            "evicted":s.evicted,"total":selected.len(),"offset":offset,"limit":limit,"items":items,"captured_at":Utc::now()}),
        )
    }
}

fn value(value: PointValue) -> Value {
    match value {
        PointValue::Boolean(v) => json!(v),
        PointValue::UInt32(v) => json!(v),
        PointValue::String(v) => json!(v),
        PointValue::Float(v) => json!(v),
        PointValue::Double(v) => json!(v),
    }
}

fn matches_point(name: &str, description: &str, needle: &str) -> bool {
    let name = name.to_lowercase();
    name.contains(needle)
        || description.to_lowercase().contains(needle)
        || ((name.starts_with("data.") || name.starts_with("rcdsync."))
            && name.replace('.', "_").contains(needle))
}

fn point(name: &str, description: &str, direction: &str, writable: bool, sample: Sample) -> Value {
    let data_type = format!("{:?}", sample.value.data_type());
    json!({"name":name,"node_id":format!("ns=2;s={name}"),"description":description,"direction":direction,
        "data_type":data_type,"writable":writable,"value":value(sample.value),"quality":format!("{:?}",sample.quality),
        "source_timestamp":sample.source_timestamp,"error":sample.error})
}

pub fn status(config: &Config, store: &PointStore) -> Result<Value, String> {
    let mut ports = Vec::new();
    for p in &config.ports {
        let runtime = store.port(&p.id).map_err(|e| e.to_string())?;
        let tx = p
            .synchronization
            .as_ref()
            .map(|_| {
                store
                    .synchronization
                    .status(&p.id)
                    .and_then(|s| serde_json::from_str::<Value>(&s).map_err(|e| e.to_string()))
            })
            .transpose()?;
        ports.push(json!({"port_id":p.id,"device":p.device,"enabled":p.enabled,"baud_rate":p.baud_rate,
            "data_bits":p.data_bits,"parity":format!("{:?}",p.parity).to_lowercase(),"stop_bits":p.stop_bits,
            "tasks":p.tasks.iter().map(|t| json!({"id":t.id,"enabled":t.enabled,"protocol":t.protocol})).collect::<Vec<_>>(),
            "receive_state":runtime.state,"last_error":runtime.last_error,"last_success_at":runtime.last_success_at,
            "reconnects":runtime.reconnects,"rejected_frames":runtime.rejected_frames,"discarded_bytes":runtime.discarded_bytes,
            "partial_timeouts":runtime.partial_timeouts,"traffic":store.diagnostics.traffic(&p.id),"transmit":tx}));
    }
    Ok(
        json!({"schema_version":1,"instance_id":config.instance_id,"software_version":crate::build_info::current().version,
        "captured_at":Utc::now(),"generation":store.diagnostics.generation,"ports":ports}),
    )
}

pub fn points(
    config: &Config,
    store: &PointStore,
    port: &str,
    direction: &str,
    query: &str,
    offset: usize,
    limit: usize,
) -> Result<Value, String> {
    let p = config
        .ports
        .iter()
        .find(|p| p.id == port)
        .ok_or("未知通信串口")?;
    let needle = query.to_lowercase();
    let mut rows = Vec::new();
    if direction != "tx" {
        let selected: Vec<_> = store
            .definitions()
            .filter(|d| p.tasks.iter().any(|t| t.id == d.task_id))
            .collect();
        let samples = store.samples_for(&selected).map_err(|e| e.to_string())?;
        for (d, sample) in selected.into_iter().zip(samples) {
            if matches_point(&d.name, &d.description, &needle) {
                rows.push(point(&d.name, &d.description, "rx", false, sample));
            }
        }
    }
    if direction != "rx" {
        if let Some(settings) = &p.synchronization {
            if let Some(layout) = Layout::from_protocol(&settings.transmit_protocol) {
                let fields = layout.transmit_definitions(port);
                let (writable, samples) = store.synchronization.field_samples(port, &fields)?;
                for (d, sample) in fields.into_iter().zip(samples) {
                    if matches_point(&d.name, &d.description, &needle) {
                        rows.push(point(&d.name, &d.description, "tx", writable, sample));
                    }
                }
            }
        }
    }
    rows.sort_by(|a, b| a["name"].as_str().cmp(&b["name"].as_str()));
    Ok(
        json!({"generation":store.diagnostics.generation,"total":rows.len(),"offset":offset,"limit":limit,"items":rows.into_iter().skip(offset).take(limit).collect::<Vec<_>>(),"captured_at":Utc::now()}),
    )
}
