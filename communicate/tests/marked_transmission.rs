use rcd_communicate::{
    config::{self, Parity, PortConfig},
    serial::{marked::MarkedTransmission, Transport, WriteError},
};
use std::{
    cell::Cell,
    io,
    path::Path,
    time::{Duration, Instant},
};
use tokio_util::sync::CancellationToken;

fn port() -> PortConfig {
    let mut port =
        config::load(&Path::new(env!("CARGO_MANIFEST_DIR")).join("examples/unit1-receiver.toml"))
            .unwrap()
            .config
            .ports
            .remove(0);
    // Existing short-budget failure tests exercise the minimum supported gap.
    port.synchronization.as_mut().unwrap().first_byte_gap_ms = 5;
    port
}
#[derive(Default)]
struct Wire {
    parity: String,
    bytes: Vec<(String, u8)>,
    changes: Vec<String>,
    pending: Cell<u32>,
    fail_space: bool,
    fail_body: bool,
    head_delay: Duration,
}
impl Transport for Wire {
    fn set_parity(&mut self, parity: Parity) -> io::Result<()> {
        let name = format!("{parity:?}");
        if self.fail_space && name == "Space" {
            return Err(io::ErrorKind::Other.into());
        }
        self.parity = name.clone();
        self.changes.push(name);
        Ok(())
    }
    fn read(&mut self, _: &mut [u8], _: Duration) -> io::Result<usize> {
        panic!("TX must not take over RX")
    }
    fn clear_input(&mut self) -> io::Result<()> {
        panic!("must preserve RX")
    }
    fn write(&mut self, data: &[u8], _: Duration) -> io::Result<usize> {
        if self.bytes.is_empty() {
            std::thread::sleep(self.head_delay);
        }
        if self.fail_body && self.bytes.len() >= 2 {
            return Err(io::ErrorKind::BrokenPipe.into());
        }
        // Deliberately partial writes: parity must remain Space for all suffixes.
        self.bytes.push((self.parity.clone(), data[0]));
        Ok(1)
    }
    fn bytes_to_write(&self) -> io::Result<u32> {
        Ok(self.pending.get())
    }
}

#[test]
fn configurable_header_gap_is_observed_after_queue_drains() {
    for gap_ms in [5, 50, 200, 500] {
        let mut p = port();
        p.write_timeout_ms = 50;
        p.synchronization.as_mut().unwrap().first_byte_gap_ms = gap_ms;
        let token = CancellationToken::new();
        let mut wire = Wire::default();
        let mut tx = MarkedTransmission::start(&mut wire, &p, vec![42, 0, 1], &token).unwrap();
        let at = Instant::now() + Duration::from_millis(10);
        advance(&mut tx, &mut wire, at, &token).unwrap();
        wire.pending.set(1);
        advance(&mut tx, &mut wire, at + Duration::from_millis(10), &token).unwrap();
        wire.pending.set(0);
        let empty_at = at + Duration::from_millis(20);
        advance(&mut tx, &mut wire, empty_at, &token).unwrap();
        let before = empty_at + Duration::from_millis(gap_ms);
        advance(&mut tx, &mut wire, before, &token).unwrap();
        assert_eq!(
            wire.bytes.len(),
            1,
            "gap alone must not skip the wire-time guard"
        );
        assert_eq!(wire.changes, ["Mark"]);
        advance(
            &mut tx,
            &mut wire,
            before + Duration::from_millis(1),
            &token,
        )
        .unwrap();
        assert_eq!(
            wire.bytes,
            [
                ("Mark".into(), 42),
                ("Space".into(), 0),
                ("Space".into(), 1)
            ]
        );
    }
}

#[test]
fn header_receive_wait_is_bounded_without_shortening_output_guard() {
    let p = port();
    let token = CancellationToken::new();
    let mut wire = Wire::default();
    let mut tx = MarkedTransmission::start(&mut wire, &p, vec![42, 0, 1], &token).unwrap();
    assert!(tx.receive_timeout(Instant::now()) <= Duration::from_millis(1));
    let at = Instant::now() + Duration::from_millis(10);
    assert_eq!(tx.receive_timeout(at), Duration::ZERO);
    advance(&mut tx, &mut wire, at, &token).unwrap();
    advance(&mut tx, &mut wire, at, &token).unwrap(); // First observed empty queue.
    assert!(tx.receive_timeout(at) <= Duration::from_millis(1));
    advance(&mut tx, &mut wire, at + Duration::from_millis(5), &token).unwrap();
    assert_eq!(wire.bytes.len(), 1, "5 ms guard plus wire time must elapse");
    let wait = tx.receive_timeout(at + Duration::from_millis(5));
    assert!(wait > Duration::ZERO && wait < Duration::from_millis(1));
    let due = at + Duration::from_millis(5) + wait;
    assert_eq!(tx.receive_timeout(due), Duration::ZERO);
    advance(&mut tx, &mut wire, due, &token).unwrap();
    assert_eq!(wire.bytes.len(), 3);
}

#[test]
fn head_drain_deadline_starts_after_driver_acceptance() {
    let mut p = port();
    p.write_timeout_ms = 20;
    let token = CancellationToken::new();
    let mut wire = Wire {
        head_delay: Duration::from_millis(70),
        ..Wire::default()
    };
    let mut tx = MarkedTransmission::start(&mut wire, &p, vec![42, 0, 1], &token).unwrap();
    advance(
        &mut tx,
        &mut wire,
        Instant::now() + Duration::from_millis(10),
        &token,
    )
    .unwrap();
    let accepted = Instant::now();
    assert!(!advance(&mut tx, &mut wire, accepted, &token).unwrap());
    assert_eq!(wire.bytes.len(), 1);
    assert!(!advance(
        &mut tx,
        &mut wire,
        accepted + Duration::from_millis(6),
        &token
    )
    .unwrap());
    assert_eq!(wire.bytes.len(), 3);
}
fn advance(
    tx: &mut MarkedTransmission,
    wire: &mut Wire,
    at: Instant,
    token: &CancellationToken,
) -> Result<bool, WriteError> {
    tx.poll(wire, at, token)
}
#[test]
fn first_wire_byte_mark_body_space_crc_unchanged_and_receive_parity_restored() {
    for layout in [
        rcd_communicate::unit_report::Layout::Unit1To9,
        rcd_communicate::unit_report::Layout::Unit9To1,
    ] {
        let p = port();
        let cancel = CancellationToken::new();
        let mut wire = Wire::default();
        let payload = layout.default_transmit_payload();
        let limits = rcd_communicate::frame::Limits {
            frame: 4096,
            payload: 4096,
        };
        let frame = layout.encode(&payload, limits).unwrap();
        let mut tx = MarkedTransmission::start(&mut wire, &p, frame.clone(), &cancel).unwrap();
        let at = Instant::now() + Duration::from_millis(10);
        assert!(!advance(&mut tx, &mut wire, at, &cancel).unwrap());
        assert_eq!(wire.bytes, vec![("Mark".into(), frame[0])]);
        wire.pending.set(1);
        assert!(!advance(&mut tx, &mut wire, at + Duration::from_millis(20), &cancel).unwrap());
        assert_eq!(wire.bytes.len(), 1);
        wire.pending.set(0);
        assert!(!advance(&mut tx, &mut wire, at + Duration::from_millis(21), &cancel).unwrap());
        assert!(!advance(&mut tx, &mut wire, at + Duration::from_millis(22), &cancel).unwrap());
        assert_eq!(
            wire.bytes.len(),
            1,
            "empty queue alone must not allow parity change"
        );
        assert!(!advance(&mut tx, &mut wire, at + Duration::from_millis(35), &cancel).unwrap());
        assert_eq!(wire.bytes.len(), frame.len());
        assert!(wire.bytes[1..].iter().all(|(p, _)| p == "Space"));
        assert_eq!(wire.changes, vec!["Mark", "Space"]);
        assert!(!advance(&mut tx, &mut wire, at + Duration::from_millis(36), &cancel).unwrap());
        assert!(advance(&mut tx, &mut wire, at + Duration::from_millis(100), &cancel).unwrap());
        assert_eq!(wire.changes.last().unwrap(), &format!("{:?}", p.parity));
        let sent: Vec<u8> = wire.bytes.iter().map(|(_, b)| *b).collect();
        assert_eq!(sent, frame);
        assert_eq!(
            rcd_communicate::frame::decode(&sent, limits).unwrap(),
            payload
        );
    }
}
#[test]
fn head_drain_timeout_or_cancel_never_sends_body_or_switches_parity() {
    for cancel_now in [false, true] {
        let mut p = port();
        p.write_timeout_ms = 20;
        let token = CancellationToken::new();
        let mut wire = Wire::default();
        let mut tx = MarkedTransmission::start(&mut wire, &p, vec![42, 0, 1], &token).unwrap();
        let at = Instant::now() + Duration::from_millis(10);
        advance(&mut tx, &mut wire, at, &token).unwrap();
        wire.pending.set(1);
        if cancel_now {
            token.cancel();
        }
        assert!(advance(&mut tx, &mut wire, at + Duration::from_secs(1), &token).is_err());
        assert_eq!(wire.bytes, vec![("Mark".into(), 42)]);
        assert_eq!(wire.changes, vec!["Mark"]);
    }
}
#[test]
fn switch_and_partial_body_failures_report_whole_frame_count_without_replay() {
    for switch_failure in [false, true] {
        let p = port();
        let token = CancellationToken::new();
        let mut wire = Wire {
            fail_space: switch_failure,
            fail_body: !switch_failure,
            ..Default::default()
        };
        let mut tx = MarkedTransmission::start(&mut wire, &p, vec![42, 0, 1, 2], &token).unwrap();
        let at = Instant::now() + Duration::from_millis(10);
        advance(&mut tx, &mut wire, at, &token).unwrap();
        advance(&mut tx, &mut wire, at + Duration::from_millis(1), &token).unwrap();
        let err = advance(&mut tx, &mut wire, at + Duration::from_millis(20), &token).unwrap_err();
        let expected = if switch_failure { 1 } else { 2 };
        assert!(matches!(err,WriteError::Io{written,..} if written==expected));
        assert_eq!(tx.written(), expected);
        let sent = wire.bytes.clone();
        assert!(advance(&mut tx, &mut wire, at + Duration::from_millis(21), &token).is_err());
        assert_eq!(wire.bytes, sent);
    }
}
