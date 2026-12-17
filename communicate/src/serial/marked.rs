//! Unit synchronization uses a marked first WIRE byte, then space parity.
//! A single worker polls both drain fences while continuing to receive.
use super::{write_once, Transport, TxCompletion, WriteError};
use crate::config::{Parity, PortConfig};
use std::time::{Duration, Instant};
use tokio_util::sync::CancellationToken;

const SWITCH_GUARD: Duration = Duration::from_millis(5);

enum Phase {
    MarkReady(Instant),
    HeadDrain(TxCompletion),
    BodyDrain(TxCompletion),
    Done,
    Failed,
}

pub struct MarkedTransmission {
    frame: Vec<u8>,
    config: PortConfig,
    phase: Phase,
    written: usize,
    write_attempted: bool,
}

impl MarkedTransmission {
    pub fn start(
        transport: &mut dyn Transport,
        config: &PortConfig,
        frame: Vec<u8>,
        cancel: &CancellationToken,
    ) -> Result<Self, WriteError> {
        if cancel.is_cancelled() {
            return Err(WriteError::Cancelled { written: 0 });
        }
        if frame.len() < 2 {
            return Err(WriteError::Io {
                written: 0,
                source: std::io::Error::new(
                    std::io::ErrorKind::InvalidInput,
                    "marked frame needs header and body",
                ),
            });
        }
        transport
            .set_parity(Parity::Mark)
            .map_err(|source| WriteError::Io { written: 0, source })?;
        Ok(Self {
            frame,
            config: config.clone(),
            phase: Phase::MarkReady(Instant::now() + SWITCH_GUARD),
            written: 0,
            write_attempted: false,
        })
    }

    pub fn write_attempted(&self) -> bool {
        self.write_attempted
    }

    pub fn written(&self) -> usize {
        self.written
    }

    /// Keep receiving without letting an idle 10 ms read delay the marked
    /// header transition. The completion fence still controls parity changes.
    pub fn receive_timeout(&self, now: Instant) -> Duration {
        let fast_poll = Duration::from_millis(1);
        match &self.phase {
            Phase::MarkReady(ready) => ready.saturating_duration_since(now).min(fast_poll),
            Phase::HeadDrain(fence) => fence.next_poll_after(now, fast_poll),
            Phase::BodyDrain(fence) => fence.next_poll_after(now, Duration::from_millis(10)),
            Phase::Done | Phase::Failed => Duration::ZERO,
        }
    }

    pub fn poll(
        &mut self,
        transport: &mut dyn Transport,
        now: Instant,
        cancel: &CancellationToken,
    ) -> Result<bool, WriteError> {
        let result = self.advance(transport, now, cancel);
        if let Err(error) = &result {
            self.written = self.written.max(match error {
                WriteError::Cancelled { written }
                | WriteError::Timeout { written }
                | WriteError::Io { written, .. } => *written,
            });
            self.phase = Phase::Failed;
        }
        result
    }

    fn advance(
        &mut self,
        transport: &mut dyn Transport,
        now: Instant,
        cancel: &CancellationToken,
    ) -> Result<bool, WriteError> {
        if cancel.is_cancelled() {
            return Err(WriteError::Cancelled {
                written: self.written,
            });
        }
        match &mut self.phase {
            Phase::MarkReady(ready) => {
                if now < *ready {
                    return Ok(false);
                }
                super::write_observed(
                    transport,
                    &self.frame[..1],
                    Instant::now() + Duration::from_millis(self.config.write_timeout_ms),
                    cancel,
                    &mut self.write_attempted,
                )?;
                self.written = 1;
                let mut line = self.config.clone();
                line.parity = Parity::Mark;
                // Acceptance can block; never start the drain budget before write returns.
                let mut fence = TxCompletion::new(&line, 1, Instant::now())?;
                // Keep the marked first byte separate from the body. Start this
                // configurable gap only after the output queue is empty, in
                // addition to the conservative one-character wire budget.
                let gap = Duration::from_millis(
                    self.config
                        .synchronization
                        .as_ref()
                        .map_or(50, |s| s.first_byte_gap_ms),
                );
                fence.line_time += gap;
                fence.deadline += gap * 2;
                self.phase = Phase::HeadDrain(fence);
                Ok(false)
            }
            Phase::HeadDrain(fence) => {
                if !fence.poll(transport, now, cancel)? {
                    return Ok(false);
                }
                transport
                    .set_parity(Parity::Space)
                    .map_err(|source| WriteError::Io { written: 1, source })?;
                write_once(
                    transport,
                    &self.frame[1..],
                    Instant::now() + Duration::from_millis(self.config.write_timeout_ms),
                    cancel,
                )
                .map_err(|error| match error {
                    WriteError::Cancelled { written } => WriteError::Cancelled {
                        written: written + 1,
                    },
                    WriteError::Timeout { written } => WriteError::Timeout {
                        written: written + 1,
                    },
                    WriteError::Io { written, source } => WriteError::Io {
                        written: written + 1,
                        source,
                    },
                })?;
                self.written = self.frame.len();
                let mut line = self.config.clone();
                line.parity = Parity::Space;
                // Count includes the already completed header for conservative protection.
                self.phase =
                    Phase::BodyDrain(TxCompletion::new(&line, self.written, Instant::now())?);
                Ok(false)
            }
            Phase::BodyDrain(fence) => {
                if !fence.poll(transport, now, cancel)? {
                    return Ok(false);
                }
                transport
                    .set_parity(self.config.parity)
                    .map_err(|source| WriteError::Io {
                        written: self.written,
                        source,
                    })?;
                self.phase = Phase::Done;
                Ok(true)
            }
            Phase::Done => Ok(true),
            Phase::Failed => Err(WriteError::Io {
                written: self.written,
                source: std::io::Error::other("failed frame must not be resumed"),
            }),
        }
    }
}
