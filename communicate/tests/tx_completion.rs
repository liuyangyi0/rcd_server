use rcd_communicate::{
    config::{self, Parity, PortConfig},
    serial::{Transport, TxCompletion, WriteError},
};
use std::{
    cell::Cell,
    io,
    path::Path,
    time::{Duration, Instant},
};
use tokio_util::sync::CancellationToken;

fn port() -> PortConfig {
    config::load(&Path::new(env!("CARGO_MANIFEST_DIR")).join("examples/unit1-receiver.toml"))
        .unwrap()
        .config
        .ports
        .remove(0)
}

#[derive(Default)]
struct Queue {
    pending: Cell<u32>,
    error: Cell<Option<io::ErrorKind>>,
    polls: Cell<usize>,
}

impl Transport for Queue {
    fn read(&mut self, _: &mut [u8], _: Duration) -> io::Result<usize> {
        unreachable!("completion polling must not take ownership of receiving")
    }
    fn write(&mut self, _: &[u8], _: Duration) -> io::Result<usize> {
        unreachable!("completion polling must never resubmit frame data")
    }
    fn clear_input(&mut self) -> io::Result<()> {
        unreachable!("completion polling must preserve received data")
    }
    fn bytes_to_write(&self) -> io::Result<u32> {
        self.polls.set(self.polls.get() + 1);
        match self.error.get() {
            Some(error) => Err(error.into()),
            None => Ok(self.pending.get()),
        }
    }
}

#[test]
fn line_budget_uses_wire_bytes_start_data_parity_stop_and_rounds_up() {
    let mut p = port();
    let at = Instant::now();
    p.baud_rate = 115_200;
    p.data_bits = 8;
    p.parity = Parity::Even;
    p.stop_bits = 2;
    let tx = TxCompletion::new(&p, 1166, at).unwrap();
    assert_eq!(tx.line_time(), Duration::from_nanos(121_458_334));
    assert_eq!(
        tx.deadline().duration_since(at),
        tx.line_time() * 2 + Duration::from_millis(p.write_timeout_ms)
    );
    p.baud_rate = 19_200;
    p.parity = Parity::None;
    p.stop_bits = 1;
    assert_eq!(
        TxCompletion::new(&p, 1, at).unwrap().line_time(),
        Duration::from_nanos(520_834)
    );
}

#[test]
fn empty_driver_queue_still_waits_a_full_actual_frame_line_budget() {
    let q = Queue::default();
    let at = Instant::now();
    let mut tx = TxCompletion::new(&port(), 1166, at).unwrap();
    let cancel = CancellationToken::new();
    assert!(!tx.poll(&q, at, &cancel).unwrap());
    assert!(!tx
        .poll(&q, at + tx.line_time() - Duration::from_nanos(1), &cancel)
        .unwrap());
    assert!(tx.poll(&q, at + tx.line_time(), &cancel).unwrap());
}

#[test]
fn short_acceptance_timeout_still_allows_normal_read_and_completion_poll_slices() {
    let mut p = port();
    p.baud_rate = 115_200;
    p.write_timeout_ms = 1;
    let at = Instant::now();
    let mut tx = TxCompletion::new(&p, 1, at).unwrap();
    let cancel = CancellationToken::new();
    let q = Queue::default();
    assert_eq!(
        tx.deadline().duration_since(at),
        Duration::from_millis(20) + tx.line_time() * 2
    );
    assert!(!tx
        .poll(&q, at + Duration::from_millis(10), &cancel)
        .unwrap());
    assert!(tx
        .poll(&q, at + Duration::from_millis(20), &cancel)
        .unwrap());
}

#[test]
fn later_driver_data_restarts_the_empty_queue_guard_without_extending_deadline() {
    let q = Queue::default();
    let at = Instant::now();
    let mut tx = TxCompletion::new(&port(), 1166, at).unwrap();
    let deadline = tx.deadline();
    let cancel = CancellationToken::new();
    assert!(!tx.poll(&q, at, &cancel).unwrap());
    q.pending.set(1);
    assert!(!tx.poll(&q, at + tx.line_time(), &cancel).unwrap());
    q.pending.set(0);
    let empty = at + tx.line_time() + Duration::from_millis(10);
    assert!(!tx.poll(&q, empty, &cancel).unwrap());
    assert!(!tx
        .poll(
            &q,
            empty + tx.line_time() - Duration::from_nanos(1),
            &cancel
        )
        .unwrap());
    assert!(tx.poll(&q, empty + tx.line_time(), &cancel).unwrap());
    assert_eq!(tx.deadline(), deadline);
}

#[test]
fn low_baud_wire_time_is_not_mistaken_for_a_driver_timeout() {
    let mut p = port();
    p.baud_rate = 300;
    p.parity = Parity::Even;
    p.stop_bits = 2;
    p.write_timeout_ms = 1000;
    let at = Instant::now();
    let mut tx = TxCompletion::new(&p, 1166, at).unwrap();
    assert_eq!(tx.line_time(), Duration::from_millis(46_640));
    let q = Queue::default();
    let cancel = CancellationToken::new();
    q.pending.set(300);
    assert!(!tx.poll(&q, at + Duration::from_secs(2), &cancel).unwrap());
    q.pending.set(0);
    let empty = at + tx.line_time();
    assert!(!tx.poll(&q, empty, &cancel).unwrap());
    assert!(tx.poll(&q, empty + tx.line_time(), &cancel).unwrap());
}

#[test]
fn interrupted_query_restarts_the_unobserved_empty_queue_guard() {
    let q = Queue::default();
    let at = Instant::now();
    let mut tx = TxCompletion::new(&port(), 1166, at).unwrap();
    let cancel = CancellationToken::new();
    assert!(!tx.poll(&q, at, &cancel).unwrap());
    q.error.set(Some(io::ErrorKind::Interrupted));
    assert!(!tx.poll(&q, at + tx.line_time(), &cancel).unwrap());
    q.error.set(None);
    let empty = at + tx.line_time() + Duration::from_millis(10);
    assert!(!tx.poll(&q, empty, &cancel).unwrap());
    assert!(tx.poll(&q, empty + tx.line_time(), &cancel).unwrap());
}

#[test]
fn pending_driver_queue_is_bounded_and_cancellation_is_immediate() {
    let q = Queue::default();
    q.pending.set(12);
    let at = Instant::now();
    let mut tx = TxCompletion::new(&port(), 1166, at).unwrap();
    let cancel = CancellationToken::new();
    assert!(!tx.poll(&q, at, &cancel).unwrap());
    let polls = q.polls.get();
    assert!(matches!(
        tx.poll(&q, tx.deadline(), &cancel),
        Err(WriteError::Timeout { written: 1166 })
    ));
    assert_eq!(q.polls.get(), polls);
    cancel.cancel();
    assert!(matches!(
        tx.poll(&q, at, &cancel),
        Err(WriteError::Cancelled { written: 1166 })
    ));
    assert_eq!(q.polls.get(), polls);
}

#[test]
fn output_query_failure_never_becomes_an_assumed_success() {
    let q = Queue::default();
    q.error.set(Some(io::ErrorKind::Unsupported));
    let at = Instant::now();
    let mut tx = TxCompletion::new(&port(), 10, at).unwrap();
    assert!(matches!(
        tx.poll(&q, at, &CancellationToken::new()),
        Err(WriteError::Io { written: 10, source })
            if source.kind() == io::ErrorKind::Unsupported
    ));
    q.error.set(Some(io::ErrorKind::BrokenPipe));
    assert!(matches!(
        tx.poll(&q, at, &CancellationToken::new()),
        Err(WriteError::Io { written: 10, source })
            if source.kind() == io::ErrorKind::BrokenPipe
    ));
}

#[test]
fn malformed_line_configuration_and_unrepresentable_budgets_are_rejected() {
    let at = Instant::now();
    let mut p = port();
    assert!(TxCompletion::new(&p, 0, at).is_err());
    p.baud_rate = 0;
    assert!(TxCompletion::new(&p, 10, at).is_err());
    p.baud_rate = 300;
    assert!(TxCompletion::new(&p, usize::MAX, at).is_err());
}
