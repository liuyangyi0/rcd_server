//! Non-blocking HTTP delivery for lower-gateway log records.
//!
//! The logger only calls `try_send`; network and spool I/O are isolated on a
//! dedicated OS thread. Local rolling files remain the authoritative fallback.

use std::collections::VecDeque;
use std::fs::{self, File};
use std::io::{self, BufRead, BufReader, BufWriter, Read, Write};
use std::net::{TcpStream, ToSocketAddrs};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc::{self, Receiver, SyncSender, TrySendError};
use std::sync::{Arc, RwLock};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use chrono::{SecondsFormat, Utc};
use hmac::{Hmac, Mac};
use log::{Level, Record};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

const PUSH_URL_ENV: &str = "RCD_LOG_PUSH_URL";
const PUSH_SOURCE_ENV: &str = "RCD_LOG_PUSH_SOURCE_ID";
const PUSH_KEY_FILE_ENV: &str = "RCD_LOG_PUSH_KEY_FILE";
const SPOOL_FILE: &str = "http-log-spool.jsonl";
// A fully escaped 16 KiB message plus all identifiers fits comfortably.
const MAX_SPOOL_LINE_BYTES: u64 = 128 * 1024;
const MAX_MESSAGE_BYTES: usize = 16 * 1024;
const HIGH_PRIORITY_CAPACITY: usize = 512;
// The manager limits an uncompressed request to 1 MiB. Reserve room for
// the envelope, including the two escaped identifiers (128 bytes each).
const MAX_BATCH_EVENT_BYTES: u64 = (1 << 20) - 2048;
const MAX_RESPONSE_BYTES: usize = 64 * 1024;
static BOOT_ID_SEQ: AtomicU64 = AtomicU64::new(1);
static SPOOL_TMP_SEQ: AtomicU64 = AtomicU64::new(1);

const MIN_BATCH_INTERVAL_MS: u64 = 50;
const MAX_BATCH_INTERVAL_MS: u64 = 60_000;
const MIN_BATCH_SIZE: usize = 1;
const MAX_BATCH_SIZE: usize = 500;
const MIN_QUEUE_CAPACITY: usize = 100;
const MAX_QUEUE_CAPACITY: usize = 100_000;
const MIN_SPOOL_MAX_BYTES: u64 = 1024 * 1024;
const MAX_SPOOL_MAX_BYTES: u64 = 512 * 1024 * 1024;
const MIN_REQUEST_TIMEOUT_MS: u64 = 250;
const MAX_REQUEST_TIMEOUT_MS: u64 = 30_000;

#[derive(Deserialize, Debug, Clone)]
#[serde(default)]
pub struct HttpLogPushConfig {
    /// Disabled by default so an existing deployment is unchanged until the
    /// source identity and manager URL are explicitly configured.
    pub enabled: bool,
    /// Full manager ingest URL, for example
    /// `http://192.168.10.46:8087/api/v1/lower-ingest/logs`.
    pub url: String,
    /// Stable source id configured for this lower in RCD Manager.
    pub source_id: String,
    pub batch_interval_ms: u64,
    pub batch_size: usize,
    pub queue_capacity: usize,
    pub spool_directory: Option<String>,
    pub spool_max_bytes: u64,
    pub request_timeout_ms: u64,
}

impl Default for HttpLogPushConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            url: String::new(),
            source_id: String::new(),
            batch_interval_ms: 500,
            batch_size: 100,
            queue_capacity: 10_000,
            spool_directory: None,
            spool_max_bytes: 16 * 1024 * 1024,
            request_timeout_ms: 3_000,
        }
    }
}

#[derive(Debug, Default)]
pub(crate) struct HttpLogPushValidation {
    pub errors: Vec<String>,
    pub warnings: Vec<String>,
}

impl HttpLogPushConfig {
    /// Validate persisted `logging.http_push` settings before saving so broken
    /// configs fail `validate_config` instead of silently disabling after restart,
    /// while respecting env-injected URL/source_id and warning on clamped bounds.
    pub(crate) fn validate_config(&self) -> HttpLogPushValidation {
        let env_url = std::env::var(PUSH_URL_ENV).ok();
        let env_source_id = std::env::var(PUSH_SOURCE_ENV).ok();
        self.validate_config_with_env(env_url.as_deref(), env_source_id.as_deref())
    }

    pub(crate) fn validate_config_with_env(
        &self,
        env_url: Option<&str>,
        env_source_id: Option<&str>,
    ) -> HttpLogPushValidation {
        let mut errors = Vec::new();
        let mut warnings = Vec::new();
        if let Some(dir) = &self.spool_directory {
            if dir.chars().any(char::is_control) {
                errors.push("logging.http_push.spool_directory 不能包含控制字符".to_string());
            }
        }
        if !self.enabled {
            return HttpLogPushValidation { errors, warnings };
        }
        let env_url = env_url.map(str::trim).filter(|value| !value.is_empty());
        let env_source_id = env_source_id
            .map(str::trim)
            .filter(|value| !value.is_empty());
        let effective_url = env_url.unwrap_or_else(|| self.url.trim());
        match HttpEndpoint::parse(effective_url) {
            Ok(endpoint) => {
                if endpoint.port == 0 {
                    errors.push("logging.http_push.url 端口必须为 1–65535".to_string());
                }
                if matches!(endpoint.host.as_str(), "0.0.0.0" | "::") {
                    errors.push(format!(
                        "logging.http_push.url 不能使用通配主机地址: {}",
                        endpoint.host
                    ));
                }
            }
            Err(error) => errors.push(error),
        }
        let source_id = env_source_id.unwrap_or_else(|| self.source_id.trim());
        if source_id.is_empty() || source_id.len() > 128 {
            errors.push("logging.http_push.source_id 必须包含 1–128 个非空字符".to_string());
        } else if source_id.chars().any(char::is_control) {
            errors.push("logging.http_push.source_id 不能包含控制字符".to_string());
        }
        if !(MIN_BATCH_INTERVAL_MS..=MAX_BATCH_INTERVAL_MS).contains(&self.batch_interval_ms) {
            warnings.push(format!(
                "logging.http_push.batch_interval_ms 超出推荐范围 {MIN_BATCH_INTERVAL_MS}–{MAX_BATCH_INTERVAL_MS} 毫秒，运行期将自动钳制"
            ));
        }
        if !(MIN_BATCH_SIZE..=MAX_BATCH_SIZE).contains(&self.batch_size) {
            warnings.push(format!(
                "logging.http_push.batch_size 超出推荐范围 {MIN_BATCH_SIZE}–{MAX_BATCH_SIZE}，运行期将自动钳制"
            ));
        }
        if !(MIN_QUEUE_CAPACITY..=MAX_QUEUE_CAPACITY).contains(&self.queue_capacity) {
            warnings.push(format!(
                "logging.http_push.queue_capacity 超出推荐范围 {MIN_QUEUE_CAPACITY}–{MAX_QUEUE_CAPACITY}，运行期将自动钳制"
            ));
        }
        if !(MIN_SPOOL_MAX_BYTES..=MAX_SPOOL_MAX_BYTES).contains(&self.spool_max_bytes) {
            warnings.push(format!(
                "logging.http_push.spool_max_bytes 超出推荐范围 {MIN_SPOOL_MAX_BYTES}–{MAX_SPOOL_MAX_BYTES} 字节，运行期将自动钳制"
            ));
        }
        if !(MIN_REQUEST_TIMEOUT_MS..=MAX_REQUEST_TIMEOUT_MS).contains(&self.request_timeout_ms) {
            warnings.push(format!(
                "logging.http_push.request_timeout_ms 超出推荐范围 {MIN_REQUEST_TIMEOUT_MS}–{MAX_REQUEST_TIMEOUT_MS} 毫秒，运行期将自动钳制"
            ));
        }
        HttpLogPushValidation { errors, warnings }
    }

    fn resolved(mut self, log_dir: &Path) -> Result<ResolvedConfig, String> {
        if let Ok(value) = std::env::var(PUSH_URL_ENV) {
            if !value.trim().is_empty() {
                self.enabled = true;
                self.url = value;
            }
        }
        if let Ok(value) = std::env::var(PUSH_SOURCE_ENV) {
            if !value.trim().is_empty() {
                self.source_id = value;
            }
        }
        if !self.enabled {
            return Err("disabled".to_string());
        }
        let endpoint = HttpEndpoint::parse(self.url.trim())?;
        let source_id = self.source_id.trim().to_string();
        if source_id.is_empty() || source_id.len() > 128 {
            return Err("logging.http_push.source_id must contain 1..128 characters".to_string());
        }
        if source_id.chars().any(char::is_control) {
            return Err(
                "logging.http_push.source_id must not contain control characters".to_string(),
            );
        }
        let spool_dir = match self.spool_directory.as_deref().map(str::trim) {
            Some(value) if !value.is_empty() => {
                let path = PathBuf::from(value);
                if path.is_absolute() {
                    path
                } else {
                    log_dir.join(path)
                }
            }
            _ => log_dir.join("push-spool"),
        };
        Ok(ResolvedConfig {
            endpoint,
            signer: std::env::var_os(PUSH_KEY_FILE_ENV)
                .map(|path| LogSigner::load(Path::new(&path)))
                .transpose()?,
            source_id,
            batch_interval: Duration::from_millis(
                self.batch_interval_ms
                    .clamp(MIN_BATCH_INTERVAL_MS, MAX_BATCH_INTERVAL_MS),
            ),
            batch_size: self.batch_size.clamp(MIN_BATCH_SIZE, MAX_BATCH_SIZE),
            queue_capacity: self
                .queue_capacity
                .clamp(MIN_QUEUE_CAPACITY, MAX_QUEUE_CAPACITY),
            spool_path: spool_dir.join(SPOOL_FILE),
            spool_max_bytes: self
                .spool_max_bytes
                .clamp(MIN_SPOOL_MAX_BYTES, MAX_SPOOL_MAX_BYTES),
            request_timeout: Duration::from_millis(
                self.request_timeout_ms
                    .clamp(MIN_REQUEST_TIMEOUT_MS, MAX_REQUEST_TIMEOUT_MS),
            ),
        })
    }
}

// Never put the key or its path in the editable gateway configuration, status
// JSON, or Debug output. A configured but unreadable key disables HTTP only.
#[derive(Clone)]
struct LogSigner([u8; 32]);

impl LogSigner {
    fn load(path: &Path) -> Result<Self, String> {
        let mut text = String::new();
        File::open(path)
            .and_then(|file| file.take(129).read_to_string(&mut text))
            .map_err(|_| format!("cannot read {PUSH_KEY_FILE_ENV}"))?;
        let value = text.trim();
        if text.len() > 128 || value.len() != 64 || !value.bytes().all(|b| b.is_ascii_hexdigit()) {
            return Err(format!("{PUSH_KEY_FILE_ENV} must contain 64 hex digits"));
        }
        let mut key = [0u8; 32];
        for (i, byte) in key.iter_mut().enumerate() {
            *byte = u8::from_str_radix(&value[i * 2..i * 2 + 2], 16)
                .map_err(|_| format!("invalid {PUSH_KEY_FILE_ENV}"))?;
        }
        Ok(Self(key))
    }

    fn signature(&self, timestamp: i64, body: &[u8]) -> String {
        let mut mac = Hmac::<Sha256>::new_from_slice(&self.0).expect("fixed HMAC key");
        mac.update(format!("rcd-log-v1\n{timestamp}\n").as_bytes());
        mac.update(&Sha256::digest(body));
        format!("{:x}", mac.finalize().into_bytes())
    }
}

#[derive(Clone)]
struct ResolvedConfig {
    endpoint: HttpEndpoint,
    signer: Option<LogSigner>,
    source_id: String,
    batch_interval: Duration,
    batch_size: usize,
    queue_capacity: usize,
    spool_path: PathBuf,
    spool_max_bytes: u64,
    request_timeout: Duration,
}

#[derive(Debug, Clone)]
struct PendingRecord {
    timestamp: String,
    level: String,
    component: String,
    message: String,
    urgent: bool,
}

#[derive(Debug)]
struct LogChannels {
    normal: SyncSender<PendingRecord>,
    high: SyncSender<PendingRecord>,
}

#[derive(Debug, Clone)]
pub(crate) struct HttpLogSink(Arc<RwLock<Option<LogChannels>>>);

impl HttpLogSink {
    fn new(normal: SyncSender<PendingRecord>, high: SyncSender<PendingRecord>) -> Self {
        Self(Arc::new(RwLock::new(Some(LogChannels { normal, high }))))
    }

    // A logger or audit sink may still have a clone. Close all of them
    // before draining, waiting only for try_send calls already in progress.
    fn close(&self) {
        self.0.write().unwrap_or_else(|e| e.into_inner()).take();
    }

    pub(crate) fn enqueue_command_audit(&self, level: Level, message: &str) {
        self.enqueue_pending(PendingRecord {
            timestamp: Utc::now().to_rfc3339_opts(SecondsFormat::Millis, true),
            level: level.to_string(),
            component: crate::logging::COMMAND_AUDIT_TARGET.into(),
            message: truncate_utf8(message, MAX_MESSAGE_BYTES),
            urgent: true,
        });
    }

    pub(crate) fn enqueue(&self, record: &Record<'_>) {
        let level = record.level();
        let pending = PendingRecord {
            timestamp: Utc::now().to_rfc3339_opts(SecondsFormat::Millis, true),
            level: level.to_string(),
            component: truncate_utf8(record.target(), 256),
            message: truncate_utf8(&record.args().to_string(), MAX_MESSAGE_BYTES),
            urgent: matches!(level, Level::Warn | Level::Error),
        };
        self.enqueue_pending(pending);
    }

    fn enqueue_pending(&self, pending: PendingRecord) {
        let Ok(guard) = self.0.try_read() else {
            return;
        };
        let Some(channels) = guard.as_ref() else {
            return;
        };
        let pending = if pending.urgent {
            match channels.high.try_send(pending) {
                Ok(()) | Err(TrySendError::Disconnected(_)) => return,
                Err(TrySendError::Full(value)) => value,
            }
        } else {
            pending
        };
        let _ = channels.normal.try_send(pending);
    }
}

pub(crate) struct HttpLogPushGuard {
    sink: HttpLogSink,
    shutdown: mpsc::Sender<()>,
    worker: Option<JoinHandle<()>>,
}

impl HttpLogPushGuard {
    pub(crate) fn start(
        config: HttpLogPushConfig,
        log_dir: &Path,
    ) -> Result<(HttpLogSink, Self), String> {
        let resolved = config.resolved(log_dir)?;
        if let Some(parent) = resolved.spool_path.parent() {
            fs::create_dir_all(parent)
                .map_err(|error| format!("create HTTP log spool directory {parent:?}: {error}"))?;
        }
        let (normal_tx, normal_rx) = mpsc::sync_channel(resolved.queue_capacity);
        let (high_tx, high_rx) = mpsc::sync_channel(HIGH_PRIORITY_CAPACITY);
        let (shutdown_tx, shutdown_rx) = mpsc::channel();
        let sink = HttpLogSink::new(normal_tx, high_tx);
        let worker = thread::Builder::new()
            .name("rcd-http-log-push".to_string())
            .spawn(move || run_worker(resolved, normal_rx, high_rx, shutdown_rx))
            .map_err(|error| format!("start HTTP log push worker: {error}"))?;
        Ok((
            sink.clone(),
            Self {
                sink,
                shutdown: shutdown_tx,
                worker: Some(worker),
            },
        ))
    }

    pub(crate) fn shutdown(&mut self) {
        if let Some(worker) = self.worker.take() {
            self.sink.close();
            let _ = self.shutdown.send(());
            let _ = worker.join();
        }
    }
}

impl Drop for HttpLogPushGuard {
    fn drop(&mut self) {
        self.shutdown();
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
struct StoredLogEvent {
    #[serde(skip)]
    line_bytes: u64,
    source_id: String,
    boot_id: String,
    sequence: u64,
    timestamp: String,
    level: String,
    component: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    port_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    device_id: Option<String>,
    message: String,
}

impl StoredLogEvent {
    // Match the manager's ingestion constraints before replay. An old spool
    // may begin after an ACK, so only adjacent sequences can be checked here.
    fn replayable(&self, source: &str, previous: Option<&Self>) -> bool {
        self.source_id == source
            && !self.boot_id.is_empty()
            && self.boot_id.len() <= 128
            && !self.boot_id.chars().any(char::is_control)
            && self.sequence > 0
            && previous.is_none_or(|prev| {
                prev.boot_id != self.boot_id || prev.sequence.checked_add(1) == Some(self.sequence)
            })
            && matches!(
                self.level.as_str(),
                "TRACE" | "DEBUG" | "INFO" | "WARN" | "ERROR"
            )
            && chrono::DateTime::parse_from_rfc3339(&self.timestamp).is_ok_and(|time| {
                // Go rejects its zero time and leap seconds.
                chrono::Datelike::year(&time) > 1 && time.timestamp_subsec_nanos() < 1_000_000_000
            })
    }
}

#[derive(Serialize)]
struct LogBatch<'a> {
    source_id: &'a str,
    boot_id: &'a str,
    first_sequence: u64,
    events: &'a [&'a StoredLogEvent],
}

#[derive(Deserialize)]
struct LogAck {
    source_id: String,
    boot_id: String,
    accepted_through: u64,
}

#[derive(Default)]
struct Spool {
    events: VecDeque<StoredLogEvent>,
    bytes: u64,
    boot_id: String,
    next_sequence: u64,
    dirty: bool,
    // Never replace an unread file, including after an in-memory HTTP ACK.
    pending_restore: Option<String>,
}

impl Spool {
    fn load(path: &Path, source_id: &str) -> Self {
        let mut spool = Self {
            boot_id: new_boot_id(),
            pending_restore: Some(source_id.into()),
            ..Self::default()
        };
        if let Err(error) = spool.restore(path) {
            eprintln!("HTTP 日志补发文件未能读取，保留原件并继续内存推送: {error}");
        }
        spool
    }

    fn restore(&mut self, path: &Path) -> io::Result<()> {
        let Some(source) = self.pending_restore.as_deref() else {
            return Ok(());
        };
        let file = match File::open(path) {
            Ok(file) => file,
            Err(error) if error.kind() == io::ErrorKind::NotFound => {
                self.pending_restore = None;
                return Ok(());
            }
            Err(error) => return Err(error),
        };
        // Stage the whole read separately. A mid-file I/O failure must not
        // expose a partial queue or cause a retry to duplicate its prefix.
        let mut previous = Self::default();
        let mut reader = BufReader::new(file);
        let mut line = Vec::new();
        loop {
            line.clear();
            let n = reader
                .by_ref()
                .take(MAX_SPOOL_LINE_BYTES + 1)
                .read_until(b'\n', &mut line)?;
            if n == 0 {
                break;
            }
            if let Some(event) =
                serde_json::from_slice::<StoredLogEvent>(&line)
                    .ok()
                    .filter(|event| {
                        n as u64 <= MAX_SPOOL_LINE_BYTES
                            && event.replayable(source, previous.events.back())
                    })
            {
                previous.push(event);
                continue;
            }
            // A missing sequence poisons every later upload for this boot.
            // Keep a single immutable copy, never overwrite older evidence.
            // If that slot is occupied or unavailable, leave the original
            // alone and keep the current boot delivering directly over HTTP.
            drop(reader);
            let evidence = path.with_extension("jsonl.damaged");
            fs::hard_link(path, &evidence)?;
            fs::remove_file(path)?;
            eprintln!(
                "HTTP 日志补发文件第 {} 行损坏或不连续，仅重放此前记录；原件保留于 {evidence:?}",
                previous.events.len() + 1
            );
            self.dirty = true;
            break;
        }
        previous.events.append(&mut self.events);
        self.events = previous.events;
        self.bytes += previous.bytes;
        self.pending_restore = None;
        Ok(())
    }

    fn push(&mut self, mut event: StoredLogEvent) {
        // Older spool files could include an ellipsis outside the byte limit.
        bound_field(&mut event.component, 256);
        bound_field(&mut event.message, MAX_MESSAGE_BYTES);
        if let Some(port) = &mut event.port_id {
            bound_field(port, 256);
        }
        if let Some(device) = &mut event.device_id {
            bound_field(device, 128);
        }
        event.line_bytes = serde_json::to_vec(&event).expect("log event JSON").len() as u64 + 1;
        self.bytes += event.line_bytes;
        self.events.push_back(event);
    }

    fn enqueue(&mut self, source_id: &str, record: PendingRecord) {
        self.next_sequence += 1;
        let (port_id, device_id) = extract_log_context(&record.message);
        self.push(StoredLogEvent {
            line_bytes: 0,
            source_id: source_id.into(),
            boot_id: self.boot_id.clone(),
            sequence: self.next_sequence,
            timestamp: record.timestamp,
            level: record.level,
            component: record.component,
            port_id,
            device_id,
            message: record.message,
        });
        self.dirty = true;
    }

    fn persist(&mut self, path: &Path, limit: u64) -> io::Result<()> {
        self.restore(path)?;
        self.enforce_limit(limit);
        if self.dirty {
            save_spool(path, &self.events)?;
            self.dirty = false;
        }
        Ok(())
    }

    fn retry_interval(&self) -> Duration {
        // A corrupt file with a full evidence slot may be costly to re-read.
        Duration::from_secs(if self.pending_restore.is_some() {
            30
        } else {
            1
        })
    }

    fn next_batch(&self, max: usize) -> Vec<&StoredLogEvent> {
        let Some(first) = self.events.front() else {
            return Vec::new();
        };
        let mut bytes = 0;
        self.events
            .iter()
            .take(max)
            .take_while(|event| {
                bytes += event.line_bytes;
                event.boot_id == first.boot_id && bytes <= MAX_BATCH_EVENT_BYTES
            })
            .collect()
    }

    fn remove_prefix(&mut self, count: usize) {
        for event in self.events.drain(..count) {
            self.bytes -= event.line_bytes;
        }
        self.dirty = true;
    }

    fn quarantine_gap(&mut self, path: &Path, expected: u64) -> io::Result<()> {
        // Preserve a complete snapshot before touching the queue. save_spool
        // replaces the file by rename, so future writes cannot alter this link.
        if self.dirty {
            save_spool(path, &self.events)?;
        }
        let evidence = path.with_extension(format!("jsonl.gap-{}", new_boot_id()));
        fs::hard_link(path, &evidence)?;
        let first = &self.events[0];
        let count = self
            .events
            .iter()
            .take_while(|event| event.boot_id == first.boot_id)
            .count();
        eprintln!(
            "HTTP 日志补发缺序，旧 boot {} 期望 {expected}、首条 {}；隔离 {count} 条未确认记录，完整队列保留于 {evidence:?}",
            first.boot_id, first.sequence
        );
        self.remove_prefix(count);
        Ok(())
    }

    fn enforce_limit(&mut self, limit: u64) {
        if self.bytes <= limit {
            return;
        }
        // A dropped entry creates a gap. Budget for the new identity before
        // eviction, then renumber retained entries without changing their order.
        self.boot_id = new_boot_id();
        let max_digits = self.events.len().ilog10() + 1;
        for event in &mut self.events {
            self.bytes -= event.line_bytes;
            event.line_bytes -= event.boot_id.len() as u64 + u64::from(event.sequence.ilog10() + 1);
            event.boot_id.clone_from(&self.boot_id);
            event.line_bytes += self.boot_id.len() as u64 + u64::from(max_digits);
            self.bytes += event.line_bytes;
        }
        self.events.retain(|event| {
            if self.bytes > limit && matches!(event.level.as_str(), "TRACE" | "DEBUG" | "INFO") {
                self.bytes -= event.line_bytes;
                return false;
            }
            true
        });
        while self.bytes > limit {
            let Some(event) = self.events.pop_front() else {
                break;
            };
            self.bytes -= event.line_bytes;
        }
        for (index, event) in self.events.iter_mut().enumerate() {
            event.sequence = index as u64 + 1;
            let excess = u64::from(max_digits - event.sequence.ilog10() - 1);
            self.bytes -= excess;
            event.line_bytes -= excess;
        }
        self.next_sequence = self.events.len() as u64;
        self.dirty = true;
    }
}

fn run_worker(
    config: ResolvedConfig,
    normal_rx: Receiver<PendingRecord>,
    high_rx: Receiver<PendingRecord>,
    shutdown_rx: Receiver<()>,
) {
    let mut spool = Spool::load(&config.spool_path, &config.source_id);
    let mut last_batch_at = Instant::now();
    let mut next_attempt_at = Instant::now();
    let mut next_save_at = Instant::now();
    let mut retry_delay = Duration::from_secs(1);
    let mut wake_record = None;

    loop {
        // The sink closes both senders before shutdown. Drain everything
        // accepted, but still make at most one final HTTP request.
        let stopping = shutdown_rx.try_recv().is_ok();
        let limit = if stopping { usize::MAX } else { 512 };
        let mut urgent = false;
        for record in wake_record
            .take()
            .into_iter()
            .chain(high_rx.try_iter())
            .chain(normal_rx.try_iter())
            .take(limit)
        {
            urgent |= record.urgent;
            spool.enqueue(&config.source_id, record);
        }
        spool.enforce_limit(config.spool_max_bytes);
        let due = stopping
            || urgent
            || spool.events.len() >= config.batch_size
            || last_batch_at.elapsed() >= config.batch_interval;
        if due && (stopping || Instant::now() >= next_save_at) {
            if let Err(error) = spool.persist(&config.spool_path, config.spool_max_bytes) {
                eprintln!("HTTP 日志补发文件写入失败: {error}");
                next_save_at = Instant::now() + spool.retry_interval();
            }
        }

        if due && !spool.events.is_empty() && Instant::now() >= next_attempt_at {
            match post_batch(&config, &mut spool) {
                Ok(()) => {
                    retry_delay = Duration::from_secs(1);
                    next_attempt_at = Instant::now();
                    last_batch_at = Instant::now();
                }
                Err(error) => {
                    if retry_delay == Duration::from_secs(1) {
                        eprintln!("HTTP 日志推送暂不可用，将在后台补发: {error}");
                    }
                    next_attempt_at = Instant::now() + retry_delay;
                    retry_delay = (retry_delay * 2).min(Duration::from_secs(30));
                }
            }
        }
        if stopping || (spool.dirty && due && Instant::now() >= next_save_at) {
            if let Err(error) = spool.persist(&config.spool_path, config.spool_max_bytes) {
                eprintln!("HTTP 日志补发文件未能保存，请核对本机滚动日志: {error}");
                next_save_at = Instant::now() + spool.retry_interval();
            }
        }
        if stopping {
            return;
        }
        wake_record = high_rx.recv_timeout(Duration::from_millis(25)).ok();
    }
}

fn post_batch(config: &ResolvedConfig, spool: &mut Spool) -> Result<(), String> {
    let events = spool.next_batch(config.batch_size);
    let first = events
        .first()
        .ok_or_else(|| "empty log batch".to_string())?;
    let body = serde_json::to_vec(&LogBatch {
        source_id: &first.source_id,
        boot_id: &first.boot_id,
        first_sequence: first.sequence,
        events: &events,
    })
    .map_err(|error| format!("encode log batch: {error}"))?;
    let (status, response) = http_post_json(config, &body)?;
    if !(200..300).contains(&status) {
        if let Some(expected) = replay_gap(status, &response, first, &spool.boot_id) {
            return spool
                .quarantine_gap(&config.spool_path, expected)
                .map_err(|error| format!("旧 boot 日志隔离失败，保留队列: {error}"));
        }
        return Err(format!(
            "manager returned HTTP {status}: {}",
            truncate_utf8(&String::from_utf8_lossy(&response), 512)
        ));
    }
    let ack: LogAck = serde_json::from_slice(&response)
        .map_err(|error| format!("decode manager log ACK: {error}"))?;
    let count = acknowledged_count(&events, &spool.boot_id, ack)?;
    spool.remove_prefix(count);
    Ok(())
}

fn replay_gap(status: u16, body: &[u8], first: &StoredLogEvent, active_boot: &str) -> Option<u64> {
    if status != 409 || first.boot_id == active_boot {
        return None;
    }
    let response: serde_json::Value = serde_json::from_slice(body).ok()?;
    let error = &response["error"];
    if error["code"] != "log_sequence_gap" {
        return None;
    }
    let expected = error["details"]["expected_sequence"].as_u64()?;
    let actual = error["details"]["actual_sequence"].as_u64()?;
    (expected > 0 && expected < actual && actual == first.sequence).then_some(expected)
}

fn acknowledged_count(
    events: &[&StoredLogEvent],
    active_boot: &str,
    ack: LogAck,
) -> Result<usize, String> {
    let first = events[0];
    if ack.source_id != first.source_id || ack.boot_id != first.boot_id {
        return Err("manager log ACK identity does not match request".to_string());
    }
    if ack.accepted_through < first.sequence {
        return Err("manager log ACK did not accept the first event".to_string());
    }
    // Older managers reply with the stream cursor. Only a replay from a
    // previous boot may already be ahead, and only this request can be removed.
    if first.boot_id == active_boot && ack.accepted_through > events[events.len() - 1].sequence {
        return Err("manager log ACK exceeds the submitted batch".to_string());
    }
    Ok(events.partition_point(|event| event.sequence <= ack.accepted_through))
}

#[cfg(windows)]
fn replace_file_atomic(from: &Path, to: &Path) -> io::Result<()> {
    use std::os::windows::ffi::OsStrExt;

    const MOVEFILE_REPLACE_EXISTING: u32 = 0x1;
    const MOVEFILE_WRITE_THROUGH: u32 = 0x8;

    #[link(name = "kernel32")]
    extern "system" {
        fn MoveFileExW(existing: *const u16, new: *const u16, flags: u32) -> i32;
    }

    let from_wide: Vec<u16> = from.as_os_str().encode_wide().chain(Some(0)).collect();
    let to_wide: Vec<u16> = to.as_os_str().encode_wide().chain(Some(0)).collect();
    let ok = unsafe {
        MoveFileExW(
            from_wide.as_ptr(),
            to_wide.as_ptr(),
            MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH,
        )
    };
    if ok != 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    }
}

#[cfg(not(windows))]
fn replace_file_atomic(from: &Path, to: &Path) -> io::Result<()> {
    fs::rename(from, to)
}

fn save_spool(path: &Path, events: &VecDeque<StoredLogEvent>) -> io::Result<()> {
    let parent = path.parent().unwrap_or_else(|| Path::new("."));
    fs::create_dir_all(parent)?;
    let seq = SPOOL_TMP_SEQ.fetch_add(1, Ordering::Relaxed);
    let temporary = path.with_extension(format!("tmp-{}-{seq}", std::process::id()));
    let write_result = (|| -> io::Result<()> {
        let mut file = BufWriter::new(File::create(&temporary)?);
        for event in events {
            serde_json::to_writer(&mut file, event).map_err(io::Error::other)?;
            file.write_all(b"\n")?;
        }
        file.flush()?;
        file.get_ref().sync_all()?;
        Ok(())
    })();
    if let Err(error) = write_result {
        let _ = fs::remove_file(&temporary);
        return Err(error);
    }
    if let Err(error) = replace_file_atomic(&temporary, path) {
        let _ = fs::remove_file(&temporary);
        return Err(error);
    }
    Ok(())
}

fn bound_field(value: &mut String, max: usize) {
    if value.len() > max {
        *value = truncate_utf8(value, max);
    }
}

fn new_boot_id() -> String {
    let seq = BOOT_ID_SEQ.fetch_add(1, Ordering::Relaxed);
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_nanos();
    format!("{:x}-{:x}-{:x}", nanos, std::process::id(), seq)
}

fn truncate_utf8(value: &str, max_bytes: usize) -> String {
    if value.len() <= max_bytes {
        return value.to_string();
    }
    let mut end = max_bytes.saturating_sub('…'.len_utf8());
    while !value.is_char_boundary(end) {
        end -= 1;
    }
    format!("{}…", &value[..end])
}

fn extract_log_context(message: &str) -> (Option<String>, Option<String>) {
    if message.starts_with('{') {
        if let Ok(value) = serde_json::from_str::<serde_json::Value>(message) {
            return (
                value
                    .get("port_id")
                    .and_then(|v| v.as_str())
                    .map(str::to_owned),
                value
                    .get("device_id")
                    .and_then(|v| v.as_str())
                    .map(str::to_owned),
            );
        }
    }
    let port = extract_token(message, &["port_id=", "port=", "串口="]).or_else(|| {
        message
            .split_whitespace()
            .find(|part| part.starts_with("/dev/tty"))
            .map(clean_token)
    });
    let device = extract_token(message, &["device_id=", "device=", "站点="]);
    (port, device)
}

fn extract_token(message: &str, prefixes: &[&str]) -> Option<String> {
    prefixes.iter().find_map(|prefix| {
        let start = message.find(prefix)? + prefix.len();
        let value = message[start..]
            .split_whitespace()
            .next()
            .map(clean_token)?;
        (!value.is_empty()).then_some(value)
    })
}

fn clean_token(value: &str) -> String {
    value
        .trim_matches(|character: char| matches!(character, ',' | ';' | ']' | ')' | '"' | '\''))
        .chars()
        .take(128)
        .collect()
}

#[derive(Debug, Clone)]
struct HttpEndpoint {
    host: String,
    port: u16,
    path: String,
    host_header: String,
}

impl HttpEndpoint {
    fn parse(value: &str) -> Result<Self, String> {
        if value.chars().any(|c| c.is_control() || c.is_whitespace()) {
            return Err("logging.http_push.url contains invalid whitespace".into());
        }
        let rest = value.strip_prefix("http://").ok_or_else(|| {
            "logging.http_push.url must use http:// while TLS is disabled".to_string()
        })?;
        let (authority, path) = match rest.find('/') {
            Some(index) => (&rest[..index], &rest[index..]),
            None => (rest, "/"),
        };
        if authority.is_empty() || authority.contains('@') || path.contains('#') {
            return Err("logging.http_push.url is invalid".to_string());
        }
        let (host, port) = if let Some(bracketed) = authority.strip_prefix('[') {
            let end = bracketed
                .find(']')
                .ok_or_else(|| "invalid IPv6 log push URL".to_string())?;
            let host = &bracketed[..end];
            let suffix = &bracketed[end + 1..];
            let port = if suffix.is_empty() {
                80
            } else if let Some(port_str) = suffix.strip_prefix(':') {
                port_str
                    .parse::<u16>()
                    .map_err(|_| "invalid log push URL port".to_string())?
            } else {
                return Err("invalid IPv6 log push URL port".to_string());
            };
            (host.to_string(), port)
        } else if let Some((host, port)) = authority.rsplit_once(':') {
            (
                host.to_string(),
                port.parse::<u16>()
                    .map_err(|_| "invalid log push URL port".to_string())?,
            )
        } else {
            (authority.to_string(), 80)
        };
        if host.trim().is_empty() {
            return Err("log push URL host is empty".to_string());
        }
        Ok(Self {
            host,
            port,
            path: path.to_string(),
            host_header: authority.to_string(),
        })
    }
}

fn http_post_json(config: &ResolvedConfig, body: &[u8]) -> Result<(u16, Vec<u8>), String> {
    let endpoint = &config.endpoint;
    let timeout = config.request_timeout;
    let address = (endpoint.host.as_str(), endpoint.port)
        .to_socket_addrs()
        .map_err(|error| format!("resolve manager address: {error}"))?
        .next()
        .ok_or_else(|| "manager address did not resolve".to_string())?;
    let mut stream = TcpStream::connect_timeout(&address, timeout)
        .map_err(|error| format!("connect manager: {error}"))?;
    stream
        .set_read_timeout(Some(timeout))
        .map_err(|error| error.to_string())?;
    stream
        .set_write_timeout(Some(timeout))
        .map_err(|error| error.to_string())?;
    let auth = config
        .signer
        .as_ref()
        .map(|signer| {
            let time = Utc::now().timestamp();
            format!(
                "X-RCD-Log-Time: {time}\r\nX-RCD-Log-Signature: {}\r\n",
                signer.signature(time, body)
            )
        })
        .unwrap_or_default();
    write!(stream,
        "POST {} HTTP/1.1\r\nHost: {}\r\nContent-Type: application/json\r\nAccept: application/json\r\nContent-Length: {}\r\n{auth}Connection: close\r\n\r\n",
        endpoint.path, endpoint.host_header, body.len())
        .and_then(|_| stream.write_all(body))
        .and_then(|_| stream.flush())
        .map_err(|error| format!("write manager request: {error}"))?;
    read_bounded_http_response(stream)
}

fn read_bounded_http_response<R: Read>(reader: R) -> Result<(u16, Vec<u8>), String> {
    let mut response = Vec::new();
    reader
        .take((MAX_RESPONSE_BYTES + 1) as u64)
        .read_to_end(&mut response)
        .map_err(|error| format!("read manager response: {error}"))?;
    if response.len() > MAX_RESPONSE_BYTES {
        return Err(format!(
            "manager response exceeded {} bytes limit",
            MAX_RESPONSE_BYTES
        ));
    }
    parse_http_response(&response)
}

fn parse_http_response(response: &[u8]) -> Result<(u16, Vec<u8>), String> {
    let split = response
        .windows(4)
        .position(|window| window == b"\r\n\r\n")
        .ok_or_else(|| "manager returned an invalid HTTP response".to_string())?;
    let headers = std::str::from_utf8(&response[..split])
        .map_err(|_| "manager returned non-UTF8 HTTP headers".to_string())?;
    let status = headers
        .lines()
        .next()
        .and_then(|line| line.split_whitespace().nth(1))
        .and_then(|value| value.parse::<u16>().ok())
        .ok_or_else(|| "manager HTTP status is invalid".to_string())?;
    let mut body = response[split + 4..].to_vec();
    let chunked = headers.lines().skip(1).any(|line| {
        line.split_once(':').is_some_and(|(name, value)| {
            name.eq_ignore_ascii_case("transfer-encoding")
                && value.to_ascii_lowercase().contains("chunked")
        })
    });
    if chunked {
        body = decode_chunked(&body)?;
    }
    Ok((status, body))
}

fn decode_chunked(body: &[u8]) -> Result<Vec<u8>, String> {
    let mut result = Vec::new();
    let mut offset = 0;
    loop {
        let line_end = body[offset..]
            .windows(2)
            .position(|window| window == b"\r\n")
            .map(|index| offset + index)
            .ok_or_else(|| "invalid chunked response".to_string())?;
        let size_text = std::str::from_utf8(&body[offset..line_end])
            .map_err(|_| "invalid chunk size".to_string())?;
        let size = usize::from_str_radix(size_text.split(';').next().unwrap_or(""), 16)
            .map_err(|_| "invalid chunk size".to_string())?;
        offset = line_end + 2;
        if size == 0 {
            return Ok(result);
        }
        let chunk_end = offset
            .checked_add(size)
            .ok_or_else(|| "chunk size overflow".to_string())?;
        let next_offset = chunk_end
            .checked_add(2)
            .ok_or_else(|| "chunk size overflow".to_string())?;
        if next_offset > body.len() {
            return Err("truncated chunked response".to_string());
        }
        if &body[chunk_end..next_offset] != b"\r\n" {
            return Err("invalid chunk terminator".to_string());
        }
        if result.len().saturating_add(size) > MAX_RESPONSE_BYTES {
            return Err(format!(
                "chunked response exceeded {} bytes limit",
                MAX_RESPONSE_BYTES
            ));
        }
        result.extend_from_slice(&body[offset..chunk_end]);
        offset = next_offset;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_manager_http_url() {
        let endpoint =
            HttpEndpoint::parse("http://192.168.10.46:8087/api/v1/lower-ingest/logs").unwrap();
        assert_eq!(endpoint.host, "192.168.10.46");
        assert_eq!(endpoint.port, 8087);
        assert_eq!(endpoint.path, "/api/v1/lower-ingest/logs");
        assert!(HttpEndpoint::parse("https://manager/logs").is_err());
    }

    #[test]
    fn chunked_ack_is_decoded() {
        let response =
            b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n4\r\ntest\r\n0\r\n\r\n";
        assert_eq!(
            parse_http_response(response).unwrap(),
            (200, b"test".to_vec())
        );
    }

    fn record(message: &str, urgent: bool) -> PendingRecord {
        PendingRecord {
            timestamp: "2026-01-01T00:00:00Z".into(),
            level: if urgent { "ERROR" } else { "INFO" }.into(),
            component: "serial".into(),
            message: message.into(),
            urgent,
        }
    }

    #[test]
    fn signed_log_shared_vector_and_invalid_files() {
        let dir = tempfile::tempdir().unwrap();
        let file = dir.path().join("key");
        assert!(LogSigner::load(&file).is_err());
        for text in [
            "",
            "secret",
            &"ab".repeat(31),
            &"ab".repeat(33),
            &"gg".repeat(32),
        ] {
            fs::write(&file, text).unwrap();
            assert!(LogSigner::load(&file).is_err());
        }
        fs::write(&file, format!("{}\r\n", "ab".repeat(32))).unwrap();
        let signer = LogSigner::load(&file).unwrap();
        assert_eq!(
            signer.signature(1700000000, br#"{"source_id":"test-source"}"#),
            "d86df167879c3c035fa5c955e39bebb44eeb39a771b8461f3a6b744e541b59eb"
        );
        assert!(HttpEndpoint::parse("http://localhost/logs\r\nX-Another: header").is_err());
    }

    #[test]
    fn shutdown_drains_more_than_one_batch_and_closes_all_sink_clones() {
        let dir = tempfile::tempdir().unwrap();
        let config = ResolvedConfig {
            endpoint: HttpEndpoint::parse("http://127.0.0.1:0/logs").unwrap(),
            signer: None,
            source_id: "s".into(),
            batch_interval: Duration::from_secs(60),
            batch_size: 100,
            queue_capacity: 1500,
            spool_path: dir.path().join(SPOOL_FILE),
            spool_max_bytes: 1 << 20,
            request_timeout: Duration::from_millis(250),
        };
        let (normal, normal_rx) = mpsc::sync_channel(config.queue_capacity);
        let (high, high_rx) = mpsc::sync_channel(HIGH_PRIORITY_CAPACITY);
        let sink = HttpLogSink::new(normal, high);
        let clone = sink.clone();
        for i in 0..1200 {
            sink.enqueue_pending(record(&format!("message {i}"), false));
        }
        clone.enqueue_pending(record("important", true));
        let (shutdown, shutdown_rx) = mpsc::channel();
        sink.close();
        clone.enqueue_pending(record("too late", true));
        shutdown.send(()).unwrap();
        run_worker(config.clone(), normal_rx, high_rx, shutdown_rx);
        let spool = Spool::load(&config.spool_path, "s");
        assert_eq!(spool.events.len(), 1201);
        assert_eq!(spool.events[0].message, "important");
        assert_eq!(spool.events[1200].message, "message 1199");
        assert_eq!(spool.events[1200].sequence, 1201);
        assert_eq!(spool.bytes, fs::metadata(config.spool_path).unwrap().len());
    }

    #[test]
    fn failed_save_retries_without_new_events_including_after_ack() {
        let dir = tempfile::tempdir().unwrap();
        let blocked = dir.path().join("not-a-directory");
        fs::write(&blocked, "busy").unwrap();
        let path = blocked.join(SPOOL_FILE);
        let mut spool = Spool::load(&path, "s");
        spool.enqueue("s", record("hello", false));
        assert!(spool.persist(&path, 1 << 20).is_err());
        assert!(spool.dirty);
        fs::remove_file(&blocked).unwrap();
        spool.persist(&path, 1 << 20).unwrap();
        assert!(!spool.dirty);
        assert_eq!(Spool::load(&path, "s").events.len(), 1);

        spool.remove_prefix(1);
        assert!(spool.persist(&path.join("blocked"), 1 << 20).is_err());
        assert!(spool.dirty);
        spool.persist(&path, 1 << 20).unwrap();
        assert!(!spool.dirty);
        assert_eq!(fs::metadata(path).unwrap().len(), 0);
    }

    #[test]
    fn damaged_replay_is_preserved_without_blocking_a_new_boot() {
        for bad in ["not JSON\n", "", "\u{fffd}\n"] {
            let dir = tempfile::tempdir().unwrap();
            let path = dir.path().join(SPOOL_FILE);
            let mut old = Spool::load(&path, "s");
            old.enqueue("s", record("first", false));
            old.enqueue("s", record("missing", false));
            old.enqueue("s", record("third", false));
            let bytes = format!(
                "{}\n{bad}{}\n",
                serde_json::to_string(&old.events[0]).unwrap(),
                serde_json::to_string(&old.events[2]).unwrap()
            );
            fs::write(&path, &bytes).unwrap();
            let mut replay = Spool::load(&path, "s");
            replay.enqueue("s", record("new", false));
            replay.persist(&path, 1 << 20).unwrap();
            assert_eq!(replay.next_batch(100).len(), 1);
            assert_eq!(replay.events[0].message, "first");
            replay.remove_prefix(1);
            let batch = replay.next_batch(100);
            assert_eq!(batch[0].boot_id, replay.boot_id);
            assert_eq!(batch[0].sequence, 1);
            assert_eq!(batch[0].message, "new");
            let evidence = path.with_extension("jsonl.damaged");
            assert_eq!(fs::read_to_string(&evidence).unwrap(), bytes);

            // A second failure must not replace the first evidence or create
            // an unbounded sequence of quarantine files.
            fs::write(&path, "broken again").unwrap();
            let mut blocked = Spool::load(&path, "s");
            blocked.enqueue("s", record("live", false));
            assert!(blocked.persist(&path, 1 << 20).is_err());
            assert_eq!(blocked.next_batch(100)[0].message, "live");
            blocked.remove_prefix(1);
            assert!(blocked.persist(&path, 1 << 20).is_err());
            assert_eq!(fs::read_to_string(&path).unwrap(), "broken again");
            assert_eq!(fs::read_to_string(evidence).unwrap(), bytes);
            assert_eq!(fs::read_dir(dir.path()).unwrap().count(), 2);
        }
    }

    #[test]
    fn unread_spool_is_not_overwritten_and_precedes_new_events_after_recovery() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join(SPOOL_FILE);
        // A directory at the file path fails open (Windows) or read (Linux),
        // even when running tests as root.
        fs::create_dir(&path).unwrap();
        let mut current = Spool::load(&path, "s");
        current.enqueue("s", record("live", false));
        assert!(current.persist(&path, 1 << 20).is_err());
        assert!(path.is_dir());
        assert!(current.pending_restore.is_some());
        assert_eq!(current.next_batch(10)[0].message, "live");
        fs::remove_dir(&path).unwrap();
        let mut old = Spool::load(&path, "s");
        old.enqueue("s", record("old", false));
        old.persist(&path, 1 << 20).unwrap();
        current.persist(&path, 1 << 20).unwrap();
        current.persist(&path, 1 << 20).unwrap();
        let replay = Spool::load(&path, "s");
        assert_eq!(replay.events.len(), 2);
        assert_eq!(replay.next_batch(10)[0].message, "old");
        assert_eq!(replay.events[1].message, "live");
        assert_eq!(replay.bytes, fs::metadata(path).unwrap().len());
    }

    #[test]
    fn only_confirmed_missing_prefix_of_previous_boot_allows_quarantine() {
        let mut old = Spool {
            boot_id: "old".into(),
            next_sequence: 8,
            ..Spool::default()
        };
        old.enqueue("s", record("nine", false));
        let first = &old.events[0];
        let gap = |expected, actual| {
            serde_json::to_vec(&serde_json::json!({"error":{
                "code":"log_sequence_gap",
                "details":{"expected_sequence":expected, "actual_sequence":actual}
            }}))
            .unwrap()
        };
        let body = gap(2, 9);
        assert_eq!(replay_gap(409, &body, first, "new"), Some(2));
        assert_eq!(replay_gap(409, &body, first, "old"), None);
        assert_eq!(replay_gap(500, &body, first, "new"), None);
        for rejected in [
            gap(0, 9),
            gap(9, 9),
            gap(10, 9),
            gap(2, 10),
            br#"{"error":{"code":"other","details":{"expected_sequence":2,"actual_sequence":9}}}"#
                .to_vec(),
            br#"{"error":{"code":"log_sequence_gap"}}"#.to_vec(),
            b"incomplete".to_vec(),
        ] {
            assert_eq!(replay_gap(409, &rejected, first, "new"), None);
        }
    }

    #[test]
    fn gap_preserves_unacknowledged_boot_and_unblocks_subsequent_boot() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join(SPOOL_FILE);
        let previous = path.with_extension("jsonl.gap-previous");
        fs::write(&previous, "original").unwrap();
        let mut old = Spool {
            boot_id: "old".into(),
            next_sequence: 8,
            ..Spool::default()
        };
        old.enqueue("s", record("nine", false));
        old.enqueue("s", record("ten", false));
        old.persist(&path, 1 << 20).unwrap();
        let mut replay = Spool::load(&path, "s");
        replay.enqueue("s", record("new", false));
        replay.persist(&path, 1 << 20).unwrap();
        let snapshot = fs::read(&path).unwrap();
        assert!(replay.quarantine_gap(&path.join("blocked"), 2).is_err());
        assert_eq!(replay.events.len(), 3);
        assert_eq!(replay.next_batch(1)[0].sequence, 9);
        replay.quarantine_gap(&path, 2).unwrap();
        replay.persist(&path, 1 << 20).unwrap();
        assert_eq!(replay.events.len(), 1);
        assert_eq!(replay.events[0].boot_id, replay.boot_id);
        assert_eq!(replay.events[0].sequence, 1);
        assert_eq!(replay.bytes, fs::metadata(&path).unwrap().len());
        assert_eq!(fs::read_to_string(&previous).unwrap(), "original");
        let evidence = fs::read_dir(dir.path())
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .find(|file| file != &path && file != &previous)
            .unwrap();
        assert_eq!(fs::read(evidence).unwrap(), snapshot);
    }

    #[test]
    fn smaller_replay_caps_legacy_cursor_to_the_submitted_batch() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join(SPOOL_FILE);
        let mut spool = Spool::load(&path, "s");
        spool.boot_id = "old".into();
        for _ in 0..100 {
            spool.enqueue("s", record("old", false));
        }
        let ack = |accepted_through| LogAck {
            source_id: "s".into(),
            boot_id: "old".into(),
            accepted_through,
        };
        let batch = spool.next_batch(20);
        assert!(acknowledged_count(&batch, "old", ack(100)).is_err());
        assert_eq!(acknowledged_count(&batch, "old", ack(8)), Ok(8));
        spool.persist(&path, 1 << 20).unwrap();

        let mut replay = Spool::load(&path, "s");
        replay.enqueue("s", record("new", false));
        let batch = replay.next_batch(20);
        let mut wrong = ack(100);
        wrong.boot_id = "different".into();
        assert!(acknowledged_count(&batch, &replay.boot_id, wrong).is_err());
        let mut wrong = ack(100);
        wrong.source_id = "different".into();
        assert!(acknowledged_count(&batch, &replay.boot_id, wrong).is_err());
        assert!(acknowledged_count(&batch, &replay.boot_id, ack(0)).is_err());
        for _ in 0..5 {
            let batch = replay.next_batch(20);
            let count = acknowledged_count(&batch, &replay.boot_id, ack(100)).unwrap();
            assert_eq!(count, 20);
            replay.remove_prefix(count);
        }
        assert_eq!(replay.events.len(), 1);
        assert_eq!(replay.events[0].message, "new");
        assert_eq!(replay.events[0].sequence, 1);
    }

    #[test]
    fn batch_respects_manager_byte_limits_after_json_escaping() {
        let mut spool = Spool {
            boot_id: "old".into(),
            ..Spool::default()
        };
        let text = "测".repeat(MAX_MESSAGE_BYTES);
        assert!(truncate_utf8(&text, MAX_MESSAGE_BYTES).len() <= MAX_MESSAGE_BYTES);
        let mut large = record(&"\u{1}".repeat(MAX_MESSAGE_BYTES + 1), false);
        large.component = text;
        for _ in 0..32 {
            spool.enqueue("s", large.clone());
        }
        let batch = spool.next_batch(500);
        assert!(!batch.is_empty() && batch.len() < spool.events.len());
        assert!(batch[0].message.len() <= MAX_MESSAGE_BYTES);
        assert!(batch[0].component.len() <= 256);
        let body = serde_json::to_vec(&LogBatch {
            source_id: "s",
            boot_id: "old",
            first_sequence: 1,
            events: &batch,
        })
        .unwrap();
        assert!(body.len() <= 1 << 20);
    }

    #[test]
    fn overflowing_spool_rebases_retained_events_without_gaps() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join(SPOOL_FILE);
        let mut spool = Spool::load(&path, "s");
        spool.boot_id = "old".into();
        for _ in 0..15 {
            spool.enqueue("s", record(&"x".repeat(1024), false));
            spool.enqueue("s", record("important", true));
        }
        spool.enforce_limit(3000);
        assert!(!spool.events.is_empty());
        assert_ne!(spool.boot_id, "old");
        assert!(spool.bytes <= 3000);
        for (index, event) in spool.events.iter().enumerate() {
            assert_eq!(event.level, "ERROR");
            assert_eq!(event.sequence, index as u64 + 1);
            assert_eq!(event.boot_id, spool.boot_id);
        }
        assert_eq!(spool.next_sequence, spool.events.len() as u64);
        spool.persist(&path, 1 << 20).unwrap();
        assert_eq!(spool.bytes, fs::metadata(&path).unwrap().len());
        spool.enforce_limit(1);
        assert_eq!(spool.bytes, 0);
        assert!(spool.events.is_empty());
    }

    #[test]
    fn extracts_common_serial_context() {
        let (port, device) =
            extract_log_context("poll failed port_id=/dev/ttyWCH0 device_id=13 timeout");
        assert_eq!(port.as_deref(), Some("/dev/ttyWCH0"));
        assert_eq!(device.as_deref(), Some("13"));
    }

    #[test]
    fn command_audit_push_is_structured_urgent_and_nonblocking() {
        let (normal, normal_rx) = mpsc::sync_channel(1);
        let (high, high_rx) = mpsc::sync_channel(1);
        let sink = HttpLogSink::new(normal, high);
        let message =
            r#"{"schema_version":1,"port_id":"/dev/ttyWCH0","device_id":"13","sent_count":3}"#;
        sink.enqueue_command_audit(Level::Info, message);
        let record = high_rx.try_recv().unwrap();
        assert_eq!(record.component, crate::logging::COMMAND_AUDIT_TARGET);
        assert!(record.urgent);
        assert_eq!(
            extract_log_context(&record.message),
            (Some("/dev/ttyWCH0".into()), Some("13".into()))
        );
        // A full queue must never block the serial worker.
        for _ in 0..10 {
            sink.enqueue_command_audit(Level::Warn, message);
        }
        assert!(high_rx.try_recv().is_ok());
        assert!(normal_rx.try_recv().is_ok());
    }

    #[test]
    fn http_response_bounds_chunked_overflow_boot_id_and_ipv6_url_validation() {
        // Bounded HTTP response rejects oversized payloads.
        let mut oversized = b"HTTP/1.1 200 OK\r\n\r\n".to_vec();
        oversized.resize(MAX_RESPONSE_BYTES + 16, b'a');
        assert!(read_bounded_http_response(&oversized[..]).is_err());

        // Chunked decoder rejects usize-overflowing chunk sizes without panicking.
        let overflow_chunk =
            b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nffffffffffffffff\r\nabc\r\n0\r\n\r\n";
        assert!(parse_http_response(overflow_chunk).is_err());

        // Consecutive new_boot_id calls are always distinct even on coarse clocks.
        let id1 = new_boot_id();
        let id2 = new_boot_id();
        assert_ne!(id1, id2);

        // IPv6 URL port validation accepts empty or :port and rejects trailing garbage.
        let v6_default = HttpEndpoint::parse("http://[::1]/logs").unwrap();
        assert_eq!(v6_default.host, "::1");
        assert_eq!(v6_default.port, 80);
        let v6_port = HttpEndpoint::parse("http://[::1]:8087/logs").unwrap();
        assert_eq!(v6_port.host, "::1");
        assert_eq!(v6_port.port, 8087);
        assert!(HttpEndpoint::parse("http://[::1]garbage/logs").is_err());
        assert!(HttpEndpoint::parse("http://[::1]:/logs").is_err());
        assert!(HttpEndpoint::parse("http://[::1]:abc/logs").is_err());
    }

    #[test]
    fn validate_config_merges_env_vars_and_warns_on_clamped_numeric_bounds() {
        let env_backed = HttpLogPushConfig {
            enabled: true,
            url: String::new(),
            source_id: String::new(),
            ..HttpLogPushConfig::default()
        };
        let without_env = env_backed.validate_config_with_env(None, None);
        assert_eq!(without_env.errors.len(), 2);
        assert!(without_env.warnings.is_empty());

        let with_env = env_backed.validate_config_with_env(
            Some("http://192.168.10.46:8087/api/v1/lower-ingest/logs"),
            Some("lower-a"),
        );
        assert!(
            with_env.errors.is_empty(),
            "env-injected url/source_id must pass validation: {:?}",
            with_env.errors
        );
        assert!(with_env.warnings.is_empty());

        let out_of_range = HttpLogPushConfig {
            enabled: true,
            url: "http://192.168.10.46:8087/api/v1/lower-ingest/logs".to_string(),
            source_id: "lower-a".to_string(),
            batch_interval_ms: 10,
            batch_size: 1000,
            queue_capacity: 10,
            spool_directory: None,
            spool_max_bytes: 1024,
            request_timeout_ms: 60_000,
        };
        let clamped = out_of_range.validate_config_with_env(None, None);
        assert!(
            clamped.errors.is_empty(),
            "clamped numeric values must not be hard errors: {:?}",
            clamped.errors
        );
        assert_eq!(clamped.warnings.len(), 5);
    }
}
