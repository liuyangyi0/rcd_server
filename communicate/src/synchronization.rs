//! Periodic bidirectional data synchronization, not control command retries.
//! One serial owner receives continuously and yields its transmit slot to an
//! in-progress peer frame. Configured defaults may complete missing inputs;
//! synthesized values remain distinguishable from supplied observations.
use crate::{
    config::{Config, ConfigError, PortConfig},
    frame::{FrameDecoder, Limits},
    points::{PointStore, Quality},
    poller::PollTask,
    protocol::Response,
    serial::{self, Transport},
    unit_report::Layout,
};
use serde::Deserialize;
use std::{
    collections::BTreeMap,
    io,
    sync::Mutex,
    time::{Duration, Instant},
};
use tokio_util::sync::CancellationToken;

#[derive(Clone, Copy, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum MissingInputPolicy {
    RequireComplete,
    #[default]
    FillNormal,
}
impl MissingInputPolicy {
    fn as_str(self) -> &'static str {
        match self {
            Self::RequireComplete => "require_complete",
            Self::FillNormal => "fill_normal",
        }
    }
}

#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Settings {
    pub transmit_enabled: bool,
    #[serde(default)]
    pub send_on_change: bool,
    #[serde(default)]
    pub missing_input_policy: MissingInputPolicy,
    // Accept older config files without applying their retired input deadlines.
    #[serde(default, rename = "input_expiry_enabled")]
    _legacy_input_expiry: Option<bool>,
    pub transmit_protocol: String,
    #[serde(default = "default_first_byte_gap")]
    pub first_byte_gap_ms: u64,
    pub send_interval_ms: u64,
    pub initial_delay_ms: u64,
    pub idle_gap_ms: u64,
    pub receive_timeout_ms: u64,
    #[serde(default, rename = "input_refresh_interval_ms")]
    _legacy_input_refresh: Option<u64>,
    #[serde(default, rename = "snapshot_max_age_ms")]
    _legacy_input_timeout: Option<u64>,
}
fn default_first_byte_gap() -> u64 {
    50
}

pub fn validate_port(port: &PortConfig) -> Result<(), ConfigError> {
    let known = port
        .tasks
        .iter()
        .filter(|t| Layout::from_protocol(&t.protocol).is_some())
        .count();
    let reject = |s: &str| ConfigError::Invalid(format!("port {}: {s}", port.id));
    if known > 0 && (known != 1 || port.tasks.len() != 1 || port.synchronization.is_none()) {
        return Err(reject(
            "unit reports need one task and explicit synchronization settings",
        ));
    }
    let Some(settings) = &port.synchronization else {
        return Ok(());
    };
    if port.id.contains('.') {
        return Err(reject("synchronization port id must not contain '.'"));
    }
    let receive = port
        .tasks
        .first()
        .and_then(|t| Layout::from_protocol(&t.protocol));
    let transmit = Layout::from_protocol(&settings.transmit_protocol);
    if known != 1 || receive.is_none() || transmit.is_none() || receive == transmit {
        return Err(reject(
            "synchronization requires opposite supported receive/transmit layouts",
        ));
    }
    if !(5..=500).contains(&settings.first_byte_gap_ms) {
        return Err(reject(
            "首字节发送间隔 first_byte_gap_ms 必须为 5–500 ms（默认 50 ms）",
        ));
    }
    if !(100..=3_600_000).contains(&settings.send_interval_ms)
        || settings.initial_delay_ms >= settings.send_interval_ms
        || !(1..=60_000).contains(&settings.idle_gap_ms)
        || settings.idle_gap_ms >= settings.send_interval_ms
        || !(100..=3_600_000).contains(&settings.receive_timeout_ms)
        || settings.receive_timeout_ms < port.frame_timeout_ms
        || port.max_payload_bytes
            < receive
                .unwrap()
                .payload_len()
                .max(transmit.unwrap().payload_len())
    {
        return Err(reject(
            "invalid synchronization deadlines or payload capacity",
        ));
    }
    // Worst case is an uncompressed snapshot. Never accept a configuration
    // that only works while the payload happens to compress well.
    if port.max_frame_bytes < transmit.unwrap().payload_len() + 10
        || port.max_frame_bytes < receive.unwrap().payload_len() + 10
    {
        return Err(reject(
            "frame capacity must fit the full uncompressed snapshot",
        ));
    }
    Ok(())
}

struct Slot {
    settings: Settings,
    enabled: bool,
    revision: u64,
    raw_snapshot_at: Option<Instant>,
    sent: u64,
    error: String,
    fields: BTreeMap<String, (crate::points::Value, chrono::DateTime<chrono::Utc>)>,
    field_payload: Vec<u8>,
    atomic_mode: bool,
    required_inputs: usize,
    last_sent: Option<PreparedPayload>,
    transmit_state: &'static str,
    tx_result_unknown: bool,
    fault_admission: Option<crate::maintenance::Admission>,
}
pub struct Mailboxes(
    Mutex<BTreeMap<String, Slot>>,
    Mutex<Option<crate::maintenance::Gate>>,
);
impl Mailboxes {
    pub fn set_maintenance(&self, gate: crate::maintenance::Gate) {
        *self.1.lock().unwrap_or_else(|e| e.into_inner()) = Some(gate);
    }
    // Read the gate before locking any slot. Diagnostics must never take an
    // admission or make a maintenance drain wait for the diagnostic response.
    fn maintenance_blocked(&self) -> bool {
        self.1.lock().map_or(true, |gate| {
            gate.as_ref().is_some_and(|gate| gate.admission_blocked())
        })
    }
    pub fn admit_transmit(&self) -> Result<Option<crate::maintenance::Admission>, String> {
        self.admit(true)
    }
    fn admit(&self, port: bool) -> Result<Option<crate::maintenance::Admission>, String> {
        self.1
            .lock()
            .map_err(|_| "maintenance lock poisoned")?
            .as_ref()
            .map(|g| g.admit(port))
            .transpose()
    }
    pub fn submit_json(&self, port: &str, input: &str) -> String {
        #[derive(Deserialize)]
        #[serde(deny_unknown_fields)]
        struct Request {
            revision: u64,
            payload_hex: String,
        }
        let result = (|| -> Result<u64, String> {
            if input.len() > 8192 {
                return Err("snapshot request too large".into());
            }
            let request: Request = serde_json::from_str(input).map_err(|e| e.to_string())?;
            let hex: String = request
                .payload_hex
                .chars()
                .filter(|c| !c.is_ascii_whitespace())
                .collect();
            if !hex.len().is_multiple_of(2) || !hex.is_ascii() {
                return Err("invalid hexadecimal payload".into());
            }
            let bytes: Result<Vec<_>, _> = (0..hex.len())
                .step_by(2)
                .map(|i| u8::from_str_radix(&hex[i..i + 2], 16))
                .collect();
            self.submit(
                port,
                request.revision,
                &bytes.map_err(|_| "invalid hexadecimal payload")?,
            )
        })();
        match result { Ok(revision) => serde_json::json!({"ok":true,"revision":revision,"state":"snapshot_accepted_not_delivered"}),
            Err(error) => serde_json::json!({"ok":false,"error":error}) }.to_string()
    }
    pub fn new(config: &Config) -> Self {
        Self(
            Mutex::new(
                config
                    .ports
                    .iter()
                    .filter_map(|p| {
                        p.synchronization.clone().map(|settings| {
                            (
                                p.id.clone(),
                                Slot {
                                    required_inputs: Layout::from_protocol(
                                        &settings.transmit_protocol,
                                    )
                                    .map_or(0, |layout| layout.transmit_definitions(&p.id).len()),
                                    settings,
                                    enabled: p.enabled,
                                    revision: 0,
                                    raw_snapshot_at: None,
                                    sent: 0,
                                    error: String::new(),
                                    fields: BTreeMap::new(),
                                    field_payload: Vec::new(),
                                    atomic_mode: false,
                                    last_sent: None,
                                    transmit_state: "idle",
                                    tx_result_unknown: false,
                                    fault_admission: None,
                                },
                            )
                        })
                    })
                    .collect(),
            ),
            Mutex::new(None),
        )
    }
    /// CAS replaces the whole uncompressed snapshot. No partial field updates,
    /// no persistence/replay of stale process state, no queue of old snapshots.
    pub fn submit(&self, port: &str, revision: u64, payload: &[u8]) -> Result<u64, String> {
        let _admission = self.admit(false)?;
        let mut slots = self.0.lock().map_err(|_| "snapshot lock poisoned")?;
        let slot = slots.get_mut(port).ok_or("unknown synchronization port")?;
        slot.require_writable()?;
        if revision != slot.revision {
            return Err("snapshot revision conflict".into());
        }
        let layout =
            Layout::from_protocol(&slot.settings.transmit_protocol).ok_or("unsupported layout")?;
        layout
            .validate_payload(payload)
            .map_err(|e| e.to_string())?;
        let now = Instant::now();
        let utc = chrono::Utc::now();
        let fields = layout
            .decode(port, payload)
            .map_err(|e| e.to_string())?
            .into_iter()
            .filter(|field| field.name != "DATA.Header.nBlock.z")
            .map(|field| (field.name, (field.value, utc)))
            .collect();
        slot.revision = slot
            .revision
            .checked_add(1)
            .ok_or("snapshot revision exhausted")?;
        slot.raw_snapshot_at = Some(now);
        slot.fields = fields;
        slot.field_payload = payload.to_vec();
        slot.atomic_mode = true;
        Ok(slot.revision)
    }
    /// Whole field set accepted in one critical section. Validation builds a
    /// private candidate; even an invalid last field cannot mutate live data.
    pub fn submit_fields_json(&self, port: &str, input: &str) -> Result<u64, String> {
        let _admission = self.admit(false)?;
        #[derive(Deserialize)]
        #[serde(deny_unknown_fields)]
        struct Request {
            revision: u64,
            #[serde(deserialize_with = "unique_fields")]
            fields: BTreeMap<String, serde_json::Value>,
        }
        if input.len() > 64 * 1024 {
            return Err("snapshot request too large".into());
        }
        let request: Request = serde_json::from_str(input).map_err(|e| e.to_string())?;
        let mut slots = self.0.lock().map_err(|_| "snapshot lock poisoned")?;
        let slot = slots.get_mut(port).ok_or("unknown port")?;
        slot.require_writable()?;
        if request.revision != slot.revision {
            return Err("snapshot revision conflict".into());
        }
        let layout =
            Layout::from_protocol(&slot.settings.transmit_protocol).ok_or("unsupported layout")?;
        let definitions = layout.transmit_definitions(port);
        if request.fields.len() != definitions.len() {
            return Err("snapshot requires every input exactly once".into());
        }
        let mut payload = layout.empty_transmit_payload();
        let mut fields = BTreeMap::new();
        let utc = chrono::Utc::now();
        for definition in definitions {
            let raw = request
                .fields
                .get(&definition.name)
                .ok_or("missing snapshot input")?;
            let value = match definition.data_type {
                crate::points::DataType::UInt32 => crate::points::Value::UInt32(
                    raw.as_u64()
                        .and_then(|v| u32::try_from(v).ok())
                        .ok_or("input must be UInt32")?,
                ),
                crate::points::DataType::String => {
                    crate::points::Value::String(raw.as_str().ok_or("input must be String")?.into())
                }
                _ => return Err("unsupported input type".into()),
            };
            layout
                .write_transmit_field(port, &definition.name, &value, &mut payload)
                .map_err(|e| e.to_string())?;
            fields.insert(definition.name, (value, utc));
        }
        let revision = slot
            .revision
            .checked_add(1)
            .ok_or("snapshot revision exhausted")?;
        slot.fields = fields;
        slot.field_payload = payload;
        slot.raw_snapshot_at = None;
        slot.atomic_mode = true;
        slot.revision = revision;
        Ok(revision)
    }
    /// An accepted write replaces this field for all subsequent sends in this process.
    pub fn write_field(
        &self,
        port: &str,
        name: &str,
        value: crate::points::Value,
    ) -> Result<(), String> {
        let _admission = self.admit(false)?;
        let mut slots = self.0.lock().map_err(|_| "snapshot lock poisoned")?;
        let slot = slots.get_mut(port).ok_or("unknown port")?;
        slot.require_writable()?;
        if slot.atomic_mode {
            return Err("atomic snapshot active; submit a complete snapshot".into());
        }
        let layout =
            Layout::from_protocol(&slot.settings.transmit_protocol).ok_or("unsupported layout")?;
        if slot.field_payload.is_empty() {
            slot.field_payload = layout.default_transmit_payload();
        }
        let revision = slot
            .revision
            .checked_add(1)
            .ok_or("snapshot revision exhausted")?;
        layout
            .write_transmit_field(port, name, &value, &mut slot.field_payload)
            .map_err(|e| e.to_string())?;
        slot.raw_snapshot_at = None;
        slot.fields.insert(name.into(), (value, chrono::Utc::now()));
        slot.revision = revision;
        Ok(())
    }
    pub fn field_sample(
        &self,
        port: &str,
        name: &str,
        data_type: crate::points::DataType,
    ) -> Result<crate::points::Sample, String> {
        let slots = self.0.lock().map_err(|_| "snapshot lock poisoned")?;
        let slot = slots.get(port).ok_or("unknown port")?;
        Ok(slot.sample(name, data_type))
    }

    pub(crate) fn field_samples(
        &self,
        port: &str,
        definitions: &[crate::config::PointDefinition],
    ) -> Result<(bool, Vec<crate::points::Sample>), String> {
        let blocked = self.maintenance_blocked();
        let slots = self.0.lock().map_err(|_| "snapshot lock poisoned")?;
        let slot = slots.get(port).ok_or("unknown port")?;
        let samples = definitions
            .iter()
            .map(|d| slot.sample(&d.name, d.data_type))
            .collect();
        Ok((!blocked && slot.single_write_allowed(), samples))
    }
    pub fn current(&self, port: &str, _now: Instant) -> Option<Vec<u8>> {
        self.prepared(port).map(|candidate| candidate.payload)
    }
    fn prepared(&self, port: &str) -> Option<PreparedPayload> {
        let slots = self.0.lock().ok()?;
        let slot = slots.get(port)?;
        if !slot.enabled || !slot.settings.transmit_enabled || slot.tx_result_unknown {
            return None;
        }
        slot.candidate()
    }
    pub fn status(&self, port: &str) -> Result<String, String> {
        let blocked = self.maintenance_blocked();
        let slots = self.0.lock().map_err(|_| "snapshot lock poisoned")?;
        let slot = slots.get(port).ok_or("unknown synchronization port")?;
        let required = slot.required_inputs;
        let age = slot.raw_snapshot_at.map(|at| at.elapsed().as_millis());
        let received = slot.fields.len();
        let missing = required.saturating_sub(received);
        let complete = missing == 0;
        let candidate = slot.candidate();
        let enabled = slot.enabled && slot.settings.transmit_enabled;
        let ready = enabled && !slot.tx_result_unknown && !blocked && candidate.is_some();
        let filled = if ready { missing } else { 0 };
        let wait_reason = if !slot.enabled {
            "port_disabled"
        } else if !slot.settings.transmit_enabled {
            "transmission_disabled"
        } else if slot.tx_result_unknown {
            "tx_result_unknown"
        } else if blocked {
            "maintenance"
        } else if ready {
            ""
        } else {
            "missing_inputs"
        };
        let changed = candidate.as_ref().is_some_and(|p| p.changed);
        Ok(serde_json::json!({
            "revision":slot.revision,
            "input_mode":if slot.atomic_mode {"atomic"} else {"individual"},
            "single_write_allowed":!blocked && slot.single_write_allowed(),
            "last_complete_filled_inputs":slot.last_sent.as_ref().map(|p| p.filled),
            "last_complete_revision":slot.last_sent.as_ref().map(|p| p.revision),
            "transmit_enabled":slot.settings.transmit_enabled,
            "send_on_change":slot.settings.send_on_change,
            "first_byte_gap_ms":slot.settings.first_byte_gap_ms,
            "missing_input_policy":slot.settings.missing_input_policy.as_str(),
            "input_expiry_enabled":false,
            "snapshot_age_ms":age,"snapshot_fresh":complete,
            "send_ready":ready,"send_wait_reason":wait_reason,"change_pending":ready && changed,
            "required_inputs":required,"received_inputs":received,"missing_inputs":missing,
            "stale_inputs":0,"filled_inputs":filled,
            "input_refresh_interval_ms":0,
            "input_timeout_ms":0,
            "transmit_state":slot.transmit_state,
            "transmission_in_progress":matches!(slot.transmit_state, "writing" | "draining"),
            "tx_result_unknown":slot.tx_result_unknown,
            "complete_writes":slot.sent,"last_send_error":slot.error,
            "meaning":"完整写出不代表对方已接收或业务动作完成；补齐值不是实测值"
        })
        .to_string())
    }
    fn sent(&self, port: &str, packet: &PreparedPayload) {
        let mut slots = self.0.lock().unwrap_or_else(|poison| poison.into_inner());
        if let Some(slot) = slots.get_mut(port) {
            slot.sent = slot.sent.saturating_add(1);
            slot.error.clear();
            // Only commit the actual frozen bytes, leaving later changes pending.
            slot.last_sent = Some(packet.clone());
            slot.transmit_state = "idle";
        }
    }
    fn not_sent(&self, port: &str, message: &str) {
        let mut slots = self.0.lock().unwrap_or_else(|poison| poison.into_inner());
        if let Some(slot) = slots.get_mut(port) {
            slot.transmit_state = "not_sent";
            slot.error = message.into();
        }
    }
    fn transmit_state(&self, port: &str, state: &'static str) {
        if let Ok(mut slots) = self.0.lock() {
            if let Some(slot) = slots.get_mut(port) {
                slot.transmit_state = state;
            }
        }
    }
    fn retain_transmit_fault(
        &self,
        port: &str,
        message: &str,
        admission: Option<crate::maintenance::Admission>,
    ) {
        {
            let mut slots = self.0.lock().unwrap_or_else(|poison| poison.into_inner());
            if let Some(slot) = slots.get_mut(port) {
                slot.transmit_state = "uncertain";
                slot.tx_result_unknown = true;
                slot.error = message.into();
                // Never claim maintenance drained after an uncertain physical
                // transmission. This admission and the fault survive serial
                // reconnects; operator-led recovery requires process replacement.
                if slot.fault_admission.is_none() {
                    slot.fault_admission = admission;
                }
            }
        }
    }
}

#[derive(Clone)]
struct PreparedPayload {
    payload: Vec<u8>,
    changed: bool,
    filled: usize,
    revision: u64,
}
impl Slot {
    fn single_write_allowed(&self) -> bool {
        !self.atomic_mode && self.require_writable().is_ok()
    }

    fn require_writable(&self) -> Result<(), String> {
        if self.tx_result_unknown {
            return Err("previous transmission unresolved".into());
        }
        if !self.enabled || !self.settings.transmit_enabled {
            return Err("transmission disabled".into());
        }
        Ok(())
    }

    fn sample(&self, name: &str, data_type: crate::points::DataType) -> crate::points::Sample {
        let sample = self.fields.get(name);
        let quality = if self.require_writable().is_err() {
            Quality::OutOfService
        } else if sample.is_none() {
            Quality::Waiting
        } else {
            Quality::Good
        };
        crate::points::Sample {
            value: sample
                .map(|(v, _)| v.clone())
                .unwrap_or_else(|| data_type.zero()),
            source_timestamp: sample.map(|(_, at)| *at),
            quality,
            error: String::new(),
        }
    }

    fn candidate(&self) -> Option<PreparedPayload> {
        let layout = Layout::from_protocol(&self.settings.transmit_protocol)?;
        let filled = self.required_inputs.saturating_sub(self.fields.len());
        if self.settings.missing_input_policy == MissingInputPolicy::RequireComplete && filled != 0
        {
            return None;
        }
        let payload = if self.field_payload.is_empty() {
            layout.default_transmit_payload()
        } else {
            self.field_payload.clone()
        };
        let changed = self
            .last_sent
            .as_ref()
            .is_none_or(|previous| previous.payload != payload);
        Some(PreparedPayload {
            payload,
            changed,
            filled,
            revision: self.revision,
        })
    }
}

fn unique_fields<'de, D: serde::Deserializer<'de>>(
    deserializer: D,
) -> Result<BTreeMap<String, serde_json::Value>, D::Error> {
    struct Unique;
    impl<'de> serde::de::Visitor<'de> for Unique {
        type Value = BTreeMap<String, serde_json::Value>;
        fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            f.write_str("unique input fields")
        }
        fn visit_map<M: serde::de::MapAccess<'de>>(
            self,
            mut map: M,
        ) -> Result<Self::Value, M::Error> {
            let mut result = BTreeMap::new();
            while let Some((key, value)) = map.next_entry::<String, serde_json::Value>()? {
                if result.insert(key, value).is_some() {
                    return Err(serde::de::Error::custom("duplicate input field"));
                }
            }
            Ok(result)
        }
    }
    deserializer.deserialize_map(Unique)
}

/// Clock-injected scheduling for deterministic collision/timeout tests.
pub struct Schedule {
    due: Instant,
    first_send_at: Instant,
    last_rx: Instant,
    last_tx_finished: Option<Instant>,
    partial_since: Option<Instant>,
    partial_checked_at: Option<Instant>,
    period: Duration,
    gap: Duration,
    frame_timeout: Duration,
    partial_retention: Duration,
}
impl Schedule {
    pub fn new(settings: &Settings, frame_timeout: Duration, now: Instant) -> Self {
        Self {
            due: now + Duration::from_millis(settings.initial_delay_ms),
            first_send_at: now + Duration::from_millis(settings.initial_delay_ms),
            last_rx: now,
            last_tx_finished: None,
            partial_since: None,
            partial_checked_at: None,
            period: Duration::from_millis(settings.send_interval_ms),
            gap: Duration::from_millis(settings.idle_gap_ms),
            frame_timeout,
            partial_retention: Duration::from_millis(settings.receive_timeout_ms),
        }
    }
    pub fn received(&mut self, now: Instant, partial: bool) {
        self.last_rx = now;
        if partial {
            self.partial_since.get_or_insert(now);
        } else {
            self.discard_partial();
        }
    }
    /// The frame timeout is a soft resynchronization opportunity for unsolicited
    /// data. Repeated bytes must not extend the absolute partial-frame lifetime.
    pub fn partial_expired(&self, now: Instant) -> bool {
        self.partial_since.is_some_and(|started| {
            self.partial_hard_expired(now)
                || now.saturating_duration_since(self.partial_checked_at.unwrap_or(started))
                    >= self.frame_timeout
        })
    }
    pub fn partial_hard_expired(&self, now: Instant) -> bool {
        self.partial_since
            .is_some_and(|t| now.saturating_duration_since(t) >= self.partial_retention)
    }
    pub fn partial_checked(&mut self, now: Instant, partial: bool) {
        if partial {
            self.partial_since.get_or_insert(now);
            self.partial_checked_at = Some(now);
        } else {
            self.discard_partial();
        }
    }
    pub fn discard_partial(&mut self) {
        self.partial_since = None;
        self.partial_checked_at = None;
    }
    pub fn may_send(&self, now: Instant) -> bool {
        self.may_send_changed(now, false)
    }
    pub fn may_send_changed(&self, now: Instant, changed: bool) -> bool {
        now >= self.first_send_at
            && (now >= self.due || changed)
            && self.partial_since.is_none()
            && now.saturating_duration_since(self.last_rx) >= self.gap
            && self
                .last_tx_finished
                .is_none_or(|at| now.saturating_duration_since(at) >= self.gap)
    }
    pub fn sent_or_skipped(&mut self, now: Instant) {
        self.due = now + self.period;
    }
    pub fn transmission_finished(&mut self, now: Instant) {
        self.last_tx_finished = Some(now);
        self.due = now + self.period;
    }
}

struct TransmissionFence<'a> {
    mailboxes: &'a Mailboxes,
    diagnostics: &'a crate::diagnostics::Diagnostics,
    trace_id: String,
    port: &'a str,
    admission: Option<crate::maintenance::Admission>,
    finished: bool,
}
impl<'a> TransmissionFence<'a> {
    fn new(
        mailboxes: &'a Mailboxes,
        diagnostics: &'a crate::diagnostics::Diagnostics,
        trace_id: String,
        port: &'a str,
        admission: Option<crate::maintenance::Admission>,
    ) -> Self {
        mailboxes.transmit_state(port, "writing");
        Self {
            mailboxes,
            diagnostics,
            trace_id,
            port,
            admission,
            finished: false,
        }
    }
    fn fail(&mut self, attempted: bool, message: &str) {
        // Once the first driver write was attempted, even a reported zero
        // count cannot prove that the transmitter was idle.
        let state = if attempted {
            self.mailboxes
                .retain_transmit_fault(self.port, message, self.admission.take());
            "uncertain"
        } else {
            self.mailboxes.not_sent(self.port, message);
            "not_sent"
        };
        self.diagnostics
            .finish_tx(&self.trace_id, self.port, state, message);
        self.finished = true;
        drop(self.admission.take());
    }
    fn complete(&mut self) {
        self.diagnostics
            .finish_tx(&self.trace_id, self.port, "complete", "");
        self.finished = true;
        drop(self.admission.take());
    }
}
impl Drop for TransmissionFence<'_> {
    fn drop(&mut self) {
        if !self.finished {
            self.fail(true, "发送未确认完成，保留原事务，不自动重发");
        }
    }
}
struct PendingTransmission<'a> {
    packet: PreparedPayload,
    completion: serial::marked::MarkedTransmission,
    // A maintenance transition must keep waiting until this frame leaves the
    // serial transmitter, not merely until the driver accepts its bytes.
    fence: TransmissionFence<'a>,
}

struct StreamReceiveState {
    last_valid: Instant,
    timed_out: bool,
    received_valid: bool,
}
impl StreamReceiveState {
    fn publish_frames(
        &mut self,
        frames: crate::frame::FeedResult,
        task: &mut PollTask,
        port: &str,
        store: &PointStore,
        now: Instant,
    ) -> Result<(), crate::points::StoreError> {
        for (payload, trace) in frames
            .payloads
            .into_iter()
            .zip(frames.traces.into_iter().filter(|t| t.error.is_none()))
        {
            let response = task.protocol.response(&task.config, &payload);
            trace_response(store, port, &trace.wire, &payload, &response);
            // TX-only ports still listen for bus arbitration and record decoded RX
            // frames in diagnostics, without updating business RX points.
            if !task.config.enabled {
                continue;
            }
            let result = match response {
                Ok(Response::Matched(points)) => {
                    store.attempt(&task.config.id)?;
                    store
                        .publish(&task.config.id, &points, chrono::Utc::now())
                        .map_err(|e| e.to_string())
                }
                Ok(Response::Ignore) => continue,
                Err(e) => Err(e.to_string()),
            };
            match result {
                Ok(()) => {
                    self.last_valid = now;
                    self.timed_out = false;
                    self.received_valid = true;
                }
                Err(e) => store.fail(
                    &task.config.id,
                    if self.timed_out {
                        Quality::NoCommunication
                    } else {
                        Quality::Configuration
                    },
                    &e,
                )?,
            }
        }
        Ok(())
    }
}

/// Returns only on cancellation or transport failure. Noise/invalid snapshots
/// never refresh peer liveness and never cause outgoing command replays.
/// The result reports whether a valid peer snapshot was published on this
/// connection, so the supervisor can reset its reconnect backoff.
pub fn run_stream(
    transport: &mut dyn Transport,
    port: &PortConfig,
    task: &mut PollTask,
    store: &PointStore,
    cancel: &CancellationToken,
) -> Result<bool, crate::points::StoreError> {
    let settings = port
        .synchronization
        .as_ref()
        .expect("validated stream settings");
    let limits = Limits {
        frame: port.max_frame_bytes,
        payload: port.max_payload_bytes,
    };
    let mut decoder = FrameDecoder::new(limits).expect("validated frame limits");
    let mut schedule = Schedule::new(
        settings,
        Duration::from_millis(port.frame_timeout_ms),
        Instant::now(),
    );
    let mut receive = StreamReceiveState {
        last_valid: Instant::now(),
        timed_out: false,
        received_valid: false,
    };
    let mut last_frame_warning: Option<Instant> = None;
    let mut buffer = vec![0; port.max_frame_bytes.min(1024)];
    let mut transmitting: Option<PendingTransmission<'_>> = None;
    while !cancel.is_cancelled() {
        // Read before each send decision, including when a scheduled slot is due.
        let read_timeout = transmitting
            .as_ref()
            .map(|pending| pending.completion.receive_timeout(Instant::now()))
            .unwrap_or(Duration::from_millis(10));
        match transport.read(&mut buffer, read_timeout) {
            Ok(n) if n > 0 && n <= buffer.len() => {
                store.diagnostics.received(&port.id, n);
                // The peer may start in the Mark setup interval. Before the
                // first write it is safe to yield and later capture fresh data.
                if transmitting
                    .as_ref()
                    .is_some_and(|p| !p.completion.write_attempted())
                {
                    if let Some(mut pending) = transmitting.take() {
                        if let Err(error) = transport.set_parity(port.parity) {
                            pending.fence.fail(false, &error.to_string());
                            store.port_state(
                                &port.id,
                                "Disconnected",
                                &error.to_string(),
                                false,
                            )?;
                            break;
                        }
                        pending.fence.diagnostics.finish_tx(
                            &pending.fence.trace_id,
                            &port.id,
                            "not_sent",
                            "对端先发送，已避让",
                        );
                        pending.fence.mailboxes.transmit_state(&port.id, "idle");
                        pending.fence.finished = true;
                    }
                }
                let now = Instant::now();
                // Check before appending too: a late suffix must not bypass the
                // absolute lifetime by making an expired candidate complete.
                if schedule.partial_hard_expired(now) {
                    let recovered = decoder.recover_expired();
                    report_frame_errors(
                        store,
                        &port.id,
                        &recovered,
                        true,
                        &mut last_frame_warning,
                    )?;
                    receive.publish_frames(recovered, task, &port.id, store, now)?;
                    schedule.discard_partial();
                }
                match decoder.feed(&buffer[..n]) {
                    Ok(frames) => {
                        if frames.traces.is_empty() {
                            store.diagnostics.record(
                                &port.id,
                                "rx",
                                "fragment",
                                &buffer[..n],
                                &[],
                                "",
                            );
                        }
                        report_frame_errors(
                            store,
                            &port.id,
                            &frames,
                            false,
                            &mut last_frame_warning,
                        )?;
                        if !frames.payloads.is_empty() {
                            schedule.discard_partial();
                        }
                        schedule.received(now, decoder.has_partial_frame());
                        receive.publish_frames(frames, task, &port.id, store, now)?;
                    }
                    Err(e) => {
                        schedule.received(now, false);
                        if task.config.enabled {
                            store.fail(
                                &task.config.id,
                                if receive.timed_out {
                                    Quality::NoCommunication
                                } else {
                                    Quality::Configuration
                                },
                                &e.to_string(),
                            )?;
                        }
                    }
                }
            }
            Err(e)
                if matches!(
                    e.kind(),
                    io::ErrorKind::TimedOut
                        | io::ErrorKind::WouldBlock
                        | io::ErrorKind::Interrupted
                ) => {}
            result => {
                store.port_state(
                    &port.id,
                    "Disconnected",
                    &format!("serial receive: {result:?}"),
                    false,
                )?;
                break;
            }
        }
        let now = Instant::now();
        if schedule.partial_expired(now) {
            let expired = schedule.partial_hard_expired(now);
            let recovered = if expired {
                decoder.recover_expired()
            } else {
                decoder.recover_stream_partial()
            };
            report_frame_errors(
                store,
                &port.id,
                &recovered,
                expired,
                &mut last_frame_warning,
            )?;
            // A verified frame may leave a different partial successor behind.
            if !recovered.payloads.is_empty() {
                schedule.discard_partial();
            }
            receive.publish_frames(recovered, task, &port.id, store, now)?;
            schedule.partial_checked(now, decoder.has_partial_frame());
        }
        if task.config.enabled
            && !receive.timed_out
            && now.saturating_duration_since(receive.last_valid)
                >= Duration::from_millis(settings.receive_timeout_ms)
        {
            store.fail(
                &task.config.id,
                Quality::NoCommunication,
                "peer snapshot timeout",
            )?;
            receive.timed_out = true;
        }
        if let Some(pending) = transmitting.as_mut() {
            let awaiting_head = pending.completion.written() == 0;
            match pending.completion.poll(transport, now, cancel) {
                Ok(false) => {
                    if awaiting_head && pending.completion.written() > 0 {
                        store.synchronization.transmit_state(&port.id, "draining");
                        store.diagnostics.finish_tx(
                            &pending.fence.trace_id,
                            &port.id,
                            "draining",
                            "",
                        );
                    }
                    continue;
                }
                Ok(true) => {
                    store.synchronization.sent(&port.id, &pending.packet);
                    pending.fence.complete();
                    schedule.transmission_finished(now);
                    transmitting = None;
                    // Continue receiving through the configured post-TX quiet
                    // window. A new candidate is captured only when that window
                    // and peer-frame avoidance both allow the next transmission.
                    continue;
                }
                Err(error) => {
                    let message = error.to_string();
                    pending
                        .fence
                        .fail(pending.completion.write_attempted(), &message);
                    drop(transmitting.take());
                    store.port_state(&port.id, "Disconnected", &message, false)?;
                    break;
                }
            }
        }
        if cancel.is_cancelled() {
            break;
        }
        // Avoid rebuilding snapshots while a peer frame or the initial slot
        // prevents any send. Periodic-only mode does not sample at read-loop rate.
        let candidate = if schedule.may_send_changed(now, settings.send_on_change) {
            store.synchronization.prepared(&port.id)
        } else {
            None
        };
        let changed = settings.send_on_change && candidate.as_ref().is_some_and(|p| p.changed);
        if schedule.may_send_changed(now, changed) {
            let Some(candidate) = candidate else {
                schedule.sent_or_skipped(now);
                continue;
            };
            let admission = store.synchronization.admit_transmit();
            if admission.is_err() {
                schedule.sent_or_skipped(now);
                continue;
            }
            let admission = admission.unwrap();
            let frame = crate::frame::encode(&candidate.payload, limits)
                .map_err(|e| crate::points::StoreError::InvalidBatch(e.to_string()))?;
            let trace_id =
                store
                    .diagnostics
                    .record(&port.id, "tx", "writing", &frame, &candidate.payload, "");
            let mut fence = TransmissionFence::new(
                &store.synchronization,
                &store.diagnostics,
                trace_id,
                &port.id,
                admission,
            );
            let completion =
                match serial::marked::MarkedTransmission::start(transport, port, frame, cancel) {
                    Ok(completion) => completion,
                    Err(error) => {
                        let message = error.to_string();
                        fence.fail(false, &message);
                        store.port_state(&port.id, "Disconnected", &message, false)?;
                        break;
                    }
                };
            transmitting = Some(PendingTransmission {
                packet: candidate,
                completion,
                fence,
            });
            continue;
        }
    }
    if let Some(mut pending) = transmitting {
        // Cancellation or a receive failure is not proof that buffered TX
        // bytes left the hardware. Never turn this unfinished frame into a
        // completed write or replay its frozen payload.
        let error = if cancel.is_cancelled() {
            serial::WriteError::Cancelled {
                written: pending.completion.written(),
            }
        } else {
            serial::WriteError::Io {
                written: pending.completion.written(),
                source: io::Error::new(
                    io::ErrorKind::Interrupted,
                    "serial connection ended before TX completion",
                ),
            }
        };
        let message = error.to_string();
        pending
            .fence
            .fail(pending.completion.write_attempted(), &message);
    }
    Ok(receive.received_valid)
}

fn report_frame_errors(
    store: &PointStore,
    port: &str,
    frames: &crate::frame::FeedResult,
    expired: bool,
    last_warning: &mut Option<Instant>,
) -> Result<(), crate::points::StoreError> {
    for trace in frames.traces.iter().filter(|t| t.error.is_some()) {
        store.diagnostics.record(
            port,
            "rx",
            "envelope_error",
            &trace.wire,
            &[],
            trace.error.as_deref().unwrap_or_default(),
        );
    }
    if frames.rejected_frames == 0 && frames.discarded_bytes == 0 && !expired {
        return Ok(());
    }
    store.record_frame_errors(
        port,
        frames.rejected_frames,
        frames.discarded_bytes,
        expired,
    )?;
    let now = Instant::now();
    if last_warning.is_none_or(|at| now.duration_since(at) >= Duration::from_secs(10)) {
        let totals = store.port(port)?;
        log::warn!(
            "port={} frame errors (cumulative): rejected={} discarded_bytes={} partial_timeouts={}",
            port,
            totals.rejected_frames,
            totals.discarded_bytes,
            totals.partial_timeouts
        );
        *last_warning = Some(now);
    }
    Ok(())
}

fn trace_response(
    store: &PointStore,
    port: &str,
    wire: &[u8],
    payload: &[u8],
    result: &Result<Response, crate::protocol::ProtocolError>,
) {
    let (stage, error) = match result {
        Ok(Response::Matched(_)) => ("decoded", String::new()),
        Ok(Response::Ignore) => ("ignored", "有效帧不属于当前任务".into()),
        Err(error) => ("decode_error", error.to_string()),
    };
    store
        .diagnostics
        .record(port, "rx", stage, wire, payload, &error);
}

#[cfg(test)]
mod policy_tests {
    use super::*;
    use crate::points::{DataType, Value};

    fn mailboxes(policy: MissingInputPolicy) -> Mailboxes {
        let mut loaded = crate::config::load(
            &std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("examples/unit1-receiver.toml"),
        )
        .unwrap();
        let port = &mut loaded.config.ports[0];
        port.enabled = true;
        port.tasks[0].enabled = true;
        let settings = port.synchronization.as_mut().unwrap();
        settings.transmit_enabled = true;
        settings.missing_input_policy = policy;
        Mailboxes::new(&loaded.config)
    }
    fn status(mailboxes: &Mailboxes) -> serde_json::Value {
        serde_json::from_str(&mailboxes.status("sync").unwrap()).unwrap()
    }
    #[test]
    fn policies_have_requested_defaults_and_strict_enum_validation() {
        let text = std::fs::read_to_string(
            std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("examples/unit1-receiver.toml"),
        )
        .unwrap();
        // Strip explicit policy examples so absence independently verifies defaults.
        let text = text
            .lines()
            .filter(|line| {
                !line.starts_with("send_on_change")
                    && !line.starts_with("input_expiry_enabled")
                    && !line.starts_with("missing_input_policy")
            })
            .collect::<Vec<_>>()
            .join("\n");
        let config: Config = toml::from_str(&text).unwrap();
        let settings = config.ports[0].synchronization.as_ref().unwrap();
        assert!(!settings.send_on_change);
        assert_eq!(settings._legacy_input_expiry, None);
        assert_eq!(
            settings.missing_input_policy,
            MissingInputPolicy::FillNormal
        );
        assert!(toml::from_str::<Settings>(
            r#"
transmit_enabled = true
transmit_protocol = "unit1-to9-v1"
send_interval_ms = 5000
initial_delay_ms = 0
idle_gap_ms = 50
receive_timeout_ms = 15000
missing_input_policy = "silently_send_anything"
"#
        )
        .is_err());
    }

    #[test]
    fn unit9_defaults_remain_fire_normal_and_explicit_zero_blocks() {
        for layout in [Layout::Unit9To1] {
            let payload = layout.default_transmit_payload();
            assert_eq!(payload.len(), layout.payload_len());
            let decoded = layout.decode("sync", &payload).unwrap();
            for field in layout.transmit_definitions("sync") {
                let value = &decoded.iter().find(|v| v.name == field.name).unwrap().value;
                if field.name.ends_with(".Fire") {
                    assert_eq!(*value, Value::UInt32(10));
                } else if field.name.ends_with(".Fire_01") {
                    assert_eq!(*value, Value::UInt32(0x8500_0600));
                } else if field.data_type == DataType::UInt32 {
                    assert_eq!(*value, Value::UInt32(0));
                } else if let Value::String(raw) = value {
                    assert!(raw.bytes().all(|b| b == b'0'));
                    assert!(!raw.is_empty());
                } else {
                    panic!("unexpected default type");
                }
            }
        }
    }

    #[test]
    fn fill_missing_inputs_preserves_explicit_values_without_faking_observations() {
        let mailboxes = mailboxes(MissingInputPolicy::FillNormal);
        assert!(mailboxes.current("sync", Instant::now()).is_some());
        let before = status(&mailboxes);
        assert_eq!(before["filled_inputs"], 74);
        assert_eq!(before["received_inputs"], 0);
        assert_eq!(before["send_ready"], true);
        assert_eq!(before["snapshot_fresh"], false);
        mailboxes
            .write_field("sync", "DATA.Buildings.11UBE.Fire", Value::UInt32(1))
            .unwrap();
        let decoded = Layout::Unit1To9
            .decode("sync", &mailboxes.current("sync", Instant::now()).unwrap())
            .unwrap();
        assert_eq!(
            decoded
                .iter()
                .find(|v| v.name == "DATA.Buildings.11UBE.Fire")
                .unwrap()
                .value,
            Value::UInt32(1)
        );
        assert_eq!(
            decoded
                .iter()
                .find(|v| v.name == "DATA.Buildings.11UBE.Fire_01")
                .unwrap()
                .value,
            Value::UInt32(0x8200_1200)
        );
        assert_eq!(
            decoded
                .iter()
                .find(|v| v.name == "DATA.Buildings.11UBF.Fire")
                .unwrap()
                .value,
            Value::UInt32(6)
        );
        assert_eq!(
            decoded
                .iter()
                .find(|v| v.name == "DATA.Buildings.11UBF.Fire_01")
                .unwrap()
                .value,
            Value::UInt32(0x8200_1200)
        );
        let current = status(&mailboxes);
        assert_eq!(current["filled_inputs"], 73);
        assert_eq!(current["missing_inputs"], 73);
        assert_eq!(current["received_inputs"], 1);
        assert_eq!(
            mailboxes
                .field_sample("sync", "DATA.Buildings.11UBF.Fire", DataType::UInt32)
                .unwrap()
                .quality,
            Quality::Waiting
        );
        assert_eq!(
            mailboxes
                .field_sample("sync", "DATA.Buildings.11UBE.Fire_01", DataType::UInt32)
                .unwrap()
                .quality,
            Quality::Waiting
        );
        let frozen = mailboxes.current("sync", Instant::now()).unwrap();
        assert!(mailboxes
            .write_field("sync", "DATA.Buildings.11UBE.Fire", Value::UInt32(256))
            .is_err());
        assert_eq!(mailboxes.current("sync", Instant::now()).unwrap(), frozen);
        assert_eq!(status(&mailboxes)["revision"], current["revision"]);
        mailboxes
            .write_field(
                "sync",
                "DATA.Buildings.11UBE.Fire_01",
                Value::UInt32(0xC800_0700),
            )
            .unwrap();
        let after_extra = Layout::Unit1To9
            .decode("sync", &mailboxes.current("sync", Instant::now()).unwrap())
            .unwrap();
        assert_eq!(
            after_extra
                .iter()
                .find(|v| v.name == "DATA.Buildings.11UBE.Fire")
                .unwrap()
                .value,
            Value::UInt32(1)
        );
        assert_eq!(
            after_extra
                .iter()
                .find(|v| v.name == "DATA.Buildings.11UBE.Fire_01")
                .unwrap()
                .value,
            Value::UInt32(0xC800_0700)
        );
        assert_eq!(status(&mailboxes)["filled_inputs"], 72);
        assert_eq!(status(&mailboxes)["received_inputs"], 2);
    }

    #[test]
    fn previously_written_fields_survive_unrelated_writes_and_repeated_sends() {
        let m = mailboxes(MissingInputPolicy::FillNormal);
        let point = "DATA.Buildings.11UBE.Fire";
        let future = Instant::now() + Duration::from_secs(86400);
        m.write_field("sync", point, Value::UInt32(9)).unwrap();
        let first = m.prepared("sync").unwrap();
        m.sent("sync", &first);
        m.write_field("sync", "DATA.Buildings.11UBF.Fire", Value::UInt32(1))
            .unwrap();
        let second = m.current("sync", future).unwrap();
        assert_ne!(first.payload, second);
        let fields = Layout::Unit1To9.decode("sync", &second).unwrap();
        assert_eq!(
            fields.iter().find(|v| v.name == point).unwrap().value,
            Value::UInt32(9)
        );
        assert_eq!(status(&m)["filled_inputs"], 72);
        assert_eq!(status(&m)["stale_inputs"], 0);
        assert_eq!(
            m.field_sample("sync", point, DataType::UInt32)
                .unwrap()
                .quality,
            Quality::Good
        );
    }

    #[test]
    fn atomic_snapshot_stays_whole_until_replaced() {
        let mailboxes = mailboxes(MissingInputPolicy::FillNormal);
        assert!(mailboxes
            .submit_fields_json(
                "sync",
                r#"{"revision":0,"fields":{"DATA.Buildings.11UBE.Fire":1}}"#
            )
            .is_err());
        let mut payload = Layout::Unit1To9.default_transmit_payload();
        Layout::Unit1To9
            .write_transmit_field(
                "sync",
                "DATA.Buildings.11UBE.Fire",
                &Value::UInt32(1),
                &mut payload,
            )
            .unwrap();
        Layout::Unit1To9
            .write_transmit_field(
                "sync",
                "DATA.Buildings.11UBE.Fire_01",
                &Value::UInt32(0x8800_0700),
                &mut payload,
            )
            .unwrap();
        mailboxes.submit("sync", 0, &payload).unwrap();
        assert_eq!(mailboxes.current("sync", Instant::now()).unwrap(), payload);
        assert_eq!(status(&mailboxes)["received_inputs"], 74);
        let readback = mailboxes
            .field_sample("sync", "DATA.Buildings.11UBE.Fire", DataType::UInt32)
            .unwrap();
        assert_eq!(readback.value, Value::UInt32(1));
        assert_eq!(readback.quality, Quality::Good);
        assert!(readback.source_timestamp.is_some());
        let extra = mailboxes
            .field_sample("sync", "DATA.Buildings.11UBE.Fire_01", DataType::UInt32)
            .unwrap();
        assert_eq!(extra.value, Value::UInt32(0x8800_0700));
        assert_eq!(extra.quality, Quality::Good);
        assert!(extra.source_timestamp.is_some());
        let future = Instant::now() + Duration::from_secs(86400);
        assert_eq!(mailboxes.current("sync", future).unwrap(), payload);
        assert_eq!(status(&mailboxes)["input_expiry_enabled"], false);
        assert_eq!(status(&mailboxes)["filled_inputs"], 0);
        assert!(mailboxes
            .write_field("sync", "DATA.Buildings.11UBE.Fire", Value::UInt32(3))
            .is_err());
        assert!(mailboxes
            .write_field(
                "sync",
                "DATA.Buildings.11UBE.Fire_01",
                Value::UInt32(0x8500_0600)
            )
            .is_err());
    }

    #[test]
    fn send_completion_cannot_erase_changes_arriving_during_write() {
        let mailboxes = mailboxes(MissingInputPolicy::FillNormal);
        let first = mailboxes.prepared("sync").unwrap();
        assert!(first.changed);
        mailboxes
            .write_field("sync", "DATA.Buildings.11UBE.Fire", Value::UInt32(2))
            .unwrap();
        // The transport was still writing the old packet when the client changed a value.
        assert!(status(&mailboxes)["last_complete_filled_inputs"].is_null());
        mailboxes.sent("sync", &first);
        let snapshot = status(&mailboxes);
        assert_eq!(snapshot["last_complete_filled_inputs"], 74);
        assert_eq!(snapshot["last_complete_revision"], first.revision);
        assert_eq!(snapshot["filled_inputs"], 73);
        let second = mailboxes.prepared("sync").unwrap();
        assert!(second.changed);
        assert_ne!(first.payload, second.payload);
        mailboxes.sent("sync", &second);
        assert_eq!(status(&mailboxes)["last_complete_filled_inputs"], 73);
        mailboxes
            .write_field("sync", "DATA.Buildings.11UBE.Fire", Value::UInt32(2))
            .unwrap();
        assert!(!mailboxes.prepared("sync").unwrap().changed);
        // Several changes coalesce to the latest effective packet, including a return to the sent value.
        for value in [3, 4, 2] {
            mailboxes
                .write_field("sync", "DATA.Buildings.11UBE.Fire", Value::UInt32(value))
                .unwrap();
        }
        assert!(!mailboxes.prepared("sync").unwrap().changed);
        mailboxes
            .write_field("sync", "DATA.Buildings.11UBE.Fire", Value::UInt32(5))
            .unwrap();
        mailboxes.retain_transmit_fault(
            "sync",
            &serial::WriteError::Timeout { written: 3 }.to_string(),
            None,
        );
        assert!(mailboxes.prepared("sync").is_none());
        assert_eq!(status(&mailboxes)["complete_writes"], 2);
        assert!(status(&mailboxes)["last_send_error"]
            .as_str()
            .unwrap()
            .contains("3 bytes"));
    }

    #[test]
    fn immediate_schedule_respects_startup_partial_peer_frame_idle_and_period() {
        let mailboxes = mailboxes(MissingInputPolicy::FillNormal);
        let mut settings = mailboxes.0.lock().unwrap()["sync"].settings.clone();
        settings.initial_delay_ms = 200;
        settings.idle_gap_ms = 50;
        let now = Instant::now();
        let mut schedule = Schedule::new(&settings, Duration::from_millis(500), now);
        assert!(!schedule.may_send_changed(now + Duration::from_millis(100), true));
        assert!(schedule.may_send_changed(now + Duration::from_millis(200), true));
        schedule.sent_or_skipped(now + Duration::from_millis(200));
        assert!(!schedule.may_send(now + Duration::from_millis(300)));
        assert!(schedule.may_send_changed(now + Duration::from_millis(300), true));
        schedule.received(now + Duration::from_millis(300), true);
        assert!(!schedule.may_send_changed(now + Duration::from_millis(400), true));
        schedule.discard_partial();
        schedule.received(now + Duration::from_millis(400), false);
        assert!(!schedule.may_send_changed(now + Duration::from_millis(449), true));
        assert!(schedule.may_send_changed(now + Duration::from_millis(450), true));
        assert!(!schedule.may_send(now + Duration::from_millis(450)));
        assert!(schedule.may_send(now + Duration::from_millis(5200)));
    }
}
