use std::{
    collections::HashMap,
    sync::{
        atomic::{AtomicU32, Ordering},
        Arc,
    },
    time::{Duration, Instant},
};

use opcua_core::{comms::secure_channel::SecureChannel, trace_read_lock, trace_write_lock};
use opcua_crypto::{random, CertificateStore, SecurityPolicy};
use parking_lot::RwLock;
use tokio::sync::Notify;
use tracing::{error, info};

use crate::{identity_token::IdentityToken, info::ServerInfo};
use opcua_types::{
    ActivateSessionRequest, ActivateSessionResponse, CloseSessionRequest, CloseSessionResponse,
    CreateSessionRequest, CreateSessionResponse, Error, NodeId, ResponseHeader, SignatureData,
    StatusCode,
};

use super::{instance::Session, message_handler::MessageHandler};

static NEXT_SESSION_ID: AtomicU32 = AtomicU32::new(1);

pub(super) fn next_session_id() -> (NodeId, u32) {
    // Session id will be a string identifier
    let session_id = NEXT_SESSION_ID.fetch_add(1, Ordering::Relaxed);
    (NodeId::new(1, session_id), session_id)
}

fn revise_session_timeout_ms(requested_session_timeout: f64, max_session_timeout_ms: u64) -> u64 {
    if !requested_session_timeout.is_finite() || requested_session_timeout <= 0.0 {
        return max_session_timeout_ms;
    }
    let requested_ms = requested_session_timeout.floor() as u64;
    if requested_ms == 0 {
        max_session_timeout_ms
    } else {
        max_session_timeout_ms.min(requested_ms)
    }
}

/// Manages all sessions on the server.
pub struct SessionManager {
    sessions: HashMap<NodeId, Arc<RwLock<Session>>>,
    info: Arc<ServerInfo>,
    notify: Arc<Notify>,
}

impl SessionManager {
    pub(crate) fn new(info: Arc<ServerInfo>, notify: Arc<Notify>) -> Self {
        Self {
            sessions: Default::default(),
            info,
            notify,
        }
    }

    /// Get a session by its authentication token.
    pub fn find_by_token(&self, authentication_token: &NodeId) -> Option<Arc<RwLock<Session>>> {
        Self::find_by_token_int(&self.sessions, authentication_token)
    }

    fn find_by_token_int(
        sessions: &HashMap<NodeId, Arc<RwLock<Session>>>,
        authentication_token: &NodeId,
    ) -> Option<Arc<RwLock<Session>>> {
        sessions
            .iter()
            .find(|(_, s)| &s.read().authentication_token == authentication_token)
            .map(|p| p.1.clone())
    }

    pub(crate) fn create_session(
        &mut self,
        channel: &mut SecureChannel,
        certificate_store: &RwLock<CertificateStore>,
        request: &CreateSessionRequest,
    ) -> Result<CreateSessionResponse, StatusCode> {
        if self.sessions.len() >= self.info.config.limits.max_sessions {
            return Err(StatusCode::BadTooManySessions);
        }

        // TODO: Auditing and diagnostics.
        let endpoints = self
            .info
            .new_endpoint_descriptions(request.endpoint_url.as_ref());
        // TODO request.endpoint_url should match hostname of server application certificate
        // Find matching end points for this url
        if request.endpoint_url.is_empty() {
            error!("Create session was passed an null endpoint url");
            return Err(StatusCode::BadTcpEndpointUrlInvalid);
        }

        let Some(endpoints) = endpoints else {
            return Err(StatusCode::BadTcpEndpointUrlInvalid);
        };

        let security_policy = channel.security_policy();

        if !matches!(security_policy, SecurityPolicy::None)
            && request.client_nonce.len() < self.info.config.session_nonce_length
        {
            error!("Create session was passed a client nonce that is too short, expected at least {} bytes, got {}",
                self.info.config.session_nonce_length, request.client_nonce.len()
            );
            return Err(StatusCode::BadNonceInvalid);
        }

        let client_certificate = if security_policy != SecurityPolicy::None {
            let cert = opcua_crypto::X509::from_byte_string(&request.client_certificate)?;
            let store = trace_read_lock!(certificate_store);
            store.validate_or_reject_application_instance_cert(
                &cert,
                security_policy,
                None,
                None,
            )?;
            Some(cert)
        } else {
            None
        };

        let session_timeout = revise_session_timeout_ms(
            request.requested_session_timeout,
            self.info.config.max_session_timeout_ms,
        );
        let max_request_message_size = self.info.config.limits.max_message_size as u32;

        let server_signature = if let Some(ref pkey) = self.info.server_pkey {
            opcua_crypto::create_signature_data(
                pkey,
                security_policy,
                &request.client_certificate,
                &request.client_nonce,
            )
            .unwrap_or_else(|err| {
                error!(
                    "Cannot create signature data from private key, check log and error {:?}",
                    err
                );
                SignatureData::null()
            })
        } else {
            SignatureData::null()
        };

        let authentication_token = NodeId::new(0, random::byte_string(32));
        let server_nonce = random::byte_string(self.info.config.session_nonce_length);
        let server_certificate = self.info.server_certificate_as_byte_string();
        let server_endpoints = Some(endpoints);

        let session = Session::create(
            &self.info,
            authentication_token.clone(),
            channel.secure_channel_id(),
            session_timeout,
            max_request_message_size,
            request.max_response_message_size,
            request.endpoint_url.clone(),
            security_policy.to_uri().to_string(),
            IdentityToken::None,
            client_certificate,
            server_nonce.clone(),
            request.session_name.clone(),
            request.client_description.clone(),
            channel.security_mode(),
        );
        info!("Created new session with ID {}", session.session_id());

        let session_id = session.session_id().clone();
        self.sessions
            .insert(session_id.clone(), Arc::new(RwLock::new(session)));

        // Increment metrics.
        self.info
            .diagnostics
            .set_current_session_count(self.sessions.len() as u32);
        self.info.diagnostics.inc_session_count();

        self.notify.notify_one();

        Ok(CreateSessionResponse {
            response_header: ResponseHeader::new_good(&request.request_header),
            session_id,
            authentication_token,
            revised_session_timeout: session_timeout as f64,
            server_nonce,
            server_certificate,
            server_endpoints,
            server_software_certificates: None,
            server_signature,
            max_request_message_size,
        })
    }

    fn verify_client_signature(
        security_policy: SecurityPolicy,
        info: &ServerInfo,
        session: &Session,
        client_signature: &SignatureData,
    ) -> Result<(), Error> {
        if let Some(client_certificate) = session.client_certificate() {
            if let Some(ref server_certificate) = info.server_certificate {
                opcua_crypto::verify_signature_data(
                    client_signature,
                    security_policy,
                    client_certificate,
                    server_certificate,
                    session.session_nonce().as_ref(),
                )?;
                Ok(())
            } else {
                Err(Error::new(
                    StatusCode::BadUnexpectedError,
                    "Client signature verification failed, server has no server certificate",
                ))
            }
        } else {
            Err(Error::new(
                StatusCode::BadUnexpectedError,
                "Client signature verification failed, session has no client certificate",
            ))
        }
    }

    pub(crate) fn expire_session(&mut self, id: &NodeId) {
        let Some(session) = self.sessions.remove(id) else {
            return;
        };
        self.info
            .diagnostics
            .set_current_session_count(self.sessions.len() as u32);
        self.info.diagnostics.inc_session_timeout_count();

        info!("Session {id} has expired, removing it from the session map. Subscriptions will remain until they individually expire");

        let mut session = trace_write_lock!(session);
        session.close();
    }

    pub(crate) fn check_session_expiry(&self) -> (Instant, Vec<NodeId>) {
        let now = Instant::now();
        let mut expired = Vec::new();
        let mut expiry = now + Duration::from_millis(self.info.config.max_session_timeout_ms);
        for (id, session) in &self.sessions {
            let deadline = session.read().deadline();
            if deadline < now {
                expired.push(id.clone());
            } else if deadline < expiry {
                expiry = deadline;
            }
        }

        (expiry, expired)
    }
}

// This is a non-self method to avoid holding the manager
// across an await point.
pub(crate) async fn close_session(
    mgr_lck: &RwLock<SessionManager>,
    channel: &mut SecureChannel,
    handler: &mut MessageHandler,
    request: &CloseSessionRequest,
) -> Result<CloseSessionResponse, StatusCode> {
    let (session, id, token) = {
        let mut mgr = trace_write_lock!(mgr_lck);
        let Some(session) = mgr.find_by_token(&request.request_header.authentication_token) else {
            return Err(StatusCode::BadSessionIdInvalid);
        };
        let (id, token, session_id) = {
            let session = trace_read_lock!(session);
            let id = session.session_id_numeric();
            let token = session.user_token().cloned();

            let secure_channel_id = channel.secure_channel_id();
            if !session.is_activated() && session.secure_channel_id() != secure_channel_id {
                error!("close_session rejected, secure channel id {} for inactive session does not match one used to create session, {}", secure_channel_id, session.secure_channel_id());
                return Err(StatusCode::BadSecureChannelIdInvalid);
            }
            let session_id = session.session_id().clone();
            (id, token, session_id)
        };

        info!("Closed session with ID {}", session_id);
        let session = mgr.sessions.remove(&session_id).unwrap();
        {
            let mut session_lck = trace_write_lock!(session);
            session_lck.close();
        }
        mgr.info
            .diagnostics
            .set_current_session_count(mgr.sessions.len() as u32);
        (session, id, token)
    };

    if request.delete_subscriptions {
        if let Some(token) = token {
            handler
                .delete_session_subscriptions(id, session, token)
                .await;
        }
        // The token might be None if the session was never activated. No need to delete subscriptions in that case.
    }

    Ok(CloseSessionResponse {
        response_header: ResponseHeader::new_good(&request.request_header),
    })
}

pub(crate) async fn activate_session(
    mgr_lck: &RwLock<SessionManager>,
    channel: &mut SecureChannel,
    request: &ActivateSessionRequest,
    handler: &mut MessageHandler,
) -> Result<ActivateSessionResponse, StatusCode> {
    let security_policy = channel.security_policy();
    let security_mode = channel.security_mode();
    let secure_channel_id = channel.secure_channel_id();
    let server_nonce = security_policy.random_nonce();
    let (endpoint_url, session_nonce, session_lck, info) = {
        let mgr = trace_read_lock!(mgr_lck);
        let Some(session_lck) = mgr.find_by_token(&request.request_header.authentication_token)
        else {
            return Err(StatusCode::BadSessionIdInvalid);
        };

        let (endpoint_url, session_nonce) = {
            let session = trace_read_lock!(session_lck);
            if session.is_closed() {
                return Err(StatusCode::BadSessionClosed);
            }
            session.validate_timed_out()?;

            let endpoint_url = session.endpoint_url().to_string();

            if !mgr
                .info
                .endpoint_exists(&endpoint_url, security_policy, security_mode)
            {
                error!("activate_session, Endpoint dues not exist for requested url & mode {}, {:?} / {:?}",
                endpoint_url, security_policy, security_mode);
                return Err(StatusCode::BadTcpEndpointUrlInvalid);
            }

            if security_policy != SecurityPolicy::None {
                SessionManager::verify_client_signature(
                    security_policy,
                    &mgr.info,
                    &session,
                    &request.client_signature,
                )?;
            }
            (endpoint_url, session.session_nonce().clone())
        };
        (endpoint_url, session_nonce, session_lck, mgr.info.clone())
    };

    let user_token = info
        .authenticate_endpoint(
            request,
            &endpoint_url,
            security_policy,
            security_mode,
            request.user_identity_token.clone(),
            &session_nonce,
        )
        .await?;

    let (server_nonce, session_id) = {
        let mut session = trace_write_lock!(session_lck);

        if session.is_closed() {
            return Err(StatusCode::BadSessionClosed);
        }
        session.validate_timed_out()?;

        if !session.is_activated() && session.secure_channel_id() != secure_channel_id {
            error!("activate session, rejected secure channel id {} for inactive session does not match one used to create session, {}", secure_channel_id, session.secure_channel_id());
            return Err(StatusCode::BadSecureChannelIdInvalid);
        } else {
            // TODO additional secure channel validation here for client certificate and user identity
            //  token
        }

        // TODO: If the user identity changed here, we need to re-check permissions for any created monitored items.
        // It may be possible to just create a "fake" UserAccessLevel for each monitored item and pass it to the auth manager.
        // The standard also mentions that a server may need to
        // "Tear down connections to an underlying system and re-establish them using the new credentials". We need some way to
        // handle this eventuality, perhaps a dedicated node-manager endpoint that can be called here.
        session.activate(
            secure_channel_id,
            server_nonce,
            IdentityToken::new(request.user_identity_token.clone()),
            request.locale_ids.clone(),
            user_token.clone(),
        );
        (
            session.session_nonce().clone(),
            session.session_id_numeric(),
        )
    };

    let namespaces = handler.get_namespaces_for_user(session_lck.clone(), session_id, user_token);
    {
        channel.set_namespaces(namespaces);
    }

    // TODO: Audit

    Ok(ActivateSessionResponse {
        response_header: ResponseHeader::new_good(&request.request_header),
        server_nonce,
        results: None,
        diagnostic_infos: None,
    })
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;

    use async_trait::async_trait;
    use opcua_core::{
        comms::secure_channel::{Role, SecureChannel},
        sync::RwLock,
    };
    use opcua_crypto::CertificateStore;
    use opcua_types::{
        ActivateSessionRequest, AnonymousIdentityToken, CreateSessionRequest, Error,
        ExtensionObject, NodeId, RequestHeader, StatusCode, UAString, UserTokenPolicy,
        UserTokenType,
    };
    use tokio::sync::Notify;

    use crate::{
        authenticator::AuthManager, diagnostics::NamespaceMetadata,
        identity_token::POLICY_ID_ANONYMOUS, node_manager::memory::simple_node_manager,
        session::message_handler::MessageHandler, ServerBuilder, ServerEndpoint,
    };

    use super::{activate_session, revise_session_timeout_ms, SessionManager};

    #[test]
    fn revise_session_timeout_normalizes_non_positive_and_non_finite() {
        assert_eq!(revise_session_timeout_ms(0.0, 60_000), 60_000);
        assert_eq!(revise_session_timeout_ms(-100.0, 60_000), 60_000);
        assert_eq!(revise_session_timeout_ms(f64::NAN, 60_000), 60_000);
        assert_eq!(revise_session_timeout_ms(f64::INFINITY, 60_000), 60_000);
        assert_eq!(revise_session_timeout_ms(f64::NEG_INFINITY, 60_000), 60_000);
        assert_eq!(revise_session_timeout_ms(0.5, 60_000), 60_000);
        assert_eq!(revise_session_timeout_ms(1_500.9, 60_000), 1_500);
        assert_eq!(revise_session_timeout_ms(120_000.0, 60_000), 60_000);
    }

    #[tokio::test]
    async fn create_session_revised_timeout_matches_session_timeout_for_zero_and_nan() {
        let pki_dir = std::env::temp_dir().join(format!(
            "async_opcua_session_mgr_timeout_test_{}",
            std::process::id()
        ));
        let (_server, handle) = ServerBuilder::new_anonymous("session-mgr-timeout-test")
            .host("127.0.0.1")
            .port(0)
            .pki_dir(&pki_dir)
            .create_sample_keypair(false)
            .with_node_manager(simple_node_manager(
                NamespaceMetadata {
                    namespace_uri: "urn:session-mgr-timeout-test".to_owned(),
                    ..Default::default()
                },
                "simple",
            ))
            .build()
            .expect("test server should build");

        let cert_store = Arc::new(RwLock::new(CertificateStore::new(&pki_dir)));
        let mut channel = SecureChannel::new(
            cert_store.clone(),
            Role::Server,
            Arc::new(RwLock::new(handle.info().initial_encoding_context())),
        );
        let mut mgr = SessionManager::new(handle.info().clone(), Arc::new(Notify::new()));
        let expected_max = handle.info().config.max_session_timeout_ms as f64;

        for bad_timeout in [0.0, -50.0, f64::NAN] {
            let req = CreateSessionRequest {
                endpoint_url: handle.info().base_endpoint().into(),
                requested_session_timeout: bad_timeout,
                ..Default::default()
            };
            let resp = mgr
                .create_session(&mut channel, &cert_store, &req)
                .expect("create_session should normalize invalid timeout");
            assert_eq!(resp.revised_session_timeout, expected_max);
        }
    }

    struct ClosingDuringAuth {
        session_mgr: RwLock<Option<(Arc<RwLock<SessionManager>>, NodeId)>>,
    }

    #[async_trait]
    impl AuthManager for ClosingDuringAuth {
        async fn authenticate_anonymous_token(
            &self,
            _endpoint: &ServerEndpoint,
        ) -> Result<(), Error> {
            // Simulate concurrent session expiry/closure while authentication is in flight.
            if let Some((mgr, id)) = self.session_mgr.read().clone() {
                mgr.write().expire_session(&id);
            }
            Ok(())
        }

        fn user_token_policies(&self, _endpoint: &ServerEndpoint) -> Vec<UserTokenPolicy> {
            vec![UserTokenPolicy {
                policy_id: UAString::from(POLICY_ID_ANONYMOUS),
                token_type: UserTokenType::Anonymous,
                issued_token_type: UAString::null(),
                issuer_endpoint_url: UAString::null(),
                security_policy_uri: UAString::null(),
            }]
        }
    }

    #[tokio::test]
    async fn activate_session_rejects_session_closed_during_authentication() {
        let pki_dir = std::env::temp_dir().join(format!(
            "async_opcua_session_activate_race_test_{}",
            std::process::id()
        ));
        let auth = Arc::new(ClosingDuringAuth {
            session_mgr: RwLock::new(None),
        });
        let (_server, handle) = ServerBuilder::new_anonymous("session-activate-race-test")
            .host("127.0.0.1")
            .port(0)
            .pki_dir(&pki_dir)
            .create_sample_keypair(false)
            .with_authenticator(auth.clone())
            .with_node_manager(simple_node_manager(
                NamespaceMetadata {
                    namespace_uri: "urn:session-activate-race-test".to_owned(),
                    ..Default::default()
                },
                "simple",
            ))
            .build()
            .expect("test server should build");

        let cert_store = Arc::new(RwLock::new(CertificateStore::new(&pki_dir)));
        let mut channel = SecureChannel::new(
            cert_store.clone(),
            Role::Server,
            Arc::new(RwLock::new(handle.info().initial_encoding_context())),
        );
        channel.set_secure_channel_id(42);
        let mgr = Arc::new(RwLock::new(SessionManager::new(
            handle.info().clone(),
            Arc::new(Notify::new()),
        )));

        let create_req = CreateSessionRequest {
            endpoint_url: handle.info().base_endpoint().into(),
            requested_session_timeout: 5_000.0,
            ..Default::default()
        };
        let created = mgr
            .write()
            .create_session(&mut channel, &cert_store, &create_req)
            .expect("session creation should succeed");
        let session_arc = mgr
            .read()
            .find_by_token(&created.authentication_token)
            .expect("session must exist");

        *auth.session_mgr.write() = Some((mgr.clone(), created.session_id.clone()));

        let mut handler = MessageHandler::new(
            handle.info().clone(),
            handle.node_managers().clone(),
            handle.subscriptions().clone(),
        );
        let activate_req = ActivateSessionRequest {
            request_header: RequestHeader {
                authentication_token: created.authentication_token,
                ..Default::default()
            },
            user_identity_token: ExtensionObject::from_message(AnonymousIdentityToken {
                policy_id: POLICY_ID_ANONYMOUS.into(),
            }),
            ..Default::default()
        };

        let result = activate_session(&mgr, &mut channel, &activate_req, &mut handler).await;
        assert_eq!(result, Err(StatusCode::BadSessionClosed));
        assert!(session_arc.read().is_closed());
        assert!(!session_arc.read().is_activated());
    }
}
