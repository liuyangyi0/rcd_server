use std::{collections::HashMap, sync::Arc, time::Duration};

use async_trait::async_trait;
use opcua_core::{trace_read_lock, trace_write_lock};
use opcua_nodes::NodeSetImport;

use crate::{
    address_space::{read_node_value, write_node_value, AccessLevel, AddressSpace, NodeType},
    node_manager::{
        MethodCall, MonitoredItemRef, MonitoredItemUpdateRef, NodeManagerBuilder, NodeManagersRef,
        ParsedReadValueId, RequestContext, ServerContext, SyncSampler, WriteNode,
    },
    CreateMonitoredItem,
};
use opcua_core::sync::RwLock;
use opcua_types::{
    AttributeId, DataValue, MonitoringMode, NodeClass, NodeId, NumericRange, StatusCode,
    TimestampsToReturn, Variant,
};

use super::{
    InMemoryNodeManager, InMemoryNodeManagerBuilder, InMemoryNodeManagerImpl,
    InMemoryNodeManagerImplBuilder, NamespaceMetadata,
};

/// A simple in-memory node manager with utility methods for updating the address space,
/// and a mechanism for setting callbacks on `Read` and `Write` of values.
pub type SimpleNodeManager = InMemoryNodeManager<SimpleNodeManagerImpl>;

type WriteCB = Arc<dyn Fn(DataValue, &NumericRange) -> StatusCode + Send + Sync + 'static>;
type ReadCB = Arc<
    dyn Fn(&NumericRange, TimestampsToReturn, f64) -> Result<DataValue, StatusCode>
        + Send
        + Sync
        + 'static,
>;
type MethodCB = Arc<dyn Fn(&[Variant]) -> Result<Vec<Variant>, StatusCode> + Send + Sync + 'static>;

enum WriteAction {
    Callback {
        node_id: NodeId,
        attribute_id: AttributeId,
        write_cb: WriteCB,
        read_cb: Option<ReadCB>,
    },
    Notify {
        node_id: NodeId,
        attribute_id: AttributeId,
        value: DataValue,
    },
    Done,
}

/// Builder for the [SimpleNodeManager].
pub struct SimpleNodeManagerBuilder {
    namespaces: Vec<NamespaceMetadata>,
    imports: Vec<Box<dyn NodeSetImport>>,
    name: String,
}

impl SimpleNodeManagerBuilder {
    /// Create a new simple node manager builder with the given namespace
    /// and name.
    pub fn new(namespace: NamespaceMetadata, name: &str) -> Self {
        Self {
            namespaces: vec![namespace],
            imports: Vec::new(),
            name: name.to_owned(),
        }
    }

    /// Create a new simple node manager that imports from the given list
    /// of [NodeSetImport]s.
    pub fn new_imports(imports: Vec<Box<dyn NodeSetImport>>, name: &str) -> Self {
        Self {
            namespaces: Vec::new(),
            imports,
            name: name.to_owned(),
        }
    }
}

impl InMemoryNodeManagerImplBuilder for SimpleNodeManagerBuilder {
    type Impl = SimpleNodeManagerImpl;

    fn build(mut self, context: ServerContext, address_space: &mut AddressSpace) -> Self::Impl {
        {
            let mut type_tree = context.type_tree.write();
            for import in self.imports {
                address_space.import_node_set(&*import, type_tree.namespaces_mut());
                let nss = import.get_own_namespaces();
                for ns in nss {
                    if !self.namespaces.iter().any(|n| n.namespace_uri == ns) {
                        self.namespaces.push(NamespaceMetadata {
                            namespace_uri: ns,
                            ..Default::default()
                        });
                    }
                }
            }
            for ns in &mut self.namespaces {
                ns.namespace_index = type_tree.namespaces_mut().add_namespace(&ns.namespace_uri);
            }
        }
        for ns in &self.namespaces {
            address_space.add_namespace(&ns.namespace_uri, ns.namespace_index);
        }
        SimpleNodeManagerImpl::new(self.namespaces, &self.name, context.node_managers.clone())
    }
}

/// Create a node manager builder for the simple node manager with the given
/// namespace and name.
pub fn simple_node_manager(namespace: NamespaceMetadata, name: &str) -> impl NodeManagerBuilder {
    InMemoryNodeManagerBuilder::new(SimpleNodeManagerBuilder::new(namespace, name))
}

/// Create a new simple node manager that imports from the given list
/// of [NodeSetImport]s.
pub fn simple_node_manager_imports(
    imports: Vec<Box<dyn NodeSetImport>>,
    name: &str,
) -> impl NodeManagerBuilder {
    InMemoryNodeManagerBuilder::new(SimpleNodeManagerBuilder::new_imports(imports, name))
}

/// Node manager designed to deal with simple, entirely in-memory, synchronous OPC-UA servers.
///
/// Use this if
///
///  - Your node hierarchy is known and small enough to fit in memory.
///  - No read, write, or method call operations are async or particularly time consuming.
///  - and you don't need to be able to write attributes other than `Value`.
pub struct SimpleNodeManagerImpl {
    write_cbs: RwLock<HashMap<NodeId, WriteCB>>,
    read_cbs: RwLock<HashMap<NodeId, ReadCB>>,
    method_cbs: RwLock<HashMap<NodeId, MethodCB>>,
    namespaces: Vec<NamespaceMetadata>,
    #[allow(unused)]
    node_managers: NodeManagersRef,
    name: String,
    samplers: SyncSampler,
}

#[async_trait]
impl InMemoryNodeManagerImpl for SimpleNodeManagerImpl {
    async fn init(&self, _address_space: &mut AddressSpace, context: ServerContext) {
        self.samplers.run(
            Duration::from_micros(
                // If this is set too low the server will just spin at 100% CPU. Cap it at
                // 100 ms. In custom node manager implementations using the sync sampler
                // users are free to set whatever minimum they want.
                // In practice, if you need sampling rates much lower than 100ms you
                // will likely want a different mechanism than the sync sampler.
                (context
                    .info
                    .config
                    .limits
                    .subscriptions
                    .min_sampling_interval_ms
                    .max(100.0)
                    * 1000.0) as u64,
            ),
            context.subscriptions.clone(),
        );
    }

    fn namespaces(&self) -> Vec<NamespaceMetadata> {
        self.namespaces.clone()
    }

    fn name(&self) -> &str {
        &self.name
    }

    async fn read_values(
        &self,
        context: &RequestContext,
        address_space: &RwLock<AddressSpace>,
        nodes: &[&ParsedReadValueId],
        max_age: f64,
        timestamps_to_return: TimestampsToReturn,
    ) -> Vec<DataValue> {
        let address_space = address_space.read();
        let cbs = trace_read_lock!(self.read_cbs);

        nodes
            .iter()
            .map(|n| {
                self.read_node_value(
                    &cbs,
                    context,
                    &address_space,
                    n,
                    max_age,
                    timestamps_to_return,
                )
            })
            .collect()
    }

    async fn create_value_monitored_items(
        &self,
        context: &RequestContext,
        address_space: &RwLock<AddressSpace>,
        items: &mut [&mut &mut CreateMonitoredItem],
    ) {
        let address_space = address_space.read();
        let cbs = trace_read_lock!(self.read_cbs);

        for node in items.iter_mut() {
            let item_to_monitor = node.item_to_monitor();
            let addr_node = match address_space.validate_node_read(context, item_to_monitor) {
                Ok(n) => n,
                Err(e) => {
                    node.set_status(e);
                    continue;
                }
            };

            match addr_node {
                NodeType::Variable(var) => {
                    if !var.access_level().contains(AccessLevel::CURRENT_READ) {
                        node.set_status(StatusCode::BadNotReadable);
                        continue;
                    }
                }
                NodeType::VariableType(_) => {}
                _ => {
                    node.set_status(StatusCode::BadAttributeIdInvalid);
                    continue;
                }
            }

            let value = if let Some(cb) = cbs.get(&item_to_monitor.node_id) {
                match cb(&item_to_monitor.index_range, TimestampsToReturn::Both, 0.0) {
                    Err(e) => DataValue {
                        status: Some(e),
                        ..Default::default()
                    },
                    Ok(v) => v,
                }
            } else {
                read_node_value(
                    addr_node,
                    context,
                    item_to_monitor,
                    0.0,
                    TimestampsToReturn::Both,
                )
            };

            if matches!(
                value.status(),
                StatusCode::BadNodeIdUnknown
                    | StatusCode::BadAttributeIdInvalid
                    | StatusCode::BadUserAccessDenied
                    | StatusCode::BadNotReadable
                    | StatusCode::BadIndexRangeNoData
                    | StatusCode::BadIndexRangeInvalid
            ) {
                node.set_status(value.status());
                continue;
            }

            node.set_initial_value(value);
            node.set_status(StatusCode::Good);

            let rf = &node.item_to_monitor().node_id;
            if let Some(cb) = cbs.get(rf).cloned() {
                self.samplers.add_sampler(
                    node.item_to_monitor().node_id.clone(),
                    AttributeId::Value,
                    move || {
                        Some(match cb(&NumericRange::None, TimestampsToReturn::Both, 0.0) {
                            Err(e) => DataValue {
                                status: Some(e),
                                ..Default::default()
                            },
                            Ok(v) => v,
                        })
                    },
                    node.monitoring_mode(),
                    node.handle(),
                    Duration::from_millis(node.sampling_interval() as u64),
                )
            }
        }
    }

    async fn modify_monitored_items(
        &self,
        _context: &RequestContext,
        items: &[&MonitoredItemUpdateRef],
    ) {
        for it in items {
            self.samplers.update_sampler(
                it.node_id(),
                it.attribute(),
                it.handle(),
                Duration::from_millis(it.update().revised_sampling_interval as u64),
            );
        }
    }

    async fn set_monitoring_mode(
        &self,
        _context: &RequestContext,
        mode: MonitoringMode,
        items: &[&MonitoredItemRef],
    ) {
        for it in items {
            self.samplers
                .set_sampler_mode(it.node_id(), it.attribute(), it.handle(), mode);
        }
    }

    async fn delete_monitored_items(&self, _context: &RequestContext, items: &[&MonitoredItemRef]) {
        for it in items {
            self.samplers
                .remove_sampler(it.node_id(), it.attribute(), it.handle());
        }
    }

    async fn write(
        &self,
        context: &RequestContext,
        address_space: &RwLock<AddressSpace>,
        nodes_to_write: &mut [&mut WriteNode],
    ) -> Result<(), StatusCode> {
        for write in nodes_to_write {
            self.write_node_value(context, address_space, write);
        }

        Ok(())
    }

    async fn call(
        &self,
        _context: &RequestContext,
        _address_space: &RwLock<AddressSpace>,
        methods_to_call: &mut [&mut &mut MethodCall],
    ) -> Result<(), StatusCode> {
        let cbs = trace_read_lock!(self.method_cbs);
        for method in methods_to_call {
            if let Some(cb) = cbs.get(method.method_id()) {
                match cb(method.arguments()) {
                    Ok(r) => {
                        method.set_outputs(r);
                        method.set_status(StatusCode::Good);
                    }
                    Err(e) => method.set_status(e),
                }
            }
        }

        Ok(())
    }
}

impl SimpleNodeManagerImpl {
    fn new(namespaces: Vec<NamespaceMetadata>, name: &str, node_managers: NodeManagersRef) -> Self {
        Self {
            write_cbs: Default::default(),
            read_cbs: Default::default(),
            method_cbs: Default::default(),
            namespaces,
            name: name.to_owned(),
            node_managers,
            samplers: SyncSampler::new(),
        }
    }

    fn read_node_value(
        &self,
        cbs: &HashMap<NodeId, ReadCB>,
        context: &RequestContext,
        address_space: &AddressSpace,
        node_to_read: &ParsedReadValueId,
        max_age: f64,
        timestamps_to_return: TimestampsToReturn,
    ) -> DataValue {
        let mut result_value = DataValue::null();
        // Check that the read is permitted.
        let node = match address_space.validate_node_read(context, node_to_read) {
            Ok(n) => n,
            Err(e) => {
                result_value.status = Some(e);
                return result_value;
            }
        };

        // If there is a callback registered, call that, otherwise read it from the node hierarchy.
        if let Some(cb) = cbs.get(&node_to_read.node_id) {
            match cb(&node_to_read.index_range, timestamps_to_return, max_age) {
                Err(e) => DataValue {
                    status: Some(e),
                    ..Default::default()
                },
                Ok(v) => v,
            }
        } else {
            // If it can't be found, read it from the node hierarchy.
            read_node_value(node, context, node_to_read, max_age, timestamps_to_return)
        }
    }

    fn write_node_value(
        &self,
        context: &RequestContext,
        address_space: &RwLock<AddressSpace>,
        write: &mut WriteNode,
    ) {
        let action = {
            let mut address_space = trace_write_lock!(address_space);
            let type_tree = trace_read_lock!(context.type_tree);
            let node = match address_space.validate_node_write(context, write.value(), &*type_tree)
            {
                Ok(v) => v,
                Err(e) => {
                    write.set_status(e);
                    return;
                }
            };

            if node.node_class() != NodeClass::Variable
                || write.value().attribute_id != AttributeId::Value
            {
                write.set_status(StatusCode::BadNotWritable);
                return;
            }

            let node_id = node.as_node().node_id().clone();
            let attribute_id = write.value().attribute_id;
            let write_cb = {
                let cbs = trace_read_lock!(self.write_cbs);
                cbs.get(&node_id).cloned()
            };

            if let Some(write_cb) = write_cb {
                let read_cb = {
                    let cbs = trace_read_lock!(self.read_cbs);
                    cbs.get(&node_id).cloned()
                };
                WriteAction::Callback {
                    node_id,
                    attribute_id,
                    write_cb,
                    read_cb,
                }
            } else {
                if write.value().value.value.is_some() {
                    // If not, write the value to the node hierarchy.
                    match write_node_value(node, write.value()) {
                        Ok(_) => write.set_status(StatusCode::Good),
                        Err(e) => write.set_status(e),
                    }
                } else {
                    // If no value is passed return an error.
                    write.set_status(StatusCode::BadNothingToDo);
                }

                if write.status().is_good() {
                    if let Some(value) = node.as_mut_node().get_attribute(
                        TimestampsToReturn::Both,
                        attribute_id,
                        &NumericRange::None,
                        &opcua_types::DataEncoding::Binary,
                    ) {
                        WriteAction::Notify {
                            node_id,
                            attribute_id,
                            value,
                        }
                    } else {
                        WriteAction::Done
                    }
                } else {
                    WriteAction::Done
                }
            }
        };

        match action {
            WriteAction::Callback {
                node_id,
                attribute_id,
                write_cb,
                read_cb,
            } => {
                // Release address_space / callback map locks before invoking callbacks to
                // avoid AB-BA deadlocks with external locks or blocking I/O in write_cb.
                let status = write_cb(write.value().value.clone(), &write.value().index_range);
                write.set_status(status);
                if status.is_good() {
                    if let Some(read_cb) = read_cb {
                        if let Ok(value) =
                            read_cb(&NumericRange::None, TimestampsToReturn::Both, 0.0)
                        {
                            context
                                .subscriptions
                                .notify_data_change([(value, &node_id, attribute_id)].into_iter());
                        }
                    }
                }
            }
            WriteAction::Notify {
                node_id,
                attribute_id,
                value,
            } => {
                context
                    .subscriptions
                    .notify_data_change([(value, &node_id, attribute_id)].into_iter());
            }
            WriteAction::Done => {}
        }
    }

    /// Add a callback called on `Write` for the node given by `id`.
    pub fn add_write_callback(
        &self,
        id: NodeId,
        cb: impl Fn(DataValue, &NumericRange) -> StatusCode + Send + Sync + 'static,
    ) {
        let mut cbs = trace_write_lock!(self.write_cbs);
        cbs.insert(id, Arc::new(cb));
    }

    /// Add a callback for `Read` on the node given by `id`.
    pub fn add_read_callback(
        &self,
        id: NodeId,
        cb: impl Fn(&NumericRange, TimestampsToReturn, f64) -> Result<DataValue, StatusCode>
            + Send
            + Sync
            + 'static,
    ) {
        let mut cbs = trace_write_lock!(self.read_cbs);
        cbs.insert(id, Arc::new(cb));
    }

    /// Add a callback for `Call` on the method given by `id`.
    pub fn add_method_callback(
        &self,
        id: NodeId,
        cb: impl Fn(&[Variant]) -> Result<Vec<Variant>, StatusCode> + Send + Sync + 'static,
    ) {
        let mut cbs = trace_write_lock!(self.method_cbs);
        cbs.insert(id, Arc::new(cb));
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;

    use opcua_core::sync::RwLock;
    use opcua_types::{
        ApplicationDescription, AttributeId, ByteString, CreateSubscriptionRequest, DataTypeId,
        DataValue, DateTime, MessageSecurityMode, MonitoredItemCreateRequest, MonitoringMode,
        MonitoringParameters, NodeId, ObjectId, ReadValueId, StatusCode, TimestampsToReturn,
        UAString, Variant,
    };

    use crate::{
        address_space::{AccessLevel, EventNotifier, Object, ReferenceDirection, Variable},
        authenticator::UserToken,
        diagnostics::NamespaceMetadata,
        identity_token::IdentityToken,
        node_manager::{
            memory::{simple_node_manager, SimpleNodeManager},
            NodeManager, RequestContext, RequestContextInner,
        },
        session::instance::Session,
        CreateMonitoredItem, ServerBuilder,
    };

    #[tokio::test]
    async fn create_value_monitored_items_validates_nodes_and_preserves_waiting_quality() {
        let pki_dir = std::env::temp_dir().join(format!(
            "async_opcua_simple_nm_monitored_test_{}",
            std::process::id()
        ));
        let (_server, handle) = ServerBuilder::new_anonymous("simple-nm-test")
            .host("127.0.0.1")
            .port(0)
            .pki_dir(pki_dir)
            .create_sample_keypair(false)
            .with_node_manager(simple_node_manager(
                NamespaceMetadata {
                    namespace_uri: "urn:simple-nm-test".to_owned(),
                    ..Default::default()
                },
                "simple",
            ))
            .build()
            .expect("test server should build");

        let nm = handle
            .node_managers()
            .get_of_type::<SimpleNodeManager>()
            .expect("simple node manager should exist");
        let ns = handle
            .get_namespace_index("urn:simple-nm-test")
            .expect("namespace should be registered");

        let good_id = NodeId::new(ns, "good_var");
        let waiting_id = NodeId::new(ns, "waiting_var");
        let nocomm_id = NodeId::new(ns, "nocomm_var");
        let obj_id = NodeId::new(ns, "folder_obj");
        let denied_id = NodeId::new(ns, "user_denied_var");
        let not_readable_id = NodeId::new(ns, "not_readable_var");
        let missing_id = NodeId::new(ns, "does_not_exist");

        {
            let mut address_space = nm.address_space().write();
            address_space.insert::<_, NodeId>(
                Variable::new(&good_id, "good", "good", 42i32),
                Some(&[(
                    &ObjectId::ObjectsFolder.into(),
                    &opcua_types::ReferenceTypeId::Organizes.into(),
                    ReferenceDirection::Inverse,
                )]),
            );

            let mut waiting_var = Variable::new_data_value(
                &waiting_id,
                "waiting",
                "waiting",
                DataTypeId::Float,
                None,
                None,
                Variant::Empty,
            );
            waiting_var.set_data_value(DataValue {
                value: Some(Variant::Empty),
                status: Some(StatusCode::BadWaitingForInitialData),
                source_timestamp: None,
                source_picoseconds: None,
                server_timestamp: Some(DateTime::now()),
                server_picoseconds: None,
            });
            address_space.insert::<_, NodeId>(waiting_var, None);

            let mut nocomm_var = Variable::new_data_value(
                &nocomm_id,
                "nocomm",
                "nocomm",
                DataTypeId::Float,
                None,
                None,
                Variant::Float(0.0),
            );
            nocomm_var.set_data_value(DataValue {
                value: Some(Variant::Float(0.0)),
                status: Some(StatusCode::BadNoCommunication),
                source_timestamp: None,
                source_picoseconds: None,
                server_timestamp: Some(DateTime::now()),
                server_picoseconds: None,
            });
            address_space.insert::<_, NodeId>(nocomm_var, None);

            address_space.insert::<_, NodeId>(
                Object::new(&obj_id, "folder_obj", "folder_obj", EventNotifier::empty()),
                None,
            );

            let mut denied_var = Variable::new(&denied_id, "denied", "denied", 1i32);
            denied_var.set_user_access_level(AccessLevel::CURRENT_WRITE);
            address_space.insert::<_, NodeId>(denied_var, None);

            let mut not_readable_var =
                Variable::new(&not_readable_id, "not_readable", "not_readable", 1i32);
            not_readable_var.set_access_level(AccessLevel::CURRENT_WRITE);
            not_readable_var.set_user_access_level(AccessLevel::CURRENT_READ);
            address_space.insert::<_, NodeId>(not_readable_var, None);
        }

        let mut session_val = Session::create(
            handle.info(),
            NodeId::new(0, 1u32),
            1,
            60_000,
            65536,
            65536,
            UAString::from("opc.tcp://127.0.0.1:4840/"),
            "http://opcfoundation.org/UA/SecurityPolicy#None".to_owned(),
            IdentityToken::None,
            None,
            ByteString::null(),
            UAString::from("test-session"),
            ApplicationDescription::default(),
            MessageSecurityMode::None,
        );
        session_val.activate(
            1,
            ByteString::null(),
            IdentityToken::None,
            None,
            UserToken("ANONYMOUS".to_owned()),
        );
        let session = Arc::new(RwLock::new(session_val));
        let session_id = session.read().session_id_numeric();
        let ctx = RequestContext {
            current_node_manager_index: 0,
            inner: Arc::new(RequestContextInner {
                session,
                session_id,
                authenticator: handle.info().authenticator.clone(),
                token: UserToken("ANONYMOUS".to_owned()),
                type_tree: handle.info().type_tree.clone(),
                subscriptions: handle.subscriptions().clone(),
                info: handle.info().clone(),
                type_tree_getter: handle.info().type_tree_getter.clone(),
            }),
        };

        let sub_resp = handle
            .subscriptions()
            .create_subscription(
                session_id,
                &CreateSubscriptionRequest {
                    requested_publishing_interval: 100.0,
                    requested_lifetime_count: 30,
                    requested_max_keep_alive_count: 10,
                    publishing_enabled: true,
                    ..Default::default()
                },
                &ctx,
            )
            .expect("subscription creation should succeed");

        let requested_ids = [
            &missing_id,
            &obj_id,
            &denied_id,
            &not_readable_id,
            &good_id,
            &waiting_id,
            &nocomm_id,
        ];
        let type_tree = ctx.get_type_tree_for_user();
        let mut items: Vec<CreateMonitoredItem> = requested_ids
            .iter()
            .enumerate()
            .map(|(idx, node_id)| {
                CreateMonitoredItem::new(
                    MonitoredItemCreateRequest {
                        item_to_monitor: ReadValueId {
                            node_id: (*node_id).clone(),
                            attribute_id: AttributeId::Value as u32,
                            ..Default::default()
                        },
                        monitoring_mode: MonitoringMode::Reporting,
                        requested_parameters: MonitoringParameters {
                            client_handle: (idx + 1) as u32,
                            sampling_interval: 0.0,
                            queue_size: 1,
                            discard_oldest: true,
                            ..Default::default()
                        },
                    },
                    (idx + 1) as u32,
                    sub_resp.subscription_id,
                    handle.info(),
                    TimestampsToReturn::Both,
                    type_tree.get(),
                    None,
                )
            })
            .collect();
        drop(type_tree);

        let mut item_refs: Vec<&mut CreateMonitoredItem> = items.iter_mut().collect();
        nm.create_monitored_items(&ctx, &mut item_refs)
            .await
            .expect("create_monitored_items call should succeed");

        let results = handle
            .subscriptions()
            .create_monitored_items(session_id, sub_resp.subscription_id, &items)
            .expect("subscription cache create_monitored_items should succeed");

        assert_eq!(results[0].status_code, StatusCode::BadNodeIdUnknown);
        assert_eq!(results[0].monitored_item_id, 0);
        assert_eq!(results[1].status_code, StatusCode::BadAttributeIdInvalid);
        assert_eq!(results[1].monitored_item_id, 0);
        assert_eq!(results[2].status_code, StatusCode::BadUserAccessDenied);
        assert_eq!(results[2].monitored_item_id, 0);
        assert_eq!(results[3].status_code, StatusCode::BadNotReadable);
        assert_eq!(results[3].monitored_item_id, 0);

        assert_eq!(results[4].status_code, StatusCode::Good);
        assert_ne!(results[4].monitored_item_id, 0);
        assert_eq!(results[5].status_code, StatusCode::Good);
        assert_ne!(results[5].monitored_item_id, 0);
        assert_eq!(results[6].status_code, StatusCode::Good);
        assert_ne!(results[6].monitored_item_id, 0);

        // Only the 3 valid Variable nodes should be registered in the subscription (zero leaked items).
        assert_eq!(
            handle
                .subscriptions()
                .get_monitored_item_count(session_id, sub_resp.subscription_id),
            Some(3)
        );
    }

    #[tokio::test]
    async fn write_callback_releases_address_space_lock_and_notifies_from_read_callback() {
        use std::sync::atomic::{AtomicU32, Ordering};
        use opcua_types::{DiagnosticBits, NumericRange, WriteValue};
        use crate::node_manager::WriteNode;

        let pki_dir = std::env::temp_dir().join(format!(
            "async_opcua_simple_nm_write_cb_test_{}",
            std::process::id()
        ));
        let mut builder = ServerBuilder::new_anonymous("simple-nm-write-cb-test")
            .host("127.0.0.1")
            .port(0)
            .pki_dir(pki_dir)
            .create_sample_keypair(false)
            .with_node_manager(simple_node_manager(
                NamespaceMetadata {
                    namespace_uri: "urn:simple-nm-write-cb-test".to_owned(),
                    ..Default::default()
                },
                "simple",
            ));
        builder.limits_mut().subscriptions.min_sampling_interval_ms = 0.0;
        let (_server, handle) = builder.build().expect("test server should build");

        let nm = handle
            .node_managers()
            .get_of_type::<SimpleNodeManager>()
            .expect("simple node manager should exist");
        let ns = handle
            .get_namespace_index("urn:simple-nm-write-cb-test")
            .expect("namespace should be registered");

        let with_read_id = NodeId::new(ns, "with_read_cb");
        let write_only_id = NodeId::new(ns, "write_only_cb");

        {
            let mut address_space = nm.address_space().write();
            let mut with_read = Variable::new(&with_read_id, "with_read", "with_read", 0u32);
            with_read.set_access_level(AccessLevel::CURRENT_READ | AccessLevel::CURRENT_WRITE);
            with_read.set_user_access_level(AccessLevel::CURRENT_READ | AccessLevel::CURRENT_WRITE);
            address_space.insert::<_, NodeId>(with_read, None);

            let mut write_only = Variable::new(&write_only_id, "write_only", "write_only", 0u32);
            write_only.set_access_level(AccessLevel::CURRENT_READ | AccessLevel::CURRENT_WRITE);
            write_only
                .set_user_access_level(AccessLevel::CURRENT_READ | AccessLevel::CURRENT_WRITE);
            address_space.insert::<_, NodeId>(write_only, None);
        }

        let backing = Arc::new(AtomicU32::new(1));
        let read_backing = backing.clone();
        nm.inner()
            .add_read_callback(with_read_id.clone(), move |range, _, _| {
                if !matches!(range, NumericRange::None) {
                    return Err(StatusCode::BadIndexRangeNoData);
                }
                Ok(DataValue::new_now(read_backing.load(Ordering::SeqCst)))
            });

        let write_backing = backing.clone();
        let nm_for_cb = nm.clone();
        nm.inner()
            .add_write_callback(with_read_id.clone(), move |dv, _| {
                // Must be able to acquire address_space write lock inside write_cb without deadlocking.
                let _guard = nm_for_cb.address_space().write();
                if let Some(Variant::UInt32(v)) = dv.value {
                    write_backing.store(v, Ordering::SeqCst);
                    StatusCode::Good
                } else {
                    StatusCode::BadTypeMismatch
                }
            });

        nm.inner()
            .add_write_callback(write_only_id.clone(), |_dv, _| StatusCode::Good);

        let mut session_val = Session::create(
            handle.info(),
            NodeId::new(0, 2u32),
            2,
            60_000,
            65536,
            65536,
            UAString::from("opc.tcp://127.0.0.1:4840/"),
            "http://opcfoundation.org/UA/SecurityPolicy#None".to_owned(),
            IdentityToken::None,
            None,
            ByteString::null(),
            UAString::from("test-session"),
            ApplicationDescription::default(),
            MessageSecurityMode::None,
        );
        session_val.activate(
            1,
            ByteString::null(),
            IdentityToken::None,
            None,
            UserToken("ANONYMOUS".to_owned()),
        );
        let session = Arc::new(RwLock::new(session_val));
        let session_id = session.read().session_id_numeric();
        let ctx = RequestContext {
            current_node_manager_index: 0,
            inner: Arc::new(RequestContextInner {
                session,
                session_id,
                authenticator: handle.info().authenticator.clone(),
                token: UserToken("ANONYMOUS".to_owned()),
                type_tree: handle.info().type_tree.clone(),
                subscriptions: handle.subscriptions().clone(),
                info: handle.info().clone(),
                type_tree_getter: handle.info().type_tree_getter.clone(),
            }),
        };

        let sub_resp = handle
            .subscriptions()
            .create_subscription(
                session_id,
                &CreateSubscriptionRequest {
                    requested_publishing_interval: 100.0,
                    requested_lifetime_count: 30,
                    requested_max_keep_alive_count: 10,
                    publishing_enabled: true,
                    ..Default::default()
                },
                &ctx,
            )
            .expect("subscription creation should succeed");

        let type_tree = ctx.get_type_tree_for_user();
        let mut items = vec![
            CreateMonitoredItem::new(
                MonitoredItemCreateRequest {
                    item_to_monitor: ReadValueId {
                        node_id: with_read_id.clone(),
                        attribute_id: AttributeId::Value as u32,
                        ..Default::default()
                    },
                    monitoring_mode: MonitoringMode::Reporting,
                    requested_parameters: MonitoringParameters {
                        client_handle: 1,
                        sampling_interval: 0.0,
                        queue_size: 10,
                        discard_oldest: true,
                        ..Default::default()
                    },
                },
                1,
                sub_resp.subscription_id,
                handle.info(),
                TimestampsToReturn::Both,
                type_tree.get(),
                None,
            ),
            CreateMonitoredItem::new(
                MonitoredItemCreateRequest {
                    item_to_monitor: ReadValueId {
                        node_id: write_only_id.clone(),
                        attribute_id: AttributeId::Value as u32,
                        ..Default::default()
                    },
                    monitoring_mode: MonitoringMode::Reporting,
                    requested_parameters: MonitoringParameters {
                        client_handle: 2,
                        sampling_interval: 0.0,
                        queue_size: 10,
                        discard_oldest: true,
                        ..Default::default()
                    },
                },
                2,
                sub_resp.subscription_id,
                handle.info(),
                TimestampsToReturn::Both,
                type_tree.get(),
                None,
            ),
        ];
        drop(type_tree);

        let mut item_refs: Vec<&mut CreateMonitoredItem> = items.iter_mut().collect();
        nm.create_monitored_items(&ctx, &mut item_refs)
            .await
            .expect("create_monitored_items should succeed");
        let results = handle
            .subscriptions()
            .create_monitored_items(session_id, sub_resp.subscription_id, &items)
            .expect("subscription cache create_monitored_items should succeed");
        assert_eq!(results[0].status_code, StatusCode::Good);
        assert_eq!(results[1].status_code, StatusCode::Good);

        let mut wn1 = WriteNode::new(
            WriteValue {
                node_id: with_read_id.clone(),
                attribute_id: AttributeId::Value as u32,
                value: DataValue::value_only(7u32),
                ..Default::default()
            },
            DiagnosticBits::empty(),
        );
        let mut wn2 = WriteNode::new(
            WriteValue {
                node_id: write_only_id.clone(),
                attribute_id: AttributeId::Value as u32,
                value: DataValue::value_only(9u32),
                ..Default::default()
            },
            DiagnosticBits::empty(),
        );
        nm.write(&ctx, &mut [&mut wn1, &mut wn2])
            .await
            .expect("write should succeed");
        assert_eq!(wn1.status(), StatusCode::Good);
        assert_eq!(wn2.status(), StatusCode::Good);

        let session_subs = handle
            .subscriptions()
            .get_session_subscriptions(session_id)
            .expect("session subscriptions should exist");
        let subs = session_subs.lock();
        let sub = subs
            .get(sub_resp.subscription_id)
            .expect("subscription should exist");
        // Item 1 must have received the authoritative read_cb value (7), NOT stale static 0.
        let item1 = sub.get(&results[0].monitored_item_id).unwrap();
        assert_eq!(
            item1.last_data_value().and_then(|v| v.value.as_ref()),
            Some(&Variant::UInt32(7))
        );
        assert_eq!(item1.notification_queue_len(), 2);

        // Item 2 has no read_cb, so writing must NOT push a duplicate/stale static notification.
        let item2 = sub.get(&results[1].monitored_item_id).unwrap();
        assert_eq!(item2.notification_queue_len(), 1);
    }

    #[tokio::test]
    async fn create_value_monitored_items_rejects_bad_index_range_and_uses_unfiltered_sampler() {
        use std::sync::atomic::{AtomicU32, Ordering};
        use opcua_types::NumericRange;

        let pki_dir = std::env::temp_dir().join(format!(
            "async_opcua_simple_nm_sampler_test_{}",
            std::process::id()
        ));
        let mut builder = ServerBuilder::new_anonymous("simple-nm-sampler-test")
            .host("127.0.0.1")
            .port(0)
            .pki_dir(pki_dir)
            .create_sample_keypair(false)
            .with_node_manager(simple_node_manager(
                NamespaceMetadata {
                    namespace_uri: "urn:simple-nm-sampler-test".to_owned(),
                    ..Default::default()
                },
                "simple",
            ));
        builder.limits_mut().subscriptions.min_sampling_interval_ms = 0.0;
        let (_server, handle) = builder.build().expect("test server should build");

        let nm = handle
            .node_managers()
            .get_of_type::<SimpleNodeManager>()
            .expect("simple node manager should exist");
        let ns = handle
            .get_namespace_index("urn:simple-nm-sampler-test")
            .expect("namespace should be registered");

        let point_id = NodeId::new(ns, "sampled_point");
        {
            let mut address_space = nm.address_space().write();
            address_space.insert::<_, NodeId>(
                Variable::new(&point_id, "sampled", "sampled", 0u32),
                None,
            );
        }

        let current_val = Arc::new(AtomicU32::new(10));
        let read_val = current_val.clone();
        nm.inner()
            .add_read_callback(point_id.clone(), move |range, timestamps, _| {
                if !matches!(range, NumericRange::None) {
                    return Err(StatusCode::BadIndexRangeNoData);
                }
                let mut dv = DataValue::new_now(read_val.load(Ordering::SeqCst));
                if !matches!(
                    timestamps,
                    TimestampsToReturn::Source | TimestampsToReturn::Both
                ) {
                    dv.source_timestamp = None;
                }
                Ok(dv)
            });

        let mut session_val = Session::create(
            handle.info(),
            NodeId::new(0, 3u32),
            3,
            60_000,
            65536,
            65536,
            UAString::from("opc.tcp://127.0.0.1:4840/"),
            "http://opcfoundation.org/UA/SecurityPolicy#None".to_owned(),
            IdentityToken::None,
            None,
            ByteString::null(),
            UAString::from("test-session"),
            ApplicationDescription::default(),
            MessageSecurityMode::None,
        );
        session_val.activate(
            1,
            ByteString::null(),
            IdentityToken::None,
            None,
            UserToken("ANONYMOUS".to_owned()),
        );
        let session = Arc::new(RwLock::new(session_val));
        let session_id = session.read().session_id_numeric();
        let ctx = RequestContext {
            current_node_manager_index: 0,
            inner: Arc::new(RequestContextInner {
                session,
                session_id,
                authenticator: handle.info().authenticator.clone(),
                token: UserToken("ANONYMOUS".to_owned()),
                type_tree: handle.info().type_tree.clone(),
                subscriptions: handle.subscriptions().clone(),
                info: handle.info().clone(),
                type_tree_getter: handle.info().type_tree_getter.clone(),
            }),
        };

        let sub_resp = handle
            .subscriptions()
            .create_subscription(
                session_id,
                &CreateSubscriptionRequest {
                    requested_publishing_interval: 100.0,
                    requested_lifetime_count: 30,
                    requested_max_keep_alive_count: 10,
                    publishing_enabled: true,
                    ..Default::default()
                },
                &ctx,
            )
            .expect("subscription creation should succeed");

        let type_tree = ctx.get_type_tree_for_user();
        let mut items = vec![
            // Invalid index range must be rejected and not poison the shared sampler.
            CreateMonitoredItem::new(
                MonitoredItemCreateRequest {
                    item_to_monitor: ReadValueId {
                        node_id: point_id.clone(),
                        attribute_id: AttributeId::Value as u32,
                        index_range: NumericRange::Index(0),
                        ..Default::default()
                    },
                    monitoring_mode: MonitoringMode::Reporting,
                    requested_parameters: MonitoringParameters {
                        client_handle: 1,
                        sampling_interval: 0.0,
                        queue_size: 4,
                        discard_oldest: true,
                        ..Default::default()
                    },
                },
                1,
                sub_resp.subscription_id,
                handle.info(),
                TimestampsToReturn::Both,
                type_tree.get(),
                None,
            ),
            // First valid subscriber requests Server timestamps only.
            CreateMonitoredItem::new(
                MonitoredItemCreateRequest {
                    item_to_monitor: ReadValueId {
                        node_id: point_id.clone(),
                        attribute_id: AttributeId::Value as u32,
                        ..Default::default()
                    },
                    monitoring_mode: MonitoringMode::Reporting,
                    requested_parameters: MonitoringParameters {
                        client_handle: 2,
                        sampling_interval: 0.0,
                        queue_size: 4,
                        discard_oldest: true,
                        ..Default::default()
                    },
                },
                2,
                sub_resp.subscription_id,
                handle.info(),
                TimestampsToReturn::Server,
                type_tree.get(),
                None,
            ),
            // Second valid subscriber requests Both timestamps.
            CreateMonitoredItem::new(
                MonitoredItemCreateRequest {
                    item_to_monitor: ReadValueId {
                        node_id: point_id.clone(),
                        attribute_id: AttributeId::Value as u32,
                        ..Default::default()
                    },
                    monitoring_mode: MonitoringMode::Reporting,
                    requested_parameters: MonitoringParameters {
                        client_handle: 3,
                        sampling_interval: 0.0,
                        queue_size: 4,
                        discard_oldest: true,
                        ..Default::default()
                    },
                },
                3,
                sub_resp.subscription_id,
                handle.info(),
                TimestampsToReturn::Both,
                type_tree.get(),
                None,
            ),
        ];
        drop(type_tree);

        let mut item_refs: Vec<&mut CreateMonitoredItem> = items.iter_mut().collect();
        nm.create_monitored_items(&ctx, &mut item_refs)
            .await
            .expect("create_monitored_items should succeed");
        let results = handle
            .subscriptions()
            .create_monitored_items(session_id, sub_resp.subscription_id, &items)
            .expect("subscription cache create_monitored_items should succeed");
        assert_eq!(results[0].status_code, StatusCode::BadIndexRangeNoData);
        assert_eq!(results[0].monitored_item_id, 0);
        assert_eq!(results[1].status_code, StatusCode::Good);
        assert_eq!(results[2].status_code, StatusCode::Good);

        current_val.store(20, Ordering::SeqCst);
        nm.inner().samplers.sample_now(handle.subscriptions());

        let session_subs = handle
            .subscriptions()
            .get_session_subscriptions(session_id)
            .expect("session subscriptions should exist");
        let subs = session_subs.lock();
        let sub = subs
            .get(sub_resp.subscription_id)
            .expect("subscription should exist");
        let item_both = sub.get(&results[2].monitored_item_id).unwrap();
        let last = item_both.last_data_value().expect("sampled value expected");
        assert_eq!(last.value, Some(Variant::UInt32(20)));
        assert_eq!(last.status(), StatusCode::Good);
        assert!(
            last.source_timestamp.is_some(),
            "first subscriber requesting Server timestamps must not strip source_timestamp from Both subscribers"
        );
    }
}
