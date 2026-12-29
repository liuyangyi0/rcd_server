use std::{
    collections::{BTreeSet, VecDeque},
    time::Instant,
};

use chrono::TimeDelta;
use opcua_nodes::{Event, ParsedEventFilter, TypeTree};
use tracing::{error, warn};

use super::MonitoredItemHandle;
use crate::{info::ServerInfo, node_manager::ParsedReadValueId};
use opcua_types::{
    match_extension_object_owned, DataChangeFilter, DataValue, DateTime, EventFieldList,
    EventFilter, EventFilterResult, ExtensionObject, MonitoredItemCreateRequest,
    MonitoredItemModifyRequest, MonitoredItemNotification, MonitoringMode, NumericRange,
    ParsedDataChangeFilter, StatusCode, TimestampsToReturn, Variant,
};

#[derive(Debug, Clone, PartialEq)]
pub(crate) enum Notification {
    MonitoredItemNotification(MonitoredItemNotification),
    Event(EventFieldList),
}

impl From<MonitoredItemNotification> for Notification {
    fn from(v: MonitoredItemNotification) -> Self {
        Notification::MonitoredItemNotification(v)
    }
}

impl From<EventFieldList> for Notification {
    fn from(v: EventFieldList) -> Self {
        Notification::Event(v)
    }
}

fn variants_equal_for_data_change(lhs: Option<&Variant>, rhs: Option<&Variant>) -> bool {
    match (lhs, rhs) {
        (Some(a), Some(b)) => variant_equal_for_data_change(a, b),
        (None, None) => true,
        _ => false,
    }
}

fn variant_equal_for_data_change(a: &Variant, b: &Variant) -> bool {
    match (a, b) {
        (Variant::Float(x), Variant::Float(y)) => (x.is_nan() && y.is_nan()) || x == y,
        (Variant::Double(x), Variant::Double(y)) => (x.is_nan() && y.is_nan()) || x == y,
        (Variant::Variant(x), Variant::Variant(y)) => variant_equal_for_data_change(x, y),
        (Variant::Array(x), Variant::Array(y)) => {
            x.value_type == y.value_type
                && x.dimensions == y.dimensions
                && x.values.len() == y.values.len()
                && x.values
                    .iter()
                    .zip(y.values.iter())
                    .all(|(vx, vy)| variant_equal_for_data_change(vx, vy))
        }
        (Variant::DataValue(x), Variant::DataValue(y)) => {
            x.status() == y.status()
                && variants_equal_for_data_change(x.value.as_ref(), y.value.as_ref())
                && x.source_timestamp == y.source_timestamp
                && x.source_picoseconds == y.source_picoseconds
                && x.server_timestamp == y.server_timestamp
                && x.server_picoseconds == y.server_picoseconds
        }
        _ => a == b,
    }
}

fn parse_sampling_interval(int: f64) -> SamplingInterval {
    match int {
        ..0.0 => SamplingInterval::Subscription,
        0.0 => SamplingInterval::Zero,
        _ => {
            if !int.is_finite() {
                warn!("Invalid sampling interval {}, using maximum", int);
                return SamplingInterval::NonZero(TimeDelta::MAX);
            }
            let raw = int * 1000.0;
            SamplingInterval::NonZero(if raw > i64::MAX as f64 {
                TimeDelta::MAX
            } else {
                TimeDelta::microseconds(raw as i64)
            })
        }
    }
}

#[derive(Debug, Clone)]
/// Parsed filter type for a monitored item.
pub enum FilterType {
    None,
    DataChangeFilter(ParsedDataChangeFilter),
    EventFilter(ParsedEventFilter),
}

impl FilterType {
    /// Try to create a filter from an extension object, returning
    /// an `EventFilterResult` if the filter is for events.
    pub fn from_filter(
        filter: ExtensionObject,
        eu_range: Option<(f64, f64)>,
        type_tree: &dyn TypeTree,
    ) -> (Option<EventFilterResult>, Result<FilterType, StatusCode>) {
        // Check if the filter is a supported filter type
        if filter.is_null() {
            return (None, Ok(FilterType::None));
        }

        match_extension_object_owned!(filter,
            v: DataChangeFilter => {
                let res = ParsedDataChangeFilter::parse(v, eu_range);
                (None, res.map(FilterType::DataChangeFilter))
            },
            v: EventFilter => {
                let (res, filter_res) = ParsedEventFilter::new(v, type_tree);
                (Some(res), filter_res.map(FilterType::EventFilter))
            },
            _ => {
                error!(
                    "Requested data filter type is not supported: {}",
                    filter
                        .body
                        .as_ref()
                        .map(|b| b.type_name())
                        .unwrap_or("Unknown")
                );
                (None, Err(StatusCode::BadFilterNotAllowed))
            }
        )
    }
}

#[derive(Debug)]
/// Container for a request to create a single monitored item.
pub struct CreateMonitoredItem {
    id: u32,
    subscription_id: u32,
    item_to_monitor: ParsedReadValueId,
    monitoring_mode: MonitoringMode,
    client_handle: u32,
    discard_oldest: bool,
    queue_size: usize,
    sampling_interval: f64,
    initial_value: Option<DataValue>,
    status_code: StatusCode,
    filter: FilterType,
    filter_res: Option<EventFilterResult>,
    timestamps_to_return: TimestampsToReturn,
    eu_range: Option<(f64, f64)>,
}

/// Takes the requested sampling interval value supplied by client and ensures it is within
/// the range supported by the server
fn sanitize_sampling_interval(info: &ServerInfo, requested_sampling_interval: f64) -> f64 {
    if requested_sampling_interval < 0.0 || !requested_sampling_interval.is_finite() {
        // From spec "any negative number is interpreted as -1"
        // -1 means monitored item's sampling interval defaults to the subscription's publishing interval
        -1.0
    } else if requested_sampling_interval == 0.0
        || requested_sampling_interval < info.config.limits.subscriptions.min_sampling_interval_ms
    {
        info.config.limits.subscriptions.min_sampling_interval_ms
    } else {
        requested_sampling_interval
    }
}

/// Takes the requested queue size and ensures it is within the range supported by the server
fn sanitize_queue_size(info: &ServerInfo, requested_queue_size: usize) -> usize {
    if requested_queue_size == 0 || requested_queue_size == 1 {
        // For data monitored items 0 -> 1
        // Future - for event monitored items, queue size should be the default queue size for event notifications
        1
    // Future - for event monitored items, the minimum queue size the server requires for event notifications
    } else if requested_queue_size
        > info
            .config
            .limits
            .subscriptions
            .max_monitored_item_queue_size
    {
        info.config
            .limits
            .subscriptions
            .max_monitored_item_queue_size
    // Future - for event monitored items MaxUInt32 returns the maximum queue size the server support
    // for event notifications
    } else {
        requested_queue_size
    }
}

impl CreateMonitoredItem {
    pub(crate) fn new(
        req: MonitoredItemCreateRequest,
        id: u32,
        sub_id: u32,
        info: &ServerInfo,
        timestamps_to_return: TimestampsToReturn,
        type_tree: &dyn TypeTree,
        eu_range: Option<(f64, f64)>,
    ) -> Self {
        let (filter_res, filter) =
            FilterType::from_filter(req.requested_parameters.filter, eu_range, type_tree);
        let sampling_interval =
            sanitize_sampling_interval(info, req.requested_parameters.sampling_interval);
        let queue_size = sanitize_queue_size(info, req.requested_parameters.queue_size as usize);

        let (filter, mut status) = match filter {
            Ok(s) => (s, StatusCode::BadNodeIdUnknown),
            Err(e) => (FilterType::None, e),
        };

        let item_to_monitor = match ParsedReadValueId::parse(req.item_to_monitor) {
            Ok(r) => r,
            Err(e) => {
                status = e;
                ParsedReadValueId::null()
            }
        };

        Self {
            id,
            subscription_id: sub_id,
            item_to_monitor,
            monitoring_mode: req.monitoring_mode,
            client_handle: req.requested_parameters.client_handle,
            discard_oldest: req.requested_parameters.discard_oldest,
            queue_size,
            sampling_interval,
            initial_value: None,
            status_code: status,
            filter,
            timestamps_to_return,
            filter_res,
            eu_range,
        }
    }

    /// Get the monitored item handle of this create request.
    pub fn handle(&self) -> MonitoredItemHandle {
        MonitoredItemHandle {
            monitored_item_id: self.id,
            subscription_id: self.subscription_id,
        }
    }

    /// Set the initial value of the monitored item.
    pub fn set_initial_value(&mut self, value: DataValue) {
        self.initial_value = Some(value);
    }

    /// Set the status of the monitored item create request.
    /// If this is an error after all node managers have been evulated, the
    /// monitored item will not be created on the server.
    ///
    /// Note: Only consider a monitored item to be created if this is set to a
    /// `Good` status code.
    pub fn set_status(&mut self, status: StatusCode) {
        self.status_code = status;
    }

    /// Attribute to monitor.
    pub fn item_to_monitor(&self) -> &ParsedReadValueId {
        &self.item_to_monitor
    }

    /// Requested monitoring mode.
    pub fn monitoring_mode(&self) -> MonitoringMode {
        self.monitoring_mode
    }

    /// Requested sampling interval in milliseconds.
    pub fn sampling_interval(&self) -> f64 {
        self.sampling_interval
    }

    /// Requested queue size.
    pub fn queue_size(&self) -> usize {
        self.queue_size
    }

    /// Requested filter type.
    pub fn filter(&self) -> &FilterType {
        &self.filter
    }

    /// Revise the queue size, setting it equal to the given `queue_size` if it is smaller
    /// or if the requested queue size is 0.
    pub fn revise_queue_size(&mut self, queue_size: usize) {
        if queue_size < self.queue_size && queue_size > 0 || self.queue_size == 0 {
            self.queue_size = queue_size;
        }
    }

    /// Revise the sampling interval, settign it equal to the given `sampling_interval` if
    /// it is larger.
    pub fn revise_sampling_interval(&mut self, sampling_interval: f64) {
        if sampling_interval < self.sampling_interval && sampling_interval > 0.0
            || self.sampling_interval == 0.0
        {
            self.sampling_interval = sampling_interval;
        }
    }

    /// Requested timestamps to return.
    pub fn timestamps_to_return(&self) -> TimestampsToReturn {
        self.timestamps_to_return
    }

    /// Get the current result status code.
    pub fn status_code(&self) -> StatusCode {
        self.status_code
    }

    pub(crate) fn filter_res(&self) -> Option<&EventFilterResult> {
        self.filter_res.as_ref()
    }
}

#[derive(Debug)]
/// State of an active monitored item on the server.
pub struct MonitoredItem {
    id: u32,
    item_to_monitor: ParsedReadValueId,
    monitoring_mode: MonitoringMode,
    // Triggered items are other monitored items in the same subscription which are reported if this
    // monitored item changes.
    triggered_items: BTreeSet<u32>,
    client_handle: u32,
    sampling_interval: SamplingInterval,
    filter: FilterType,
    discard_oldest: bool,
    queue_size: usize,
    notification_queue: VecDeque<Notification>,
    queue_overflow: bool,
    timestamps_to_return: TimestampsToReturn,
    last_data_value: Option<DataValue>,
    #[cfg(feature = "preserve-source-timestamps")]
    last_sample_at: Option<Instant>,
    /// Value skipped due to sampling interval, we keep these
    /// so that we can generate a new notification later.
    sample_skipped_data_value: Option<DataValue>,
    any_new_notification: bool,
    eu_range: Option<(f64, f64)>,
}

#[derive(Debug)]
pub(super) enum SamplingInterval {
    Subscription,
    Zero,
    NonZero(TimeDelta),
}

impl MonitoredItem {
    pub(super) fn new(request: &CreateMonitoredItem) -> Self {
        let mut v = Self {
            id: request.id,
            item_to_monitor: request.item_to_monitor.clone(),
            monitoring_mode: request.monitoring_mode,
            triggered_items: BTreeSet::new(),
            client_handle: request.client_handle,
            sampling_interval: parse_sampling_interval(request.sampling_interval),
            filter: request.filter.clone(),
            discard_oldest: request.discard_oldest,
            timestamps_to_return: request.timestamps_to_return,
            last_data_value: None,
            #[cfg(feature = "preserve-source-timestamps")]
            last_sample_at: None,
            sample_skipped_data_value: None,
            queue_size: request.queue_size,
            notification_queue: VecDeque::new(),
            queue_overflow: false,
            any_new_notification: false,
            eu_range: request.eu_range,
        };
        let now = DateTime::now();
        let now_instant = Instant::now();
        if let Some(val) = request.initial_value.as_ref() {
            v.notify_data_value_at(val.clone(), &now, now_instant, true);
        } else {
            v.notify_data_value_at(
                DataValue {
                    value: Some(Variant::Empty),
                    status: Some(StatusCode::BadWaitingForInitialData),
                    source_timestamp: Some(now),
                    source_picoseconds: None,
                    server_timestamp: Some(now),
                    server_picoseconds: None,
                },
                &now,
                now_instant,
                true,
            );
        }
        v
    }

    /// Modifies the existing item with the values of the modify request. On success, the result
    /// holds the filter result.
    pub(super) fn modify(
        &mut self,
        info: &ServerInfo,
        timestamps_to_return: TimestampsToReturn,
        request: &MonitoredItemModifyRequest,
        type_tree: &dyn TypeTree,
    ) -> (Option<EventFilterResult>, StatusCode) {
        self.timestamps_to_return = timestamps_to_return;
        let (filter_res, filter) = FilterType::from_filter(
            request.requested_parameters.filter.clone(),
            self.eu_range,
            type_tree,
        );
        self.filter = match filter {
            Ok(f) => f,
            Err(e) => return (filter_res, e),
        };
        let parsed_sampling_interval =
            sanitize_sampling_interval(info, request.requested_parameters.sampling_interval);
        self.sampling_interval = parse_sampling_interval(parsed_sampling_interval);
        self.queue_size =
            sanitize_queue_size(info, request.requested_parameters.queue_size as usize);
        self.client_handle = request.requested_parameters.client_handle;
        self.discard_oldest = request.requested_parameters.discard_oldest;

        // Shrink / grow the notification queue to the new threshold
        if self.notification_queue.len() > self.queue_size {
            // Discard old notifications
            let discard = self.notification_queue.len() - self.queue_size;
            for _ in 0..discard {
                if self.discard_oldest {
                    let _ = self.notification_queue.pop_front();
                } else {
                    let _ = self.notification_queue.pop_back();
                }
            }
            // Shrink the queue
            self.notification_queue.shrink_to_fit();
        }
        (filter_res, StatusCode::Good)
    }

    fn filter_by_sampling_interval(
        &self,
        _old: &DataValue,
        new: &DataValue,
        from_subscription_tick: bool,
        _now: &DateTime,
        now_instant: Instant,
    ) -> bool {
        #[cfg(feature = "preserve-source-timestamps")]
        {
            if new.source_timestamp.is_none() {
                // Always include server event-style pushes without a source timestamp
                // (e.g. command status transitions) so fast updates are never coalesced away.
                return true;
            }
            self.sampling_due(now_instant, from_subscription_tick)
        }

        #[cfg(not(feature = "preserve-source-timestamps"))]
        {
            let _ = now_instant;
            let old = _old;
            let (Some(old), Some(new)) = (&old.source_timestamp, &new.source_timestamp) else {
                // Always include measurements without source timestamp, we don't know enough about these,
                // assume the server implementation did filtering elsewhere.
                return true;
            };

            let elapsed = new.as_chrono().signed_duration_since(old.as_chrono());

            match self.sampling_interval {
                SamplingInterval::Subscription => {
                    // If the sampling interval is set to subscription, we use the subscription's
                    // sampling interval, so we should never allow notifications through unless
                    // it's due to a subscription tick.
                    // This means we always store the sampled value in `sample_skipped_data_value`,
                    // then we can use it later if we get a subscription tick.
                    from_subscription_tick
                }
                // If the sampling interval is set to zero, we always allow notifications through.
                SamplingInterval::Zero => true,
                SamplingInterval::NonZero(interval) => {
                    // If the sampling interval is set to non-zero, we use that.
                    elapsed >= interval
                }
            }
        }
    }

    #[cfg(feature = "preserve-source-timestamps")]
    fn sampling_due(&self, now_instant: Instant, from_subscription_tick: bool) -> bool {
        match self.sampling_interval {
            SamplingInterval::Subscription => from_subscription_tick,
            SamplingInterval::Zero => true,
            SamplingInterval::NonZero(interval) => self.last_sample_at.is_none_or(|last| {
                now_instant.saturating_duration_since(last)
                    >= interval.to_std().unwrap_or(std::time::Duration::ZERO)
            }),
        }
    }

    pub(super) fn has_skipped_value(&self) -> bool {
        self.sample_skipped_data_value.is_some()
    }

    pub(super) fn skipped_value_due(&self, now: &DateTime, now_instant: Instant) -> bool {
        #[cfg(feature = "preserve-source-timestamps")]
        {
            let _ = now;
            self.sample_skipped_data_value.is_some() && self.sampling_due(now_instant, true)
        }
        #[cfg(not(feature = "preserve-source-timestamps"))]
        {
            let _ = now_instant;
            self.sample_skipped_data_value
                .as_ref()
                .is_some_and(|value| value.source_timestamp.is_some_and(|v| v <= *now))
        }
    }

    /// Enqueue a value skipped due to sampling interval,
    /// if its new timestamp is in the past.
    ///
    /// Effectively what this mechanism does is to delay a notification
    /// if it arrives too early. I.e. with a sampling interval of 100ms, we get
    /// a notification at 0ms, and at 50ms. The second one is skipped, but if we don't
    /// get any new notifications until after 100ms, we will send the 50ms notification with
    /// timestamp equal to 100ms.
    ///
    /// This specifically avoids situations where two value changes arrive quickly,
    /// and then we get no new value changes for a long time. In this case,
    /// for the client it would appear as if the value changed at 0ms, and then
    /// was held constant for a long time.
    ///
    /// Instead, we want it to appear as if we actually sampled the value at 0ms and
    /// at 100ms, even if we actually don't sample at all.
    ///
    /// A corner case occurs if a new value arrives at exactly 100ms, in which case
    /// we discard the previous value after all. If a new value arrives at 101ms, it
    /// would be delayed to 200ms, giving the appearance of regular samples at 100ms intervals,
    /// even at the cost of delaying the actual update by a little bit.
    ///
    /// Users that want to avoid this should just set the sampling interval to 0.
    pub(super) fn maybe_enqueue_skipped_value_at(
        &mut self,
        now: &DateTime,
        now_instant: Instant,
    ) -> bool {
        #[cfg(feature = "preserve-source-timestamps")]
        {
            if !self.sampling_due(now_instant, true) {
                return false;
            }
            match self.sample_skipped_data_value.take() {
                Some(value) => self.notify_data_value_at(value, now, now_instant, true),
                None => false,
            }
        }
        #[cfg(not(feature = "preserve-source-timestamps"))]
        {
            match self.sample_skipped_data_value.take() {
                Some(value) if value.source_timestamp.is_some_and(|v| v <= *now) => {
                    self.notify_data_value_at(value, now, now_instant, true);
                    true
                }
                Some(value) => {
                    // If there is no new sample, we can keep the last skipped value.
                    self.sample_skipped_data_value = Some(value);
                    false
                }
                None => false,
            }
        }
    }

    #[allow(dead_code)]
    pub(super) fn maybe_enqueue_skipped_value(&mut self, now: &DateTime) -> bool {
        self.maybe_enqueue_skipped_value_at(now, Instant::now())
    }

    #[cfg(test)]
    pub(super) fn notify_data_value(
        &mut self,
        value: DataValue,
        now: &DateTime,
        from_subscription_tick: bool,
    ) -> bool {
        self.notify_data_value_at(value, now, Instant::now(), from_subscription_tick)
    }

    pub(super) fn notify_data_value_at(
        &mut self,
        mut value: DataValue,
        now: &DateTime,
        now_instant: Instant,
        from_subscription_tick: bool,
    ) -> bool {
        if self.monitoring_mode == MonitoringMode::Disabled {
            return false;
        }

        #[cfg(feature = "preserve-source-timestamps")]
        let extra_enqueued = false;
        #[cfg(feature = "preserve-source-timestamps")]
        {
            self.sample_skipped_data_value = None;
        }
        #[cfg(not(feature = "preserve-source-timestamps"))]
        let mut extra_enqueued = false;
        #[cfg(not(feature = "preserve-source-timestamps"))]
        if let Some(skipped_value) = self.sample_skipped_data_value.take() {
            // We may use the skipped value if it is in the past,
            // and if it is earlier than the value we are currently reporting.
            if skipped_value
                .source_timestamp
                .is_some_and(|v| v <= *now && value.source_timestamp.is_none_or(|v2| v2 >= v))
            {
                // We still pass it through regular filtering, so it's not guaranteed to be enqueued,
                // for example if the sampling interval is `Subscription`.
                extra_enqueued = self.notify_data_value_at(skipped_value, now, now_instant, false);
            }
        }

        if !matches!(self.item_to_monitor.index_range, NumericRange::None) {
            if let Some(v) = value.value {
                match v.range_of(&self.item_to_monitor.index_range) {
                    Ok(r) => value.value = Some(r),
                    Err(e) => {
                        value.status = Some(e);
                        value.value = Some(Variant::Empty);
                    }
                }
            }
        }

        let (matches_filter, matches_sampling_interval) =
            match (&self.last_data_value, &self.filter) {
                (Some(last_dv), FilterType::DataChangeFilter(filter)) => (
                    filter.is_changed(&value, last_dv),
                    self.filter_by_sampling_interval(
                        last_dv,
                        &value,
                        from_subscription_tick,
                        now,
                        now_instant,
                    ),
                ),
                (Some(last_dv), FilterType::None) => (
                    !variants_equal_for_data_change(value.value.as_ref(), last_dv.value.as_ref())
                        || value.status() != last_dv.status(),
                    self.filter_by_sampling_interval(
                        last_dv,
                        &value,
                        from_subscription_tick,
                        now,
                        now_instant,
                    ),
                ),
                (None, _) => (true, true),
                _ => (false, false),
            };

        if !matches_filter {
            return extra_enqueued;
        }

        // If we're outside the sampling interval, keep the value for now,
        // but shift it to the next sample.
        if !matches_sampling_interval {
            #[cfg(not(feature = "preserve-source-timestamps"))]
            {
                value.source_timestamp = self
                    .last_data_value
                    .as_ref()
                    .and_then(|dv| dv.source_timestamp)
                    .unwrap_or(*now)
                    .as_chrono()
                    .checked_add_signed(self.sampling_interval_as_time_delta())
                    .map(|v| v.into());
            }

            self.sample_skipped_data_value = Some(value);
            // We need to return true here, so that the subscription knows it needs to tick this
            // monitored item later.
            return true;
        }

        self.last_data_value = Some(value.clone());
        #[cfg(feature = "preserve-source-timestamps")]
        {
            self.last_sample_at = Some(now_instant);
        }
        #[cfg(not(feature = "preserve-source-timestamps"))]
        let _ = now_instant;

        match self.timestamps_to_return {
            TimestampsToReturn::Neither | TimestampsToReturn::Invalid => {
                value.source_timestamp = None;
                value.source_picoseconds = None;
                value.server_timestamp = None;
                value.server_picoseconds = None
            }
            TimestampsToReturn::Server => {
                value.source_timestamp = None;
                value.source_picoseconds = None;
            }
            TimestampsToReturn::Source => {
                value.server_timestamp = None;
                value.server_picoseconds = None
            }
            TimestampsToReturn::Both => {
                // DO NOTHING
            }
        }

        let client_handle = self.client_handle;
        self.enqueue_notification(MonitoredItemNotification {
            client_handle,
            value,
        });

        true
    }

    pub(super) fn notify_event(&mut self, event: &dyn Event, type_tree: &dyn TypeTree) -> bool {
        if self.monitoring_mode == MonitoringMode::Disabled {
            return false;
        }

        let FilterType::EventFilter(filter) = &self.filter else {
            return false;
        };

        let Some(notif) = filter.evaluate(event, self.client_handle, type_tree) else {
            return false;
        };

        self.enqueue_notification(notif);

        true
    }

    fn enqueue_notification(&mut self, notification: impl Into<Notification>) {
        self.any_new_notification = true;
        let overflow = self.notification_queue.len() == self.queue_size;
        if overflow {
            if self.discard_oldest {
                self.notification_queue.pop_front();
            } else {
                self.notification_queue.pop_back();
            }
        }

        let mut notification = notification.into();
        if overflow {
            if let Notification::MonitoredItemNotification(n) = &mut notification {
                n.value.status = Some(n.value.status().set_overflow(true));
            }
            self.queue_overflow = true;
        }

        self.notification_queue.push_back(notification);
    }

    pub(super) fn add_current_value_to_queue(&mut self) {
        // Check if the last value is already enqueued
        let last_value = self.notification_queue.front();
        if let Some(Notification::MonitoredItemNotification(it)) = last_value {
            if Some(&it.value) == self.last_data_value.as_ref() {
                return;
            }
        }

        let Some(value) = self.last_data_value.as_ref() else {
            return;
        };

        self.enqueue_notification(Notification::MonitoredItemNotification(
            MonitoredItemNotification {
                client_handle: self.client_handle,
                value: value.clone(),
            },
        ));
    }

    /// Return `true` if this item has a stored last value.
    pub fn has_last_value(&self) -> bool {
        self.last_data_value.is_some()
    }

    /// Return `true` if this item has any new notifications.
    /// Note that this clears the `any_new_notification` flag and should
    /// be used with care.
    pub(super) fn has_new_notifications(&mut self) -> bool {
        let any_new = self.any_new_notification;
        self.any_new_notification = false;
        any_new
    }

    pub(super) fn pop_notification(&mut self) -> Option<Notification> {
        self.notification_queue.pop_front()
    }

    /// Adds or removes other monitored items which will be triggered when this monitored item changes
    pub(super) fn set_triggering(&mut self, items_to_add: &[u32], items_to_remove: &[u32]) {
        // Spec says to process remove items before adding new ones.
        items_to_remove.iter().for_each(|i| {
            self.triggered_items.remove(i);
        });
        items_to_add.iter().for_each(|i| {
            self.triggered_items.insert(*i);
        });
    }

    pub(super) fn remove_dead_trigger(&mut self, id: u32) {
        self.triggered_items.remove(&id);
    }

    /// Whether this monitored item is currently reporting new values.
    pub fn is_reporting(&self) -> bool {
        matches!(self.monitoring_mode, MonitoringMode::Reporting)
    }

    /// Whether this monitored item is currently storing new values.
    pub fn is_sampling(&self) -> bool {
        matches!(
            self.monitoring_mode,
            MonitoringMode::Reporting | MonitoringMode::Sampling
        )
    }

    /// Items that are triggered by updates to this monitored item.
    pub fn triggered_items(&self) -> &BTreeSet<u32> {
        &self.triggered_items
    }

    /// Whether this monitored item has enqueued notifications.
    pub fn has_notifications(&self) -> bool {
        !self.notification_queue.is_empty()
    }

    /// Monitored item ID.
    pub fn id(&self) -> u32 {
        self.id
    }

    /// Sampling interval.
    pub fn sampling_interval(&self) -> f64 {
        match &self.sampling_interval {
            SamplingInterval::Subscription => -1.0,
            SamplingInterval::Zero => 0.0,
            SamplingInterval::NonZero(time_delta) => time_delta
                .num_microseconds()
                .map(|v| v as f64 / 1000.0)
                .unwrap_or(time_delta.num_milliseconds() as f64),
        }
    }

    /// Get the sampling interval as a `TimeDelta`.
    pub fn sampling_interval_as_time_delta(&self) -> TimeDelta {
        match &self.sampling_interval {
            SamplingInterval::Subscription => TimeDelta::zero(),
            SamplingInterval::Zero => TimeDelta::zero(),
            SamplingInterval::NonZero(time_delta) => *time_delta,
        }
    }

    /// Current maximum queue size.
    pub fn queue_size(&self) -> usize {
        self.queue_size
    }

    /// Item being monitored.
    pub fn item_to_monitor(&self) -> &ParsedReadValueId {
        &self.item_to_monitor
    }

    pub(super) fn set_monitoring_mode(&mut self, monitoring_mode: MonitoringMode) {
        self.monitoring_mode = monitoring_mode;
    }

    /// Current monitoring mode.
    pub fn monitoring_mode(&self) -> MonitoringMode {
        self.monitoring_mode
    }

    /// Whether oldest or newest values are discarded when the queue
    /// overflows.
    pub fn discard_oldest(&self) -> bool {
        self.discard_oldest
    }

    /// Get the client defined handle for this monitored item.
    pub fn client_handle(&self) -> u32 {
        self.client_handle
    }

    #[cfg(test)]
    pub(crate) fn last_data_value(&self) -> Option<&DataValue> {
        self.last_data_value.as_ref()
    }

    #[cfg(test)]
    pub(crate) fn notification_queue_len(&self) -> usize {
        self.notification_queue.len()
    }
}

#[cfg(test)]
pub(super) mod tests {
    use chrono::{Duration, TimeDelta, Utc};

    use crate::{
        node_manager::ParsedReadValueId,
        subscriptions::monitored_item::{Notification, SamplingInterval},
    };
    use opcua_types::{
        AttributeId, DataChangeFilter, DataChangeTrigger, DataValue, DateTime, Deadband,
        DeadbandType, MonitoringMode, NodeId, ParsedDataChangeFilter, ReadValueId, StatusCode,
        Variant,
    };

    use super::{FilterType, MonitoredItem};

    pub(crate) fn new_monitored_item(
        id: u32,
        item_to_monitor: ReadValueId,
        monitoring_mode: MonitoringMode,
        filter: FilterType,
        sampling_interval: SamplingInterval,
        discard_oldest: bool,
        initial_value: Option<DataValue>,
    ) -> MonitoredItem {
        let mut v = MonitoredItem {
            id,
            item_to_monitor: ParsedReadValueId::parse(item_to_monitor).unwrap(),
            monitoring_mode,
            triggered_items: Default::default(),
            client_handle: Default::default(),
            sampling_interval,
            filter,
            discard_oldest,
            queue_size: 10,
            notification_queue: Default::default(),
            queue_overflow: false,
            timestamps_to_return: opcua_types::TimestampsToReturn::Both,
            last_data_value: None,
            #[cfg(feature = "preserve-source-timestamps")]
            last_sample_at: None,
            sample_skipped_data_value: None,
            any_new_notification: false,
            eu_range: None,
        };

        #[cfg(feature = "preserve-source-timestamps")]
        let now = initial_value
            .as_ref()
            .and_then(|v| v.source_timestamp)
            .unwrap_or_else(DateTime::now);
        #[cfg(not(feature = "preserve-source-timestamps"))]
        let now = DateTime::now();
        if let Some(val) = initial_value {
            v.notify_data_value(val, &now, true);
        } else {
            let now = DateTime::now();
            v.notify_data_value(
                DataValue {
                    value: Some(Variant::Empty),
                    status: Some(StatusCode::BadWaitingForInitialData),
                    source_timestamp: Some(now),
                    source_picoseconds: None,
                    server_timestamp: Some(now),
                    server_picoseconds: None,
                },
                &now,
                true,
            );
        }

        v
    }

    #[cfg(feature = "preserve-source-timestamps")]
    #[test]
    fn delayed_quality_change_preserves_source_time() {
        let source = DateTime::now();
        let good = DataValue {
            value: Some(Variant::Double(0.0)),
            status: Some(StatusCode::Good),
            source_timestamp: Some(source),
            ..Default::default()
        };
        let mut item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::new(2, "test"),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::NonZero(chrono::TimeDelta::milliseconds(100)),
            true,
            Some(good.clone()),
        );
        let start_inst = item.last_sample_at.unwrap();
        let at_dt = |ms| DateTime::from(source.as_chrono() + chrono::TimeDelta::milliseconds(ms));
        let at_inst = |ms| start_inst + std::time::Duration::from_millis(ms);
        let bad = DataValue {
            status: Some(StatusCode::BadNoCommunication),
            ..good
        };
        assert!(item.notify_data_value_at(bad, &at_dt(50), at_inst(50), false));
        assert_eq!(
            item.sample_skipped_data_value
                .as_ref()
                .unwrap()
                .source_timestamp,
            Some(source)
        );
        assert!(!item.maybe_enqueue_skipped_value_at(&at_dt(99), at_inst(99)));
        assert!(item.maybe_enqueue_skipped_value_at(&at_dt(100), at_inst(100)));
        let notified = item.last_data_value.as_ref().unwrap();
        assert_eq!(notified.status, Some(StatusCode::BadNoCommunication));
        assert_eq!(notified.source_timestamp, Some(source));
    }

    #[cfg(feature = "preserve-source-timestamps")]
    #[test]
    fn coalesced_latest_value_drops_obsolete_quality_and_keeps_old_source_clock() {
        let source = DateTime::now();
        let good = DataValue {
            value: Some(Variant::Double(0.0)),
            status: Some(StatusCode::Good),
            source_timestamp: Some(source),
            ..Default::default()
        };
        let mut item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::new(2, "test"),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::NonZero(chrono::TimeDelta::milliseconds(100)),
            true,
            Some(good.clone()),
        );
        let start_inst = item.last_sample_at.unwrap();
        let at_dt = |ms| DateTime::from(source.as_chrono() + chrono::TimeDelta::milliseconds(ms));
        let at_inst = |ms| start_inst + std::time::Duration::from_millis(ms);
        let bad = DataValue {
            status: Some(StatusCode::BadNoCommunication),
            ..good.clone()
        };
        assert!(item.notify_data_value_at(bad, &at_dt(50), at_inst(50), false));
        assert!(!item.notify_data_value_at(good.clone(), &at_dt(60), at_inst(60), false));
        assert!(!item.maybe_enqueue_skipped_value_at(&at_dt(100), at_inst(100)));
        let older = DateTime::from(source.as_chrono() - chrono::TimeDelta::seconds(1));
        assert!(item.notify_data_value_at(
            DataValue {
                value: Some(Variant::Double(1.0)),
                source_timestamp: Some(older),
                ..good
            },
            &at_dt(150),
            at_inst(150),
            false
        ));
        assert_eq!(
            item.last_data_value.as_ref().unwrap().source_timestamp,
            Some(older)
        );
    }

    #[cfg(feature = "preserve-source-timestamps")]
    #[test]
    fn wall_clock_rollback_does_not_freeze_sampling_due() {
        let source = DateTime::now();
        let good = DataValue {
            value: Some(Variant::Double(1.0)),
            status: Some(StatusCode::Good),
            source_timestamp: Some(source),
            ..Default::default()
        };
        let mut item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::new(2, "ntp_test"),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::NonZero(chrono::TimeDelta::milliseconds(100)),
            true,
            Some(good.clone()),
        );
        let start_inst = item.last_sample_at.unwrap();
        let rolled_back_dt = DateTime::from(source.as_chrono() - chrono::TimeDelta::hours(1));
        let changed = DataValue {
            value: Some(Variant::Double(2.0)),
            status: Some(StatusCode::Good),
            source_timestamp: Some(rolled_back_dt),
            ..Default::default()
        };
        assert!(item.notify_data_value_at(
            changed,
            &rolled_back_dt,
            start_inst + std::time::Duration::from_millis(50),
            false
        ));
        assert!(item.sample_skipped_data_value.is_some());
        // Even though wall-clock rolled back 1 hour, monotonic Instant advancing 100ms must flush.
        assert!(item.maybe_enqueue_skipped_value_at(
            &rolled_back_dt,
            start_inst + std::time::Duration::from_millis(100)
        ));
        assert_eq!(
            item.last_data_value.as_ref().and_then(|v| v.value.as_ref()),
            Some(&Variant::Double(2.0))
        );
    }

    #[cfg(feature = "preserve-source-timestamps")]
    #[test]
    fn none_source_timestamp_event_pushes_bypass_sampling_throttle() {
        let make_status = |s: &str| DataValue {
            value: Some(Variant::from(s)),
            status: Some(StatusCode::Good),
            source_timestamp: None,
            server_timestamp: Some(DateTime::now()),
            ..Default::default()
        };
        let mut item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::new(2, "COM1_Send"),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::NonZero(chrono::TimeDelta::milliseconds(100)),
            true,
            Some(make_status("3")),
        );
        let start_inst = item.last_sample_at.unwrap();
        let now = DateTime::now();
        // Rapid "3" -> "2" -> "3" within 5ms must NOT drop "2" or collapse "3" == "3".
        assert!(item.notify_data_value_at(
            make_status("2"),
            &now,
            start_inst + std::time::Duration::from_millis(1),
            false
        ));
        assert!(item.notify_data_value_at(
            make_status("3"),
            &now,
            start_inst + std::time::Duration::from_millis(2),
            false
        ));
        assert!(item.sample_skipped_data_value.is_none());
        let vals: Vec<String> = item
            .notification_queue
            .drain(..)
            .map(|n| match n {
                Notification::MonitoredItemNotification(m) => match m.value.value {
                    Some(Variant::String(s)) => s.as_ref().to_owned(),
                    other => panic!("unexpected value: {other:?}"),
                },
                other => panic!("unexpected notification: {other:?}"),
            })
            .collect();
        assert_eq!(vals, vec!["3", "2", "3"]);
    }

    #[test]
    fn data_change_filter() {
        let filter = DataChangeFilter {
            trigger: DataChangeTrigger::Status,
            deadband_type: DeadbandType::None as u32,
            deadband_value: 0f64,
        };
        let mut filter = ParsedDataChangeFilter::parse(filter, None).unwrap();

        let mut v1 = DataValue {
            value: None,
            status: None,
            source_timestamp: None,
            source_picoseconds: None,
            server_timestamp: None,
            server_picoseconds: None,
        };

        let mut v2 = DataValue {
            value: None,
            status: None,
            source_timestamp: None,
            source_picoseconds: None,
            server_timestamp: None,
            server_picoseconds: None,
        };

        assert!(!filter.is_changed(&v1, &v2));

        // Change v1 status
        v1.status = Some(StatusCode::Good);
        assert!(filter.is_changed(&v1, &v2));

        // Change v2 status
        v2.status = Some(StatusCode::Good);
        assert!(!filter.is_changed(&v1, &v2));

        // Change value - but since trigger is status, this should not matter
        v1.value = Some(Variant::Boolean(true));
        assert!(!filter.is_changed(&v1, &v2));

        // Change trigger to status-value and change should matter
        filter.trigger = DataChangeTrigger::StatusValue;
        assert!(filter.is_changed(&v1, &v2));

        // Now values are the same
        v2.value = Some(Variant::Boolean(true));
        assert!(!filter.is_changed(&v1, &v2));

        // And for status-value-timestamp
        filter.trigger = DataChangeTrigger::StatusValueTimestamp;
        assert!(!filter.is_changed(&v1, &v2));

        // Change timestamps to differ
        let now = DateTime::now();
        v1.source_timestamp = Some(now);
        assert!(filter.is_changed(&v1, &v2));
    }

    #[test]
    fn data_change_deadband_abs() {
        let filter = DataChangeFilter {
            trigger: DataChangeTrigger::StatusValue,
            // Abs compare
            deadband_type: DeadbandType::Absolute as u32,
            deadband_value: 1f64,
        };
        let filter = ParsedDataChangeFilter::parse(filter, None).unwrap();

        let v1 = DataValue {
            value: Some(Variant::Double(10f64)),
            status: None,
            source_timestamp: None,
            source_picoseconds: None,
            server_timestamp: None,
            server_picoseconds: None,
        };

        let mut v2 = DataValue {
            value: Some(Variant::Double(10f64)),
            status: None,
            source_timestamp: None,
            source_picoseconds: None,
            server_timestamp: None,
            server_picoseconds: None,
        };

        // Values are the same so deadband should not matter
        assert!(!filter.is_changed(&v1, &v2));

        // Adjust by less than deadband
        v2.value = Some(Variant::Double(10.9f64));
        assert!(!filter.is_changed(&v1, &v2));

        // Adjust by equal deadband
        v2.value = Some(Variant::Double(11f64));
        assert!(!filter.is_changed(&v1, &v2));

        // Adjust by equal deadband plus a little bit
        v2.value = Some(Variant::Double(11.00001f64));
        assert!(filter.is_changed(&v1, &v2));
    }

    // Legacy tests advance the source clock while holding server time fixed.
    // The opt-in path intentionally samples on server time; advance both in
    // shared tests, keeping the legacy inputs unchanged when it is disabled.
    fn test_clock(start: chrono::DateTime<Utc>, _ms: i64) -> DateTime {
        #[cfg(feature = "preserve-source-timestamps")]
        {
            (start + TimeDelta::milliseconds(_ms)).into()
        }
        #[cfg(not(feature = "preserve-source-timestamps"))]
        {
            start.into()
        }
    }

    #[test]
    fn monitored_item_filter() {
        let start = Utc::now();
        let mut item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::null(),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::DataChangeFilter(ParsedDataChangeFilter {
                trigger: DataChangeTrigger::StatusValue,
                // Abs compare
                deadband: Deadband::Absolute(0.9),
            }),
            SamplingInterval::NonZero(TimeDelta::milliseconds(100)),
            true,
            Some(DataValue::new_at(1.0, start.into())),
        );
        let start_inst = std::time::Instant::now();
        let inst = |ms: u64| start_inst + std::time::Duration::from_millis(ms);

        // Not within sampling interval
        assert!(item.notify_data_value_at(
            DataValue::new_at(
                2.0,
                (start + Duration::try_milliseconds(50).unwrap()).into()
            ),
            &test_clock(start, 50),
            inst(50),
            false
        ));
        assert_eq!(1, item.notification_queue.len());
        assert!(item.sample_skipped_data_value.is_some());
        // In deadband
        assert!(!item.notify_data_value_at(
            DataValue::new_at(
                1.5,
                (start + Duration::try_milliseconds(100).unwrap()).into()
            ),
            &test_clock(start, 100),
            inst(100),
            false
        ));
        // Sampling is disabled, don't notify anything.
        item.set_monitoring_mode(MonitoringMode::Disabled);
        assert!(!item.notify_data_value_at(
            DataValue::new_at(
                3.0,
                (start + Duration::try_milliseconds(250).unwrap()).into()
            ),
            &test_clock(start, 250),
            inst(250),
            false
        ));
        item.set_monitoring_mode(MonitoringMode::Reporting);
        // Ok
        assert!(item.notify_data_value_at(
            DataValue::new_at(
                2.0,
                (start + Duration::try_milliseconds(100).unwrap()).into()
            ),
            &test_clock(start, 100),
            inst(100),
            false
        ));
        // Now in deadband
        assert!(!item.notify_data_value_at(
            DataValue::new_at(
                2.5,
                (start + Duration::try_milliseconds(200).unwrap()).into()
            ),
            &test_clock(start, 200),
            inst(200),
            false
        ));
        // And outside deadband
        assert!(item.notify_data_value_at(
            DataValue::new_at(
                3.0,
                (start + Duration::try_milliseconds(250).unwrap()).into()
            ),
            &test_clock(start, 250),
            inst(250),
            false
        ));
        assert_eq!(item.notification_queue.len(), 3);
    }

    #[test]
    fn monitored_item_overflow() {
        let start = Utc::now();
        let mut item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::null(),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::NonZero(TimeDelta::milliseconds(100)),
            true,
            Some(DataValue::new_at(0, start.into())),
        );
        let start_inst = std::time::Instant::now();
        let inst = |ms: u64| start_inst + std::time::Duration::from_millis(ms);
        item.queue_size = 5;
        for i in 0..4 {
            assert!(item.notify_data_value_at(
                DataValue::new_at(
                    i as i32 + 1,
                    (start + Duration::try_milliseconds(100 * i + 100).unwrap()).into(),
                ),
                &test_clock(start, 100 * i + 100),
                inst((100 * i + 100) as u64),
                false
            ));
        }
        assert_eq!(item.notification_queue.len(), 5);

        assert!(item.notify_data_value_at(
            DataValue::new_at(5, (start + Duration::try_milliseconds(600).unwrap()).into(),),
            &test_clock(start, 600),
            inst(600),
            false
        ));

        assert_eq!(item.notification_queue.len(), 5);
        let items: Vec<_> = item.notification_queue.drain(..).collect();
        for (idx, notif) in items.iter().enumerate() {
            let Notification::MonitoredItemNotification(n) = notif else {
                panic!("Wrong notification type");
            };
            let Some(Variant::Int32(v)) = &n.value.value else {
                panic!("Wrong value type");
            };
            // Values should be 1, 2, 3, 4, 5, since the first value 0 was dropped.
            assert_eq!(*v, idx as i32 + 1);
            // Last status code should have the overflow flag set.
            if idx == 4 {
                assert_eq!(n.value.status, Some(StatusCode::Good.set_overflow(true)));
            } else {
                assert_eq!(n.value.status, Some(StatusCode::Good));
            }
        }
    }

    #[test]
    fn unfiltered_item_reports_status_only_change() {
        let mut item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::null(),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::Zero,
            true,
            Some(DataValue::new_now(0u32)),
        );
        let now = DateTime::now();
        let mut offline = DataValue::new_now(0u32);
        offline.status = Some(StatusCode::BadNoCommunication);

        assert!(item.notify_data_value(offline, &now, false));
        assert_eq!(item.notification_queue.len(), 2);
        let Notification::MonitoredItemNotification(notification) =
            item.notification_queue.back().unwrap()
        else {
            panic!("Wrong notification type");
        };
        assert_eq!(
            notification.value.status,
            Some(StatusCode::BadNoCommunication)
        );
    }

    #[test]
    fn unfiltered_item_treats_nan_to_nan_as_unchanged() {
        let now = DateTime::now();
        let mut float_item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::null(),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::Zero,
            true,
            Some(DataValue::new_now(f32::NAN)),
        );
        assert_eq!(float_item.notification_queue.len(), 1);
        assert!(!float_item.notify_data_value(DataValue::new_now(f32::NAN), &now, false));
        assert_eq!(float_item.notification_queue.len(), 1);
        assert!(float_item.notify_data_value(DataValue::new_now(1.5f32), &now, false));
        assert_eq!(float_item.notification_queue.len(), 2);

        let mut double_item = new_monitored_item(
            2,
            ReadValueId {
                node_id: NodeId::null(),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::Zero,
            true,
            Some(DataValue::new_now(f64::NAN)),
        );
        assert!(!double_item.notify_data_value(DataValue::new_now(f64::NAN), &now, false));
        assert_eq!(double_item.notification_queue.len(), 1);
        assert!(double_item.notify_data_value(DataValue::new_now(2.5f64), &now, false));
        assert_eq!(double_item.notification_queue.len(), 2);
    }

    #[test]
    fn unfiltered_item_treats_none_and_good_status_as_equal() {
        let now = DateTime::now();
        let mut item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::null(),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::Zero,
            true,
            Some(DataValue::value_only(42u32)),
        );
        assert_eq!(item.notification_queue.len(), 1);

        let mut explicit_good = DataValue::value_only(42u32);
        explicit_good.status = Some(StatusCode::Good);
        assert!(!item.notify_data_value(explicit_good, &now, false));
        assert_eq!(item.notification_queue.len(), 1);

        let mut bad = DataValue::value_only(42u32);
        bad.status = Some(StatusCode::BadNoCommunication);
        assert!(item.notify_data_value(bad, &now, false));
        assert_eq!(item.notification_queue.len(), 2);
    }

    #[test]
    fn monitored_item_delayed_sample() {
        let start = Utc::now();
        let mut item = new_monitored_item(
            1,
            ReadValueId {
                node_id: NodeId::null(),
                attribute_id: AttributeId::Value as u32,
                ..Default::default()
            },
            MonitoringMode::Reporting,
            FilterType::None,
            SamplingInterval::NonZero(TimeDelta::milliseconds(100)),
            true,
            Some(DataValue::new_at(0, start.into())),
        );
        let start_inst = std::time::Instant::now();
        let inst = |ms: u64| start_inst + std::time::Duration::from_millis(ms);
        let t = start + TimeDelta::milliseconds(50);
        // Skipped due to sampling interval
        assert!(item.notify_data_value_at(DataValue::new_at(1, t.into()), &t.into(), inst(50), false));
        assert_eq!(item.notification_queue.len(), 1);
        assert!(item.sample_skipped_data_value.is_some());

        // Now, trigger a new notification after 100 milliseconds, we should delete the skipped value
        // and send the new value, since its timestamp is not after the next sample.
        // This is to avoid cases where we indefinitely delay notifications.
        let t = start + TimeDelta::milliseconds(100);
        assert!(item.notify_data_value_at(
            DataValue::new_at(2, t.into()),
            &test_clock(start, 100),
            inst(100),
            false
        ));
        assert!(item.sample_skipped_data_value.is_none());
        assert_eq!(item.notification_queue.len(), 2);
        item.notification_queue.drain(..);

        // Again, skip a value due to sampling interval
        let t = start + TimeDelta::milliseconds(150);
        assert!(item.notify_data_value_at(DataValue::new_at(3, t.into()), &t.into(), inst(150), false));
        assert_eq!(item.notification_queue.len(), 0);
        assert!(item.sample_skipped_data_value.is_some());

        // This time, enqueue a new value far enough in the future that there is "room" for the skipped value.
        let t = start + TimeDelta::milliseconds(300);
        assert!(item.notify_data_value_at(DataValue::new_at(4, t.into()), &t.into(), inst(300), false));
        assert!(item.sample_skipped_data_value.is_none());
        #[cfg(not(feature = "preserve-source-timestamps"))]
        assert_eq!(item.notification_queue.len(), 2);
        #[cfg(feature = "preserve-source-timestamps")]
        assert_eq!(item.notification_queue.len(), 1); // latest sample supersedes the skipped one

        item.notification_queue.drain(..);
        // A skipped value should also be enqueued on tick.
        let t = start + TimeDelta::milliseconds(350);
        assert!(item.notify_data_value_at(DataValue::new_at(5, t.into()), &t.into(), inst(350), false));
        assert!(item.sample_skipped_data_value.is_some());
        assert_eq!(item.notification_queue.len(), 0);

        let t = start + TimeDelta::milliseconds(400);
        // If we tick the item, we should get the skipped value.
        assert!(item.maybe_enqueue_skipped_value_at(&t.into(), inst(400)));
        assert_eq!(item.notification_queue.len(), 1);
        assert!(item.sample_skipped_data_value.is_none());
    }

    #[tokio::test]
    async fn modify_shrinks_queue_respecting_discard_oldest_order() {
        use opcua_nodes::DefaultTypeTree;
        use opcua_types::{
            ExtensionObject, MonitoredItemModifyRequest, MonitoringParameters, TimestampsToReturn,
        };

        use crate::{
            diagnostics::NamespaceMetadata, node_manager::memory::simple_node_manager,
            ServerBuilder,
        };

        let pki_dir = std::env::temp_dir().join(format!(
            "async_opcua_monitored_item_modify_test_{}",
            std::process::id()
        ));
        let (_server, handle) = ServerBuilder::new_anonymous("mi-modify-test")
            .host("127.0.0.1")
            .port(0)
            .pki_dir(pki_dir)
            .create_sample_keypair(false)
            .with_node_manager(simple_node_manager(
                NamespaceMetadata {
                    namespace_uri: "urn:mi-modify-test".to_owned(),
                    ..Default::default()
                },
                "simple",
            ))
            .build()
            .expect("test server should build");

        let make_populated_item = || {
            let mut item = new_monitored_item(
                1,
                ReadValueId {
                    node_id: NodeId::null(),
                    attribute_id: AttributeId::Value as u32,
                    ..Default::default()
                },
                MonitoringMode::Reporting,
                FilterType::None,
                SamplingInterval::Zero,
                true,
                Some(DataValue::value_only(0i32)),
            );
            let now = DateTime::now();
            for v in 1..5i32 {
                assert!(item.notify_data_value(DataValue::value_only(v), &now, false));
            }
            assert_eq!(item.notification_queue.len(), 5);
            item
        };

        let drain_values = |item: &mut MonitoredItem| -> Vec<i32> {
            item.notification_queue
                .drain(..)
                .map(|n| match n {
                    Notification::MonitoredItemNotification(m) => match m.value.value {
                        Some(Variant::Int32(v)) => v,
                        other => panic!("unexpected value: {other:?}"),
                    },
                    other => panic!("unexpected notification: {other:?}"),
                })
                .collect()
        };

        let type_tree = DefaultTypeTree::new();

        // discard_oldest == true must pop oldest values from front, keeping [3, 4].
        let mut item_discard_oldest = make_populated_item();
        let (_, status) = item_discard_oldest.modify(
            handle.info(),
            TimestampsToReturn::Both,
            &MonitoredItemModifyRequest {
                monitored_item_id: 1,
                requested_parameters: MonitoringParameters {
                    client_handle: 1,
                    sampling_interval: 0.0,
                    filter: ExtensionObject::null(),
                    queue_size: 2,
                    discard_oldest: true,
                },
            },
            &type_tree,
        );
        assert_eq!(status, StatusCode::Good);
        assert_eq!(drain_values(&mut item_discard_oldest), vec![3, 4]);

        // discard_oldest == false must pop newest values from back, keeping [0, 1].
        let mut item_discard_newest = make_populated_item();
        let (_, status) = item_discard_newest.modify(
            handle.info(),
            TimestampsToReturn::Both,
            &MonitoredItemModifyRequest {
                monitored_item_id: 1,
                requested_parameters: MonitoringParameters {
                    client_handle: 1,
                    sampling_interval: 0.0,
                    filter: ExtensionObject::null(),
                    queue_size: 2,
                    discard_oldest: false,
                },
            },
            &type_tree,
        );
        assert_eq!(status, StatusCode::Good);
        assert_eq!(drain_values(&mut item_discard_newest), vec![0, 1]);
    }
}
