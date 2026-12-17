mod monitored_item;
mod notify;
mod session_subscriptions;
mod subscription;

use std::{hash::Hash, sync::Arc, time::Instant};

use chrono::Utc;
use hashbrown::{Equivalent, HashMap};
pub use monitored_item::{CreateMonitoredItem, MonitoredItem};
use opcua_core::{trace_read_lock, trace_write_lock, ResponseMessage};
use opcua_nodes::{Event, TypeTree};
pub use session_subscriptions::SessionSubscriptions;
use subscription::TickReason;
pub use subscription::{MonitoredItemHandle, Subscription, SubscriptionState};
use tracing::error;

pub use notify::{
    SubscriptionDataNotifier, SubscriptionDataNotifierBatch, SubscriptionEventNotifier,
    SubscriptionEventNotifierBatch,
};

use opcua_core::sync::{Mutex, RwLock};

use opcua_types::{
    node_id::{IdentifierRef, NodeIdRef},
    AttributeId, CreateSubscriptionRequest, CreateSubscriptionResponse, DataEncoding, DataValue,
    DateTimeUtc, MessageSecurityMode, ModifySubscriptionRequest, ModifySubscriptionResponse,
    MonitoredItemCreateResult, MonitoredItemModifyRequest, MonitoringMode, NodeId,
    NotificationMessage, NumericRange, PublishRequest, RepublishRequest, RepublishResponse,
    ResponseHeader, SetPublishingModeRequest, SetPublishingModeResponse, StatusCode,
    TimestampsToReturn, TransferResult, TransferSubscriptionsRequest,
    TransferSubscriptionsResponse,
};

use crate::node_manager::RequestContextInner;

use super::{
    authenticator::UserToken,
    info::ServerInfo,
    node_manager::{MonitoredItemRef, MonitoredItemUpdateRef, RequestContext, ServerContext},
    session::instance::Session,
    SubscriptionLimits,
};

#[derive(Debug, Clone, PartialEq, Eq, Hash)]
struct MonitoredItemKey {
    id: NodeId,
    attribute_id: AttributeId,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct MonitoredItemKeyRef<T: IdentifierRef> {
    id: NodeIdRef<T>,
    attribute_id: AttributeId,
}

impl<T> Hash for MonitoredItemKeyRef<T>
where
    T: IdentifierRef,
{
    fn hash<H: std::hash::Hasher>(&self, state: &mut H) {
        self.id.hash(state);
        self.attribute_id.hash(state);
    }
}

impl<T: IdentifierRef> Equivalent<MonitoredItemKey> for MonitoredItemKeyRef<T> {
    fn equivalent(&self, key: &MonitoredItemKey) -> bool {
        self.id == key.id && self.attribute_id == key.attribute_id
    }
}

/// A basic description of the monitoring parameters for a monitored item, used
/// for conditional sampling.
pub struct MonitoredItemEntry {
    /// Whether the monitored item is currently active.
    pub enabled: bool,
    /// The data encoding of the monitored item.
    pub data_encoding: DataEncoding,
    /// The index range of the monitored item.
    pub index_range: NumericRange,
}

struct SubscriptionCacheInner {
    /// Map from session ID to subscription cache
    session_subscriptions: HashMap<u32, Arc<Mutex<SessionSubscriptions>>>,
    /// Map from subscription ID to session ID.
    subscription_to_session: HashMap<u32, u32>,
    /// Map from notifier node ID to monitored item handles.
    monitored_items: HashMap<MonitoredItemKey, HashMap<MonitoredItemHandle, MonitoredItemEntry>>,
}

impl SubscriptionCacheInner {
    fn remove_monitored_item_ref(&mut self, rf: &MonitoredItemRef) {
        let key = MonitoredItemKeyRef {
            id: rf.node_id().into(),
            attribute_id: rf.attribute(),
        };
        let is_empty = if let Some(it) = self.monitored_items.get_mut(&key) {
            it.remove(&rf.handle());
            it.is_empty()
        } else {
            false
        };
        if is_empty {
            self.monitored_items.remove(&key);
        }
    }
}

/// Structure storing all subscriptions and monitored items on the server.
/// Used to notify users of changes.
///
/// Subscriptions can outlive sessions, and sessions can outlive connections,
/// so neither can be owned by the connection. This provides convenient methods for
/// manipulating subscriptions.
pub struct SubscriptionCache {
    inner: RwLock<SubscriptionCacheInner>,
    /// Configured limits on subscriptions.
    limits: SubscriptionLimits,
}

impl SubscriptionCache {
    pub(crate) fn new(limits: SubscriptionLimits) -> Self {
        Self {
            inner: RwLock::new(SubscriptionCacheInner {
                session_subscriptions: HashMap::new(),
                subscription_to_session: HashMap::new(),
                monitored_items: HashMap::new(),
            }),
            limits,
        }
    }

    /// Get the `SessionSubscriptions` object for a single session by its numeric ID.
    pub fn get_session_subscriptions(
        &self,
        session_id: u32,
    ) -> Option<Arc<Mutex<SessionSubscriptions>>> {
        let inner = trace_read_lock!(self.inner);
        inner.session_subscriptions.get(&session_id).cloned()
    }

    /// This is the periodic subscription tick where we check for
    /// triggered subscriptions.
    ///
    pub(crate) async fn periodic_tick(&self, context: &ServerContext) {
        // TODO: Look into replacing this with a smarter system, in theory it should be possible to
        // always just sleep for the exact time until the next expired publish request, which could
        // be more efficient, and would be more responsive.
        let mut to_delete = Vec::new();
        let mut items_to_delete = Vec::new();
        let mut removed_subscriptions = Vec::new();
        {
            let now = Utc::now();
            let now_instant = Instant::now();
            let lck = trace_read_lock!(self.inner);
            for (session_id, sub) in lck.session_subscriptions.iter() {
                let mut sub_lck = sub.lock();
                let (expired_items, expired_subs) =
                    sub_lck.tick(&now, now_instant, TickReason::TickTimerFired);
                if !expired_items.is_empty() {
                    items_to_delete.push((sub_lck.session().clone(), expired_items));
                }
                removed_subscriptions.extend(expired_subs);
                if sub_lck.is_ready_to_delete() {
                    to_delete.push(*session_id);
                }
            }
        }
        if !to_delete.is_empty() || !items_to_delete.is_empty() || !removed_subscriptions.is_empty()
        {
            let mut lck = trace_write_lock!(self.inner);
            for (_, items) in &items_to_delete {
                for rf in items {
                    lck.remove_monitored_item_ref(rf);
                }
            }
            for sub_id in &removed_subscriptions {
                lck.subscription_to_session.remove(sub_id);
            }
            for id in &to_delete {
                let ready = lck
                    .session_subscriptions
                    .get(id)
                    .is_some_and(|sub| sub.lock().is_ready_to_delete());
                if ready {
                    lck.session_subscriptions.remove(id);
                    lck.subscription_to_session
                        .retain(|_, session_id| session_id != id);
                }
            }
            context
                .info
                .diagnostics
                .set_current_subscription_count(lck.subscription_to_session.len() as u32);
        }
        if !items_to_delete.is_empty() {
            Self::delete_expired_monitored_items(context, items_to_delete).await;
        }
    }

    async fn delete_expired_monitored_items(
        context: &ServerContext,
        items_to_delete: Vec<(Arc<RwLock<Session>>, Vec<MonitoredItemRef>)>,
    ) {
        for (session, items) in items_to_delete {
            // Create a local request context, since we need to call delete monitored items.

            let (id, token) = {
                let lck = session.read();
                let Some(token) = lck.user_token() else {
                    error!("Active session missing user token, this should be impossible");
                    continue;
                };

                (lck.session_id_numeric(), token.clone())
            };
            let ctx = RequestContext {
                current_node_manager_index: 0,
                inner: Arc::new(RequestContextInner {
                    session,
                    session_id: id,
                    authenticator: context.authenticator.clone(),
                    token,
                    type_tree: context.type_tree.clone(),
                    subscriptions: context.subscriptions.clone(),
                    info: context.info.clone(),
                    type_tree_getter: context.type_tree_getter.clone(),
                }),
            };

            for mgr in context.node_managers.iter() {
                let owned: Vec<_> = items
                    .iter()
                    .filter(|n| mgr.owns_node(n.node_id()))
                    .collect();

                if owned.is_empty() {
                    continue;
                }

                mgr.delete_monitored_items(&ctx, &owned).await;
            }
        }
    }

    pub(crate) fn get_monitored_item_count(
        &self,
        session_id: u32,
        subscription_id: u32,
    ) -> Option<usize> {
        let cache = ({
            let lck = trace_read_lock!(self.inner);
            lck.session_subscriptions.get(&session_id).cloned()
        })?;
        let cache_lck = cache.lock();
        cache_lck.get_monitored_item_count(subscription_id)
    }

    pub(crate) fn create_subscription(
        &self,
        session_id: u32,
        request: &CreateSubscriptionRequest,
        context: &RequestContext,
    ) -> Result<CreateSubscriptionResponse, StatusCode> {
        let mut lck = trace_write_lock!(self.inner);
        let cache = lck
            .session_subscriptions
            .entry(session_id)
            .or_insert_with(|| {
                Arc::new(Mutex::new(SessionSubscriptions::new(
                    self.limits,
                    Self::get_key(&context.session),
                    context.session.clone(),
                    context.info.type_tree_getter.get_type_tree_static(context),
                )))
            })
            .clone();
        let mut cache_lck = cache.lock();
        let res = cache_lck.create_subscription(request, &context.info)?;
        lck.subscription_to_session
            .insert(res.subscription_id, session_id);
        context
            .info
            .diagnostics
            .set_current_subscription_count(lck.subscription_to_session.len() as u32);
        context.info.diagnostics.inc_subscription_count();
        Ok(res)
    }

    pub(crate) fn modify_subscription(
        &self,
        session_id: u32,
        request: &ModifySubscriptionRequest,
        info: &ServerInfo,
    ) -> Result<ModifySubscriptionResponse, StatusCode> {
        let Some(cache) = ({
            let lck = trace_read_lock!(self.inner);
            lck.session_subscriptions.get(&session_id).cloned()
        }) else {
            return Err(StatusCode::BadNoSubscription);
        };
        let mut cache_lck = cache.lock();
        cache_lck.modify_subscription(request, info)
    }

    pub(crate) fn set_publishing_mode(
        &self,
        session_id: u32,
        request: &SetPublishingModeRequest,
    ) -> Result<SetPublishingModeResponse, StatusCode> {
        let Some(cache) = ({
            let lck = trace_read_lock!(self.inner);
            lck.session_subscriptions.get(&session_id).cloned()
        }) else {
            return Err(StatusCode::BadNoSubscription);
        };
        let mut cache_lck = cache.lock();
        cache_lck.set_publishing_mode(request)
    }

    pub(crate) fn republish(
        &self,
        session_id: u32,
        request: &RepublishRequest,
    ) -> Result<RepublishResponse, StatusCode> {
        let Some(cache) = ({
            let lck = trace_read_lock!(self.inner);
            lck.session_subscriptions.get(&session_id).cloned()
        }) else {
            return Err(StatusCode::BadNoSubscription);
        };
        let cache_lck = cache.lock();
        cache_lck.republish(request)
    }

    pub(crate) fn enqueue_publish_request(
        &self,
        session_id: u32,
        now: &DateTimeUtc,
        now_instant: Instant,
        request: PendingPublish,
        info: &ServerInfo,
    ) -> Result<(), StatusCode> {
        let Some(cache) = ({
            let lck = trace_read_lock!(self.inner);
            lck.session_subscriptions.get(&session_id).cloned()
        }) else {
            return Err(StatusCode::BadNoSubscription);
        };

        let removed_subscriptions = {
            let mut cache_lck = cache.lock();
            cache_lck.enqueue_publish_request(now, now_instant, request)
        };
        if !removed_subscriptions.is_empty() {
            let mut lck = trace_write_lock!(self.inner);
            for sub_id in removed_subscriptions {
                lck.subscription_to_session.remove(&sub_id);
            }
            info.diagnostics
                .set_current_subscription_count(lck.subscription_to_session.len() as u32);
        }
        Ok(())
    }

    /// Return a notifier for notifying the server of a batch of changes.
    ///
    /// Note: This contains a lock, and should _not_ be kept around for long periods of time,
    /// or held over await points.
    ///
    /// The notifier submits notifications only once dropped.
    ///
    /// # Example
    ///
    /// ```ignore
    /// let mut notifier = cache.data_notifier();
    /// for (node_id, data_value) in my_changes {
    ///     notifier.notify(node_id, AttributeId::Value, value);
    /// }
    /// ```
    pub fn data_notifier<'a>(&'a self) -> SubscriptionDataNotifier<'a> {
        SubscriptionDataNotifier::new(trace_read_lock!(self.inner))
    }

    /// Return a notifier for notifying the server of a batch of events.
    ///
    /// Note: This contains a lock, and should _not_ be kept around for long periods of time,
    /// or held over await points.
    ///
    /// The notifier submits notifications only once dropped.
    ///
    /// # Example
    ///
    /// ```ignore
    /// let mut notifier = cache.event_notifier();
    /// for evt in my_evts {
    ///     notifier.notify(emitter_id, evt);
    /// }
    /// ```
    pub fn event_notifier<'a, 'b>(&'a self) -> SubscriptionEventNotifier<'a, 'b> {
        SubscriptionEventNotifier::new(trace_read_lock!(self.inner))
    }

    /// Notify any listening clients about a list of data changes.
    /// This can be called any time anything changes on the server, or only for values with
    /// an existing monitored item. Either way this method will deal with distributing the values
    /// to the appropriate monitored items.
    pub fn notify_data_change<'a>(
        &self,
        items: impl Iterator<Item = (DataValue, &'a NodeId, AttributeId)>,
    ) {
        let mut notif = self.data_notifier();
        for (dv, node_id, attribute_id) in items {
            notif.notify(node_id, attribute_id, dv);
        }
    }

    /// Notify with a dynamic sampler, to avoid getting values for nodes that
    /// may not have monitored items.
    /// This is potentially much more efficient than simply notifying blindly, but is
    /// also somewhat harder to use.
    pub fn maybe_notify<'a>(
        &self,
        items: impl Iterator<Item = (&'a NodeId, AttributeId)>,
        sample: impl Fn(&NodeId, AttributeId, &NumericRange, &DataEncoding) -> Option<DataValue>,
    ) {
        let mut notif = self.data_notifier();
        for (id, attribute_id) in items {
            if let Some(mut batch) = notif.notify_for(id, attribute_id) {
                for (handle, entry) in batch.entries() {
                    if let Some(value) =
                        sample(id, attribute_id, &entry.index_range, &entry.data_encoding)
                    {
                        batch.data_value_to_item(value, handle);
                    }
                }
            }
        }
    }

    /// Notify listening clients to events. Without a custom node manager implementing
    /// event history, this is the only way to report events in the server.
    pub fn notify_events<'a>(&self, items: impl Iterator<Item = (&'a dyn Event, &'a NodeId)>) {
        let mut notif = self.event_notifier();
        for (evt, id) in items {
            notif.notify(id, evt);
        }
    }

    pub(crate) fn create_monitored_items(
        &self,
        session_id: u32,
        subscription_id: u32,
        requests: &[CreateMonitoredItem],
    ) -> Result<Vec<MonitoredItemCreateResult>, StatusCode> {
        let mut lck = trace_write_lock!(self.inner);
        let Some(cache) = lck.session_subscriptions.get(&session_id).cloned() else {
            return Err(StatusCode::BadNoSubscription);
        };

        let mut cache_lck = cache.lock();
        let result = cache_lck.create_monitored_items(subscription_id, requests);
        if let Ok(res) = &result {
            for (create, res) in requests.iter().zip(res.iter()) {
                if res.status_code.is_good() {
                    let key = MonitoredItemKey {
                        id: create.item_to_monitor().node_id.clone(),
                        attribute_id: create.item_to_monitor().attribute_id,
                    };

                    let index_range = create.item_to_monitor().index_range.clone();

                    lck.monitored_items.entry(key).or_default().insert(
                        create.handle(),
                        MonitoredItemEntry {
                            enabled: !matches!(create.monitoring_mode(), MonitoringMode::Disabled),
                            index_range,
                            data_encoding: create.item_to_monitor().data_encoding.clone(),
                        },
                    );
                }
            }
        }

        result
    }

    pub(crate) fn modify_monitored_items(
        &self,
        session_id: u32,
        subscription_id: u32,
        info: &ServerInfo,
        timestamps_to_return: TimestampsToReturn,
        requests: Vec<MonitoredItemModifyRequest>,
        type_tree: &dyn TypeTree,
    ) -> Result<Vec<MonitoredItemUpdateRef>, StatusCode> {
        let Some(cache) = ({
            let lck = trace_read_lock!(self.inner);
            lck.session_subscriptions.get(&session_id).cloned()
        }) else {
            return Err(StatusCode::BadNoSubscription);
        };

        let mut cache_lck = cache.lock();
        cache_lck.modify_monitored_items(
            subscription_id,
            info,
            timestamps_to_return,
            requests,
            type_tree,
        )
    }

    fn get_key(session: &RwLock<Session>) -> PersistentSessionKey {
        let lck = trace_read_lock!(session);
        PersistentSessionKey::new(
            lck.user_token().unwrap(),
            lck.message_security_mode(),
            lck.application_description().application_uri.as_ref(),
        )
    }

    pub(crate) fn set_monitoring_mode(
        &self,
        session_id: u32,
        subscription_id: u32,
        monitoring_mode: MonitoringMode,
        items: Vec<u32>,
    ) -> Result<Vec<(StatusCode, MonitoredItemRef)>, StatusCode> {
        let mut lck = trace_write_lock!(self.inner);
        let Some(cache) = lck.session_subscriptions.get(&session_id).cloned() else {
            return Err(StatusCode::BadNoSubscription);
        };

        let mut cache_lck = cache.lock();
        let result = cache_lck.set_monitoring_mode(subscription_id, monitoring_mode, items);

        if let Ok(res) = &result {
            for (status, rf) in res {
                if status.is_good() {
                    let key = MonitoredItemKeyRef {
                        id: rf.node_id().into(),
                        attribute_id: rf.attribute(),
                    };
                    if let Some(it) = lck
                        .monitored_items
                        .get_mut(&key)
                        .and_then(|it| it.get_mut(&rf.handle()))
                    {
                        it.enabled = !matches!(monitoring_mode, MonitoringMode::Disabled);
                    }
                }
            }
        }
        result
    }

    pub(crate) fn set_triggering(
        &self,
        session_id: u32,
        subscription_id: u32,
        triggering_item_id: u32,
        links_to_add: Vec<u32>,
        links_to_remove: Vec<u32>,
    ) -> Result<(Vec<StatusCode>, Vec<StatusCode>), StatusCode> {
        let Some(cache) = ({
            let lck = trace_read_lock!(self.inner);
            lck.session_subscriptions.get(&session_id).cloned()
        }) else {
            return Err(StatusCode::BadNoSubscription);
        };

        let mut cache_lck = cache.lock();
        cache_lck.set_triggering(
            subscription_id,
            triggering_item_id,
            links_to_add,
            links_to_remove,
        )
    }

    pub(crate) fn delete_monitored_items(
        &self,
        session_id: u32,
        subscription_id: u32,
        items: &[u32],
    ) -> Result<Vec<(StatusCode, MonitoredItemRef)>, StatusCode> {
        let mut lck = trace_write_lock!(self.inner);
        let Some(cache) = lck.session_subscriptions.get(&session_id).cloned() else {
            return Err(StatusCode::BadNoSubscription);
        };

        let mut cache_lck = cache.lock();
        let result = cache_lck.delete_monitored_items(subscription_id, items);
        if let Ok(res) = &result {
            for (status, rf) in res {
                if status.is_good() {
                    lck.remove_monitored_item_ref(rf);
                }
            }
        }
        result
    }

    pub(crate) fn delete_subscriptions(
        &self,
        session_id: u32,
        ids: &[u32],
        info: &ServerInfo,
    ) -> Result<Vec<(StatusCode, Vec<MonitoredItemRef>)>, StatusCode> {
        let mut lck = trace_write_lock!(self.inner);
        let Some(cache) = lck.session_subscriptions.get(&session_id).cloned() else {
            return Err(StatusCode::BadNoSubscription);
        };
        let mut cache_lck = cache.lock();
        for id in ids {
            if cache_lck.contains(*id) {
                lck.subscription_to_session.remove(id);
            }
        }
        info.diagnostics
            .set_current_subscription_count(lck.subscription_to_session.len() as u32);
        let result = cache_lck.delete_subscriptions(ids);

        for (status, item_res) in &result {
            if !status.is_good() {
                continue;
            }

            for rf in item_res {
                lck.remove_monitored_item_ref(rf);
            }
        }

        Ok(result)
    }

    pub(crate) fn get_session_subscription_ids(&self, session_id: u32) -> Vec<u32> {
        let Some(cache) = ({
            let lck = trace_read_lock!(self.inner);
            lck.session_subscriptions.get(&session_id).cloned()
        }) else {
            return Vec::new();
        };

        let cache_lck = cache.lock();
        cache_lck.subscription_ids()
    }

    pub(crate) fn transfer(
        &self,
        req: &TransferSubscriptionsRequest,
        context: &RequestContext,
    ) -> TransferSubscriptionsResponse {
        let mut results: Vec<_> = req
            .subscription_ids
            .iter()
            .flatten()
            .map(|id| {
                (
                    *id,
                    TransferResult {
                        status_code: StatusCode::BadSubscriptionIdInvalid,
                        available_sequence_numbers: None,
                    },
                )
            })
            .collect();

        let key = Self::get_key(&context.session);
        {
            let mut lck = trace_write_lock!(self.inner);
            let session_subs = lck
                .session_subscriptions
                .entry(context.session_id)
                .or_insert_with(|| {
                    Arc::new(Mutex::new(SessionSubscriptions::new(
                        self.limits,
                        key.clone(),
                        context.session.clone(),
                        context.info.type_tree_getter.get_type_tree_static(context),
                    )))
                })
                .clone();
            let mut session_subs_lck = session_subs.lock();

            for (sub_id, res) in &mut results {
                let Some(current_owner_session_id) = lck.subscription_to_session.get(sub_id) else {
                    continue;
                };
                if context.session_id == *current_owner_session_id {
                    res.status_code = StatusCode::Good;
                    res.available_sequence_numbers =
                        session_subs_lck.available_sequence_numbers(*sub_id);
                    continue;
                }

                let Some(session_cache) = lck
                    .session_subscriptions
                    .get(current_owner_session_id)
                    .cloned()
                else {
                    // Should be impossible.
                    continue;
                };

                let mut session_lck = session_cache.lock();

                if !session_lck.user_token().is_equivalent_for_transfer(&key) {
                    res.status_code = StatusCode::BadUserAccessDenied;
                    continue;
                }

                if let (Some(sub), notifs) = session_lck.remove(*sub_id) {
                    tracing::debug!(
                        "Transfer subscription {} to session {}",
                        sub.id(),
                        context.session_id
                    );
                    res.status_code = StatusCode::Good;
                    res.available_sequence_numbers =
                        Some(notifs.iter().map(|n| n.message.sequence_number).collect());

                    if let Err((e, sub, notifs)) = session_subs_lck.insert(sub, notifs) {
                        res.status_code = e;
                        let _ = session_lck.insert(sub, notifs);
                    } else {
                        if req.send_initial_values {
                            if let Some(sub) = session_subs_lck.get_mut(*sub_id) {
                                sub.set_resend_data();
                            }
                        }
                        lck.subscription_to_session
                            .insert(*sub_id, context.session_id);
                    }
                }
            }
        }

        TransferSubscriptionsResponse {
            response_header: ResponseHeader::new_good(&req.request_header),
            results: Some(results.into_iter().map(|r| r.1).collect()),
            diagnostic_infos: None,
        }
    }
}

pub(crate) struct PendingPublish {
    pub response: tokio::sync::oneshot::Sender<ResponseMessage>,
    pub request: Box<PublishRequest>,
    pub ack_results: Option<Vec<StatusCode>>,
    pub deadline: Instant,
}

struct NonAckedPublish {
    message: NotificationMessage,
    subscription_id: u32,
}

#[derive(Debug, Clone)]
struct PersistentSessionKey {
    token: UserToken,
    security_mode: MessageSecurityMode,
    application_uri: String,
}

impl PersistentSessionKey {
    fn new(token: &UserToken, security_mode: MessageSecurityMode, application_uri: &str) -> Self {
        Self {
            token: token.clone(),
            security_mode,
            application_uri: application_uri.to_owned(),
        }
    }

    fn is_equivalent_for_transfer(&self, other: &PersistentSessionKey) -> bool {
        if self.token.is_anonymous() {
            other.token.is_anonymous()
                && matches!(
                    other.security_mode,
                    MessageSecurityMode::Sign | MessageSecurityMode::SignAndEncrypt
                )
                && self.application_uri == other.application_uri
        } else {
            other.token == self.token
        }
    }
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::{AtomicU16, AtomicU8};
    use std::sync::Arc;

    use arc_swap::ArcSwap;
    use opcua_core::handle::AtomicHandle;
    use opcua_core::sync::RwLock;
    use opcua_nodes::DefaultTypeTree;
    use opcua_types::{
        ApplicationDescription, AttributeId, ByteString, CreateSubscriptionRequest, DataValue,
        DateTime, LocalizedText, MessageSecurityMode, MonitoredItemCreateRequest, MonitoringMode,
        MonitoringParameters, NodeId, PublishRequest, ReadValueId, StatusCode, TimestampsToReturn,
        TypeLoaderCollection, UAString, VariableId, Variant,
    };

    use crate::{
        authenticator::{DefaultAuthenticator, UserToken},
        config::ServerConfig,
        diagnostics::ServerDiagnostics,
        identity_token::IdentityToken,
        info::ServerInfo,
        node_manager::{
            DefaultTypeTreeGetter, NodeManagersRef, RequestContext, RequestContextInner,
            ServerContext,
        },
        session::instance::Session,
        subscriptions::{CreateMonitoredItem, PendingPublish, SubscriptionCache},
        ServerCapabilities, ServerStatusWrapper, SubscriptionLimits, ANONYMOUS_USER_TOKEN_ID,
    };

    fn test_server_info() -> Arc<ServerInfo> {
        let config = Arc::new(ServerConfig::default());
        let type_tree = Arc::new(RwLock::new(DefaultTypeTree::new()));
        Arc::new(ServerInfo {
            application_uri: UAString::from("urn:test"),
            product_uri: UAString::from("urn:test"),
            application_name: LocalizedText::new("", "test"),
            start_time: ArcSwap::new(Arc::new(DateTime::now())),
            servers: vec!["urn:test".to_string()],
            config: config.clone(),
            server_certificate: None,
            server_pkey: None,
            operational_limits: config.limits.operational.clone(),
            state: ArcSwap::new(Arc::new(opcua_types::ServerState::Running)),
            send_buffer_size: config.limits.send_buffer_size,
            receive_buffer_size: config.limits.receive_buffer_size,
            authenticator: Arc::new(DefaultAuthenticator::new(config.user_tokens.clone())),
            type_tree,
            type_tree_getter: Arc::new(DefaultTypeTreeGetter),
            subscription_id_handle: AtomicHandle::new(1),
            monitored_item_id_handle: AtomicHandle::new(1),
            secure_channel_id_handle: Arc::new(AtomicHandle::new(1)),
            capabilities: ServerCapabilities::default(),
            service_level: Arc::new(AtomicU8::new(255)),
            port: AtomicU16::new(0),
            type_loaders: RwLock::new(TypeLoaderCollection::new()),
            diagnostics: ServerDiagnostics {
                enabled: true,
                ..Default::default()
            },
        })
    }

    fn current_subscription_count(info: &ServerInfo) -> u32 {
        match info
            .diagnostics
            .get(VariableId::Server_ServerDiagnostics_ServerDiagnosticsSummary_CurrentSubscriptionCount)
            .and_then(|dv| dv.value)
        {
            Some(Variant::UInt32(count)) => count,
            other => panic!("Unexpected CurrentSubscriptionCount value: {other:?}"),
        }
    }

    fn test_request_context(
        info: Arc<ServerInfo>,
        subscriptions: Arc<SubscriptionCache>,
    ) -> (u32, RequestContext, ServerContext) {
        let mut session = Session::create(
            &info,
            NodeId::new(1, 1),
            1,
            60_000,
            65_536,
            65_536,
            UAString::from("opc.tcp://localhost:4840/"),
            String::new(),
            IdentityToken::None,
            None,
            ByteString::null(),
            UAString::from("test-session"),
            ApplicationDescription::default(),
            MessageSecurityMode::None,
        );
        session.activate(
            1,
            ByteString::null(),
            IdentityToken::None,
            None,
            UserToken(ANONYMOUS_USER_TOKEN_ID.to_string()),
        );
        let session_id = session.session_id_numeric();
        let session = Arc::new(RwLock::new(session));

        let req_ctx = RequestContext {
            current_node_manager_index: 0,
            inner: Arc::new(RequestContextInner {
                session,
                session_id,
                authenticator: info.authenticator.clone(),
                token: UserToken(ANONYMOUS_USER_TOKEN_ID.to_string()),
                type_tree: info.type_tree.clone(),
                subscriptions: subscriptions.clone(),
                info: info.clone(),
                type_tree_getter: info.type_tree_getter.clone(),
            }),
        };

        let status = Arc::new(ServerStatusWrapper::new(
            Default::default(),
            subscriptions.clone(),
        ));
        let server_ctx = ServerContext {
            node_managers: NodeManagersRef::new_empty(),
            subscriptions,
            info: info.clone(),
            authenticator: info.authenticator.clone(),
            type_tree: info.type_tree.clone(),
            type_tree_getter: info.type_tree_getter.clone(),
            status,
        };

        (session_id, req_ctx, server_ctx)
    }

    #[tokio::test]
    async fn delete_subscriptions_removes_value_handles_and_prunes_empty_maps() {
        let info = test_server_info();
        let cache = Arc::new(SubscriptionCache::new(SubscriptionLimits::default()));
        let (session_id, req_ctx, _server_ctx) = test_request_context(info.clone(), cache.clone());

        let sub = cache
            .create_subscription(
                session_id,
                &CreateSubscriptionRequest {
                    requested_publishing_interval: 100.0,
                    requested_lifetime_count: 10,
                    requested_max_keep_alive_count: 3,
                    publishing_enabled: true,
                    ..Default::default()
                },
                &req_ctx,
            )
            .expect("create_subscription should succeed");

        let node_id = NodeId::new(1, "POINT_A");
        let type_tree = info.type_tree.read();
        let mut create_item = CreateMonitoredItem::new(
            MonitoredItemCreateRequest {
                item_to_monitor: ReadValueId {
                    node_id: node_id.clone(),
                    attribute_id: AttributeId::Value as u32,
                    ..Default::default()
                },
                monitoring_mode: MonitoringMode::Reporting,
                requested_parameters: MonitoringParameters {
                    client_handle: 1,
                    sampling_interval: 0.0,
                    queue_size: 1,
                    discard_oldest: true,
                    ..Default::default()
                },
            },
            1,
            sub.subscription_id,
            &info,
            TimestampsToReturn::Both,
            &*type_tree,
            None,
        );
        create_item.set_status(StatusCode::Good);
        create_item.set_initial_value(DataValue::new_now(42u32));
        drop(type_tree);

        let create_results = cache
            .create_monitored_items(session_id, sub.subscription_id, &[create_item])
            .expect("create_monitored_items should succeed");
        assert_eq!(create_results[0].status_code, StatusCode::Good);
        assert_eq!(cache.inner.read().monitored_items.len(), 1);
        assert_eq!(cache.inner.read().subscription_to_session.len(), 1);

        let delete_results = cache
            .delete_subscriptions(session_id, &[sub.subscription_id], &info)
            .expect("delete_subscriptions should succeed");
        assert_eq!(delete_results[0].0, StatusCode::Good);
        assert_eq!(delete_results[0].1.len(), 1);

        let inner = cache.inner.read();
        assert!(
            inner.monitored_items.is_empty(),
            "Value monitored item handles and empty maps must be removed on delete_subscriptions"
        );
        assert!(inner.subscription_to_session.is_empty());
    }

    #[tokio::test]
    async fn periodic_tick_cleans_up_expired_subscription_monitored_items_and_mappings() {
        let info = test_server_info();
        let cache = Arc::new(SubscriptionCache::new(SubscriptionLimits::default()));
        let (session_id, req_ctx, server_ctx) = test_request_context(info.clone(), cache.clone());

        let sub = cache
            .create_subscription(
                session_id,
                &CreateSubscriptionRequest {
                    requested_publishing_interval: 1.0,
                    requested_lifetime_count: 3,
                    requested_max_keep_alive_count: 1,
                    publishing_enabled: true,
                    ..Default::default()
                },
                &req_ctx,
            )
            .expect("create_subscription should succeed");

        let node_id = NodeId::new(1, "POINT_EXPIRE");
        let type_tree = info.type_tree.read();
        let mut create_item = CreateMonitoredItem::new(
            MonitoredItemCreateRequest {
                item_to_monitor: ReadValueId {
                    node_id,
                    attribute_id: AttributeId::Value as u32,
                    ..Default::default()
                },
                monitoring_mode: MonitoringMode::Reporting,
                requested_parameters: MonitoringParameters {
                    client_handle: 1,
                    sampling_interval: 0.0,
                    queue_size: 1,
                    discard_oldest: true,
                    ..Default::default()
                },
            },
            1,
            sub.subscription_id,
            &info,
            TimestampsToReturn::Both,
            &*type_tree,
            None,
        );
        create_item.set_status(StatusCode::Good);
        create_item.set_initial_value(DataValue::new_now(1u32));
        drop(type_tree);

        cache
            .create_monitored_items(session_id, sub.subscription_id, &[create_item])
            .expect("create_monitored_items should succeed");

        // Force the subscription to expire by advancing its publishing interval and ticking.
        {
            let session_subs = cache.get_session_subscriptions(session_id).unwrap();
            let mut lck = session_subs.lock();
            let s = lck.get_mut(sub.subscription_id).unwrap();
            s.set_publishing_interval(std::time::Duration::from_millis(0));
            s.set_max_keep_alive_counter(1);
            s.set_max_lifetime_counter(1);
            s.reset_lifetime_counter();
            s.reset_keep_alive_counter();
        }

        // Tick 1: Creating -> Normal; Tick 2: Normal -> Late; Tick 3: Late -> Closed (Expired).
        cache.periodic_tick(&server_ctx).await;
        cache.periodic_tick(&server_ctx).await;
        cache.periodic_tick(&server_ctx).await;

        let inner = cache.inner.read();
        assert!(
            inner.monitored_items.is_empty(),
            "Expired subscription monitored items must be purged from SubscriptionCache"
        );
        drop(inner);

        // Drain the final BadTimeout status notification so the closed subscription is removed.
        {
            let session_subs = cache.get_session_subscriptions(session_id).unwrap();
            let mut lck = session_subs.lock();
            let s = lck.get_mut(sub.subscription_id).unwrap();
            let _ = s.take_notification();
        }
        cache.periodic_tick(&server_ctx).await;

        let inner = cache.inner.read();
        assert!(
            inner.subscription_to_session.is_empty(),
            "Removed expired subscriptions must be purged from subscription_to_session"
        );
        assert!(inner.session_subscriptions.is_empty());
    }

    #[tokio::test]
    async fn periodic_tick_reclaims_expired_subscription_on_closed_session_without_publish() {
        let info = test_server_info();
        let cache = Arc::new(SubscriptionCache::new(SubscriptionLimits::default()));
        let (session_id, req_ctx, server_ctx) = test_request_context(info.clone(), cache.clone());

        let sub = cache
            .create_subscription(
                session_id,
                &CreateSubscriptionRequest {
                    requested_publishing_interval: 1.0,
                    requested_lifetime_count: 3,
                    requested_max_keep_alive_count: 1,
                    publishing_enabled: true,
                    ..Default::default()
                },
                &req_ctx,
            )
            .expect("create_subscription should succeed");
        assert_eq!(current_subscription_count(&info), 1);

        let node_id = NodeId::new(1, "POINT_DEAD_SESSION");
        let type_tree = info.type_tree.read();
        let mut create_item = CreateMonitoredItem::new(
            MonitoredItemCreateRequest {
                item_to_monitor: ReadValueId {
                    node_id,
                    attribute_id: AttributeId::Value as u32,
                    ..Default::default()
                },
                monitoring_mode: MonitoringMode::Reporting,
                requested_parameters: MonitoringParameters {
                    client_handle: 1,
                    sampling_interval: 0.0,
                    queue_size: 1,
                    discard_oldest: true,
                    ..Default::default()
                },
            },
            1,
            sub.subscription_id,
            &info,
            TimestampsToReturn::Both,
            &*type_tree,
            None,
        );
        create_item.set_status(StatusCode::Good);
        create_item.set_initial_value(DataValue::new_now(1u32));
        drop(type_tree);

        cache
            .create_monitored_items(session_id, sub.subscription_id, &[create_item])
            .expect("create_monitored_items should succeed");

        // Close the owning session (simulating abnormal client disconnect & session expiry).
        req_ctx.session.write().close();

        {
            let session_subs = cache.get_session_subscriptions(session_id).unwrap();
            let mut lck = session_subs.lock();
            let s = lck.get_mut(sub.subscription_id).unwrap();
            s.set_publishing_interval(std::time::Duration::from_millis(0));
            s.set_max_keep_alive_counter(1);
            s.set_max_lifetime_counter(1);
            s.reset_lifetime_counter();
            s.reset_keep_alive_counter();
        }

        // Tick 1: Creating -> Normal; Tick 2: Normal -> Late; Tick 3: Late -> Closed (Expired).
        // Do NOT call take_notification() or send PublishRequest.
        cache.periodic_tick(&server_ctx).await;
        cache.periodic_tick(&server_ctx).await;
        cache.periodic_tick(&server_ctx).await;

        let inner = cache.inner.read();
        assert!(
            inner.monitored_items.is_empty(),
            "Expired subscription monitored items must be purged on closed session"
        );
        assert!(
            inner.subscription_to_session.is_empty(),
            "Expired subscription mapping must be removed without PublishRequest on closed session"
        );
        assert!(
            inner.session_subscriptions.is_empty(),
            "SessionSubscriptions must be removed once its expired subscriptions are reclaimed"
        );
        assert_eq!(current_subscription_count(&info), 0);
    }

    #[tokio::test]
    async fn periodic_tick_reclaims_already_expired_subscription_after_session_closes() {
        let info = test_server_info();
        let cache = Arc::new(SubscriptionCache::new(SubscriptionLimits::default()));
        let (session_id, req_ctx, server_ctx) = test_request_context(info.clone(), cache.clone());

        let sub = cache
            .create_subscription(
                session_id,
                &CreateSubscriptionRequest {
                    requested_publishing_interval: 1.0,
                    requested_lifetime_count: 3,
                    requested_max_keep_alive_count: 1,
                    publishing_enabled: true,
                    ..Default::default()
                },
                &req_ctx,
            )
            .expect("create_subscription should succeed");

        {
            let session_subs = cache.get_session_subscriptions(session_id).unwrap();
            let mut lck = session_subs.lock();
            let s = lck.get_mut(sub.subscription_id).unwrap();
            s.set_publishing_interval(std::time::Duration::from_millis(0));
            s.set_max_keep_alive_counter(1);
            s.set_max_lifetime_counter(1);
            s.reset_lifetime_counter();
            s.reset_keep_alive_counter();
        }

        // Expire subscription while session is still open; BadTimeout notification stays queued.
        cache.periodic_tick(&server_ctx).await;
        cache.periodic_tick(&server_ctx).await;
        cache.periodic_tick(&server_ctx).await;
        assert_eq!(cache.inner.read().subscription_to_session.len(), 1);

        // Now session closes without ever sending PublishRequest.
        req_ctx.session.write().close();
        cache.periodic_tick(&server_ctx).await;

        let inner = cache.inner.read();
        assert!(inner.subscription_to_session.is_empty());
        assert!(inner.session_subscriptions.is_empty());
        assert_eq!(current_subscription_count(&info), 0);
    }

    #[tokio::test]
    async fn enqueue_publish_request_updates_current_subscription_count_when_cleaning_expired() {
        let info = test_server_info();
        let cache = Arc::new(SubscriptionCache::new(SubscriptionLimits::default()));
        let (session_id, req_ctx, server_ctx) = test_request_context(info.clone(), cache.clone());

        let sub = cache
            .create_subscription(
                session_id,
                &CreateSubscriptionRequest {
                    requested_publishing_interval: 1.0,
                    requested_lifetime_count: 3,
                    requested_max_keep_alive_count: 1,
                    publishing_enabled: true,
                    ..Default::default()
                },
                &req_ctx,
            )
            .expect("create_subscription should succeed");
        assert_eq!(current_subscription_count(&info), 1);

        {
            let session_subs = cache.get_session_subscriptions(session_id).unwrap();
            let mut lck = session_subs.lock();
            let s = lck.get_mut(sub.subscription_id).unwrap();
            s.set_publishing_interval(std::time::Duration::from_millis(0));
            s.set_max_keep_alive_counter(1);
            s.set_max_lifetime_counter(1);
            s.reset_lifetime_counter();
            s.reset_keep_alive_counter();
        }

        // Expire subscription while session stays open so BadTimeout notification waits for Publish.
        cache.periodic_tick(&server_ctx).await;
        cache.periodic_tick(&server_ctx).await;
        cache.periodic_tick(&server_ctx).await;
        assert_eq!(current_subscription_count(&info), 1);

        // Sending a PublishRequest delivers the final StatusChangeNotification and removes the sub.
        let (tx, rx) = tokio::sync::oneshot::channel();
        cache
            .enqueue_publish_request(
                session_id,
                &chrono::Utc::now(),
                std::time::Instant::now(),
                PendingPublish {
                    response: tx,
                    request: Box::new(PublishRequest::default()),
                    ack_results: None,
                    deadline: std::time::Instant::now() + std::time::Duration::from_secs(30),
                },
                &info,
            )
            .expect("enqueue_publish_request should succeed");

        assert!(rx.await.is_ok());
        assert!(cache.inner.read().subscription_to_session.is_empty());
        assert_eq!(current_subscription_count(&info), 0);
    }
}
