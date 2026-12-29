use rcd_communicate::{
    config, frame,
    points::{PointStore, Quality},
    protocol::production_registry,
    serial::Transport,
    synchronization::{self, Schedule},
};
use std::{
    collections::VecDeque,
    io,
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};
use tokio_util::sync::CancellationToken;

fn loaded() -> config::LoadedConfig {
    let path =
        std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("examples/unit1-receiver.toml");
    let mut loaded = config::load(&path).unwrap();
    let port = &mut loaded.config.ports[0];
    port.enabled = true;
    port.tasks[0].enabled = true;
    let settings = port.synchronization.as_mut().unwrap();
    settings.transmit_enabled = true;
    settings.missing_input_policy = synchronization::MissingInputPolicy::RequireComplete;
    loaded
}

#[test]
fn stagger_yield_timeout_and_no_catchup() {
    let loaded = loaded();
    let settings = loaded.config.ports[0].synchronization.as_ref().unwrap();
    let t = Instant::now();
    let mut schedule = Schedule::new(settings, Duration::from_millis(500), t);
    assert!(!schedule.may_send(t));
    assert!(schedule.may_send(t + Duration::from_millis(50)));
    schedule.received(t + Duration::from_millis(50), true);
    assert!(!schedule.may_send(t + Duration::from_millis(200)));
    assert!(!schedule.partial_expired(t + Duration::from_millis(549)));
    assert!(schedule.partial_expired(t + Duration::from_millis(550)));
    schedule.discard_partial();
    assert!(schedule.may_send(t + Duration::from_millis(550)));
    schedule.sent_or_skipped(t + Duration::from_secs(9));
    assert!(!schedule.may_send(t + Duration::from_secs(13)));
    schedule.received(t + Duration::from_millis(13990), false);
    assert!(!schedule.may_send(t + Duration::from_secs(14)));
    assert!(schedule.may_send(t + Duration::from_millis(14040)));
}

#[test]
fn changes_wait_for_local_tx_quiet_window_and_peer_frame_avoidance() {
    let loaded = loaded();
    let settings = loaded.config.ports[0].synchronization.as_ref().unwrap();
    let now = Instant::now();
    let mut schedule = Schedule::new(settings, Duration::from_millis(500), now);
    let finished = now + Duration::from_millis(100);
    schedule.transmission_finished(finished);
    assert!(!schedule.may_send_changed(finished + Duration::from_millis(49), true));
    assert!(schedule.may_send_changed(finished + Duration::from_millis(50), true));
    schedule.received(finished + Duration::from_millis(50), true);
    assert!(!schedule.may_send_changed(finished + Duration::from_millis(200), true));
    schedule.discard_partial();
    assert!(schedule.may_send_changed(finished + Duration::from_millis(200), true));
    assert!(!schedule.may_send(finished + Duration::from_millis(4999)));
    assert!(schedule.may_send(finished + Duration::from_millis(5000)));
}

#[test]
fn delayed_partial_blocks_sending_until_complete_but_noise_cannot_extend_hard_deadline() {
    let loaded = loaded();
    let mut settings = loaded.config.ports[0].synchronization.clone().unwrap();
    settings.receive_timeout_ms = 15000;
    let now = Instant::now();
    let mut schedule = Schedule::new(&settings, Duration::from_millis(1500), now);
    schedule.received(now, true);
    assert!(schedule.partial_expired(now + Duration::from_millis(1500)));
    assert!(!schedule.partial_hard_expired(now + Duration::from_millis(1500)));
    schedule.partial_checked(now + Duration::from_millis(1500), true);
    assert!(!schedule.partial_expired(now + Duration::from_millis(1510)));
    assert!(!schedule.may_send_changed(now + Duration::from_millis(6300), true));
    assert!(!schedule.partial_hard_expired(now + Duration::from_millis(6300)));
    schedule.received(now + Duration::from_millis(6300), false);
    assert!(!schedule.may_send_changed(now + Duration::from_millis(6349), true));
    assert!(schedule.may_send_changed(now + Duration::from_millis(6350), true));

    let mut schedule = Schedule::new(&settings, Duration::from_millis(1500), now);
    for seconds in 0..15 {
        let at = now + Duration::from_secs(seconds);
        schedule.received(at, true);
        if schedule.partial_expired(at) {
            schedule.partial_checked(at, true);
        }
    }
    // The absolute deadline applies even if a soft check ran just before it.
    assert!(schedule.partial_hard_expired(now + Duration::from_millis(15000)));
    assert!(schedule.partial_expired(now + Duration::from_millis(15000)));
    schedule.discard_partial();
    assert!(schedule.may_send_changed(now + Duration::from_millis(15000), true));
}

#[test]
fn outgoing_requires_full_fresh_snapshot_cas_and_enabled_port() {
    let loaded = loaded();
    let store = PointStore::new(&loaded.config, &loaded.points);
    assert!(store
        .synchronization
        .current("sync", Instant::now())
        .is_none());
    let mut payload = vec![0; 1156];
    payload[0] = 1;
    assert!(store
        .synchronization
        .submit("sync", 0, &payload[..1155])
        .is_err());
    payload[0] = 9;
    assert!(store.synchronization.submit("sync", 0, &payload).is_err());
    payload[0] = 1;
    assert_eq!(
        store.synchronization.submit("sync", 0, &payload).unwrap(),
        1
    );
    assert!(store.synchronization.submit("sync", 0, &payload).is_err());
    assert_eq!(
        store
            .synchronization
            .current("sync", Instant::now())
            .unwrap(),
        payload
    );
    assert_eq!(
        store
            .synchronization
            .current("sync", Instant::now() + Duration::from_secs(86400))
            .unwrap(),
        payload
    );
    for input in [
        r#"{"revision":1,"payload_hex":"9"}"#,
        r#"{"revision":1,"payload_hex":"中文"}"#,
        r#"{"revision":1,"payload_hex":"GG"}"#,
    ] {
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(
                &store.synchronization.submit_json("sync", input)
            )
            .unwrap()["ok"],
            false
        );
    }
    let mut disabled = loaded.config.clone();
    disabled.ports[0].enabled = false;
    assert!(PointStore::new(&disabled, &loaded.points)
        .synchronization
        .submit("sync", 0, &payload)
        .is_err());
}

struct Stream {
    store: Arc<PointStore>,
    input: VecDeque<u8>,
    writes: Arc<Mutex<Vec<u8>>>,
    cancel: CancellationToken,
    end: Instant,
    settle_until: Instant,
    fail_write: bool,
    fail_parity: bool,
    peer_on_mark: bool,
    mark_count: usize,
}
impl Transport for Stream {
    fn set_parity(&mut self, parity: config::Parity) -> io::Result<()> {
        if self.peer_on_mark && matches!(parity, config::Parity::Mark) {
            self.mark_count += 1;
            if self.mark_count == 1 {
                self.input.extend(peer_frame());
            }
        }
        if self.fail_parity && matches!(parity, config::Parity::Mark) {
            return Err(io::ErrorKind::Unsupported.into());
        }
        Ok(())
    }
    fn read(&mut self, out: &mut [u8], _: Duration) -> io::Result<usize> {
        if let Some(b) = self.input.pop_front() {
            out[0] = b;
            return Ok(1);
        }
        if Instant::now() >= self.end
            || (Instant::now() >= self.settle_until
                && self
                    .store
                    .diagnostics
                    .traffic("sync")
                    .completed_transmit_bytes
                    > 0)
        {
            self.cancel.cancel();
        }
        std::thread::sleep(Duration::from_millis(1));
        Err(io::ErrorKind::TimedOut.into())
    }
    fn write(&mut self, bytes: &[u8], _: Duration) -> io::Result<usize> {
        if self.peer_on_mark {
            assert!(
                self.input.is_empty() && self.mark_count >= 2,
                "wrote before peer frame cleared"
            );
        }
        if self.fail_write && !self.writes.lock().unwrap().is_empty() {
            return Err(io::ErrorKind::BrokenPipe.into());
        }
        let n = bytes.len().min(3);
        self.writes.lock().unwrap().extend_from_slice(&bytes[..n]);
        Ok(n)
    }
    fn clear_input(&mut self) -> io::Result<()> {
        panic!("continuous sync must not discard receive data before sending")
    }
    fn bytes_to_write(&self) -> io::Result<u32> {
        Ok(0)
    }
}

fn run(stale: bool, fail_write: bool) -> (Arc<PointStore>, Vec<u8>) {
    run_mode(stale, fail_write, true, false, false)
}

fn run_mode(
    stale: bool,
    fail_write: bool,
    rx: bool,
    fail_parity: bool,
    peer_on_mark: bool,
) -> (Arc<PointStore>, Vec<u8>) {
    let mut loaded = loaded();
    let port = &mut loaded.config.ports[0];
    port.tasks[0].enabled = rx;
    port.frame_timeout_ms = 20;
    let settings = port.synchronization.as_mut().unwrap();
    settings.receive_timeout_ms = if stale { 60 } else { 1000 };
    settings.idle_gap_ms = 2;
    let store = Arc::new(PointStore::new(&loaded.config, &loaded.points));
    let mut outgoing = vec![0; 1156];
    outgoing[0] = 1;
    store.synchronization.submit("sync", 0, &outgoing).unwrap();
    let mut incoming = vec![0; 105];
    incoming[0] = 9;
    incoming[50..55].copy_from_slice(&[1, 0xc8, 0, 7, 0]);
    let limits = frame::Limits {
        frame: 4096,
        payload: 4096,
    };
    let wire = frame::encode(&incoming, limits).unwrap();
    let cancel = CancellationToken::new();
    let writes = Arc::new(Mutex::new(Vec::new()));
    let mut stream = Stream {
        store: store.clone(),
        input: [wire.clone(), wire].concat().into(),
        writes: writes.clone(),
        cancel: cancel.clone(),
        end: Instant::now() + Duration::from_secs(2),
        settle_until: Instant::now() + Duration::from_millis(if stale { 150 } else { 0 }),
        fail_write,
        fail_parity,
        peer_on_mark,
        mark_count: 0,
    };
    let mut tasks = production_registry().prepare(&loaded.config).unwrap();
    synchronization::run_stream(
        &mut stream,
        &loaded.config.ports[0],
        &mut tasks[0][0],
        &store,
        &cancel,
    )
    .unwrap();
    let output = writes.lock().unwrap().clone();
    (store, output)
}

#[test]
fn continuous_receive_keeps_both_frames_sends_one_snapshot_and_times_out() {
    let (store, wire) = run(false, false);
    assert_eq!(store.port("sync").unwrap().successes, 2);
    let fire = store.sample("DATA.Buildings.91UBH.Fire").unwrap();
    assert_eq!(fire.quality, Quality::Good);
    assert_eq!(fire.value, rcd_communicate::points::Value::UInt32(1));
    let fire_extra = store.sample("DATA.Buildings.91UBH.Fire_01").unwrap();
    assert_eq!(fire_extra.quality, Quality::Good);
    assert_eq!(
        fire_extra.value,
        rcd_communicate::points::Value::UInt32(0xC800_0700)
    );
    let payload = frame::decode(
        &wire,
        frame::Limits {
            frame: 4096,
            payload: 4096,
        },
    )
    .unwrap();
    assert_eq!(payload.len(), 1156);
    assert_eq!(payload[0], 1);
    let (store, _) = run(true, false);
    assert_eq!(
        store.sample("DATA.Buildings.91UBH.Fire").unwrap().quality,
        Quality::NoCommunication
    );
}

#[test]
fn peer_starting_during_mark_setup_wins_the_bus() {
    let (store, wire) = run_mode(false, false, true, false, true);
    assert!(frame::decode(
        &wire,
        frame::Limits {
            frame: 4096,
            payload: 4096
        }
    )
    .is_ok());
    let page = store
        .diagnostics
        .frames("sync", "tx", 0, 10, 0, "")
        .unwrap();
    assert_eq!(page["items"][1]["state"], "not_sent");
    assert_eq!(page["items"][0]["state"], "complete");
}

#[test]
fn transmit_only_keeps_disabled_rx_out_of_service() {
    let (store, wire) = run_mode(true, false, false, false, false);
    assert_eq!(
        frame::decode(
            &wire,
            frame::Limits {
                frame: 4096,
                payload: 4096
            }
        )
        .unwrap()
        .len(),
        1156
    );
    assert_eq!(store.port("sync").unwrap().successes, 0);
    assert_eq!(
        store.sample("DATA.Buildings.91UBH.Fire").unwrap().quality,
        Quality::OutOfService
    );
    // Decoded RX frames still appear in diagnostics in TX-only mode.
    assert_eq!(store.diagnostics.traffic("sync").decoded_frames, 2);
    let mut decoded_count = 0usize;
    let mut offset = 0usize;
    loop {
        let page = store
            .diagnostics
            .frames("sync", "rx", offset, 50, 0, "")
            .unwrap();
        let items = page["items"].as_array().unwrap();
        decoded_count += items.iter().filter(|f| f["state"] == "decoded").count();
        offset += items.len();
        let total = page["total"].as_u64().unwrap() as usize;
        if items.is_empty() || offset >= total {
            break;
        }
    }
    assert_eq!(decoded_count, 2);
}

#[test]
fn failure_before_first_write_does_not_fence_the_port() {
    let (store, wire) = run_mode(false, false, true, true, false);
    assert!(wire.is_empty());
    let status: serde_json::Value =
        serde_json::from_str(&store.synchronization.status("sync").unwrap()).unwrap();
    assert_eq!(status["tx_result_unknown"], false);
    assert_eq!(status["transmit_state"], "not_sent");
    assert_eq!(status["complete_writes"], 0);
    assert_eq!(
        store
            .diagnostics
            .frames("sync", "tx", 0, 25, 0, "")
            .unwrap()["items"][0]["state"],
        "not_sent"
    );
    let mut raw = vec![0; 1156];
    raw[0] = 1;
    assert!(store.synchronization.submit("sync", 1, &raw).is_ok());
}

#[test]
fn diagnostic_fields_never_mix_two_received_batches() {
    let config = loaded();
    let store = PointStore::new(&config.config, &config.points);
    let task = &config.config.ports[0].tasks[0].id;
    let updates = store
        .definitions()
        .filter(|d| d.task_id == *task)
        .map(|d| rcd_communicate::points::PointUpdate {
            name: d.name.clone(),
            value: d.data_type.zero(),
            quality: Quality::Good,
            error: String::new(),
        })
        .collect::<Vec<_>>();
    assert!(updates.len() > 1);
    let base = chrono::Utc::now();
    store.publish(task, &updates, base).unwrap();
    std::thread::scope(|scope| {
        scope.spawn(|| {
            for i in 1..=300 {
                store
                    .publish(task, &updates, base + chrono::Duration::milliseconds(i))
                    .unwrap();
            }
        });
        for _ in 0..100 {
            let page = rcd_communicate::diagnostics::points(
                &config.config,
                &store,
                "sync",
                "rx",
                "",
                0,
                50,
            )
            .unwrap();
            let items = page["items"].as_array().unwrap();
            assert_eq!(items.len(), updates.len());
            assert!(items[0]["source_timestamp"].is_string());
            assert!(items
                .iter()
                .all(|item| item["source_timestamp"] == items[0]["source_timestamp"]));
        }
    });
}

#[test]
fn diagnostic_fields_never_mix_two_atomic_tx_submissions() {
    let config = loaded();
    let store = PointStore::new(&config.config, &config.points);
    let mut raw = vec![0; 1156];
    raw[0] = 1;
    store.synchronization.submit("sync", 0, &raw).unwrap();
    std::thread::scope(|scope| {
        scope.spawn(|| {
            for i in 1..=300 {
                raw[2..4].fill((i % 2) as u8);
                store.synchronization.submit("sync", i, &raw).unwrap();
            }
        });
        for _ in 0..100 {
            let page = rcd_communicate::diagnostics::points(
                &config.config,
                &store,
                "sync",
                "tx",
                "detectorTemp",
                0,
                25,
            )
            .unwrap();
            assert!(page["generation"].is_string());
            assert_eq!(page["total"], 2);
            assert_eq!(page["items"][0]["value"], page["items"][1]["value"]);
        }
    });
}

#[test]
fn partial_write_failure_never_restarts_frame_or_claims_delivery() {
    let (store, wire) = run(false, true);
    assert_eq!(wire.len(), 1);
    assert_eq!(store.port("sync").unwrap().state, "Disconnected");
    assert!(store.port("sync").unwrap().last_error.contains("1 bytes"));
    let status: serde_json::Value =
        serde_json::from_str(&store.synchronization.status("sync").unwrap()).unwrap();
    assert_eq!(status["complete_writes"], 0);
    let mut raw = vec![0; 1156];
    raw[0] = 1;
    assert_eq!(
        store.synchronization.submit("sync", 1, &raw).unwrap_err(),
        "previous transmission unresolved"
    );
    assert!(status["last_send_error"]
        .as_str()
        .unwrap()
        .contains("1 bytes"));
}

struct ScheduledInput {
    events: VecDeque<(Duration, Vec<u8>)>,
    started: Instant,
    stop: Duration,
    cancel: CancellationToken,
}
impl Transport for ScheduledInput {
    fn read(&mut self, out: &mut [u8], _: Duration) -> io::Result<usize> {
        let elapsed = self.started.elapsed();
        if self.events.front().is_some_and(|(at, _)| elapsed >= *at) {
            let (_, bytes) = self.events.pop_front().unwrap();
            out[..bytes.len()].copy_from_slice(&bytes);
            return Ok(bytes.len());
        }
        if elapsed >= self.stop {
            self.cancel.cancel();
        }
        std::thread::sleep(Duration::from_millis(1));
        Err(io::ErrorKind::TimedOut.into())
    }
    fn write(&mut self, _: &[u8], _: Duration) -> io::Result<usize> {
        panic!("no producer")
    }
    fn clear_input(&mut self) -> io::Result<()> {
        panic!("continuous stream")
    }
}
fn scheduled_run(events: Vec<(u64, Vec<u8>)>, timeout: u64) -> Arc<PointStore> {
    let mut c = loaded();
    c.config.ports[0].frame_timeout_ms = 10;
    c.config.ports[0]
        .synchronization
        .as_mut()
        .unwrap()
        .receive_timeout_ms = timeout;
    scheduled_config_run(c, events, 90)
}
fn scheduled_config_run(
    c: config::LoadedConfig,
    events: Vec<(u64, Vec<u8>)>,
    stop_ms: u64,
) -> Arc<PointStore> {
    let store = Arc::new(PointStore::new(&c.config, &c.points));
    let cancel = CancellationToken::new();
    let mut input = ScheduledInput {
        events: events
            .into_iter()
            .map(|(at, b)| (Duration::from_millis(at), b))
            .collect(),
        started: Instant::now(),
        stop: Duration::from_millis(stop_ms),
        cancel: cancel.clone(),
    };
    let mut tasks = production_registry().prepare(&c.config).unwrap();
    synchronization::run_stream(
        &mut input,
        &c.config.ports[0],
        &mut tasks[0][0],
        &store,
        &cancel,
    )
    .unwrap();
    store
}
fn peer_frame() -> Vec<u8> {
    let mut payload = vec![0; 105];
    payload[0] = 9;
    payload[50..55].copy_from_slice(&[1, 0xc8, 0, 7, 0]);
    frame::encode(
        &payload,
        frame::Limits {
            frame: 4096,
            payload: 4096,
        },
    )
    .unwrap()
}
#[test]
fn stream_recovers_hidden_frame_and_records_crc_without_expiring_slow_prefixes() {
    let good = peer_frame();
    let hidden = [&[0x00, 0x10, 0x69, 0x00, 0xf6, 0x0f][..], &good].concat();
    let mut corrupt = good.clone();
    let end = corrupt.len() - 1;
    corrupt[end] ^= 1;
    let store = scheduled_run(vec![(0, hidden), (25, corrupt), (45, good)], 500);
    let port = store.port("sync").unwrap();
    assert_eq!(port.successes, 2);
    assert!(port.rejected_frames >= 1);
    assert!(port.discarded_bytes >= 6);
    assert_eq!(port.partial_timeouts, 0);
    let fire = store.sample("DATA.Buildings.91UBH.Fire").unwrap();
    assert_eq!(fire.quality, Quality::Good);
    assert_eq!(fire.value, rcd_communicate::points::Value::UInt32(1));
    let fire_extra = store.sample("DATA.Buildings.91UBH.Fire_01").unwrap();
    assert_eq!(fire_extra.quality, Quality::Good);
    assert_eq!(
        fire_extra.value,
        rcd_communicate::points::Value::UInt32(0xC800_0700)
    );
}
#[test]
fn malformed_frame_after_timeout_does_not_mask_communication_loss() {
    let short = frame::encode(
        &[9, 0],
        frame::Limits {
            frame: 4096,
            payload: 4096,
        },
    )
    .unwrap();
    let store = scheduled_run(vec![(0, peer_frame()), (50, short)], 30);
    assert_eq!(
        store.sample("DATA.Buildings.91UBH.Fire").unwrap().quality,
        Quality::NoCommunication
    );
}

#[test]
fn delayed_first_byte_then_body_6300ms_later_publishes_real_captured_frame() {
    let text = include_str!("fixtures/unit1-to9-received-20261030.hex").trim();
    let wire: Vec<u8> = (0..text.len())
        .step_by(2)
        .map(|i| u8::from_str_radix(&text[i..i + 2], 16).unwrap())
        .collect();
    assert_eq!(wire.len(), 90);
    let mut c = config::parse(
        include_str!("../examples/unit9-receiver.toml"),
        include_str!("../examples/unit9-receiver.csv"),
    )
    .unwrap();
    c.config.ports[0].enabled = true;
    c.config.ports[0].tasks[0].enabled = true;
    assert_eq!(c.config.ports[0].frame_timeout_ms, 1500);
    let store = scheduled_config_run(
        c,
        vec![
            (0, wire[..1].to_vec()),
            (6300, wire[1..65].to_vec()),
            (6311, wire[65..].to_vec()),
        ],
        6600,
    );
    let port = store.port("sync").unwrap();
    assert_eq!(port.successes, 1);
    assert_eq!(port.partial_timeouts, 0);
    assert_eq!(port.discarded_bytes, 0);
    assert_eq!(port.rejected_frames, 0);
    assert_eq!(store.diagnostics.traffic("sync").decoded_frames, 1);
    assert_eq!(
        store.diagnostics.traffic("sync").completed_transmit_bytes,
        0
    );
    assert!(store
        .definitions()
        .all(|d| store.sample(&d.name).unwrap().quality == Quality::Good));
}

#[test]
fn stream_recovery_clears_timeout_warning_but_keeps_failure_history() {
    let store = scheduled_run(vec![(0, peer_frame()), (60, peer_frame())], 40);
    let port = store.port("sync").unwrap();
    assert_eq!(port.successes, 2);
    assert_eq!(port.failures, 1);
    assert!(port.last_error.is_empty());
    let fire = store.sample("DATA.Buildings.91UBH.Fire").unwrap();
    assert_eq!(fire.quality, Quality::Good);
    assert_eq!(fire.value, rcd_communicate::points::Value::UInt32(1));
    let fire_extra = store.sample("DATA.Buildings.91UBH.Fire_01").unwrap();
    assert_eq!(fire_extra.quality, Quality::Good);
    assert_eq!(
        fire_extra.value,
        rcd_communicate::points::Value::UInt32(0xC800_0700)
    );
}

#[test]
fn abandoned_partial_expires_and_does_not_refresh_liveness() {
    let wire = peer_frame();
    let store = scheduled_run(vec![(0, wire[..1].to_vec())], 30);
    let port = store.port("sync").unwrap();
    assert_eq!(port.partial_timeouts, 1);
    assert_eq!(port.discarded_bytes, 1);
    assert_eq!(port.successes, 0);
    assert!(port.last_error.contains("peer snapshot timeout"));
    assert_eq!(
        store.sample("DATA.Buildings.91UBH.Fire").unwrap().quality,
        Quality::NoCommunication
    );
    assert_eq!(
        store.diagnostics.traffic("sync").completed_transmit_bytes,
        0
    );
}

#[test]
fn late_suffix_cannot_complete_a_hard_expired_frame() {
    let wire = peer_frame();
    let store = scheduled_run(vec![(0, wire[..1].to_vec()), (45, wire[1..].to_vec())], 30);
    assert_eq!(store.port("sync").unwrap().successes, 0);
    assert_eq!(
        store.sample("DATA.Buildings.91UBH.Fire").unwrap().quality,
        Quality::NoCommunication
    );
}

struct DelayedPeerWithSender<'a> {
    store: &'a PointStore,
    input: ScheduledInput,
    writes: Vec<Vec<u8>>,
    header_reads: usize,
}
impl Transport for DelayedPeerWithSender<'_> {
    fn set_parity(&mut self, _: config::Parity) -> io::Result<()> {
        Ok(())
    }
    fn read(&mut self, out: &mut [u8], timeout: Duration) -> io::Result<usize> {
        if self
            .store
            .diagnostics
            .traffic("sync")
            .completed_transmit_bytes
            > 0
        {
            self.input.cancel.cancel();
        }
        if self.writes.len() == 1 {
            self.header_reads += 1;
            assert!(
                timeout <= Duration::from_millis(1),
                "header drain must not wait for a full idle RX slice"
            );
        }
        self.input.read(out, timeout)
    }
    fn write(&mut self, bytes: &[u8], _: Duration) -> io::Result<usize> {
        assert!(
            self.input.events.is_empty(),
            "must not transmit into the peer's delayed frame"
        );
        self.writes.push(bytes.to_vec());
        Ok(bytes.len())
    }
    fn clear_input(&mut self) -> io::Result<()> {
        panic!("must not discard delayed peer data")
    }
    fn bytes_to_write(&self) -> io::Result<u32> {
        Ok(0)
    }
}

#[test]
fn ready_sender_yields_to_delayed_peer_body_then_sends_one_complete_snapshot() {
    let mut c = loaded();
    let port = &mut c.config.ports[0];
    port.frame_timeout_ms = 10;
    let settings = port.synchronization.as_mut().unwrap();
    settings.receive_timeout_ms = 200;
    settings.initial_delay_ms = 0;
    settings.idle_gap_ms = 2;
    settings.missing_input_policy = synchronization::MissingInputPolicy::FillNormal;
    let store = PointStore::new(&c.config, &c.points);
    let cancel = CancellationToken::new();
    let peer = peer_frame();
    let mut transport = DelayedPeerWithSender {
        store: &store,
        input: ScheduledInput {
            events: vec![
                (Duration::ZERO, peer[..1].to_vec()),
                (Duration::from_millis(60), peer[1..].to_vec()),
            ]
            .into(),
            started: Instant::now(),
            stop: Duration::from_secs(2),
            cancel: cancel.clone(),
        },
        writes: Vec::new(),
        header_reads: 0,
    };
    let mut tasks = production_registry().prepare(&c.config).unwrap();
    synchronization::run_stream(
        &mut transport,
        &c.config.ports[0],
        &mut tasks[0][0],
        &store,
        &cancel,
    )
    .unwrap();
    assert_eq!(store.port("sync").unwrap().successes, 1);
    assert_eq!(store.port("sync").unwrap().partial_timeouts, 0);
    assert_eq!(transport.writes.len(), 2);
    assert!(
        transport.header_reads > 0,
        "RX must continue during header drain"
    );
    assert_eq!(transport.writes[0].len(), 1);
    let wire = transport.writes.concat();
    let payload = frame::decode(
        &wire,
        frame::Limits {
            frame: 4096,
            payload: 4096,
        },
    )
    .unwrap();
    assert_eq!(
        payload,
        rcd_communicate::unit_report::Layout::Unit1To9.default_transmit_payload()
    );
    assert_eq!(
        store.diagnostics.traffic("sync").completed_transmit_bytes,
        wire.len() as u64
    );
}

struct BlockingSuffix {
    chunks: VecDeque<(Duration, Vec<u8>)>,
    cancel: CancellationToken,
}
impl Transport for BlockingSuffix {
    fn read(&mut self, out: &mut [u8], _: Duration) -> io::Result<usize> {
        if let Some((delay, bytes)) = self.chunks.pop_front() {
            std::thread::sleep(delay);
            out[..bytes.len()].copy_from_slice(&bytes);
            return Ok(bytes.len());
        }
        self.cancel.cancel();
        Err(io::ErrorKind::TimedOut.into())
    }
    fn write(&mut self, _: &[u8], _: Duration) -> io::Result<usize> {
        panic!("no producer")
    }
    fn clear_input(&mut self) -> io::Result<()> {
        panic!("continuous stream")
    }
}

#[test]
fn read_returning_after_hard_deadline_cannot_revive_expired_prefix() {
    let mut c = loaded();
    c.config.ports[0].frame_timeout_ms = 10;
    c.config.ports[0]
        .synchronization
        .as_mut()
        .unwrap()
        .receive_timeout_ms = 30;
    let store = PointStore::new(&c.config, &c.points);
    let cancel = CancellationToken::new();
    let peer = peer_frame();
    let mut transport = BlockingSuffix {
        chunks: vec![
            (Duration::ZERO, peer[..1].to_vec()),
            (Duration::from_millis(45), peer[1..].to_vec()),
        ]
        .into(),
        cancel: cancel.clone(),
    };
    let mut tasks = production_registry().prepare(&c.config).unwrap();
    synchronization::run_stream(
        &mut transport,
        &c.config.ports[0],
        &mut tasks[0][0],
        &store,
        &cancel,
    )
    .unwrap();
    let port = store.port("sync").unwrap();
    assert_eq!(port.successes, 0);
    assert_eq!(port.partial_timeouts, 1);
    assert_eq!(
        store.sample("DATA.Buildings.91UBH.Fire").unwrap().quality,
        Quality::NoCommunication
    );
}

/// A real run_stream transport boundary: change inputs after a frame prefix was
/// written, then complete that same frame. The next frame must contain the
/// latest input, while equal-value refreshes must not create extra frames.
struct UpdatingStream {
    store: Arc<PointStore>,
    cancel: CancellationToken,
    change: bool,
    reads: usize,
    expected: usize,
    partial: Vec<u8>,
    packets: Vec<Vec<u8>>,
    target_packets: usize,
    completed_at: Option<Instant>,
    deadline: Instant,
}
impl Transport for UpdatingStream {
    fn set_parity(&mut self, _: config::Parity) -> io::Result<()> {
        Ok(())
    }
    fn read(&mut self, _: &mut [u8], _: Duration) -> io::Result<usize> {
        self.reads += 1;
        let status: serde_json::Value =
            serde_json::from_str(&self.store.synchronization.status("sync").unwrap()).unwrap();
        if status["complete_writes"].as_u64() == Some(self.target_packets as u64) {
            self.completed_at.get_or_insert_with(Instant::now);
        }
        if Instant::now() >= self.deadline
            || self
                .completed_at
                .is_some_and(|at| at.elapsed() >= Duration::from_millis(100))
        {
            self.cancel.cancel();
        }
        std::thread::sleep(Duration::from_millis(1));
        Err(io::ErrorKind::TimedOut.into())
    }
    fn write(&mut self, bytes: &[u8], _: Duration) -> io::Result<usize> {
        if self.partial.is_empty() {
            self.expected = 0;
            if self.packets.is_empty() {
                // Inputs change while the old serial frame is still in flight.
                for value in if self.change { [2, 3] } else { [1, 1] } {
                    self.store
                        .synchronization
                        .write_field(
                            "sync",
                            "DATA.Buildings.11UBE.Fire",
                            rcd_communicate::points::Value::UInt32(value),
                        )
                        .unwrap();
                }
            }
        }
        let n = if self.partial.is_empty() {
            bytes.len().min(3)
        } else {
            bytes.len()
        };
        self.partial.extend_from_slice(&bytes[..n]);
        if self.partial.len() >= 2 {
            self.expected = u16::from_le_bytes([self.partial[0], self.partial[1]]) as usize;
        }
        if self.partial.len() == self.expected {
            self.packets.push(std::mem::take(&mut self.partial));
            // Same input content refreshes producer liveness but is not a change.
            let value = if self.change { 3 } else { 1 };
            self.store
                .synchronization
                .write_field(
                    "sync",
                    "DATA.Buildings.11UBE.Fire",
                    rcd_communicate::points::Value::UInt32(value),
                )
                .unwrap();
        }
        Ok(n)
    }
    fn clear_input(&mut self) -> io::Result<()> {
        panic!("stream synchronization must preserve peer input")
    }
    fn bytes_to_write(&self) -> io::Result<u32> {
        Ok(0)
    }
}

#[test]
fn stream_change_trigger_sends_latest_after_partial_write_and_equal_refresh_does_not_resend() {
    for (send_on_change, change, expected) in [
        (true, true, vec![1, 3]),
        (false, true, vec![1]),
        (true, false, vec![1]),
    ] {
        let mut loaded = loaded();
        let settings = loaded.config.ports[0].synchronization.as_mut().unwrap();
        settings.missing_input_policy = synchronization::MissingInputPolicy::FillNormal;
        settings.send_on_change = send_on_change;
        settings.idle_gap_ms = 1;
        settings.initial_delay_ms = 0;
        settings.send_interval_ms = 5000;
        let store = Arc::new(PointStore::new(&loaded.config, &loaded.points));
        store
            .synchronization
            .write_field(
                "sync",
                "DATA.Buildings.11UBE.Fire",
                rcd_communicate::points::Value::UInt32(1),
            )
            .unwrap();
        let cancel = CancellationToken::new();
        let mut transport = UpdatingStream {
            store: store.clone(),
            cancel: cancel.clone(),
            change,
            reads: 0,
            expected: 0,
            partial: Vec::new(),
            packets: Vec::new(),
            target_packets: expected.len(),
            completed_at: None,
            deadline: Instant::now() + Duration::from_secs(3),
        };
        let mut tasks = production_registry().prepare(&loaded.config).unwrap();
        synchronization::run_stream(
            &mut transport,
            &loaded.config.ports[0],
            &mut tasks[0][0],
            &store,
            &cancel,
        )
        .unwrap();
        let status: serde_json::Value =
            serde_json::from_str(&store.synchronization.status("sync").unwrap()).unwrap();
        assert_eq!(status["complete_writes"], expected.len());
        let actual = transport
            .packets
            .iter()
            .map(|wire| {
                let payload = frame::decode(
                    wire,
                    frame::Limits {
                        frame: 4096,
                        payload: 4096,
                    },
                )
                .unwrap();
                let points = rcd_communicate::unit_report::Layout::Unit1To9
                    .decode("sync", &payload)
                    .unwrap();
                match points
                    .iter()
                    .find(|p| p.name == "DATA.Buildings.11UBE.Fire")
                    .unwrap()
                    .value
                {
                    rcd_communicate::points::Value::UInt32(v) => v,
                    _ => panic!("wrong Fire type"),
                }
            })
            .collect::<Vec<_>>();
        assert_eq!(
            actual, expected,
            "send_on_change={send_on_change}, change={change}"
        );
        assert!(transport.partial.is_empty());
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum QueuedOutcome {
    Latest,
    Maintenance,
    Timeout,
    Cancel,
    ReceiveFailure,
}

/// The driver accepts a complete frame immediately, but its TX queue remains
/// occupied for several receive-loop iterations. This is deliberately different
/// from the old fixture that treated write() returning as physical completion.
struct QueuedStream {
    store: Arc<PointStore>,
    gate: rcd_communicate::maintenance::Gate,
    cancel: CancellationToken,
    outcome: QueuedOutcome,
    reads: usize,
    accepted_at_read: usize,
    packets: Vec<Vec<u8>>,
    head: Option<u8>,
    empty_observed: std::cell::Cell<Option<Instant>>,
    line_time: Duration,
    quiet: Duration,
    peer_sent: bool,
    entered_maintenance: bool,
    _directory: Option<tempfile::TempDir>,
    deadline: Instant,
}
impl QueuedStream {
    fn status(&self) -> serde_json::Value {
        serde_json::from_str(&self.store.synchronization.status("sync").unwrap()).unwrap()
    }
    fn maintenance_request(&self) -> serde_json::Value {
        serde_json::json!({
            "schema_version": 1,
            "expected_gateway_instance_id":self.gate.identity()["gateway_instance_id"],
            "expected_boot_id":self.gate.identity()["boot_id"],
            "deployment_id":"queued-tx-test", "fencing_token":"1",
        })
    }
}
impl Transport for QueuedStream {
    fn set_parity(&mut self, _: config::Parity) -> io::Result<()> {
        Ok(())
    }
    fn read(&mut self, out: &mut [u8], _: Duration) -> io::Result<usize> {
        self.reads += 1;
        std::thread::sleep(Duration::from_millis(1));
        if Instant::now() >= self.deadline {
            self.cancel.cancel();
        }
        if self.packets.is_empty() {
            return Err(io::ErrorKind::TimedOut.into());
        }
        let age = self.reads.saturating_sub(self.accepted_at_read);
        if self.packets.len() == 1 && age <= 4 {
            assert_eq!(self.status()["complete_writes"], 0);
            assert_eq!(self.status()["transmission_in_progress"], true);
            assert_eq!(self.gate.snapshot()["pending_port_operations"], 1);
            self.store
                .synchronization
                .write_field(
                    "sync",
                    "DATA.Buildings.11UBE.Fire",
                    rcd_communicate::points::Value::UInt32((age + 1) as u32),
                )
                .unwrap();
        }
        if self.outcome == QueuedOutcome::Maintenance && !self.entered_maintenance && age >= 5 {
            let snapshot = self.gate.change(&self.maintenance_request(), true).unwrap();
            assert_eq!(snapshot["drained"], false);
            self.entered_maintenance = true;
        }
        if self.outcome == QueuedOutcome::Cancel && age >= 5 {
            self.cancel.cancel();
        }
        if self.outcome == QueuedOutcome::ReceiveFailure && age >= 5 {
            return Err(io::ErrorKind::BrokenPipe.into());
        }
        if !self.peer_sent && age >= 3 {
            let peer = peer_frame();
            out[..peer.len()].copy_from_slice(&peer);
            self.peer_sent = true;
            return Ok(peer.len());
        }
        let target = if self.outcome == QueuedOutcome::Latest {
            2
        } else {
            1
        };
        if self.status()["complete_writes"].as_u64() == Some(target) {
            self.cancel.cancel();
        }
        Err(io::ErrorKind::TimedOut.into())
    }
    fn write(&mut self, bytes: &[u8], _: Duration) -> io::Result<usize> {
        if self.head.is_none() {
            assert_eq!(bytes.len(), 1);
            self.head = Some(bytes[0]);
            return Ok(1);
        }
        if !self.packets.is_empty() {
            assert_eq!(
                self.packets.len(),
                1,
                "intermediate input changes must not form a queue"
            );
            assert_eq!(self.status()["complete_writes"], 1);
            assert!(
                self.empty_observed.get().unwrap().elapsed()
                    >= self.line_time + self.quiet - Duration::from_millis(1)
            );
        }
        let mut wire = vec![self.head.take().unwrap()];
        wire.extend_from_slice(bytes);
        self.packets.push(wire);
        self.accepted_at_read = self.reads;
        self.empty_observed.set(None);
        Ok(bytes.len())
    }
    fn bytes_to_write(&self) -> io::Result<u32> {
        if self.head.is_some() {
            return Ok(0);
        }
        if matches!(
            self.outcome,
            QueuedOutcome::Timeout | QueuedOutcome::Cancel | QueuedOutcome::ReceiveFailure
        ) || self.reads.saturating_sub(self.accepted_at_read) < 12
        {
            return Ok(9);
        }
        if self.empty_observed.get().is_none() {
            self.empty_observed.set(Some(Instant::now()));
        }
        Ok(0)
    }
    fn clear_input(&mut self) -> io::Result<()> {
        panic!("TX completion must not discard a peer frame");
    }
}

fn run_queued(outcome: QueuedOutcome) -> QueuedStream {
    let mut loaded = loaded();
    {
        let port = &mut loaded.config.ports[0];
        port.write_timeout_ms = if outcome == QueuedOutcome::Timeout {
            10
        } else {
            100
        };
        let settings = port.synchronization.as_mut().unwrap();
        settings.send_on_change = true;
        settings.missing_input_policy = synchronization::MissingInputPolicy::FillNormal;
        settings.idle_gap_ms = 5;
        settings.initial_delay_ms = 0;
    }
    let port = &loaded.config.ports[0];
    let store = Arc::new(PointStore::new(&loaded.config, &loaded.points));
    store
        .synchronization
        .write_field(
            "sync",
            "DATA.Buildings.11UBE.Fire",
            rcd_communicate::points::Value::UInt32(1),
        )
        .unwrap();
    let directory = tempfile::tempdir().unwrap();
    let gate = rcd_communicate::maintenance::Gate::open(
        directory.path().join("maintenance.json"),
        "queued-test",
    )
    .unwrap();
    store.synchronization.set_maintenance(gate.clone());
    let payload = rcd_communicate::unit_report::Layout::Unit1To9.default_transmit_payload();
    let bytes = frame::encode(
        &payload,
        frame::Limits {
            frame: 4096,
            payload: 4096,
        },
    )
    .unwrap();
    let completion =
        rcd_communicate::serial::TxCompletion::new(port, bytes.len(), Instant::now()).unwrap();
    let cancel = CancellationToken::new();
    let mut transport = QueuedStream {
        store: store.clone(),
        gate,
        cancel: cancel.clone(),
        outcome,
        reads: 0,
        accepted_at_read: 0,
        packets: Vec::new(),
        head: None,
        empty_observed: std::cell::Cell::new(None),
        line_time: completion.line_time(),
        quiet: Duration::from_millis(5),
        peer_sent: false,
        entered_maintenance: false,
        _directory: None,
        deadline: Instant::now() + Duration::from_secs(3),
    };
    let mut tasks = production_registry().prepare(&loaded.config).unwrap();
    synchronization::run_stream(&mut transport, port, &mut tasks[0][0], &store, &cancel).unwrap();
    // Keep the path valid for assertions that enter maintenance after return.
    // The test owns this directory; it is removed when the transport is dropped.
    transport._directory = Some(directory);
    transport
}

#[test]
fn queued_tx_coalesces_latest_keeps_receiving_and_observes_post_tx_quiet() {
    let transport = run_queued(QueuedOutcome::Latest);
    assert_eq!(transport.packets.len(), 2);
    let actual = transport
        .packets
        .iter()
        .map(|bytes| {
            let payload = frame::decode(
                bytes,
                frame::Limits {
                    frame: 4096,
                    payload: 4096,
                },
            )
            .unwrap();
            rcd_communicate::unit_report::Layout::Unit1To9
                .decode("sync", &payload)
                .unwrap()
                .into_iter()
                .find(|field| field.name == "DATA.Buildings.11UBE.Fire")
                .unwrap()
                .value
        })
        .collect::<Vec<_>>();
    assert_eq!(
        actual,
        vec![
            rcd_communicate::points::Value::UInt32(1),
            rcd_communicate::points::Value::UInt32(5)
        ]
    );
    assert_eq!(transport.store.port("sync").unwrap().successes, 1);
    assert_eq!(transport.status()["complete_writes"], 2);
    let observations = transport
        .store
        .diagnostics
        .frames("sync", "", 0, 50, 0, "")
        .unwrap();
    let frames = observations["items"].as_array().unwrap();
    assert_eq!(
        frames
            .iter()
            .filter(|f| f["direction"] == "tx" && f["state"] == "complete")
            .count(),
        2
    );
    assert!(frames
        .iter()
        .any(|f| f["direction"] == "rx" && f["state"] == "decoded"));
    assert_eq!(
        transport
            .store
            .diagnostics
            .traffic("sync")
            .completed_transmit_bytes,
        transport
            .packets
            .iter()
            .map(|p| p.len() as u64)
            .sum::<u64>()
    );
    assert_eq!(transport.status()["tx_result_unknown"], false);
    assert_eq!(transport.gate.snapshot()["pending_port_operations"], 0);
}

#[test]
fn maintenance_waits_for_buffer_and_line_completion_without_sending_new_snapshot() {
    let transport = run_queued(QueuedOutcome::Maintenance);
    assert_eq!(transport.packets.len(), 1);
    assert_eq!(transport.status()["complete_writes"], 1);
    assert_eq!(transport.gate.snapshot()["drained"], true);
}

#[test]
fn tx_timeout_cancel_and_receive_failure_retain_unknown_and_block_false_drain() {
    for outcome in [
        QueuedOutcome::Timeout,
        QueuedOutcome::Cancel,
        QueuedOutcome::ReceiveFailure,
    ] {
        let transport = run_queued(outcome);
        assert_eq!(transport.packets.len(), 1);
        assert_eq!(transport.status()["complete_writes"], 0);
        assert_eq!(transport.status()["tx_result_unknown"], true);
        let observations = transport
            .store
            .diagnostics
            .frames("sync", "tx", 0, 50, 0, "")
            .unwrap();
        assert_eq!(observations["items"][0]["state"], "uncertain");
        assert_eq!(
            transport
                .store
                .diagnostics
                .traffic("sync")
                .completed_transmit_bytes,
            0
        );
        assert_eq!(transport.status()["send_ready"], false);
        assert_eq!(transport.status()["send_wait_reason"], "tx_result_unknown");
        assert!(transport
            .store
            .synchronization
            .current("sync", Instant::now())
            .is_none());
        // Reopening a serial connection must not turn an uncertain previous
        // frame into an automatic resend, even before maintenance is entered.
        let mut retry_config = loaded();
        let settings = retry_config.config.ports[0]
            .synchronization
            .as_mut()
            .unwrap();
        settings.idle_gap_ms = 1;
        settings.initial_delay_ms = 0;
        settings.send_on_change = true;
        let retry_cancel = CancellationToken::new();
        let mut reconnected = ScheduledInput {
            events: VecDeque::new(),
            started: Instant::now(),
            stop: Duration::from_millis(8),
            cancel: retry_cancel.clone(),
        };
        let mut tasks = production_registry().prepare(&retry_config.config).unwrap();
        synchronization::run_stream(
            &mut reconnected,
            &retry_config.config.ports[0],
            &mut tasks[0][0],
            &transport.store,
            &retry_cancel,
        )
        .unwrap();
        assert_eq!(transport.status()["complete_writes"], 0);
        let snapshot = transport
            .gate
            .change(&transport.maintenance_request(), true)
            .unwrap();
        assert_eq!(snapshot["drained"], false);
        assert_eq!(snapshot["pending_port_operations"], 1);
    }
}
