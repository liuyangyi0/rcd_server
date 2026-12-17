//! A single owner of a physical serial handle. No network or OPC caller writes
//! directly to this handle, and partial writes are never retried from byte zero.
use crate::config::{Parity, PortConfig};
use serialport::{DataBits, FlowControl, SerialPort, StopBits};
use std::io::{self, Read, Write};
use std::time::{Duration, Instant};
use thiserror::Error;
use tokio_util::sync::CancellationToken;

const IO_SLICE: Duration = Duration::from_millis(10);
pub mod marked;

pub trait Transport: Send {
    fn set_parity(&mut self, _parity: Parity) -> io::Result<()> {
        Err(io::Error::new(
            io::ErrorKind::Unsupported,
            "parity switching unavailable",
        ))
    }
    fn read(&mut self, buffer: &mut [u8], timeout: Duration) -> io::Result<usize>;
    fn write(&mut self, buffer: &[u8], timeout: Duration) -> io::Result<usize>;
    fn clear_input(&mut self) -> io::Result<()>;
    /// Driver output queue only. A zero count does not include every UART/USB
    /// FIFO; callers must also observe the configured line-time guard.
    fn bytes_to_write(&self) -> io::Result<u32> {
        Err(io::Error::new(
            io::ErrorKind::Unsupported,
            "transport does not expose its transmit queue",
        ))
    }
}

pub struct NativeSerial {
    port: Box<dyn SerialPort>,
}

impl NativeSerial {
    pub fn open(config: &PortConfig) -> io::Result<Self> {
        let path = config.device.canonicalize()?;
        let path = path
            .to_str()
            .ok_or_else(|| io::Error::other("serial path is not UTF-8"))?;
        let bits = match config.data_bits {
            5 => DataBits::Five,
            6 => DataBits::Six,
            7 => DataBits::Seven,
            8 => DataBits::Eight,
            _ => return Err(io::Error::other("invalid data bits")),
        };
        let stop = match config.stop_bits {
            1 => StopBits::One,
            2 => StopBits::Two,
            _ => return Err(io::Error::other("invalid stop bits")),
        };
        let parity = match config.parity {
            Parity::None => serialport::Parity::None,
            Parity::Even => serialport::Parity::Even,
            Parity::Odd => serialport::Parity::Odd,
            Parity::Mark => serialport::Parity::Mark,
            Parity::Space => serialport::Parity::Space,
        };
        let builder = serialport::new(path, config.baud_rate)
            .data_bits(bits)
            .stop_bits(stop)
            .parity(parity)
            .flow_control(FlowControl::None)
            .timeout(IO_SLICE);
        #[cfg(unix)]
        let port: Box<dyn SerialPort> = {
            let mut native = builder.open_native()?;
            native.set_exclusive(true)?;
            Box::new(native)
        };
        #[cfg(not(unix))]
        let port = builder.open()?;
        Ok(Self { port })
    }
}

impl Transport for NativeSerial {
    fn set_parity(&mut self, parity: Parity) -> io::Result<()> {
        let parity = match parity {
            Parity::None => serialport::Parity::None,
            Parity::Even => serialport::Parity::Even,
            Parity::Odd => serialport::Parity::Odd,
            Parity::Mark => serialport::Parity::Mark,
            Parity::Space => serialport::Parity::Space,
        };
        self.port.set_parity(parity)?;
        let observed = self.port.parity()?;
        if observed != parity {
            return Err(io::Error::other(format!(
                "serial parity readback mismatch: requested {parity:?}, observed {observed:?}"
            )));
        }
        Ok(())
    }
    fn read(&mut self, buffer: &mut [u8], timeout: Duration) -> io::Result<usize> {
        self.port.set_timeout(timeout.min(IO_SLICE))?;
        self.port.read(buffer)
    }
    fn write(&mut self, buffer: &[u8], timeout: Duration) -> io::Result<usize> {
        self.port.set_timeout(timeout.min(IO_SLICE))?;
        self.port.write(buffer)
    }
    fn clear_input(&mut self) -> io::Result<()> {
        self.port
            .clear(serialport::ClearBuffer::Input)
            .map_err(Into::into)
    }
    fn bytes_to_write(&self) -> io::Result<u32> {
        self.port.bytes_to_write().map_err(Into::into)
    }
}

#[derive(Debug, Error)]
pub enum WriteError {
    #[error("serial write cancelled after {written} bytes")]
    Cancelled { written: usize },
    #[error("serial write timed out after {written} bytes; delivery may be partial")]
    Timeout { written: usize },
    #[error("serial write failed after {written} bytes: {source}")]
    Io { written: usize, source: io::Error },
}

/// A nonblocking completion fence after the driver accepted one whole frame.
///
/// Neither POSIX `write` nor an empty driver queue proves that a USB/UART FIFO
/// has finished. After the first observed empty queue, allow one whole actual
/// frame's configured wire time. A nonempty observation restarts this guard.
/// This is a conservative software fence, not a peer acknowledgment.
pub struct TxCompletion {
    written: usize,
    line_time: Duration,
    deadline: Instant,
    empty_since: Option<Instant>,
}

impl TxCompletion {
    pub fn new(
        config: &PortConfig,
        written: usize,
        accepted_at: Instant,
    ) -> Result<Self, WriteError> {
        let invalid = || WriteError::Io {
            written,
            source: io::Error::new(io::ErrorKind::InvalidInput, "invalid transmit line budget"),
        };
        if written == 0
            || config.baud_rate == 0
            || !(5..=8).contains(&config.data_bits)
            || !(1..=2).contains(&config.stop_bits)
        {
            return Err(invalid());
        }
        let parity_bits = u128::from(!matches!(config.parity, Parity::None));
        let character_bits =
            1 + u128::from(config.data_bits) + parity_bits + u128::from(config.stop_bits);
        let nanoseconds = (written as u128)
            .checked_mul(character_bits)
            .and_then(|bits| bits.checked_mul(1_000_000_000))
            .ok_or_else(invalid)?
            .div_ceil(u128::from(config.baud_rate));
        let line_time = Duration::from_nanos(u64::try_from(nanoseconds).map_err(|_| invalid())?);
        // Keep drain bounded, separately from write_once's acceptance timeout.
        // Two wire budgets cover normal driver drain plus the full empty-queue
        // guard, even when a low baud rate needs longer than write_timeout_ms.
        // At least two I/O slices allow an ordinary read/poll cycle to observe
        // an empty queue and then finish its guard with very short timeouts.
        let poll_budget = Duration::from_millis(config.write_timeout_ms).max(IO_SLICE * 2);
        let budget = line_time
            .checked_mul(2)
            .and_then(|duration| duration.checked_add(poll_budget))
            .ok_or_else(invalid)?;
        let deadline = accepted_at.checked_add(budget).ok_or_else(invalid)?;
        Ok(Self {
            written,
            line_time,
            deadline,
            empty_since: None,
        })
    }

    pub fn line_time(&self) -> Duration {
        self.line_time
    }

    pub fn deadline(&self) -> Instant {
        self.deadline
    }

    pub(super) fn next_poll_after(&self, now: Instant, maximum: Duration) -> Duration {
        let mut wait = maximum.min(self.deadline.saturating_duration_since(now));
        if let Some(empty_since) = self.empty_since {
            wait = wait.min(
                self.line_time
                    .saturating_sub(now.saturating_duration_since(empty_since)),
            );
        }
        wait
    }

    /// Poll once from the sole serial worker. Receiving can continue between
    /// polls; this never sleeps or invokes an unbounded driver flush/drain.
    pub fn poll(
        &mut self,
        transport: &dyn Transport,
        now: Instant,
        cancel: &CancellationToken,
    ) -> Result<bool, WriteError> {
        if cancel.is_cancelled() {
            return Err(WriteError::Cancelled {
                written: self.written,
            });
        }
        if now >= self.deadline {
            return Err(WriteError::Timeout {
                written: self.written,
            });
        }
        let pending = match transport.bytes_to_write() {
            Ok(pending) => pending,
            Err(error) if error.kind() == io::ErrorKind::Interrupted => {
                self.empty_since = None;
                return Ok(false);
            }
            Err(source) => {
                return Err(WriteError::Io {
                    written: self.written,
                    source,
                });
            }
        };
        if pending != 0 {
            self.empty_since = None;
            return Ok(false);
        }
        let empty_since = self.empty_since.get_or_insert(now);
        Ok(now.saturating_duration_since(*empty_since) >= self.line_time)
    }
}

pub fn write_once(
    transport: &mut dyn Transport,
    bytes: &[u8],
    deadline: Instant,
    cancel: &CancellationToken,
) -> Result<(), WriteError> {
    write_observed(transport, bytes, deadline, cancel, &mut false)
}

fn write_observed(
    transport: &mut dyn Transport,
    bytes: &[u8],
    deadline: Instant,
    cancel: &CancellationToken,
    attempted: &mut bool,
) -> Result<(), WriteError> {
    let mut written = 0;
    while written < bytes.len() {
        if cancel.is_cancelled() {
            return Err(WriteError::Cancelled { written });
        }
        let remaining = deadline.saturating_duration_since(Instant::now());
        if remaining.is_zero() {
            return Err(WriteError::Timeout { written });
        }
        *attempted = true;
        match transport.write(&bytes[written..], remaining.min(IO_SLICE)) {
            Ok(0) => {
                return Err(WriteError::Io {
                    written,
                    source: io::Error::new(io::ErrorKind::WriteZero, "zero-length serial write"),
                })
            }
            Ok(n) if n <= bytes.len() - written => written += n,
            Ok(_) => {
                return Err(WriteError::Io {
                    written,
                    source: io::Error::other("invalid transport write count"),
                })
            }
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e)
                if matches!(
                    e.kind(),
                    io::ErrorKind::TimedOut | io::ErrorKind::WouldBlock
                ) =>
            {
                // A driver slice expiring is not the transaction deadline. Keep
                // the unsent suffix; never send the accepted prefix again.
                // WouldBlock may return immediately, so avoid a busy spin.
                std::thread::sleep(
                    deadline
                        .saturating_duration_since(Instant::now())
                        .min(Duration::from_millis(1)),
                );
            }
            Err(source) => return Err(WriteError::Io { written, source }),
        }
    }
    Ok(())
}

/// Discard only within a finite quarantine. An endless noise stream cannot hold
/// shutdown or the next deadline forever. No quarantined bytes reach decoders.
pub fn quarantine(
    transport: &mut dyn Transport,
    duration: Duration,
    cancel: &CancellationToken,
) -> io::Result<()> {
    transport.clear_input()?;
    let end = Instant::now() + duration;
    let mut bytes = [0u8; 1024];
    while !cancel.is_cancelled() && Instant::now() < end {
        match transport.read(
            &mut bytes,
            end.saturating_duration_since(Instant::now()).min(IO_SLICE),
        ) {
            Ok(0) => {
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "serial closed during quarantine",
                ))
            }
            Ok(_) => {}
            Err(e)
                if matches!(
                    e.kind(),
                    io::ErrorKind::TimedOut
                        | io::ErrorKind::WouldBlock
                        | io::ErrorKind::Interrupted
                ) => {}
            Err(e) => return Err(e),
        }
    }
    transport.clear_input()
}
