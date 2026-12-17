# RcdManager awcullen/opcua fork

This directory is a source copy of `github.com/awcullen/opcua` version
`v1.4.0`. The upstream MIT license is retained in `LICENSE`. The manager module
selects this copy with a Go module `replace` directive so production builds do
not silently move to a different server implementation.

## Local server patches

- `EndpointProfile` / `WithEndpointProfiles` advertise and accept only the
  configured security-policy, message-mode, and identity-token combinations.
  Unlisted secure-channel policy/mode pairs are rejected.
- `WithListenAddress` keeps the local TCP bind address independent from the
  advertised OPC UA EndpointURL.
- `SessionEvent`, `SessionSnapshot`, and `WithSessionEventHandler` expose
  Created, Activated, Attached, Detached, and Closed events. Close events carry
  client, timeout, or server-shutdown reasons. Snapshots include the peer remote
  address and do not expose mutable `Session` objects.
- Session identity reads use `Session.UserIdentity()` under the session lock.
- `WithSessionScopedWriteHandlers` lets a successful custom write handler
  perform session-local routing without replacing a variable's global backing
  value.
- `DataChangeMonitoredItem.ForceSample` and
  `Server.ForceResampleSessionNodes` enqueue a fresh sample only for matching
  `(session, node)` monitored items after a route switch. Disabled items clear
  stale queues and return without growing `prequeue`.
- `Server.Sessions` returns immutable lifecycle snapshots. Endpoint caching is
  synchronized and returns defensive slice copies.
- `Subscription.ItemCount` returns the monitored-item count in O(1) without allocating a slice.
- Secure-channel hardening & lifecycle fixes:
  - Malformed `OPN`/`MSG`/`CLO` frame bounds, padding, signature, and non-RSA
    certificate type-assertion validation without panics, plus top-level panic
    recovery in `Server.handleConnection`.
  - `OpenSecureChannel` renewal validation enforces channel ID, security policy,
    security mode, and client certificate immutability; symmetric token ID and
    sending key rotation are updated atomically under `sendingSemaphore` while
    `tokenExpiration` is synchronized with `ch.Lock()`.
  - Transport error preservation during `Open()` and `readRequest()`,
    post-`Open()` deadline refresh to `pendingTokenExpiration`, shutdown
    cancellation active before `Open()`, and `errors.As`-based disconnect
    classification (`classifySecureChannelEnd`, `io.ErrUnexpectedEOF`,
    `ServerStateShutdown`).
  - Session-ownership enforcement (`sub.belongsToSession`) across all
    subscription and monitored-item service handlers (`CreateMonitoredItems`,
    `SetMonitoringMode`, `SetTriggering`, `DeleteMonitoredItems`, `Publish`
    ACKs, and `Republish`).
  - Non-blocking `session.stateChanges` enqueue on subscription expiry,
    automatic subscription cleanup on session timeout and close, atomic
    `SessionManager.DetachChannel` clearing `SecureChannelID` to `0` while
    preserving `OldChannelID`, and hardened `UserNameIdentityToken` decryption
    using `priv.Size()`, 1024-byte password support, constant-time
    `SessionNonce` anti-replay verification, and safe `errors.As` handling of
    authenticator errors.
- Decoder, concurrency, session, and transport DoS hardening:
  - `ua.BinaryDecoder`: enforces conservative default limits for strings
    (1 MiB), byte strings (16 MiB), arrays (1M elements), and nesting depth
    (64) across `Variant`, `DataValue`, `ExtensionObject`, and `DiagnosticInfo`;
    checks length against known remaining reader bytes before allocating;
    allocates `DiagnosticInfo` pointer fields before decoding; validates
    multi-dimensional `Variant` matrix dimensions with overflow-safe bounds
    checks.
  - `BrowseNext` rejects any `ContinuationPoint` whose length is not 4 bytes
    without panicking, and all `WorkerPool().Submit` service closures use
    `defer wg.Done()` plus panic recovery returning `BadInternalError`.
  - `Subscription.publish`, `republish`, and `handleLatePublishRequest` perform
    socket writes (`ch.Write`) and `removePublishRequest` without holding
    `Subscription` locks; `handleLatePublishRequest` preserves validated ACK
    status codes; `serverSecureChannel` uses `SetReadDeadline` for idle/token
    expiry and bounded `SetWriteDeadline` (10s / 3s on `Abort`) on writes;
    `Server.Close` closes active listeners before shutting down sessions.
  - Monitored item `Poll`, `ForceSample`, `ResendData`, and triggering
    notifications (`enqueue` -> `SetTriggered`) run lock-free outside item and
    subscription locks; `SetTriggering` rejects self-triggering, deduplicates
    additions, and enforces `MaxMonitoredItemsPerCall` alongside
    `SetPublishingMode` and `DeleteSubscriptions`; NTP clock jumps in
    `DataChangeMonitoredItem` are clamped so sampling loops never spin.
  - Unactivated sessions are capped to a 30s timeout and evicted (oldest first)
    when `MaxSessionCount` is full; `CreateSession` binds `ClientCertificate`
    to `ch.RemoteCertificate()` and sanitizes `NaN`/`Inf` timeouts;
    `ActivateSession` blocks security-policy and security-mode downgrades,
    enforces bound client certificate + RSA signature verification on secured
    sessions, and records activation state.
  - `MessageTypeOpenFinal` rejects disallowed security policies before
    touching `localPrivateKey` (blocking disabled `Basic128Rsa15` padding
    oracles); `Open` updates `tokenExpiration`; symmetric key/token rotation
    commits only after HMAC verification; chunk types cannot mix `MSG` with
    `OPN`/`CLO`; `read()` handles `(n > 0, io.EOF)` and `(0, nil)` cleanly;
    `Server` caps concurrent TCP secure channels (`max(MaxSessionCount*4, 64)`);
    `Scheduler` quantizes sampling intervals into discrete buckets and stops
    empty `PollGroup` tickers; `TranslateBrowsePathsToNodeIds` enforces a max
    path depth of 32; `clientSecureChannel.Close` treats `BadSecureChannelClosed`
    after sending `CLO` as a clean close.
- Round-2 P0 & concurrency/protocol hardening:
  - `ua.BinaryDecoder`: rejects zero-element 2D/3D matrices with non-zero outer
    dimensions (preventing slice-header OOM amplification), supports 1D
    `ArrayDimensions`, bounds known-struct `ReadExtensionObject` decoding with
    `io.LimitReader` (sharing limits and recursion depth and draining exact
    `bodyLen` bytes), replaces `getSliceDecoder`'s unsafe `Pointer()` write with
    GC-safe `reflect.NewAt(...).Elem().Set(...)` + `unsafe.Add`, and removes the
    unused `split` helper.
  - `EventMonitoredItem`: skips `OnEvent` when `MonitoringModeDisabled`;
    guards `whereClause` against negative/OOB indices, operand underflow,
    cyclic/over-depth `ElementOperand` graphs (max depth 32), and uncomparable
    slice `Variant` panics (`reflect.DeepEqual`); validates `EventFilter` in
    `CreateMonitoredItems`/`ModifyMonitoredItems` (`BadEventFilterInvalid`).
  - X.509 & identity tokens: `handleActivateSession` rejects `None`/unrecognized
    X.509 policies (`BadSecurityPolicyRejected`) instead of bypassing signature
    verification, upgrades configured `None`-endpoint X.509 policies to
    `Basic256Sha256`, and matches `IssuedIdentityToken` against
    `UserTokenTypeIssuedToken`.
  - Session & monitored-item concurrency: snapshots `CreateSession` response
    fields before `SessionManager.Add`, enforces a 5s unactivated eviction grace
    period, commits `ActivateSession` atomically via `Session.activate` (failing
    with `BadSessionIDInvalid` without inverted events if deleted), tracks
    `DataChangeMonitoredItem.sampleGen` to discard stale concurrent `Poll`/
    `sampleInitial` reads across `ForceSample`/`Modify`/`SetMonitoringMode`,
    persists `Overflow` bits back into the deque via `Set`, re-anchors NTP
    wall-clock jumps (`Round(0)`), and bounds `prequeue`.
  - Subscription & channel lifecycle: `Subscription.publish` re-queues unused
    `PublishRequest`s when disabled/empty and keepalive is not due;
    `handleLatePublishRequest` skips `retransmissionQueue` and sequence advance
    when `NotificationData` is empty; sequence wrap skips `0`;
    `serverSecureChannel.Abort` serializes under `sendingSemaphore`;
    `Server.Serve(ln net.Listener)` accepts caller-provided bound listeners.
- Round-3 P1/P2 internal & protocol fixes:
  - `Scheduler`/`PollGroup`: lazily starts poll goroutines on first subscriber
    (avoiding leaks on unused `GetPollGroup`) and transparently re-acquires a
    live bucket on `PollGroup.Subscribe` TOCTOU after stop.
  - `DataChangeMonitoredItem.equalDeadbandAbsolute`: recurses on element
    `Interface()` values for slices/arrays, fixes unsigned subtraction underflow
    and signed `int64` subtraction overflow via `uint64` magnitude diff.
  - `NamespaceManager`: fixes `GetSubTypes` infinite loop (`ref.TargetID` +
    `visited`), synchronizes `GetChildren` with `visited` cycle guard, honors
    `deleteChildren == false` in `DeleteNodes`/`DeleteNode`, bounds
    `FindVariantType`/`OnEvent` traversal depth & cycles, and clones exported
    slices (`NamespaceUris`, `Server.ServerUris`, `Server.RolePermissions`).
  - `RulesBasedRolesProvider.GetRoles`: continues to next rule on application/
    endpoint mismatch instead of aborting the loop and deduplicates roles.
  - `ua.ValidateCertificate` helpers: skips subdirectories and individual
    unreadable/malformed cert/CRL files, evaluates all valid CRLs per issuer
    without early `break`, and treats zero `NextUpdate` as non-expired.
  - `clientSecureChannel`: guarantees `conn.Close()` on `Close()` errors, uses
    `atomic.Bool` for `closing`, synchronizes `channelID`/`tokenID`/`tokenRenewalTime`
    under `tokenLock`, aligns `Read` bounds with server (`>= 8`, `len(p)`), and
    uses comma-ok RSA public-key assertion.
  - `ua.BinaryEncoder`: preserves `NamespaceURI`/`ServerIndex` flags for nil
    `ExpandedNodeID`, guards nil `EncodingContext` in `WriteExtensionObject`,
    and validates rectangular 2D/3D matrix dimensions before writing.
  - `Server` service/session/node hardening: `handlePublish` checks per-session
    subscriptions (`sm.GetBySession`), `writeRange` uses comma-ok type
    assertions (`BadTypeMismatch`), `removePublishRequest` checks server-side
    `receivedAt` and treats `TimeoutHint == 0` as no timeout, `VariableNode`
    guards `historian == nil` and exposes locked handler getters alongside
    `MethodNode.CallMethodHandler`, `serverSecureChannel` guards empty
    `DiscoveryURLs` and enforces >= 32-byte `ClientNonce` on secured channels,
    and `Server.New`/`Serve`/`Close` avoid goroutine/listener leaks on error.

The focused regression suite is `server/fork_extensions_test.go`. When
upgrading the base version, port these named APIs and tests first, then run both
the fork's `go test ./server` and the manager's real gopcua loopback tests before
changing the replace target.
