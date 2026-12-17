//! Per-port control transaction spacing. This never sleeps or performs I/O:
//! the owning worker continues acquisition while its next control is waiting.
use std::time::{Duration, Instant};

#[derive(Default)]
pub(super) struct CommandPacing {
    interval: Duration,
    ready_at: Option<Instant>,
}

impl CommandPacing {
    pub(super) fn new(interval: Duration) -> Self {
        Self {
            interval,
            ready_at: None,
        }
    }

    pub(super) fn ready(&self, now: Instant) -> bool {
        self.ready_at.is_none_or(|deadline| now >= deadline)
    }

    pub(super) fn execution_deadline(
        &self,
        deadline: crate::model::command::CommandDeadline,
    ) -> Instant {
        deadline.for_port(self.ready_at)
    }

    pub(super) fn can_start_before(&self, deadline: Instant) -> bool {
        self.ready_at.is_none_or(|ready| ready < deadline)
    }

    pub(super) fn completed(&mut self, now: Instant) {
        self.ready_at = if self.interval.is_zero() {
            None
        } else {
            Some(now + self.interval)
        };
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn command_interval_zero_preserves_immediate_dispatch() {
        let now = Instant::now();
        let mut pacing = CommandPacing::default();
        pacing.completed(now);
        assert!(pacing.ready(now));
    }

    #[test]
    fn command_interval_only_credits_overlap_and_never_exceeds_budget() {
        let received = Instant::now();
        let execution_end = received + Duration::from_secs(5);
        let deadline = crate::model::command::CommandDeadline {
            received_at: received,
            execution_end,
            max_pacing: Duration::from_secs(10),
        };
        let mut pacing = CommandPacing::new(Duration::from_secs(10));
        assert_eq!(pacing.execution_deadline(deadline), execution_end);
        pacing.completed(received - Duration::from_secs(6));
        assert_eq!(
            pacing.execution_deadline(deadline),
            execution_end + Duration::from_secs(4)
        );
        pacing.completed(received);
        assert_eq!(pacing.execution_deadline(deadline), deadline.hard_limit());
        assert!(!pacing.can_start_before(received + Duration::from_secs(10)));
        assert!(pacing.can_start_before(deadline.hard_limit()));
        let shortened = crate::model::command::CommandDeadline {
            max_pacing: Duration::from_secs(2),
            ..deadline
        };
        assert!(!pacing.can_start_before(pacing.execution_deadline(shortened)));
        assert_eq!(
            pacing.execution_deadline(execution_end.into()),
            execution_end
        );
    }

    #[test]
    fn command_interval_is_per_port_and_measured_from_completion() {
        let start = Instant::now();
        let mut first = CommandPacing::new(Duration::from_millis(500));
        let other = CommandPacing::new(Duration::from_millis(500));
        assert!(
            first.ready(start),
            "the first control has no artificial delay"
        );
        let finished = start + Duration::from_secs(2);
        first.completed(finished);
        assert!(!first.ready(finished + Duration::from_millis(499)));
        assert!(first.ready(finished + Duration::from_millis(500)));
        assert!(
            other.ready(finished),
            "another port must remain independent"
        );
    }
}
