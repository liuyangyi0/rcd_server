package server

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"math/big"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awcullen/opcua/ua"
	"github.com/gammazero/workerpool"
)

func TestSubscriptionRevisesFastPublishingIntervalTo50Milliseconds(t *testing.T) {
	srv := newForkUnitServer()
	session := newForkSession(srv, "fast-publishing")
	subscription := NewSubscription(srv.subscriptionManager, session, 1, 20, 10, 0, true, 0)
	t.Cleanup(subscription.Delete)

	revised, _, _ := subscription.responseSettings()
	if revised != 50 {
		t.Fatalf("revised publishing interval = %v ms, want 50 ms", revised)
	}
}

func TestDiagnosticsSnapshotsSupportConcurrentRequestUpdates(t *testing.T) {
	srv := newForkUnitServer()
	srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
	session := newForkSession(srv, "diagnostics")
	session.SetLocaleIDs([]string{"en-US", "zh-CN"})
	srv.sessionManager.addDiagnosticsNode(session)
	diagnosticsObject, ok := srv.namespaceManager.FindNode(session.SessionId())
	if !ok {
		t.Fatal("session diagnostics object was not created")
	}
	diagnosticsNode, ok := srv.namespaceManager.FindComponent(diagnosticsObject, ua.NewQualifiedName(0, "SessionDiagnostics"))
	if !ok {
		t.Fatal("session diagnostics variable was not created")
	}
	diagnosticsRead := ua.ReadValueID{NodeID: diagnosticsNode.NodeID(), AttributeID: ua.AttributeIDValue}

	stopReaders := make(chan struct{})
	var readers sync.WaitGroup
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					summary := srv.serverDiagnosticsSnapshot()
					_ = summary.RejectedRequestsCount
					value := srv.readValue(session, diagnosticsRead)
					diagnostics, ok := value.Value.(ua.SessionDiagnosticsDataType)
					if !ok || value.StatusCode.IsBad() {
						t.Errorf("session diagnostics read = %#v", value)
						return
					}
					if len(diagnostics.LocaleIDs) != 2 {
						t.Errorf("locale IDs length = %d, want 2", len(diagnostics.LocaleIDs))
						return
					}
					_ = diagnostics.ReadCount
					_ = diagnostics.WriteCount
					_ = diagnostics.CallCount
				}
			}
		}()
	}

	const writers = 16
	const increments = 2_000
	var updates sync.WaitGroup
	for i := 0; i < writers; i++ {
		updates.Add(1)
		go func() {
			defer updates.Done()
			for j := 0; j < increments; j++ {
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
				atomic.AddUint32(&session.requestCount, 1)
				atomic.AddUint32(&session.readCount, 1)
				atomic.AddUint32(&session.writeCount, 1)
				atomic.AddUint32(&session.callCount, 1)
				if j%127 == 0 {
					session.SetLocaleIDs([]string{"en-US", "zh-CN"})
					session.SetLastAccess(time.Now())
				}
			}
		}()
	}
	updates.Wait()
	close(stopReaders)
	readers.Wait()

	want := uint32(writers * increments)
	if got := srv.serverDiagnosticsSnapshot().RejectedRequestsCount; got != want {
		t.Fatalf("rejected request count = %d, want %d", got, want)
	}
	diagnostics := session.diagnosticsSnapshot()
	if diagnostics.TotalRequestCount.TotalCount != want || diagnostics.ReadCount.TotalCount != want ||
		diagnostics.WriteCount.TotalCount != want || diagnostics.CallCount.TotalCount != want {
		t.Fatalf("session diagnostic counts = %#v, want %d each", diagnostics, want)
	}
	diagnostics.LocaleIDs[0] = "mutated"
	if got := session.diagnosticsSnapshot().LocaleIDs[0]; got != "en-US" {
		t.Fatalf("diagnostic snapshot leaked locale backing slice: %q", got)
	}
}

func TestPublishQueueDoesNotRaceOrBlockWhenSessionIsDeleted(t *testing.T) {
	newRequest := func(handle uint32) *ua.PublishRequest {
		return &ua.PublishRequest{RequestHeader: ua.RequestHeader{
			Timestamp:     time.Now(),
			RequestHandle: handle,
			TimeoutHint:   10_000,
		}}
	}

	// A full queue followed by delete used to replace publishRequests with nil;
	// the next add then selected default and blocked forever receiving from nil.
	srv := newForkUnitServer()
	session := newForkSession(srv, "full-publish-queue")
	ch, _ := newPublishTestChannel(srv)
	session.SetSecureChannelId(ch.ChannelID())
	for i := 0; i < cap(session.publishRequests); i++ {
		if err := session.addPublishRequest(ch, uint32(i), newRequest(uint32(i)), nil); err != nil {
			t.Fatalf("fill publish queue at %d: %v", i, err)
		}
	}
	session.delete()
	addResult := make(chan error, 1)
	go func() {
		addResult <- session.addPublishRequest(ch, 100, newRequest(100), nil)
	}()
	select {
	case err := <-addResult:
		if err != ua.BadSessionClosed {
			t.Fatalf("add after delete error = %v, want %s", err, ua.BadSessionClosed)
		}
	case <-time.After(time.Second):
		t.Fatal("addPublishRequest blocked after session delete")
	}
	if _, _, _, _, ok, err := session.removePublishRequest(); err != nil || ok {
		t.Fatalf("closed Session retained an eligible Publish request: ok=%v err=%v", ok, err)
	}

	// Exercise the actual add/delete interleaving repeatedly for the race
	// detector. An add that wins may succeed; one that loses must report closed.
	for i := 0; i < 200; i++ {
		session := newForkSession(srv, "publish-race")
		session.SetSecureChannelId(ch.ChannelID())
		start := make(chan struct{})
		result := make(chan error, 1)
		deleted := make(chan struct{})
		go func() {
			<-start
			result <- session.addPublishRequest(ch, 1, newRequest(1), nil)
		}()
		go func() {
			<-start
			session.delete()
			close(deleted)
		}()
		close(start)
		select {
		case err := <-result:
			if err != nil && err != ua.BadSessionClosed {
				t.Fatalf("concurrent add error = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("concurrent add/delete blocked")
		}
		<-deleted
	}
}

func TestSubscriptionDiagnosticsSnapshotConcurrentAddDelete(t *testing.T) {
	srv := newForkUnitServer()
	session := newForkSession(srv, "subscription-diagnostics")

	stop := make(chan struct{})
	var readers sync.WaitGroup
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					for _, diagnostic := range srv.subscriptionDiagnostics() {
						if _, ok := diagnostic.(ua.SubscriptionDiagnosticsDataType); !ok {
							t.Errorf("unexpected subscription diagnostic %T", diagnostic)
							return
						}
					}
				}
			}
		}()
	}

	const workers = 8
	const iterations = 300
	var writers sync.WaitGroup
	for i := 0; i < workers; i++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for j := 0; j < iterations; j++ {
				subscription := NewSubscription(srv.subscriptionManager, session, 60_000, 20, 10, 0, true, 0)
				if err := srv.subscriptionManager.Add(subscription); err != nil {
					t.Errorf("add subscription: %v", err)
					return
				}
				subscription.SetPublishingMode(j%2 == 0)
				_ = subscription.DiagnosticsSnapshot()
				srv.subscriptionManager.Delete(subscription)
				subscription.Delete()
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	if got := srv.subscriptionManager.Len(); got != 0 {
		t.Fatalf("subscriptions left after add/delete test = %d", got)
	}
}

func TestSubscriptionStopModifyDeleteAreConcurrentAndIdempotent(t *testing.T) {
	srv := newForkUnitServer()
	session := newForkSession(srv, "subscription-stop")

	for i := 0; i < 300; i++ {
		subscription := NewSubscription(srv.subscriptionManager, session, 60_000, 20, 10, 0, true, 0)
		if err := srv.subscriptionManager.Add(subscription); err != nil {
			t.Fatal(err)
		}
		subscription.startPublishing()
		start := make(chan struct{})
		var operations sync.WaitGroup
		operations.Add(4)
		go func() {
			defer operations.Done()
			<-start
			subscription.Modify(60_000, 20, 10, 0, 0)
		}()
		go func() {
			defer operations.Done()
			<-start
			srv.subscriptionManager.stopPublishingAllSubscriptions()
		}()
		go func() {
			defer operations.Done()
			<-start
			subscription.Delete()
		}()
		go func() {
			defer operations.Done()
			<-start
			srv.subscriptionManager.Delete(subscription)
		}()
		close(start)
		operations.Wait()
		// Both operations are intentionally repeated to verify terminal
		// idempotence after every possible interleaving above.
		subscription.stopPublishing()
		subscription.stopPublishing()
		subscription.Delete()
		subscription.Delete()
		subscription.RLock()
		deleted := subscription.deleted
		cancel := subscription.cancelPublishing
		subscription.RUnlock()
		if !deleted || cancel != nil {
			t.Fatalf("terminal subscription state deleted=%v cancel=%v", deleted, cancel)
		}
	}
}

func TestBrowseContinuationPointRejectsDeletedSession(t *testing.T) {
	srv := newForkUnitServer()
	for i := 0; i < 300; i++ {
		session := newForkSession(srv, "browse-race")
		start := make(chan struct{})
		result := make(chan error, 1)
		deleted := make(chan struct{})
		go func() {
			<-start
			_, err := session.addBrowseContinuationPoint([]ua.ReferenceDescription{{BrowseName: ua.NewQualifiedName(2, "KKS")}}, 1)
			result <- err
		}()
		go func() {
			<-start
			session.delete()
			close(deleted)
		}()
		close(start)
		select {
		case err := <-result:
			if err != nil && err != ua.BadSessionClosed {
				t.Fatalf("concurrent continuation-point add error = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("continuation-point add/delete blocked")
		}
		<-deleted
		if _, err := session.addBrowseContinuationPoint(nil, 1); err != ua.BadSessionClosed {
			t.Fatalf("add after delete error = %v, want %s", err, ua.BadSessionClosed)
		}
	}
}

func TestDeletedSubscriptionRejectsStaleMonitoredItemConstructionAndAppend(t *testing.T) {
	srv := newForkUnitServer()
	session := newForkSession(srv, "stale-monitored-item")
	parameters := ua.MonitoringParameters{
		ClientHandle: 1, SamplingInterval: -1, QueueSize: 1, DiscardOldest: true,
	}
	itemToMonitor := ua.ReadValueID{NodeID: ua.NewNodeIDString(2, "KKS"), AttributeID: ua.AttributeIDValue}

	for i := 0; i < 300; i++ {
		subscription := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		start := make(chan struct{})
		constructed := make(chan *DataChangeMonitoredItem, 1)
		deleted := make(chan struct{})
		go func() {
			<-start
			constructed <- NewDataChangeMonitoredItem(
				subscription, nil, itemToMonitor, ua.MonitoringModeDisabled,
				parameters, ua.TimestampsToReturnBoth, 0,
			)
		}()
		go func() {
			<-start
			subscription.Delete()
			close(deleted)
		}()
		close(start)
		item := <-constructed
		<-deleted
		if subscription.AppendItem(item) {
			t.Fatal("deleted subscription accepted a stale monitored item")
		}
		if item != nil {
			item.Delete()
		}
		if subscription.DeleteItem(1) {
			t.Fatal("deleted subscription reported a monitored item deletion")
		}
		subscription.SetPublishingMode(false)
		if got := NewDataChangeMonitoredItem(
			subscription, nil, itemToMonitor, ua.MonitoringModeDisabled,
			parameters, ua.TimestampsToReturnBoth, 0,
		); got != nil {
			t.Fatal("constructor accepted a deleted subscription")
		}
	}
}

func TestMonitoringStartAndDeleteCannotLeaveADeletedPollSubscription(t *testing.T) {
	srv := newForkUnitServer()
	srv.closing = make(chan struct{})
	srv.scheduler = NewScheduler(srv)
	defer close(srv.closing)
	session := newForkSession(srv, "monitoring-delete")
	nodeID := ua.NewNodeIDString(2, "monitoring-delete-KKS")
	node := NewVariableNode(
		srv, nodeID, ua.NewQualifiedName(2, "monitoring-delete-KKS"), ua.NewLocalizedText("monitoring-delete-KKS", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue(uint32(1), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
		ua.AccessLevelsCurrentRead, 0, false, nil,
	)
	if err := srv.namespaceManager.AddNode(node); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 300; i++ {
		subscription := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		item := NewDataChangeMonitoredItem(
			subscription, node, ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDValue}, ua.MonitoringModeDisabled,
			ua.MonitoringParameters{ClientHandle: 1, SamplingInterval: 250, QueueSize: 1, DiscardOldest: true},
			ua.TimestampsToReturnBoth, 0,
		)
		if item == nil || !subscription.AppendItem(item) {
			t.Fatal("failed to append monitored item")
		}

		start := make(chan struct{})
		var operations sync.WaitGroup
		operations.Add(2)
		go func() {
			defer operations.Done()
			<-start
			item.SetMonitoringMode(ua.MonitoringModeReporting)
		}()
		go func() {
			defer operations.Done()
			<-start
			subscription.Delete()
		}()
		close(start)
		operations.Wait()

		group := srv.scheduler.GetPollGroup(250 * time.Millisecond)
		group.Lock()
		_, subscribed := group.subs[item]
		group.Unlock()
		if subscribed {
			t.Fatal("deleted monitored item remained subscribed to poll group")
		}
	}
}

func TestRetransmissionQueueIsSerializedWithDeleteAndAcknowledge(t *testing.T) {
	srv := newForkUnitServer()
	session := newForkSession(srv, "republish-race")
	for i := 0; i < 300; i++ {
		subscription := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		subscription.Lock()
		subscription.retransmissionQueue.PushBack(ua.NotificationMessage{SequenceNumber: 1, PublishTime: time.Now()})
		subscription.Unlock()

		start := make(chan struct{})
		var operations sync.WaitGroup
		operations.Add(3)
		go func() {
			defer operations.Done()
			<-start
			_, _ = subscription.republish(1, func(ua.NotificationMessage) error { return nil })
		}()
		go func() {
			defer operations.Done()
			<-start
			_ = subscription.acknowledge(1)
		}()
		go func() {
			defer operations.Done()
			<-start
			subscription.Delete()
		}()
		close(start)
		operations.Wait()
		if found, err := subscription.republish(1, func(ua.NotificationMessage) error { return nil }); found || err != nil {
			t.Fatalf("republish after delete: found=%v err=%v", found, err)
		}
	}
}

func TestRepublishRetainsMessageUntilPublishAcknowledgement(t *testing.T) {
	srv := newForkUnitServer()
	subscription := NewSubscription(srv.subscriptionManager, newForkSession(srv, "republish-ack"), 250, 20, 10, 0, true, 0)
	subscription.Lock()
	subscription.retransmissionQueue.PushBack(ua.NotificationMessage{SequenceNumber: 7, PublishTime: time.Now()})
	subscription.Unlock()

	writes := 0
	write := func(message ua.NotificationMessage) error {
		if message.SequenceNumber != 7 {
			t.Fatalf("republished sequence = %d, want 7", message.SequenceNumber)
		}
		writes++
		return nil
	}
	for i := 0; i < 2; i++ {
		found, err := subscription.republish(7, write)
		if err != nil || !found {
			t.Fatalf("republish %d: found=%v err=%v", i, found, err)
		}
	}
	if writes != 2 {
		t.Fatalf("republish writes = %d, want 2", writes)
	}
	if !subscription.acknowledge(7) {
		t.Fatal("PublishRequest acknowledgement did not remove message")
	}
	if found, err := subscription.republish(7, write); err != nil || found {
		t.Fatalf("republish after acknowledgement: found=%v err=%v", found, err)
	}
}

func TestEventDispatchDoesNotDeadlockConcurrentMonitoredItemDelete(t *testing.T) {
	srv := newForkUnitServer()
	session := newForkSession(srv, "event-delete")
	for i := 0; i < 300; i++ {
		node := NewObjectNode(
			srv, ua.NewNodeIDNumeric(2, uint32(i+1)), ua.NewQualifiedName(2, "events"),
			ua.NewLocalizedText("events", ""), ua.LocalizedText{}, nil, nil, ua.EventNotifierSubscribeToEvents,
		)
		subscription := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		item := NewEventMonitoredItem(
			subscription, node, ua.ReadValueID{NodeID: node.NodeID(), AttributeID: ua.AttributeIDEventNotifier},
			ua.MonitoringModeReporting,
			ua.MonitoringParameters{ClientHandle: 1, QueueSize: 4, DiscardOldest: true, Filter: ua.EventFilter{}},
		)
		if item == nil || !subscription.AppendItem(item) {
			t.Fatal("failed to append event monitored item")
		}

		start := make(chan struct{})
		var operations sync.WaitGroup
		operations.Add(2)
		go func() {
			defer operations.Done()
			<-start
			node.OnEvent(&ua.BaseEvent{EventType: ua.ObjectTypeIDBaseEventType, Time: time.Now()})
		}()
		go func() {
			defer operations.Done()
			<-start
			subscription.Delete()
		}()
		close(start)
		done := make(chan struct{})
		go func() {
			operations.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("event dispatch and monitored-item deletion deadlocked")
		}
	}
}

func TestConcurrentCloseIsIdempotentAndServerStatusIsRaceFree(t *testing.T) {
	srv := &Server{
		closing:            make(chan struct{}),
		state:              ua.ServerStateUnknown,
		startTime:          time.Now(),
		serverCapabilities: ua.NewServerCapabilities(),
	}
	srv.sessionManager = NewSessionManager(srv)

	stopReaders := make(chan struct{})
	var readers sync.WaitGroup
	for i := 0; i < 16; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					status := srv.serverStatus()
					if status.StartTime.IsZero() {
						t.Errorf("server status returned zero start time")
						return
					}
				}
			}
		}()
	}

	var closers sync.WaitGroup
	for i := 0; i < 32; i++ {
		closers.Add(1)
		go func() {
			defer closers.Done()
			if err := srv.Close(); err != nil {
				t.Errorf("Close() error = %v", err)
			}
		}()
	}
	closers.Wait()
	close(stopReaders)
	readers.Wait()

	select {
	case <-srv.Closing():
	default:
		t.Fatal("closing channel was not closed")
	}
	status := srv.serverStatus()
	if status.State != ua.ServerStateShutdown || status.SecondsTillShutdown != 0 {
		t.Fatalf("final server status = %#v", status)
	}
	// A later Close remains a no-op and must not panic on the already closed
	// broadcast channel.
	if err := srv.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

func TestConfiguredEndpointDescriptionsAreExact(t *testing.T) {
	srv := &Server{
		endpointURL: "opc.tcp://localhost:4840",
		localDescription: ua.ApplicationDescription{
			ApplicationURI: "urn:test", ApplicationName: ua.NewLocalizedText("test", ""),
		},
		localCertificate:               []byte{1, 2, 3},
		anonymousIdentityAuthenticator: AuthenticateAnonymousIdentityFunc(func(ua.AnonymousIdentity, string, string) error { return nil }),
		userNameIdentityAuthenticator:  AuthenticateUserNameIdentityFunc(func(ua.UserNameIdentity, string, string) error { return nil }),
		endpointProfiles: []EndpointProfile{
			{SecurityPolicyURI: ua.SecurityPolicyURINone, SecurityMode: ua.MessageSecurityModeNone, AllowAnonymous: true},
			{SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256, SecurityMode: ua.MessageSecurityModeSignAndEncrypt, AllowAnonymous: true, AllowUserName: true},
		},
	}
	endpoints := srv.buildConfiguredEndpointDescriptions()
	if len(endpoints) != 2 {
		t.Fatalf("endpoint count = %d, want 2", len(endpoints))
	}
	if endpoints[0].SecurityPolicyURI != ua.SecurityPolicyURINone || endpoints[0].SecurityMode != ua.MessageSecurityModeNone {
		t.Fatalf("none endpoint = %#v", endpoints[0])
	}
	if len(endpoints[0].UserIdentityTokens) != 1 || endpoints[0].UserIdentityTokens[0].TokenType != ua.UserTokenTypeAnonymous {
		t.Fatalf("none tokens = %#v", endpoints[0].UserIdentityTokens)
	}
	if endpoints[1].SecurityPolicyURI != ua.SecurityPolicyURIBasic256Sha256 || endpoints[1].SecurityMode != ua.MessageSecurityModeSignAndEncrypt {
		t.Fatalf("secure endpoint = %#v", endpoints[1])
	}
	if len(endpoints[1].UserIdentityTokens) != 2 {
		t.Fatalf("secure tokens = %#v", endpoints[1].UserIdentityTokens)
	}
}

func TestEndpointProfilesRejectDuplicatesAndInvalidNoneMode(t *testing.T) {
	if err := validateEndpointProfiles(nil); err == nil {
		t.Fatal("empty endpoint profile list was accepted")
	}
	duplicate := []EndpointProfile{
		{SecurityPolicyURI: ua.SecurityPolicyURINone, SecurityMode: ua.MessageSecurityModeNone},
		{SecurityPolicyURI: ua.SecurityPolicyURINone, SecurityMode: ua.MessageSecurityModeNone},
	}
	if err := validateEndpointProfiles(duplicate); err == nil {
		t.Fatal("duplicate endpoint profiles were accepted")
	}
	if err := validateEndpointProfiles([]EndpointProfile{{
		SecurityPolicyURI: ua.SecurityPolicyURINone, SecurityMode: ua.MessageSecurityModeSign,
	}}); err == nil {
		t.Fatal("invalid None/Sign endpoint was accepted")
	}
}

func TestEndpointMatchRejectsUnlistedPolicyAndMode(t *testing.T) {
	srv := &Server{
		endpointURL: "opc.tcp://localhost:4840",
		localDescription: ua.ApplicationDescription{
			ApplicationURI: "urn:test", ApplicationName: ua.NewLocalizedText("test", ""),
		},
		endpointProfiles: []EndpointProfile{
			{SecurityPolicyURI: ua.SecurityPolicyURINone, SecurityMode: ua.MessageSecurityModeNone},
			{SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256, SecurityMode: ua.MessageSecurityModeSignAndEncrypt},
		},
	}
	if _, status := srv.matchEndpoint(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt); status != ua.Good {
		t.Fatalf("listed endpoint status = %s", status)
	}
	if _, status := srv.matchEndpoint(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSign); status != ua.BadSecurityModeRejected {
		t.Fatalf("unlisted mode status = %s", status)
	}
	if _, status := srv.matchEndpoint(ua.SecurityPolicyURIBasic256, ua.MessageSecurityModeSignAndEncrypt); status != ua.BadSecurityPolicyRejected {
		t.Fatalf("unlisted policy status = %s", status)
	}
}

func TestListenAddressOptionDoesNotChangeAdvertisedEndpoint(t *testing.T) {
	srv := &Server{endpointURL: "opc.tcp://manager.example:4840"}
	if err := WithListenAddress("127.0.0.1:5840")(srv); err != nil {
		t.Fatal(err)
	}
	if srv.ListenAddress() != "127.0.0.1:5840" {
		t.Fatalf("listen address = %q", srv.ListenAddress())
	}
	if srv.EndpointURL() != "opc.tcp://manager.example:4840" {
		t.Fatalf("advertised endpoint changed to %q", srv.EndpointURL())
	}
	if err := WithListenAddress("not-an-address")(srv); err == nil {
		t.Fatal("invalid listen address was accepted")
	}
}

func TestSessionManagerEmitsCompleteLifecycleSnapshots(t *testing.T) {
	events := make([]SessionEvent, 0, 5)
	srv := &Server{
		closing: make(chan struct{}), serverCapabilities: ua.NewServerCapabilities(),
		sessionEventHandler: func(event SessionEvent) { events = append(events, event) },
	}
	srv.sessionManager = NewSessionManager(srv)
	defer close(srv.closing)
	sessionID := ua.NewNodeIDString(1, "session")
	session := NewSession(
		srv, sessionID, "test", ua.NewNodeIDString(0, "token"), ua.ByteString(""), 60_000,
		ua.ApplicationDescription{ApplicationURI: "urn:client"}, "", "opc.tcp://localhost:4840", ua.ByteString(""), 0,
	)
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}
	firstChannel, _ := newLifecycleTestChannel(srv, 7)
	if err := srv.activateSessionBinding(session, firstChannel, ua.AnonymousIdentity{}, "", nil); err != nil {
		t.Fatal(err)
	}
	srv.sessionManager.DetachChannel(7)
	secondChannel, _ := newLifecycleTestChannel(srv, 9)
	if err := srv.activateSessionBinding(session, secondChannel, ua.AnonymousIdentity{}, "", nil); err != nil {
		t.Fatal(err)
	}
	srv.sessionManager.DeleteWithReason(session, SessionCloseReasonClient)
	// Detach after deletion must not emit a stale SessionDetached event.
	srv.sessionManager.DetachChannel(9)
	if len(events) != 5 {
		t.Fatalf("events = %#v", events)
	}
	if events[0].Kind != SessionCreated || events[1].Kind != SessionActivated || events[2].Kind != SessionDetached || events[3].Kind != SessionAttached || events[4].Kind != SessionClosed {
		t.Fatalf("event order = %#v", events)
	}
	if events[2].OldChannelID != 7 || events[2].Session.SecureChannelID != 7 || events[2].Session.ClientApplicationURI != "urn:client" {
		t.Fatalf("detached snapshot = %#v", events[2])
	}
	if events[3].OldChannelID != 7 || events[3].Session.SecureChannelID != 9 {
		t.Fatalf("attached snapshot = %#v", events[3])
	}
	if events[4].Reason != SessionCloseReasonClient || events[4].Session.SessionName != "test" || events[4].Session.RemoteAddress != "127.0.0.1:50000" {
		t.Fatalf("closed snapshot = %#v", events[4])
	}
	if time.Since(events[4].OccurredAt) > time.Second {
		t.Fatalf("stale event time: %s", events[4].OccurredAt)
	}
}

func TestSessionScopedWriteHandlerDoesNotMutateBackingValue(t *testing.T) {
	srv := newForkUnitServer()
	srv.sessionScopedWriteHandlers = true
	nodeID := ua.NewNodeIDString(2, "selection")
	node := NewVariableNode(
		srv, nodeID, ua.NewQualifiedName(2, "selection"), ua.NewLocalizedText("selection", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue("global", ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDString, ua.ValueRankScalar, nil,
		ua.AccessLevelsCurrentRead|ua.AccessLevelsCurrentWrite, 0, false, nil,
	)
	node.SetWriteValueHandler(func(_ *Session, req ua.WriteValue) (ua.DataValue, ua.StatusCode) {
		return req.Value, ua.Good
	})
	if err := srv.namespaceManager.AddNode(node); err != nil {
		t.Fatal(err)
	}
	session := newForkSession(srv, "one")
	status := srv.writeValue(session, ua.WriteValue{
		NodeID: nodeID, AttributeID: ua.AttributeIDValue,
		Value: ua.NewDataValue("session-one", ua.Good, time.Time{}, 0, time.Now(), 0),
	})
	if status != ua.Good {
		t.Fatalf("write status = %s", status)
	}
	if got := node.Value().Value; got != "global" {
		t.Fatalf("session-scoped write leaked to backing value: %#v", got)
	}

	srv.sessionScopedWriteHandlers = false
	status = srv.writeValue(session, ua.WriteValue{
		NodeID: nodeID, AttributeID: ua.AttributeIDValue,
		Value: ua.NewDataValue("legacy-global", ua.Good, time.Time{}, 0, time.Now(), 0),
	})
	if status != ua.Good || node.Value().Value != "legacy-global" {
		t.Fatalf("legacy write status=%s backing=%#v", status, node.Value().Value)
	}
}

func TestVariableNodeHandlerSnapshotsAreSafeDuringReplacement(t *testing.T) {
	srv := newForkUnitServer()
	node := NewVariableNode(
		srv, ua.NewNodeIDString(2, "hot-handler"), ua.NewQualifiedName(2, "hot-handler"),
		ua.NewLocalizedText("hot-handler", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue(uint32(0), ua.Good, time.Time{}, 0, time.Now(), 0),
		ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
		ua.AccessLevelsCurrentRead|ua.AccessLevelsCurrentWrite, 0, false, nil,
	)
	read := func(*Session, ua.ReadValueID) ua.DataValue {
		return ua.NewDataValue(uint32(1), ua.Good, time.Time{}, 0, time.Now(), 0)
	}
	write := func(_ *Session, value ua.WriteValue) (ua.DataValue, ua.StatusCode) {
		return value.Value, ua.Good
	}
	node.SetReadValueHandler(read)
	node.SetWriteValueHandler(write)

	var workers sync.WaitGroup
	workers.Add(3)
	go func() {
		defer workers.Done()
		for i := 0; i < 10_000; i++ {
			node.SetReadValueHandler(read)
			node.SetWriteValueHandler(write)
		}
	}()
	for range 2 {
		go func() {
			defer workers.Done()
			for i := 0; i < 10_000; i++ {
				if handler := node.ReadValueHandler(); handler != nil {
					_ = handler(nil, ua.ReadValueID{})
				}
				if handler := node.WriteValueHandler(); handler != nil {
					_, _ = handler(nil, ua.WriteValue{})
				}
			}
		}()
	}
	workers.Wait()
}

func TestReadValueHandlerAppliesIndexRange(t *testing.T) {
	srv := newForkUnitServer()
	nodeID := ua.NewNodeIDString(2, "handled-array")
	node := NewVariableNode(
		srv, nodeID, ua.NewQualifiedName(2, "handled-array"), ua.NewLocalizedText("handled-array", ""),
		ua.LocalizedText{}, nil, nil, ua.NewDataValue([]string{}, ua.Good, time.Time{}, 0, time.Now(), 0),
		ua.DataTypeIDString, ua.ValueRankOneDimension, nil, ua.AccessLevelsCurrentRead, 0, false, nil,
	)
	node.SetReadValueHandler(func(*Session, ua.ReadValueID) ua.DataValue {
		return ua.NewDataValue([]string{"zero", "one", "two", "three"}, ua.Good, time.Time{}, 0, time.Now(), 0)
	})
	if err := srv.namespaceManager.AddNode(node); err != nil {
		t.Fatal(err)
	}
	value := srv.readValue(newForkSession(srv, "range"), ua.ReadValueID{
		NodeID: nodeID, AttributeID: ua.AttributeIDValue, IndexRange: "1:2",
	})
	items, ok := value.Value.([]string)
	if value.StatusCode != ua.Good || !ok || len(items) != 2 || items[0] != "one" || items[1] != "two" {
		t.Fatalf("ranged handler value=%#v", value)
	}
	value = srv.readValue(newForkSession(srv, "single-range"), ua.ReadValueID{
		NodeID: nodeID, AttributeID: ua.AttributeIDValue, IndexRange: "0:0",
	})
	items, ok = value.Value.([]string)
	if value.StatusCode != ua.Good || !ok || len(items) != 1 || items[0] != "zero" {
		t.Fatalf("single-element ranged handler value=%#v", value)
	}
}

func TestForceResampleTargetsOnlyRequestedSessionAndNode(t *testing.T) {
	srv := newForkUnitServer()
	nodeID := ua.NewNodeIDString(2, "KKS")
	node := NewVariableNode(
		srv, nodeID, ua.NewQualifiedName(2, "KKS"), ua.NewLocalizedText("KKS", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue(uint32(0), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
		ua.AccessLevelsCurrentRead, 0, false, nil,
	)
	node.SetReadValueHandler(func(session *Session, _ ua.ReadValueID) ua.DataValue {
		return ua.NewDataValue(session.SessionName(), ua.Good, time.Time{}, 0, time.Now(), 0)
	})
	if err := srv.namespaceManager.AddNode(node); err != nil {
		t.Fatal(err)
	}

	firstSession := newForkSession(srv, "first")
	secondSession := newForkSession(srv, "second")
	if err := srv.sessionManager.Add(firstSession); err != nil {
		t.Fatal(err)
	}
	if err := srv.sessionManager.Add(secondSession); err != nil {
		t.Fatal(err)
	}
	firstItem := addSamplingMonitoredItem(t, srv, firstSession, node)
	secondItem := addSamplingMonitoredItem(t, srv, secondSession, node)
	disabledItem := addDisabledMonitoredItem(t, srv, firstSession, node)
	disabledItem.Lock()
	disabledItem.prequeue.PushBack(ua.NewDataValue("stale", ua.Good, time.Time{}, 0, time.Now(), 0))
	disabledItem.Unlock()

	if count := srv.ForceResampleSessionNodes(firstSession.SessionId(), []ua.NodeID{nodeID}); count != 2 {
		t.Fatalf("resampled item count = %d, want 2", count)
	}
	firstItem.RLock()
	firstLen := firstItem.prequeue.Len()
	firstValue := firstItem.prequeue.Front().Value
	firstItem.RUnlock()
	secondItem.RLock()
	secondLen := secondItem.prequeue.Len()
	secondItem.RUnlock()
	disabledItem.RLock()
	disabledLen := disabledItem.prequeue.Len()
	disabledItem.RUnlock()
	if firstLen != 1 || firstValue != "first" {
		t.Fatalf("first prequeue len=%d value=%#v", firstLen, firstValue)
	}
	if secondLen != 0 {
		t.Fatalf("second session was resampled: len=%d", secondLen)
	}
	if disabledLen != 0 {
		t.Fatalf("disabled item prequeue was not cleared/skipped: len=%d", disabledLen)
	}
	if count := srv.ForceResampleSessionNodes(firstSession.SessionId(), []ua.NodeID{ua.NewNodeIDString(2, "other")}); count != 0 {
		t.Fatalf("non-matching node resample count = %d", count)
	}
}

func TestForceResamplePublishesSameValueOnlyToTargetSession(t *testing.T) {
	srv := newForkUnitServer()
	nodeID := ua.NewNodeIDString(2, "same-value-KKS")
	node := NewVariableNode(
		srv, nodeID, ua.NewQualifiedName(2, "same-value-KKS"), ua.NewLocalizedText("same-value-KKS", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue(uint32(42), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
		ua.AccessLevelsCurrentRead, 0, false, nil,
	)
	node.SetReadValueHandler(func(*Session, ua.ReadValueID) ua.DataValue {
		return ua.NewDataValue(uint32(42), ua.Good, time.Time{}, 0, time.Now(), 0)
	})
	if err := srv.namespaceManager.AddNode(node); err != nil {
		t.Fatal(err)
	}

	newReportingItem := func(session *Session) *DataChangeMonitoredItem {
		if err := srv.sessionManager.Add(session); err != nil {
			t.Fatal(err)
		}
		subscription := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		if err := srv.subscriptionManager.Add(subscription); err != nil {
			t.Fatal(err)
		}
		// Construct disabled to avoid a scheduler goroutine in this focused unit
		// test, then enable reporting under the item lock.
		item := NewDataChangeMonitoredItem(
			subscription, node, ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDValue}, ua.MonitoringModeDisabled,
			ua.MonitoringParameters{ClientHandle: 1, SamplingInterval: 0, QueueSize: 4, DiscardOldest: true},
			ua.TimestampsToReturnBoth, 0,
		)
		if item == nil || !subscription.AppendItem(item) {
			t.Fatal("failed to append monitored item")
		}
		item.Lock()
		item.monitoringMode = ua.MonitoringModeReporting
		item.previousQueuedValue = ua.NewDataValue(uint32(42), ua.Good, time.Time{}, 0, time.Time{}, 0)
		item.Unlock()
		return item
	}

	firstSession := newForkSession(srv, "same-value-first")
	secondSession := newForkSession(srv, "same-value-second")
	firstItem := newReportingItem(firstSession)
	secondItem := newReportingItem(secondSession)

	// Normal sampling correctly suppresses an unchanged value for both items.
	firstItem.Poll()
	secondItem.Poll()
	if firstItem.notificationsAvailable(time.Now(), false, false) || secondItem.notificationsAvailable(time.Now(), false, false) {
		t.Fatal("normal sampling unexpectedly reported an unchanged value")
	}
	// Simulate both sampled and already-queued values from the old route. A
	// forced route refresh must not emit either after the new value is sampled.
	stale := ua.NewDataValue(uint32(17), ua.Good, time.Time{}, 0, time.Now(), 0)
	firstItem.Lock()
	firstItem.prequeue.PushBack(stale)
	firstItem.enqueue(stale)
	firstItem.Unlock()

	if count := srv.ForceResampleSessionNodes(firstSession.SessionId(), []ua.NodeID{nodeID}); count != 1 {
		t.Fatalf("resampled item count = %d, want 1", count)
	}
	if !firstItem.notificationsAvailable(time.Now(), false, false) {
		t.Fatal("target item did not expose a forced same-value notification")
	}
	notifications, more := firstItem.notifications(10)
	if more || len(notifications) != 1 {
		t.Fatalf("target notifications len=%d more=%v", len(notifications), more)
	}
	value, ok := notifications[0].(ua.DataValue)
	if !ok || value.Value != uint32(42) || value.StatusCode != ua.Good {
		t.Fatalf("forced notification = %#v", notifications[0])
	}
	if secondItem.notificationsAvailable(time.Now(), false, false) {
		t.Fatal("non-target session received a forced notification")
	}
}

func newForkUnitServer() *Server {
	srv := &Server{
		localDescription:   ua.ApplicationDescription{ApplicationURI: "urn:test"},
		serverCapabilities: ua.NewServerCapabilities(),
		state:              ua.ServerStateUnknown,
		maxBufferSize:      defaultMaxBufferSize,
		maxMessageSize:     defaultMaxMessageSize,
		maxChunkCount:      defaultMaxChunkCount,
		rolesProvider: GetRolesFunc(func(any, string, string) ([]ua.NodeID, error) {
			return []ua.NodeID{ua.ObjectIDWellKnownRoleAnonymous}, nil
		}),
		rolePermissions: []ua.RolePermissionType{{
			RoleID:      ua.ObjectIDWellKnownRoleAnonymous,
			Permissions: ua.PermissionTypeBrowse | ua.PermissionTypeRead | ua.PermissionTypeWrite,
		}},
	}
	srv.namespaceManager = NewNamespaceManager(srv)
	srv.sessionManager = &SessionManager{server: srv, sessionsByToken: make(map[ua.NodeID]*Session)}
	srv.subscriptionManager = &SubscriptionManager{server: srv, subscriptionsByID: make(map[uint32]*Subscription)}
	return srv
}

func newForkSession(srv *Server, name string) *Session {
	return NewSession(
		srv, ua.NewNodeIDString(1, name), name, ua.NewNodeIDString(1, name+"-token"), ua.ByteString(""), 60_000,
		ua.ApplicationDescription{ApplicationURI: "urn:client:" + name}, "", "opc.tcp://localhost:4840", ua.ByteString(""), 0,
	)
}

func addDisabledMonitoredItem(t *testing.T, srv *Server, session *Session, node Node) *DataChangeMonitoredItem {
	t.Helper()
	subscription := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
	if err := srv.subscriptionManager.Add(subscription); err != nil {
		t.Fatal(err)
	}
	item := NewDataChangeMonitoredItem(
		subscription, node, ua.ReadValueID{NodeID: node.NodeID(), AttributeID: ua.AttributeIDValue}, ua.MonitoringModeDisabled,
		ua.MonitoringParameters{ClientHandle: 1, SamplingInterval: 250, QueueSize: 1, DiscardOldest: true},
		ua.TimestampsToReturnBoth, 0,
	)
	if !subscription.AppendItem(item) {
		t.Fatal("failed to append monitored item")
	}
	return item
}

func addSamplingMonitoredItem(t *testing.T, srv *Server, session *Session, node Node) *DataChangeMonitoredItem {
	t.Helper()
	item := addDisabledMonitoredItem(t, srv, session, node)
	// Switch to sampling under lock without spawning a poll scheduler goroutine.
	item.Lock()
	item.monitoringMode = ua.MonitoringModeSampling
	item.Unlock()
	return item
}

func generateTestRSACert(t *testing.T, cn string) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, der
}

func generateTestECDSACert(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "ecdsa-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func buildOpenFrame(channelID uint32, policyURI string, cert []byte, thumbprint []byte, payload []byte) []byte {
	buf := make([]byte, 4096)
	writer := ua.NewWriter(buf)
	enc := ua.NewBinaryEncoder(writer, ua.NewEncodingContext())
	enc.WriteUInt32(ua.MessageTypeOpenFinal)
	enc.WriteUInt32(0) // placeholder length
	enc.WriteUInt32(channelID)
	enc.WriteString(policyURI)
	enc.WriteByteArray(cert)
	enc.WriteByteArray(thumbprint)
	_, _ = writer.Write(payload)
	frame := append([]byte(nil), writer.Bytes()...)
	binary.LittleEndian.PutUint32(frame[4:8], uint32(len(frame)))
	return frame
}

func buildSymmetricFrame(msgType, channelID, tokenID uint32, body []byte) []byte {
	frame := make([]byte, 16+len(body))
	binary.LittleEndian.PutUint32(frame[0:4], msgType)
	binary.LittleEndian.PutUint32(frame[4:8], uint32(len(frame)))
	binary.LittleEndian.PutUint32(frame[8:12], channelID)
	binary.LittleEndian.PutUint32(frame[12:16], tokenID)
	copy(frame[16:], body)
	return frame
}

func newPipeChannel(srv *Server, conn net.Conn) *serverSecureChannel {
	srv.maxBufferSize = defaultMaxBufferSize
	srv.maxMessageSize = defaultMaxMessageSize
	srv.maxChunkCount = defaultMaxChunkCount
	ch := newServerSecureChannel(srv, conn, false)
	ch.sendBuffer = make([]byte, defaultMaxBufferSize)
	ch.receiveBuffer = make([]byte, defaultMaxBufferSize)
	ch.encryptionBuffer = make([]byte, defaultMaxBufferSize)
	return ch
}

type panicConn struct {
	net.Conn
	readCalled atomic.Bool
	closed     atomic.Bool
}

func (c *panicConn) Read([]byte) (int, error) {
	c.readCalled.Store(true)
	panic("simulated transport panic")
}

func (c *panicConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func TestSecureChannelRejectsMalformedFramesAndNonRSACertWithoutPanic(t *testing.T) {
	srvKey, srvCert := generateTestRSACert(t, "test-server")
	_, cliCert := generateTestRSACert(t, "test-client")
	ecdsaCert := generateTestECDSACert(t)

	newServer := func() *Server {
		srv := newForkUnitServer()
		srv.localCertificate = srvCert
		srv.localPrivateKey = srvKey
		srv.closing = make(chan struct{})
		return srv
	}

	t.Run("non-RSA cert in OpenFinal rejected without panic", func(t *testing.T) {
		srv := newServer()
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		frame := buildOpenFrame(0, ua.SecurityPolicyURIBasic256Sha256, ecdsaCert, nil, make([]byte, 256))
		go func() { _, _ = clientConn.Write(frame) }()
		_, _, err := ch.readRequest()
		if err != ua.BadSecurityChecksFailed {
			t.Fatalf("readRequest() err = %v, want %s", err, ua.BadSecurityChecksFailed)
		}
	})

	t.Run("OpenFinal None truncated shorter than sequence header", func(t *testing.T) {
		srv := newServer()
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		frame := buildOpenFrame(0, ua.SecurityPolicyURINone, nil, nil, []byte{1, 2, 3})
		go func() { _, _ = clientConn.Write(frame) }()
		_, _, err := ch.readRequest()
		if err != ua.BadDecodingError {
			t.Fatalf("readRequest() err = %v, want %s", err, ua.BadDecodingError)
		}
	})

	t.Run("OpenFinal non-None unaligned ciphertext length", func(t *testing.T) {
		srv := newServer()
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		frame := buildOpenFrame(0, ua.SecurityPolicyURIBasic256Sha256, cliCert, nil, []byte{1, 2, 3, 4, 5})
		go func() { _, _ = clientConn.Write(frame) }()
		_, _, err := ch.readRequest()
		if err != ua.BadDecodingError {
			t.Fatalf("readRequest() err = %v, want %s", err, ua.BadDecodingError)
		}
	})

	t.Run("MSG frame shorter than header plus sequence header", func(t *testing.T) {
		srv := newServer()
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		ch.opened = true
		ch.tokenID = 1
		ch.securityPolicyURI = ua.SecurityPolicyURIBasic256Sha256
		ch.securityPolicy = new(ua.SecurityPolicyBasic256Sha256)
		ch.securityMode = ua.MessageSecurityModeSignAndEncrypt
		frame := buildSymmetricFrame(ua.MessageTypeFinal, ch.channelID, 1, nil)
		go func() { _, _ = clientConn.Write(frame) }()
		_, _, err := ch.readRequest()
		if err != ua.BadDecodingError {
			t.Fatalf("readRequest() err = %v, want %s", err, ua.BadDecodingError)
		}
	})

	t.Run("MSG Sign frame shorter than signature", func(t *testing.T) {
		srv := newServer()
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		ch.opened = true
		ch.tokenID = 1
		ch.securityPolicyURI = ua.SecurityPolicyURIBasic256Sha256
		ch.securityPolicy = new(ua.SecurityPolicyBasic256Sha256)
		ch.securityMode = ua.MessageSecurityModeSign
		ch.symVerifyHMAC = ch.securityPolicy.SymHMACFactory(make([]byte, 32))
		// 16 header + 16 payload < 16 + 8 + 32
		frame := buildSymmetricFrame(ua.MessageTypeFinal, ch.channelID, 1, make([]byte, 16))
		go func() { _, _ = clientConn.Write(frame) }()
		_, _, err := ch.readRequest()
		if err != ua.BadDecodingError {
			t.Fatalf("readRequest() err = %v, want %s", err, ua.BadDecodingError)
		}
	})

	t.Run("MSG SignAndEncrypt crafted excessive padding rejected without panic", func(t *testing.T) {
		srv := newServer()
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		ch.opened = true
		ch.tokenID = 1
		ch.securityPolicyURI = ua.SecurityPolicyURIBasic256Sha256
		ch.securityPolicy = new(ua.SecurityPolicyBasic256Sha256)
		ch.securityMode = ua.MessageSecurityModeSignAndEncrypt
		signKey := bytes.Repeat([]byte{0x11}, 32)
		encKey := bytes.Repeat([]byte{0x22}, 32)
		iv := bytes.Repeat([]byte{0x33}, 16)
		block, err := aes.NewCipher(encKey)
		if err != nil {
			t.Fatal(err)
		}
		ch.remoteInitializationVector = iv
		ch.symDecryptingBlockCipher = block
		ch.symVerifyHMAC = ch.securityPolicy.SymHMACFactory(signKey)

		// Build plaintext: 16 header + 8 seq + 7 body + 1 spoofed padding byte (255) + 32 HMAC = 64 bytes (48 bytes encrypted = 3 AES blocks).
		plain := make([]byte, 64)
		binary.LittleEndian.PutUint32(plain[0:4], ua.MessageTypeFinal)
		binary.LittleEndian.PutUint32(plain[4:8], uint32(len(plain)))
		binary.LittleEndian.PutUint32(plain[8:12], ch.channelID)
		binary.LittleEndian.PutUint32(plain[12:16], 1)
		binary.LittleEndian.PutUint32(plain[16:20], 1)
		binary.LittleEndian.PutUint32(plain[20:24], 1)
		plain[31] = 255 // spoofed paddingSize exceeding body
		mac := ch.securityPolicy.SymHMACFactory(signKey)
		mac.Write(plain[:32])
		copy(plain[32:], mac.Sum(nil))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(plain[16:], plain[16:])

		go func() { _, _ = clientConn.Write(plain) }()
		_, _, err = ch.readRequest()
		if err != ua.BadDecodingError {
			t.Fatalf("readRequest() err = %v, want %s", err, ua.BadDecodingError)
		}
	})

	t.Run("MSG with zero tokenID rejected without nil cipher panic", func(t *testing.T) {
		srv := newServer()
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		ch.opened = true
		ch.tokenID = 0
		ch.pendingTokenID = 1
		ch.securityPolicyURI = ua.SecurityPolicyURIBasic256Sha256
		ch.securityPolicy = new(ua.SecurityPolicyBasic256Sha256)
		ch.securityMode = ua.MessageSecurityModeSignAndEncrypt
		frame := buildSymmetricFrame(ua.MessageTypeFinal, ch.channelID, 0, make([]byte, 48))
		go func() { _, _ = clientConn.Write(frame) }()
		_, _, err := ch.readRequest()
		if err != ua.BadSecureChannelTokenUnknown {
			t.Fatalf("readRequest() err = %v, want %s", err, ua.BadSecureChannelTokenUnknown)
		}
	})

	t.Run("handleConnection recovers panic cleanly", func(t *testing.T) {
		srv := newServer()
		serverConn, clientConn := net.Pipe()
		defer clientConn.Close()
		pc := &panicConn{Conn: serverConn}
		var wg sync.WaitGroup
		wg.Add(1)
		srv.handleConnection(pc, &wg)
		wg.Wait()
		if !pc.readCalled.Load() {
			t.Fatal("simulated panic path in Read was not reached")
		}
		if !pc.closed.Load() {
			t.Fatal("connection was not closed after panic recovery")
		}
	})
}

func TestRenewalRejectsPolicyDowngradeCertSwapChannelAndModeMismatch(t *testing.T) {
	srvKey, srvCert := generateTestRSACert(t, "renew-server")
	cliKey, cliCert := generateTestRSACert(t, "renew-client-1")
	_, otherCliCert := generateTestRSACert(t, "renew-client-2")

	newOpenedSecureChannel := func(conn net.Conn) *serverSecureChannel {
		srv := newForkUnitServer()
		srv.localCertificate = srvCert
		srv.localPrivateKey = srvKey
		ch := newPipeChannel(srv, conn)
		ch.opened = true
		ch.securityPolicyURI = ua.SecurityPolicyURIBasic256Sha256
		ch.securityPolicy = new(ua.SecurityPolicyBasic256Sha256)
		ch.securityMode = ua.MessageSecurityModeSignAndEncrypt
		ch.remoteCertificate = append([]byte(nil), cliCert...)
		ch.remotePublicKey = &cliKey.PublicKey
		return ch
	}

	t.Run("policy downgrade to None rejected without mutating channel", func(t *testing.T) {
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newOpenedSecureChannel(serverConn)
		frame := buildOpenFrame(ch.channelID, ua.SecurityPolicyURINone, nil, nil, make([]byte, 16))
		go func() { _, _ = clientConn.Write(frame) }()
		_, _, err := ch.readRequest()
		if err != ua.BadSecurityPolicyRejected {
			t.Fatalf("renewal downgrade err = %v, want %s", err, ua.BadSecurityPolicyRejected)
		}
		if ch.SecurityPolicyURI() != ua.SecurityPolicyURIBasic256Sha256 {
			t.Fatalf("channel securityPolicyURI mutated to %q", ch.SecurityPolicyURI())
		}
		if !bytes.Equal(ch.RemoteCertificate(), cliCert) {
			t.Fatal("channel remoteCertificate was mutated on rejected renewal")
		}
	})

	t.Run("channelID mismatch rejected", func(t *testing.T) {
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newOpenedSecureChannel(serverConn)
		frame := buildOpenFrame(ch.channelID+1, ua.SecurityPolicyURIBasic256Sha256, cliCert, nil, make([]byte, 256))
		go func() { _, _ = clientConn.Write(frame) }()
		_, _, err := ch.readRequest()
		if err != ua.BadSecureChannelIDInvalid {
			t.Fatalf("renewal channel mismatch err = %v, want %s", err, ua.BadSecureChannelIDInvalid)
		}
	})

	t.Run("client certificate swap rejected", func(t *testing.T) {
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newOpenedSecureChannel(serverConn)
		frame := buildOpenFrame(ch.channelID, ua.SecurityPolicyURIBasic256Sha256, otherCliCert, nil, make([]byte, 256))
		go func() { _, _ = clientConn.Write(frame) }()
		_, _, err := ch.readRequest()
		if err != ua.BadSecurityChecksFailed {
			t.Fatalf("renewal cert swap err = %v, want %s", err, ua.BadSecurityChecksFailed)
		}
		if !bytes.Equal(ch.RemoteCertificate(), cliCert) {
			t.Fatal("channel remoteCertificate was overwritten on cert swap attempt")
		}
	})

	t.Run("SecurityMode mismatch in handleOpenSecureChannel rejected", func(t *testing.T) {
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newOpenedSecureChannel(serverConn)
		err := ch.handleOpenSecureChannel(1, &ua.OpenSecureChannelRequest{
			RequestType:       ua.SecurityTokenRequestTypeRenew,
			SecurityMode:      ua.MessageSecurityModeSign,
			RequestedLifetime: minTokenLifetime,
		})
		if err != ua.BadSecurityModeRejected {
			t.Fatalf("handleOpenSecureChannel() err = %v, want %s", err, ua.BadSecurityModeRejected)
		}
	})
}

func readServiceResponseFromPipe(t *testing.T, conn net.Conn) (ua.NodeID, []byte) {
	t.Helper()
	header := make([]byte, 8)
	if _, err := io.ReadFull(conn, header); err != nil {
		t.Fatalf("read response header: %v", err)
	}
	msgLen := int(binary.LittleEndian.Uint32(header[4:8]))
	rest := make([]byte, msgLen-8)
	if _, err := io.ReadFull(conn, rest); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	// rest starts at byte 8: channelID(4) + tokenID(4) + seqNum(4) + reqID(4) = 16 bytes before body
	body := rest[16:]
	dec := ua.NewBinaryDecoder(bytes.NewReader(body), ua.NewEncodingContext())
	var nodeID ua.NodeID
	if err := dec.ReadNodeID(&nodeID); err != nil {
		t.Fatalf("decode response NodeID: %v", err)
	}
	return nodeID, body
}

func decodeServiceFaultFromPipe(t *testing.T, conn net.Conn) *ua.ServiceFault {
	t.Helper()
	nodeID, body := readServiceResponseFromPipe(t, conn)
	if nodeID != ua.ObjectIDServiceFaultEncodingDefaultBinary {
		t.Fatalf("response NodeID = %v, want ServiceFault", nodeID)
	}
	dec := ua.NewBinaryDecoder(bytes.NewReader(body), ua.NewEncodingContext())
	var unused ua.NodeID
	if err := dec.ReadNodeID(&unused); err != nil {
		t.Fatal(err)
	}
	fault := new(ua.ServiceFault)
	if err := dec.Decode(fault); err != nil {
		t.Fatalf("decode ServiceFault: %v", err)
	}
	return fault
}

func TestCrossSessionSubscriptionOperationsRejected(t *testing.T) {
	srv := newForkUnitServer()
	srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
	nodeID := ua.NewNodeIDString(2, "cross-session-var")
	node := NewVariableNode(
		srv, nodeID, ua.NewQualifiedName(2, "cross-session-var"), ua.NewLocalizedText("var", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue(uint32(10), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
		ua.AccessLevelsCurrentRead, 0, false, nil,
	)
	if err := srv.namespaceManager.AddNode(node); err != nil {
		t.Fatal(err)
	}

	owner := newForkSession(srv, "owner")
	attacker := newForkSession(srv, "attacker")
	if err := srv.sessionManager.Add(owner); err != nil {
		t.Fatal(err)
	}
	if err := srv.sessionManager.Add(attacker); err != nil {
		t.Fatal(err)
	}

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	attackerCh := newPipeChannel(srv, serverConn)
	attackerCh.opened = true
	attackerCh.tokenID = 1
	attackerCh.securityMode = ua.MessageSecurityModeNone
	owner.SetSecureChannelId(attackerCh.ChannelID() + 100)
	attacker.SetSecureChannelId(attackerCh.ChannelID())

	ownerSub := NewSubscription(srv.subscriptionManager, owner, 250, 20, 10, 0, true, 0)
	if err := srv.subscriptionManager.Add(ownerSub); err != nil {
		t.Fatal(err)
	}
	ownerItem := NewDataChangeMonitoredItem(
		ownerSub, node, ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDValue}, ua.MonitoringModeDisabled,
		ua.MonitoringParameters{ClientHandle: 1, SamplingInterval: 250, QueueSize: 1, DiscardOldest: true},
		ua.TimestampsToReturnBoth, 0,
	)
	if ownerItem == nil || !ownerSub.AppendItem(ownerItem) {
		t.Fatal("failed to attach owner monitored item")
	}
	ownerSub.Lock()
	ownerSub.retransmissionQueue.PushBack(ua.NotificationMessage{SequenceNumber: 42, PublishTime: time.Now()})
	ownerSub.Unlock()

	reqHeader := ua.RequestHeader{
		AuthenticationToken: attacker.AuthenticationToken(),
		Timestamp:           time.Now(),
		RequestHandle:       1,
		TimeoutHint:         5000,
	}

	assertFault := func(name string, call func() error) {
		t.Helper()
		errCh := make(chan error, 1)
		go func() { errCh <- call() }()
		fault := decodeServiceFaultFromPipe(t, clientConn)
		if err := <-errCh; err != nil {
			t.Fatalf("%s returned error: %v", name, err)
		}
		if fault.ServiceResult != ua.BadSubscriptionIDInvalid {
			t.Fatalf("%s fault = %s, want %s", name, fault.ServiceResult, ua.BadSubscriptionIDInvalid)
		}
	}

	assertFault("CreateMonitoredItems", func() error {
		return srv.handleCreateMonitoredItems(attackerCh, 1, &ua.CreateMonitoredItemsRequest{
			RequestHeader:      reqHeader,
			SubscriptionID:     ownerSub.id,
			TimestampsToReturn: ua.TimestampsToReturnBoth,
			ItemsToCreate: []ua.MonitoredItemCreateRequest{{
				ItemToMonitor:  ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDValue},
				MonitoringMode: ua.MonitoringModeDisabled,
			}},
		})
	})

	assertFault("SetMonitoringMode", func() error {
		return srv.handleSetMonitoringMode(attackerCh, 2, &ua.SetMonitoringModeRequest{
			RequestHeader:    reqHeader,
			SubscriptionID:   ownerSub.id,
			MonitoringMode:   ua.MonitoringModeReporting,
			MonitoredItemIDs: []uint32{ownerItem.ID()},
		})
	})

	assertFault("SetTriggering", func() error {
		return srv.handleSetTriggering(attackerCh, 3, &ua.SetTriggeringRequest{
			RequestHeader:    reqHeader,
			SubscriptionID:   ownerSub.id,
			TriggeringItemID: ownerItem.ID(),
			LinksToAdd:       []uint32{ownerItem.ID()},
		})
	})

	assertFault("DeleteMonitoredItems", func() error {
		return srv.handleDeleteMonitoredItems(attackerCh, 4, &ua.DeleteMonitoredItemsRequest{
			RequestHeader:    reqHeader,
			SubscriptionID:   ownerSub.id,
			MonitoredItemIDs: []uint32{ownerItem.ID()},
		})
	})

	assertFault("Republish", func() error {
		return srv.handleRepublish(attackerCh, 5, &ua.RepublishRequest{
			RequestHeader:            reqHeader,
			SubscriptionID:           ownerSub.id,
			RetransmitSequenceNumber: 42,
		})
	})

	// Seed a pending stateChange on attacker so handlePublish writes a PublishResponse
	// immediately with the ACK Results array.
	attacker.stateChanges <- &stateChangeOp{
		subscriptionId: 999999,
		message:        ua.NotificationMessage{SequenceNumber: 1, PublishTime: time.Now()},
	}
	pubErr := make(chan error, 1)
	go func() {
		pubErr <- srv.handlePublish(attackerCh, 6, &ua.PublishRequest{
			RequestHeader: reqHeader,
			SubscriptionAcknowledgements: []ua.SubscriptionAcknowledgement{{
				SubscriptionID: ownerSub.id,
				SequenceNumber: 42,
			}},
		})
	}()
	pubNodeID, pubBody := readServiceResponseFromPipe(t, clientConn)
	if err := <-pubErr; err != nil {
		t.Fatalf("handlePublish returned error: %v", err)
	}
	if pubNodeID != ua.ObjectIDPublishResponseEncodingDefaultBinary {
		t.Fatalf("publish response NodeID = %v, want PublishResponse", pubNodeID)
	}
	dec := ua.NewBinaryDecoder(bytes.NewReader(pubBody), ua.NewEncodingContext())
	var unused ua.NodeID
	if err := dec.ReadNodeID(&unused); err != nil {
		t.Fatal(err)
	}
	pubRes := new(ua.PublishResponse)
	if err := dec.Decode(pubRes); err != nil {
		t.Fatalf("decode PublishResponse: %v", err)
	}
	if len(pubRes.Results) != 1 || pubRes.Results[0] != ua.BadSubscriptionIDInvalid {
		t.Fatalf("Publish ACK results = %v, want [%s]", pubRes.Results, ua.BadSubscriptionIDInvalid)
	}

	// Owner's monitored item and unacknowledged message must remain intact.
	if _, ok := ownerSub.FindItem(ownerItem.ID()); !ok {
		t.Fatal("attacker deleted owner's monitored item")
	}
	if found, err := ownerSub.republish(42, func(ua.NotificationMessage) error { return nil }); err != nil || !found {
		t.Fatalf("attacker acknowledged/removed owner's retransmission entry: found=%v err=%v", found, err)
	}
}

func TestExpiredSubscriptionsDoNotBlockPublishOrShutdownWhenStateChangesFull(t *testing.T) {
	srv := newForkUnitServer()
	srv.closing = make(chan struct{})
	session := newForkSession(srv, "stalled-client")
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}

	const subCount = 70 // exceeds cap(session.stateChanges) == 64
	subs := make([]*Subscription, 0, subCount)
	for i := 0; i < subCount; i++ {
		sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		if err := srv.subscriptionManager.Add(sub); err != nil {
			t.Fatal(err)
		}
		sub.Lock()
		sub.keepAliveCount = sub.maxKeepAliveCount
		sub.lifetimeCount = sub.maxLifetimeCount - 1
		sub.Unlock()
		subs = append(subs, sub)
	}

	done := make(chan struct{})
	go func() {
		now := time.Now().UTC()
		for _, sub := range subs {
			_ = sub.publish(now)
		}
		for _, sub := range subs {
			sub.Delete()
		}
		_ = srv.Close()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expired subscription publish/Delete/Server.Close deadlocked with full stateChanges channel")
	}

	if got := srv.subscriptionManager.Len(); got != 0 {
		t.Fatalf("remaining subscriptions = %d, want 0", got)
	}
	if got := len(session.stateChanges); got != cap(session.stateChanges) {
		t.Fatalf("stateChanges len = %d, want full buffer %d", got, cap(session.stateChanges))
	}
}

func TestSessionTimeoutAndAbnormalCloseCleanUpSubscriptions(t *testing.T) {
	t.Run("session timeout deletes owned subscriptions", func(t *testing.T) {
		var events []SessionEvent
		srv := newForkUnitServer()
		srv.sessionEventHandler = func(event SessionEvent) { events = append(events, event) }
		session := newForkSession(srv, "expiring")
		if err := srv.sessionManager.Add(session); err != nil {
			t.Fatal(err)
		}
		sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		if err := srv.subscriptionManager.Add(sub); err != nil {
			t.Fatal(err)
		}
		session.SetLastAccess(time.Now().Add(-2 * time.Minute))

		srv.sessionManager.checkForExpiredSessions()

		if got := srv.sessionManager.Len(); got != 0 {
			t.Fatalf("sessions remaining = %d, want 0", got)
		}
		if got := srv.subscriptionManager.Len(); got != 0 {
			t.Fatalf("subscriptions remaining after session timeout = %d, want 0", got)
		}
		sub.RLock()
		deleted := sub.deleted
		sub.RUnlock()
		if !deleted {
			t.Fatal("subscription was not marked deleted on session timeout")
		}
		if len(events) < 2 || events[len(events)-1].Kind != SessionClosed || events[len(events)-1].Reason != SessionCloseReasonTimeout {
			t.Fatalf("unexpected events = %#v", events)
		}
	})

	t.Run("abnormal close deletes owned subscriptions", func(t *testing.T) {
		srv := newForkUnitServer()
		session := newForkSession(srv, "closing")
		if err := srv.sessionManager.Add(session); err != nil {
			t.Fatal(err)
		}
		sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		if err := srv.subscriptionManager.Add(sub); err != nil {
			t.Fatal(err)
		}

		srv.sessionManager.DeleteWithReason(session, SessionCloseReasonServerShutdown)

		if got := srv.subscriptionManager.Len(); got != 0 {
			t.Fatalf("subscriptions remaining after DeleteWithReason = %d, want 0", got)
		}
		sub.RLock()
		deleted := sub.deleted
		sub.RUnlock()
		if !deleted {
			t.Fatal("subscription was not marked deleted on DeleteWithReason")
		}
	})
}

func encryptTestPasswordOAEP(t *testing.T, pub *rsa.PublicKey, password string, nonce []byte) []byte {
	t.Helper()
	var plain bytes.Buffer
	_ = binary.Write(&plain, binary.LittleEndian, uint32(len(password)+len(nonce)))
	plain.WriteString(password)
	plain.Write(nonce)
	maxBlock := pub.Size() - 42
	var out bytes.Buffer
	data := plain.Bytes()
	for len(data) > 0 {
		chunk := data
		if len(chunk) > maxBlock {
			chunk = data[:maxBlock]
		}
		data = data[len(chunk):]
		ct, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, chunk, []byte{})
		if err != nil {
			t.Fatal(err)
		}
		out.Write(ct)
	}
	return out.Bytes()
}

func TestDecryptUserNamePasswordAndAntiReplayNonce(t *testing.T) {
	priv, _ := generateTestRSACert(t, "auth-server")
	nonce := bytes.Repeat([]byte{0xAB}, nonceLength)
	decrypt := func(block []byte) ([]byte, error) {
		return rsa.DecryptOAEP(sha1.New(), rand.Reader, priv, block, []byte{})
	}

	// Valid password > 96 bytes (exercises raised 1024-byte limit & multi-block decryption)
	longPassword := string(bytes.Repeat([]byte("P"), 512))
	cipherBytes := encryptTestPasswordOAEP(t, &priv.PublicKey, longPassword, nonce)
	got, status := decryptUserNamePassword(priv, cipherBytes, nonce, decrypt)
	if status != ua.Good || got != longPassword {
		t.Fatalf("decryptUserNamePassword(long) = (%d bytes, %s), want 512 bytes Good", len(got), status)
	}

	// Wrong nonce must be rejected (anti-replay)
	otherNonce := bytes.Repeat([]byte{0xCD}, nonceLength)
	if _, status := decryptUserNamePassword(priv, cipherBytes, otherNonce, decrypt); status != ua.BadIdentityTokenRejected {
		t.Fatalf("replay nonce status = %s, want %s", status, ua.BadIdentityTokenRejected)
	}

	// Non-block-aligned or empty ciphertext must be rejected
	if _, status := decryptUserNamePassword(priv, cipherBytes[:len(cipherBytes)-1], nonce, decrypt); status != ua.BadIdentityTokenRejected {
		t.Fatalf("unaligned ciphertext status = %s, want %s", status, ua.BadIdentityTokenRejected)
	}
	if _, status := decryptUserNamePassword(priv, nil, nonce, decrypt); status != ua.BadIdentityTokenRejected {
		t.Fatalf("empty ciphertext status = %s, want %s", status, ua.BadIdentityTokenRejected)
	}

	// Oversized password (>1024 bytes) must be rejected
	tooLong := string(bytes.Repeat([]byte("X"), 1025))
	tooLongCipher := encryptTestPasswordOAEP(t, &priv.PublicKey, tooLong, nonce)
	if _, status := decryptUserNamePassword(priv, tooLongCipher, nonce, decrypt); status != ua.BadIdentityTokenRejected {
		t.Fatalf("oversized password status = %s, want %s", status, ua.BadIdentityTokenRejected)
	}

	// Non-StatusCode authenticator error must return ServiceFault(BadIdentityTokenRejected) without panicking
	srv := newForkUnitServer()
	srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
	srv.anonymousIdentityAuthenticator = AuthenticateAnonymousIdentityFunc(func(ua.AnonymousIdentity, string, string) error {
		return errors.New("authenticator backend failure")
	})
	session := newForkSession(srv, "auth-err")
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	ch := newPipeChannel(srv, serverConn)
	ch.opened = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone
	ch.localEndpoint = ua.EndpointDescription{
		EndpointURL: "opc.tcp://localhost:4840",
		UserIdentityTokens: []ua.UserTokenPolicy{{
			PolicyID:          "anon",
			TokenType:         ua.UserTokenTypeAnonymous,
			SecurityPolicyURI: ua.SecurityPolicyURINone,
		}},
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.handleActivateSession(ch, 1, &ua.ActivateSessionRequest{
			RequestHeader: ua.RequestHeader{
				AuthenticationToken: session.AuthenticationToken(),
				Timestamp:           time.Now(),
				RequestHandle:       1,
			},
			UserIdentityToken: ua.AnonymousIdentityToken{PolicyID: "anon"},
		})
	}()
	fault := decodeServiceFaultFromPipe(t, clientConn)
	if err := <-errCh; err != nil {
		t.Fatalf("handleActivateSession returned error: %v", err)
	}
	if fault.ServiceResult != ua.BadIdentityTokenRejected {
		t.Fatalf("authenticator non-StatusCode fault = %s, want %s", fault.ServiceResult, ua.BadIdentityTokenRejected)
	}
}

type notifyIOConn struct {
	net.Conn
	readOnce    sync.Once
	readEntered chan struct{}
	writeOnce   sync.Once
	writeEnter  chan struct{}
}

func newNotifyIOConn(c net.Conn) *notifyIOConn {
	return &notifyIOConn{
		Conn:        c,
		readEntered: make(chan struct{}),
		writeEnter:  make(chan struct{}),
	}
}

func (c *notifyIOConn) Read(p []byte) (int, error) {
	c.readOnce.Do(func() { close(c.readEntered) })
	return c.Conn.Read(p)
}

func (c *notifyIOConn) Write(p []byte) (int, error) {
	c.writeOnce.Do(func() { close(c.writeEnter) })
	return c.Conn.Write(p)
}

func TestIdleOpenHandshakeUnblocksOnServerClose(t *testing.T) {
	srv := newForkUnitServer()
	srv.closing = make(chan struct{})
	srv.maxBufferSize = defaultMaxBufferSize
	srv.maxMessageSize = defaultMaxMessageSize
	srv.maxChunkCount = defaultMaxChunkCount

	rawServerConn, clientConn := net.Pipe()
	defer clientConn.Close()
	serverConn := newNotifyIOConn(rawServerConn)

	var wg sync.WaitGroup
	wg.Add(1)
	go srv.handleConnection(serverConn, &wg)

	select {
	case <-serverConn.readEntered:
	case <-time.After(time.Second):
		t.Fatal("handleConnection did not enter Open() read")
	}

	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("idle TCP connection blocked Open() handshake instead of cancelling on Server.Close()")
	}
}

func decodeServiceResponseFromPipe(t *testing.T, conn net.Conn, wantNodeID ua.NodeID, dst any) {
	t.Helper()
	nodeID, body := readServiceResponseFromPipe(t, conn)
	if nodeID != wantNodeID {
		t.Fatalf("response NodeID = %v, want %v", nodeID, wantNodeID)
	}
	dec := ua.NewBinaryDecoder(bytes.NewReader(body), ua.NewEncodingContext())
	var unused ua.NodeID
	if err := dec.ReadNodeID(&unused); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(dst); err != nil {
		t.Fatalf("decode response %T: %v", dst, err)
	}
}

func generateTestRSACertWithURI(t *testing.T, cn, appURI string) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(appURI)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(10),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		URIs:         []*url.URL{u},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, der
}

func TestBrowseNextShortContinuationPointAndWorkerPoolPanicRecovery(t *testing.T) {
	srv := newForkUnitServer()
	srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
	srv.workerpool = workerpool.New(2)
	defer srv.workerpool.StopWait()

	session := newForkSession(srv, "cp-and-panic")
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	ch := newPipeChannel(srv, serverConn)
	ch.opened = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone
	session.SetSecureChannelId(ch.ChannelID())

	t.Run("BrowseNext rejects 1-3 and 5-byte continuation points without panic", func(t *testing.T) {
		for _, cp := range [][]byte{{}, {0x01}, {0x01, 0x02}, {0x01, 0x02, 0x03}, {0x01, 0x02, 0x03, 0x04, 0x05}} {
			if _, _, ok := session.removeBrowseContinuationPoint(cp); ok {
				t.Fatalf("removeBrowseContinuationPoint(len=%d) = true, want false", len(cp))
			}
		}

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.handleBrowseNext(ch, 1, &ua.BrowseNextRequest{
				RequestHeader: ua.RequestHeader{
					AuthenticationToken: session.AuthenticationToken(),
					Timestamp:           time.Now(),
					RequestHandle:       1,
				},
				ContinuationPoints: []ua.ByteString{
					ua.ByteString([]byte{0x01}),
					ua.ByteString([]byte{0x01, 0x02}),
					ua.ByteString([]byte{0x01, 0x02, 0x03}),
					ua.ByteString([]byte{0x01, 0x02, 0x03, 0x04, 0x05}),
				},
			})
		}()
		var resp ua.BrowseNextResponse
		decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDBrowseNextResponseEncodingDefaultBinary, &resp)
		if err := <-errCh; err != nil {
			t.Fatalf("handleBrowseNext err = %v", err)
		}
		if len(resp.Results) != 4 {
			t.Fatalf("len(Results) = %d, want 4", len(resp.Results))
		}
		for i, res := range resp.Results {
			if res.StatusCode != ua.BadContinuationPointInvalid {
				t.Fatalf("Results[%d].StatusCode = %s, want %s", i, res.StatusCode, ua.BadContinuationPointInvalid)
			}
		}
	})

	t.Run("workerpool Read panic recovers with BadInternalError without hanging", func(t *testing.T) {
		panicNodeID := ua.NewNodeIDString(2, "panic-read-node")
		okNodeID := ua.NewNodeIDString(2, "ok-read-node")

		panicNode := NewVariableNode(
			srv, panicNodeID, ua.NewQualifiedName(2, "panic-read-node"), ua.NewLocalizedText("panic", ""), ua.LocalizedText{},
			nil, nil, ua.NewDataValue(uint32(1), ua.Good, time.Time{}, 0, time.Now(), 0),
			ua.DataTypeIDUInt32, ua.ValueRankScalar, nil, ua.AccessLevelsCurrentRead, 0, false, nil,
		)
		panicNode.SetReadValueHandler(func(*Session, ua.ReadValueID) ua.DataValue {
			panic("simulated read handler panic")
		})
		okNode := NewVariableNode(
			srv, okNodeID, ua.NewQualifiedName(2, "ok-read-node"), ua.NewLocalizedText("ok", ""), ua.LocalizedText{},
			nil, nil, ua.NewDataValue(uint32(99), ua.Good, time.Time{}, 0, time.Now(), 0),
			ua.DataTypeIDUInt32, ua.ValueRankScalar, nil, ua.AccessLevelsCurrentRead, 0, false, nil,
		)
		if err := srv.namespaceManager.AddNode(panicNode); err != nil {
			t.Fatal(err)
		}
		if err := srv.namespaceManager.AddNode(okNode); err != nil {
			t.Fatal(err)
		}

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.handleRead(ch, 2, &ua.ReadRequest{
				RequestHeader: ua.RequestHeader{
					AuthenticationToken: session.AuthenticationToken(),
					Timestamp:           time.Now(),
					RequestHandle:       2,
				},
				TimestampsToReturn: ua.TimestampsToReturnBoth,
				NodesToRead: []ua.ReadValueID{
					{NodeID: panicNodeID, AttributeID: ua.AttributeIDValue},
					{NodeID: okNodeID, AttributeID: ua.AttributeIDValue},
				},
			})
		}()

		var resp ua.ReadResponse
		decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDReadResponseEncodingDefaultBinary, &resp)
		if err := <-errCh; err != nil {
			t.Fatalf("handleRead err = %v", err)
		}
		if len(resp.Results) != 2 {
			t.Fatalf("len(Results) = %d, want 2", len(resp.Results))
		}
		if resp.Results[0].StatusCode != ua.BadInternalError {
			t.Fatalf("panicking Read slot status = %s, want %s", resp.Results[0].StatusCode, ua.BadInternalError)
		}
		if resp.Results[1].StatusCode != ua.Good || resp.Results[1].Value != uint32(99) {
			t.Fatalf("sibling Read slot = %#v, want Good/99", resp.Results[1])
		}
	})

	t.Run("workerpool Call panic recovers with BadInternalError without hanging", func(t *testing.T) {
		srv.rolePermissions = []ua.RolePermissionType{{
			RoleID:      ua.ObjectIDWellKnownRoleAnonymous,
			Permissions: ua.PermissionTypeBrowse | ua.PermissionTypeRead | ua.PermissionTypeWrite | ua.PermissionTypeCall,
		}}
		objID := ua.NewNodeIDString(2, "panic-obj")
		methodID := ua.NewNodeIDString(2, "panic-method")
		objNode := NewObjectNode(srv, objID, ua.NewQualifiedName(2, "panic-obj"), ua.NewLocalizedText("obj", ""), ua.LocalizedText{}, nil, nil, 0)
		methodNode := NewMethodNode(srv, methodID, ua.NewQualifiedName(2, "panic-method"), ua.NewLocalizedText("m", ""), ua.LocalizedText{}, nil, []ua.Reference{
			ua.NewReference(ua.ReferenceTypeIDHasComponent, true, ua.NewExpandedNodeID(objID)),
		}, true)
		methodNode.SetCallMethodHandler(func(*Session, ua.CallMethodRequest) ua.CallMethodResult {
			panic("simulated method panic")
		})
		if err := srv.namespaceManager.AddNode(objNode); err != nil {
			t.Fatal(err)
		}
		if err := srv.namespaceManager.AddNode(methodNode); err != nil {
			t.Fatal(err)
		}

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.handleCall(ch, 3, &ua.CallRequest{
				RequestHeader: ua.RequestHeader{
					AuthenticationToken: session.AuthenticationToken(),
					Timestamp:           time.Now(),
					RequestHandle:       3,
				},
				MethodsToCall: []ua.CallMethodRequest{{ObjectID: objID, MethodID: methodID}},
			})
		}()

		var resp ua.CallResponse
		decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDCallResponseEncodingDefaultBinary, &resp)
		if err := <-errCh; err != nil {
			t.Fatalf("handleCall err = %v", err)
		}
		if len(resp.Results) != 1 || resp.Results[0].StatusCode != ua.BadInternalError {
			t.Fatalf("panicking Call result = %#v, want BadInternalError", resp.Results)
		}
	})
}

func TestServerCloseDoesNotDeadlockOnBlockedPublishWrite(t *testing.T) {
	var eventsMu sync.Mutex
	var events []SessionEvent

	srv := newForkUnitServer()
	srv.closing = make(chan struct{})
	srv.sessionEventHandler = func(ev SessionEvent) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	nodeID := ua.NewNodeIDString(2, "slow-client-var")
	node := NewVariableNode(
		srv, nodeID, ua.NewQualifiedName(2, "slow-client-var"), ua.NewLocalizedText("v", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue(uint32(7), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
		ua.AccessLevelsCurrentRead, 0, false, nil,
	)
	if err := srv.namespaceManager.AddNode(node); err != nil {
		t.Fatal(err)
	}

	session := newForkSession(srv, "slow-peer")
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}
	sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
	if err := srv.subscriptionManager.Add(sub); err != nil {
		t.Fatal(err)
	}
	item := NewDataChangeMonitoredItem(
		sub, node, ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDValue}, ua.MonitoringModeDisabled,
		ua.MonitoringParameters{ClientHandle: 1, SamplingInterval: 250, QueueSize: 2, DiscardOldest: true},
		ua.TimestampsToReturnBoth, 0,
	)
	if !sub.AppendItem(item) {
		t.Fatal("failed to append monitored item")
	}
	item.Lock()
	item.monitoringMode = ua.MonitoringModeReporting
	item.enqueue(ua.NewDataValue(uint32(8), ua.Good, time.Now(), 0, time.Now(), 0))
	item.Unlock()

	rawServerConn, clientConn := net.Pipe()
	defer clientConn.Close()
	serverConn := newNotifyIOConn(rawServerConn)
	ch := newPipeChannel(srv, serverConn)
	ch.opened = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone

	// Wire closing cancellation just like handleConnectionBody does.
	go func() {
		<-srv.closing
		_ = ch.Close()
	}()

	ch.tokenExpiration = time.Now().Add(time.Minute)
	session.SetSecureChannelId(ch.ChannelID())
	err := session.addPublishRequest(ch, 10, &ua.PublishRequest{
		RequestHeader: ua.RequestHeader{
			AuthenticationToken: session.AuthenticationToken(),
			Timestamp:           time.Now(),
			TimeoutHint:         60_000,
			RequestHandle:       10,
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	publishDone := make(chan error, 1)
	go func() {
		publishDone <- sub.publish(time.Now().Add(time.Second))
	}()

	// Deterministically wait until publish() has released sub.Lock() and entered ch.Write().
	select {
	case <-serverConn.writeEnter:
	case <-time.After(2 * time.Second):
		t.Fatal("publish() did not enter blocked socket write")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- srv.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Server.Close() err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Server.Close() deadlocked while publish() was blocked on socket write")
	}

	select {
	case <-publishDone:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked publish() did not unblock after Server.Close() closed the channel")
	}

	if got := srv.subscriptionManager.Len(); got != 0 {
		t.Fatalf("remaining subscriptions = %d, want 0", got)
	}
	eventsMu.Lock()
	defer eventsMu.Unlock()
	if len(events) == 0 || events[len(events)-1].Kind != SessionClosed || events[len(events)-1].Reason != SessionCloseReasonServerShutdown {
		t.Fatalf("expected final SessionClosed(server_shutdown) event, got %#v", events)
	}
}

func TestMonitoredItemDiagnosticPollResendDataAndSetTriggeringNoDeadlock(t *testing.T) {
	srv := newForkUnitServer()
	srv.closing = make(chan struct{})
	srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
	srv.scheduler = NewScheduler(srv)

	session := newForkSession(srv, "diag-and-trigger")
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}
	sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
	if err := srv.subscriptionManager.Add(sub); err != nil {
		t.Fatal(err)
	}

	// Node whose ReadValueHandler acquires Subscription/Session locks (like SubscriptionDiagnosticsArray).
	var readSeq atomic.Uint32
	diagNodeID := ua.NewNodeIDString(2, "diag-like-var")
	diagNode := NewVariableNode(
		srv, diagNodeID, ua.NewQualifiedName(2, "diag-like-var"), ua.NewLocalizedText("diag", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue(uint32(0), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
		ua.AccessLevelsCurrentRead, 0, false, nil,
	)
	diagNode.SetReadValueHandler(func(*Session, ua.ReadValueID) ua.DataValue {
		_ = sub.diagnosticsSnapshot()
		_ = session.diagnosticsSnapshot()
		return ua.NewDataValue(readSeq.Add(1), ua.Good, time.Now(), 0, time.Now(), 0)
	})
	if err := srv.namespaceManager.AddNode(diagNode); err != nil {
		t.Fatal(err)
	}

	itemA := NewDataChangeMonitoredItem(
		sub, diagNode, ua.ReadValueID{NodeID: diagNodeID, AttributeID: ua.AttributeIDValue}, ua.MonitoringModeReporting,
		ua.MonitoringParameters{ClientHandle: 1, SamplingInterval: 250, QueueSize: 2, DiscardOldest: true},
		ua.TimestampsToReturnBoth, 0,
	)
	itemB := NewDataChangeMonitoredItem(
		sub, diagNode, ua.ReadValueID{NodeID: diagNodeID, AttributeID: ua.AttributeIDValue}, ua.MonitoringModeSampling,
		ua.MonitoringParameters{ClientHandle: 2, SamplingInterval: 250, QueueSize: 2, DiscardOldest: true},
		ua.TimestampsToReturnBoth, 0,
	)
	if !sub.AppendItem(itemA) || !sub.AppendItem(itemB) {
		t.Fatal("failed to append monitored items")
	}
	defer sub.Delete()

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	ch := newPipeChannel(srv, serverConn)
	ch.opened = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone
	session.SetSecureChannelId(ch.ChannelID())

	// Self-triggering (A->A) must be rejected; duplicate links (A->B, A->B) must deduplicate.
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.handleSetTriggering(ch, 1, &ua.SetTriggeringRequest{
			RequestHeader: ua.RequestHeader{
				AuthenticationToken: session.AuthenticationToken(),
				Timestamp:           time.Now(),
				RequestHandle:       1,
			},
			SubscriptionID:   sub.id,
			TriggeringItemID: itemA.ID(),
			LinksToAdd:       []uint32{itemA.ID(), itemB.ID(), itemB.ID()},
		})
	}()
	var trigResp ua.SetTriggeringResponse
	decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDSetTriggeringResponseEncodingDefaultBinary, &trigResp)
	if err := <-errCh; err != nil {
		t.Fatalf("handleSetTriggering err = %v", err)
	}
	if len(trigResp.AddResults) != 3 ||
		trigResp.AddResults[0] != ua.BadMonitoredItemIDInvalid ||
		trigResp.AddResults[1] != ua.Good ||
		trigResp.AddResults[2] != ua.Good {
		t.Fatalf("SetTriggering AddResults = %#v, want [BadMonitoredItemIDInvalid, Good, Good]", trigResp.AddResults)
	}
	itemA.RLock()
	triggeredCount := len(itemA.triggeredItems)
	itemA.RUnlock()
	if triggeredCount != 1 {
		t.Fatalf("itemA.triggeredItems len = %d, want 1 (deduplicated)", triggeredCount)
	}

	// Add reverse link B->A and hammer concurrent Poll + ResendData + ForceSample to ensure zero AB-BA deadlock.
	if !itemB.AddTriggeredItem(itemA) {
		t.Fatal("failed to add reverse triggering link B->A")
	}
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				itemA.Poll()
				itemB.Poll()
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				itemA.ForceSample()
				itemB.ForceSample()
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				sub.Lock()
				sub.resend = true
				sub.Unlock()
				_ = sub.publish(time.Now().Add(time.Duration(i+1) * time.Second))
			}
		}()
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent diagnostic Poll / ResendData / cross-triggering deadlocked")
	}
}

func TestSessionEvictionAndActivateSessionSecurityBinding(t *testing.T) {
	t.Run("evicts oldest unactivated session when full and rejects when all activated", func(t *testing.T) {
		var closedReasons []SessionCloseReason
		srv := newForkUnitServer()
		srv.maxSessionCount = 2
		srv.sessionManager = &SessionManager{
			server:          srv,
			sessionsByToken: make(map[ua.NodeID]*Session),
			maxSessionCount: 2,
		}
		srv.sessionEventHandler = func(ev SessionEvent) {
			if ev.Kind == SessionClosed {
				closedReasons = append(closedReasons, ev.Reason)
			}
		}

		s1 := newForkSession(srv, "unact-1")
		s1.timeCreated = time.Now().Add(-20 * time.Second)
		s2 := newForkSession(srv, "unact-2")
		s2.timeCreated = time.Now().Add(-10 * time.Second)
		s3 := newForkSession(srv, "unact-3")

		if err := srv.sessionManager.Add(s1); err != nil {
			t.Fatal(err)
		}
		if err := srv.sessionManager.Add(s2); err != nil {
			t.Fatal(err)
		}
		// Full with unactivated sessions: s1 (oldest) must be evicted for s3.
		if err := srv.sessionManager.Add(s3); err != nil {
			t.Fatalf("expected Add(s3) to evict oldest unactivated session, got %v", err)
		}
		if _, ok := srv.sessionManager.Get(s1.AuthenticationToken()); ok {
			t.Fatal("oldest unactivated session s1 should have been evicted")
		}
		if _, ok := srv.sessionManager.Get(s2.AuthenticationToken()); !ok {
			t.Fatal("newer unactivated session s2 should still exist")
		}
		if len(closedReasons) != 1 || closedReasons[0] != SessionCloseReasonTimeout {
			t.Fatalf("eviction close reasons = %#v, want [timeout]", closedReasons)
		}

		// Once all slots are activated, adding a new session must fail with BadTooManySessions.
		s2.SetActivated(true)
		s3.SetActivated(true)
		s4 := newForkSession(srv, "overflow")
		if err := srv.sessionManager.Add(s4); err != ua.BadTooManySessions {
			t.Fatalf("Add(s4) with all activated slots err = %v, want %s", err, ua.BadTooManySessions)
		}
	})

	t.Run("unactivated session timeout capped at 30s", func(t *testing.T) {
		srv := newForkUnitServer()
		s := newForkSession(srv, "timeout-cap")
		s.timeout = 600_000
		s.SetLastAccess(time.Now().Add(-35 * time.Second))
		if !s.IsExpired() {
			t.Fatal("unactivated session idle for 35s should be expired under 30s cap")
		}
		s.SetActivated(true)
		if s.IsExpired() {
			t.Fatal("activated session idle for 35s with 600s timeout should not be expired")
		}
	})

	t.Run("CreateSession cert mismatch NaN timeout and ActivateSession security binding", func(t *testing.T) {
		srvKey, srvCert := generateTestRSACertWithURI(t, "test-srv", "urn:test:server")
		cliKeyA, cliCertA := generateTestRSACertWithURI(t, "cli-a", "urn:test:client-a")
		cliKeyB, cliCertB := generateTestRSACertWithURI(t, "cli-b", "urn:test:client-b")

		srv := newForkUnitServer()
		srv.localPrivateKey = srvKey
		srv.localCertificate = srvCert
		srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
		srv.anonymousIdentityAuthenticator = AuthenticateAnonymousIdentityFunc(func(ua.AnonymousIdentity, string, string) error {
			return nil
		})

		newSecuredPipe := func(policy string, mode ua.MessageSecurityMode, cert []byte, pub *rsa.PublicKey) (*serverSecureChannel, net.Conn, func()) {
			sc, cc := net.Pipe()
			ch := newPipeChannel(srv, sc)
			ch.opened = true
			ch.tokenID = 1
			ch.securityPolicyURI = policy
			ch.securityMode = mode
			ch.remoteCertificate = cert
			ch.remotePublicKey = pub
			ch.localEndpoint = ua.EndpointDescription{
				EndpointURL:       "opc.tcp://localhost:4840",
				SecurityPolicyURI: policy,
				SecurityMode:      mode,
				UserIdentityTokens: []ua.UserTokenPolicy{{
					PolicyID:          "anon",
					TokenType:         ua.UserTokenTypeAnonymous,
					SecurityPolicyURI: ua.SecurityPolicyURINone,
				}},
			}
			// Keep wire writes unencrypted so readServiceResponseFromPipe can decode responses directly.
			return ch, cc, func() { _ = sc.Close(); _ = cc.Close() }
		}

		// 1. CreateSession with mismatched client cert on secured channel must fail with BadSecurityChecksFailed.
		// Test using None mode on wire only after verifying securityPolicyURI check runs before signing;
		// use a secured channel with real policy URI and check ServiceFault via none-mode response frame?
		// Since ch.Write encrypts when ch.securityMode != None, set up a helper to check fault status via
		// ch.securityMode = None? Wait: CreateSession only checks ch.SecurityPolicyURI() != None!
		// Even better, check both CreateSession with policy=Basic256Sha256, mode=None? No, keep mode=SignAndEncrypt
		// by reading the raw response or testing with a direct session for ActivateSession.
		// For CreateSession, ch.Write only encrypts when ch.securityMode == Sign or SignAndEncrypt!
		// Let's test CreateSession cert mismatch with mode=None (still policy=Basic256Sha256) so pipe decode is trivial,
		// and also test NaN timeout on a None channel.
		chMismatch, ccMismatch, cleanupMismatch := newSecuredPipe(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeNone, cliCertA, &cliKeyA.PublicKey)
		defer cleanupMismatch()
		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.handleCreateSession(chMismatch, 1, &ua.CreateSessionRequest{
				RequestHeader:     ua.RequestHeader{Timestamp: time.Now(), RequestHandle: 1},
				ClientDescription: ua.ApplicationDescription{ApplicationURI: "urn:test:client-a"},
				ClientCertificate: ua.ByteString(cliCertB),
				ClientNonce:       ua.ByteString(bytes.Repeat([]byte{0x11}, nonceLength)),
			})
		}()
		fault := decodeServiceFaultFromPipe(t, ccMismatch)
		if err := <-errCh; err != nil {
			t.Fatalf("handleCreateSession mismatch err = %v", err)
		}
		if fault.ServiceResult != ua.BadSecurityChecksFailed {
			t.Fatalf("CreateSession cert mismatch fault = %s, want %s", fault.ServiceResult, ua.BadSecurityChecksFailed)
		}

		// 2. CreateSession sanitizes NaN and +Inf RequestedSessionTimeout.
		chCreate, ccCreate, cleanupCreate := newSecuredPipe(ua.SecurityPolicyURINone, ua.MessageSecurityModeNone, nil, nil)
		defer cleanupCreate()
		go func() {
			errCh <- srv.handleCreateSession(chCreate, 2, &ua.CreateSessionRequest{
				RequestHeader:           ua.RequestHeader{Timestamp: time.Now(), RequestHandle: 2},
				SessionName:             "nan-timeout",
				RequestedSessionTimeout: math.NaN(),
			})
		}()
		var createResp ua.CreateSessionResponse
		decodeServiceResponseFromPipe(t, ccCreate, ua.ObjectIDCreateSessionResponseEncodingDefaultBinary, &createResp)
		if err := <-errCh; err != nil {
			t.Fatalf("handleCreateSession NaN err = %v", err)
		}
		if math.IsNaN(createResp.RevisedSessionTimeout) || createResp.RevisedSessionTimeout != minSessionTimeout {
			t.Fatalf("RevisedSessionTimeout for NaN = %v, want %v", createResp.RevisedSessionTimeout, minSessionTimeout)
		}

		// 3. Create a secured session bound to Basic256Sha256 / SignAndEncrypt / cliCertA.
		secNonce := ua.ByteString(bytes.Repeat([]byte{0x5A}, nonceLength))
		secSession := NewSession(
			srv, ua.NewNodeIDString(1, "sec-sess"), "sec-sess",
			ua.NewNodeIDString(1, "sec-tok"), secNonce, 60_000,
			ua.ApplicationDescription{ApplicationURI: "urn:test:client-a"}, "", "opc.tcp://localhost:4840",
			ua.ByteString(cliCertA), 0,
		)
		secSession.SetInitialSecurity(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt)
		if err := srv.sessionManager.Add(secSession); err != nil {
			t.Fatal(err)
		}

		// 3a. Downgrade to SecurityPolicy None -> BadSecurityPolicyRejected
		chNone, ccNone, cleanupNone := newSecuredPipe(ua.SecurityPolicyURINone, ua.MessageSecurityModeNone, nil, nil)
		defer cleanupNone()
		go func() {
			errCh <- srv.handleActivateSession(chNone, 3, &ua.ActivateSessionRequest{
				RequestHeader:     ua.RequestHeader{AuthenticationToken: secSession.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 3},
				UserIdentityToken: ua.AnonymousIdentityToken{PolicyID: "anon"},
			})
		}()
		fault = decodeServiceFaultFromPipe(t, ccNone)
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
		if fault.ServiceResult != ua.BadSecurityPolicyRejected {
			t.Fatalf("downgrade to None fault = %s, want %s", fault.ServiceResult, ua.BadSecurityPolicyRejected)
		}

		// 3b. Downgrade security mode SignAndEncrypt -> Sign -> BadSecurityModeRejected.
		// Check directly via a custom pipe channel whose mode is Sign while we verify fault using a helper
		// that writes unencrypted? Wait: sendServiceResponse checks ch.securityMode!
		// Set up symmetric keys on chSign or test via a wrapper? Better: set up a 32-byte signing key on chSign
		// or check the ServiceResult directly with a raw symmetric helper. Actually chSign with Sign mode ONLY
		// appends an HMAC without encrypting the payload! Let's configure chSign with a valid securityPolicy + key!
		setupSignedChannel := func(policy string, mode ua.MessageSecurityMode, cert []byte, pub *rsa.PublicKey) (*serverSecureChannel, net.Conn, func()) {
			ch, cc, cleanup := newSecuredPipe(policy, mode, cert, pub)
			ch.securityPolicy = new(ua.SecurityPolicyBasic256Sha256)
			ch.symSignHMAC = hmac.New(sha256.New, bytes.Repeat([]byte{0x01}, 32))
			ch.symEncryptingBlockCipher, _ = aes.NewCipher(bytes.Repeat([]byte{0x02}, 32))
			ch.localInitializationVector = bytes.Repeat([]byte{0x03}, 16)
			return ch, cc, cleanup
		}
		readMaybeSignedFault := func(cc net.Conn, mode ua.MessageSecurityMode) ua.StatusCode {
			var header [8]byte
			if _, err := io.ReadFull(cc, header[:]); err != nil {
				t.Fatalf("read header: %v", err)
			}
			msgLen := int(binary.LittleEndian.Uint32(header[4:8]))
			rest := make([]byte, msgLen-8)
			if _, err := io.ReadFull(cc, rest); err != nil {
				t.Fatalf("read body: %v", err)
			}
			var body []byte
			if mode == ua.MessageSecurityModeSignAndEncrypt {
				// Decrypt symmetric payload starting at rest[8:] (after channelID(4)+tokenID(4))
				block, _ := aes.NewCipher(bytes.Repeat([]byte{0x02}, 32))
				dec := cipher.NewCBCDecrypter(block, bytes.Repeat([]byte{0x03}, 16))
				plain := make([]byte, len(rest)-8)
				dec.CryptBlocks(plain, rest[8:])
				// seqHeader(8) + body + padding + sig(32)
				body = plain[8:]
			} else {
				// channelID(4) + tokenID(4) + seqNum(4) + reqID(4) = 16 bytes before body
				body = rest[16:]
			}
			dec := ua.NewBinaryDecoder(bytes.NewReader(body), ua.NewEncodingContext())
			var nodeID ua.NodeID
			if err := dec.ReadNodeID(&nodeID); err != nil {
				t.Fatalf("read nodeID: %v", err)
			}
			if nodeID == ua.ObjectIDActivateSessionResponseEncodingDefaultBinary {
				return ua.Good
			}
			if nodeID != ua.ObjectIDServiceFaultEncodingDefaultBinary {
				t.Fatalf("unexpected response NodeID %v", nodeID)
			}
			fault := new(ua.ServiceFault)
			if err := dec.Decode(fault); err != nil {
				t.Fatalf("decode fault: %v", err)
			}
			return fault.ServiceResult
		}

		chSign, ccSign, cleanupSign := setupSignedChannel(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSign, cliCertA, &cliKeyA.PublicKey)
		defer cleanupSign()
		go func() {
			errCh <- srv.handleActivateSession(chSign, 4, &ua.ActivateSessionRequest{
				RequestHeader:     ua.RequestHeader{AuthenticationToken: secSession.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 4},
				UserIdentityToken: ua.AnonymousIdentityToken{PolicyID: "anon"},
			})
		}()
		if got := readMaybeSignedFault(ccSign, ua.MessageSecurityModeSign); got != ua.BadSecurityModeRejected {
			t.Fatalf("mode downgrade SignAndEncrypt->Sign status = %s, want %s", got, ua.BadSecurityModeRejected)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}

		// 3c. Certificate mismatch on SignAndEncrypt -> BadSecurityChecksFailed.
		chWrongCert, ccWrongCert, cleanupWrongCert := setupSignedChannel(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt, cliCertB, &cliKeyB.PublicKey)
		defer cleanupWrongCert()
		go func() {
			errCh <- srv.handleActivateSession(chWrongCert, 5, &ua.ActivateSessionRequest{
				RequestHeader:     ua.RequestHeader{AuthenticationToken: secSession.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 5},
				UserIdentityToken: ua.AnonymousIdentityToken{PolicyID: "anon"},
			})
		}()
		if got := readMaybeSignedFault(ccWrongCert, ua.MessageSecurityModeSignAndEncrypt); got != ua.BadSecurityChecksFailed {
			t.Fatalf("ActivateSession cert mismatch status = %s, want %s", got, ua.BadSecurityChecksFailed)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}

		// 3d. Matching cert but invalid signature -> BadApplicationSignatureInvalid.
		chGoodCert, ccGoodCert, cleanupGoodCert := setupSignedChannel(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt, cliCertA, &cliKeyA.PublicKey)
		defer cleanupGoodCert()
		go func() {
			errCh <- srv.handleActivateSession(chGoodCert, 6, &ua.ActivateSessionRequest{
				RequestHeader:     ua.RequestHeader{AuthenticationToken: secSession.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 6},
				ClientSignature:   ua.SignatureData{Algorithm: ua.RsaSha256Signature, Signature: ua.ByteString([]byte("bad-sig"))},
				UserIdentityToken: ua.AnonymousIdentityToken{PolicyID: "anon"},
			})
		}()
		if got := readMaybeSignedFault(ccGoodCert, ua.MessageSecurityModeSignAndEncrypt); got != ua.BadApplicationSignatureInvalid {
			t.Fatalf("ActivateSession invalid signature status = %s, want %s", got, ua.BadApplicationSignatureInvalid)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
		if secSession.Activated() {
			t.Fatal("session should remain unactivated after failed ActivateSession")
		}

		// 3e. Matching cert + valid RSA-SHA256 signature -> Good and session.Activated() == true!
		h := crypto.SHA256.New()
		h.Write(srv.LocalCertificate())
		h.Write([]byte(secSession.SessionNonce()))
		sig, err := rsa.SignPKCS1v15(rand.Reader, cliKeyA, crypto.SHA256, h.Sum(nil))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			errCh <- srv.handleActivateSession(chGoodCert, 7, &ua.ActivateSessionRequest{
				RequestHeader:     ua.RequestHeader{AuthenticationToken: secSession.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 7},
				ClientSignature:   ua.SignatureData{Algorithm: ua.RsaSha256Signature, Signature: ua.ByteString(sig)},
				UserIdentityToken: ua.AnonymousIdentityToken{PolicyID: "anon"},
			})
		}()
		if got := readMaybeSignedFault(ccGoodCert, ua.MessageSecurityModeSignAndEncrypt); got != ua.Good {
			t.Fatalf("ActivateSession valid secured request status = %s, want Good", got)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
		if !secSession.Activated() {
			t.Fatal("session should be marked activated after successful ActivateSession")
		}
	})
}

func TestDisabledBasic128Rsa15RejectedBeforeDecrypt(t *testing.T) {
	_, cliCert := generateTestRSACert(t, "oracle-client")
	srv := newForkUnitServer()
	srv.endpointURL = "opc.tcp://localhost:4840"
	srv.closing = make(chan struct{})
	// Configure only Basic256Sha256 (Basic128Rsa15 is disabled).
	srv.endpointProfiles = []EndpointProfile{{
		SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256,
		SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
		AllowAnonymous:    true,
	}}
	// Leave localPrivateKey nil so any attempt to decrypt would panic.
	srv.localPrivateKey = nil

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	ch := newPipeChannel(srv, serverConn)

	frame := buildOpenFrame(0, ua.SecurityPolicyURIBasic128Rsa15, cliCert, nil, make([]byte, 256))
	go func() { _, _ = clientConn.Write(frame) }()
	_, _, err := ch.readRequest()
	if err != ua.BadSecurityPolicyRejected {
		t.Fatalf("disabled Basic128Rsa15 readRequest() err = %v, want %s", err, ua.BadSecurityPolicyRejected)
	}
}

type stubPollListener struct {
	id int
}

func (*stubPollListener) Poll() {}

func TestSchedulerQuantizationAndPollGroupCleanup(t *testing.T) {
	srv := newForkUnitServer()
	srv.closing = make(chan struct{})
	sched := NewScheduler(srv)

	l1 := &stubPollListener{id: 1}
	l2 := &stubPollListener{id: 2}

	d1 := quantizeSamplingInterval(175*time.Millisecond, 100*time.Millisecond)
	d2 := quantizeSamplingInterval(200*time.Millisecond, 100*time.Millisecond)
	if d1 != 250*time.Millisecond || d2 != 250*time.Millisecond {
		t.Fatalf("quantizeSamplingInterval(175ms, 200ms) = (%v, %v), want (250ms, 250ms)", d1, d2)
	}

	pg1 := sched.Subscribe(175*time.Millisecond, l1)
	pg2 := sched.Subscribe(200*time.Millisecond, l2)
	if pg1 != pg2 {
		t.Fatal("listeners in same quantized bucket should share one PollGroup")
	}

	sched.Lock()
	count := len(sched.tickers)
	sched.Unlock()
	if count != 1 {
		t.Fatalf("ticker bucket count = %d, want 1", count)
	}

	sched.Unsubscribe(175*time.Millisecond, l1)
	sched.Lock()
	count = len(sched.tickers)
	sched.Unlock()
	if count != 1 {
		t.Fatalf("ticker bucket count with 1 remaining listener = %d, want 1", count)
	}

	sched.Unsubscribe(200*time.Millisecond, l2)
	sched.Lock()
	count = len(sched.tickers)
	sched.Unlock()
	if count != 0 {
		t.Fatalf("ticker bucket count after last unsubscribe = %d, want 0", count)
	}
	select {
	case <-pg1.stopCh:
	default:
		t.Fatal("PollGroup stopCh was not closed after last listener unsubscribed")
	}

	// Guard NaN and Inf sampling intervals on DataChangeMonitoredItem.
	item := &DataChangeMonitoredItem{
		srv:                            srv,
		node:                           NewVariableNode(srv, ua.NewNodeIDString(2, "si"), ua.NewQualifiedName(2, "si"), ua.NewLocalizedText("si", ""), ua.LocalizedText{}, nil, nil, ua.DataValue{}, ua.DataTypeIDInt32, ua.ValueRankScalar, nil, ua.AccessLevelsCurrentRead, 0, false, nil),
		sub:                            &Subscription{publishingInterval: 250},
		itemToMonitor:                  ua.ReadValueID{AttributeID: ua.AttributeIDValue},
		minSamplingInterval:            100,
		subscriptionPublishingInterval: 250,
	}
	item.setSamplingInterval(math.NaN())
	if math.IsNaN(item.samplingInterval) || item.samplingInterval != 250 {
		t.Fatalf("samplingInterval(NaN) = %v, want 250", item.samplingInterval)
	}
	item.setSamplingInterval(math.Inf(1))
	if math.IsInf(item.samplingInterval, 0) || item.samplingInterval != 250 {
		t.Fatalf("samplingInterval(+Inf) = %v, want 250", item.samplingInterval)
	}
	item.setSamplingInterval(maxSamplingInterval * 10)
	if item.samplingInterval != maxSamplingInterval {
		t.Fatalf("samplingInterval(huge) = %v, want %v", item.samplingInterval, maxSamplingInterval)
	}
}

type scriptReadStep struct {
	data []byte
	err  error
}

type scriptedReadConn struct {
	net.Conn
	steps []scriptReadStep
	idx   int
}

func (c *scriptedReadConn) Read(p []byte) (int, error) {
	if c.idx >= len(c.steps) {
		return 0, io.EOF
	}
	step := c.steps[c.idx]
	c.idx++
	n := copy(p, step.data)
	return n, step.err
}

func TestSecureChannelReadHandlesEOFWithDataAndZeroRead(t *testing.T) {
	srv := newForkUnitServer()

	t.Run("returns complete frame without error when Read returns n>0 and io.EOF", func(t *testing.T) {
		frame := make([]byte, 16)
		binary.LittleEndian.PutUint32(frame[0:4], ua.MessageTypeFinal)
		binary.LittleEndian.PutUint32(frame[4:8], uint32(len(frame)))
		copy(frame[8:], []byte("12345678"))

		conn := &scriptedReadConn{
			steps: []scriptReadStep{
				{data: frame[:8], err: nil},
				{data: frame[8:], err: io.EOF},
			},
		}
		ch := newPipeChannel(srv, conn)
		n, err := ch.read(ch.receiveBuffer)
		if err != nil {
			t.Fatalf("ch.read() with (n>0, io.EOF) err = %v, want nil", err)
		}
		if n != len(frame) {
			t.Fatalf("ch.read() n = %d, want %d", n, len(frame))
		}
		if !bytes.Equal(ch.receiveBuffer[:n], frame) {
			t.Fatalf("received bytes mismatch")
		}

		// Also verify exact 8-byte header completing with io.EOF.
		hdr := make([]byte, 8)
		binary.LittleEndian.PutUint32(hdr[0:4], ua.MessageTypeFinal)
		binary.LittleEndian.PutUint32(hdr[4:8], 8)
		ch2 := newPipeChannel(srv, &scriptedReadConn{steps: []scriptReadStep{{data: hdr, err: io.EOF}}})
		n, err = ch2.read(ch2.receiveBuffer)
		if err != nil || n != 8 {
			t.Fatalf("ch2.read() 8-byte EOF = (%d, %v), want (8, nil)", n, err)
		}
	})

	t.Run("returns io.ErrUnexpectedEOF on zero-byte nil-error Read", func(t *testing.T) {
		conn := &scriptedReadConn{
			steps: []scriptReadStep{{data: nil, err: nil}},
		}
		ch := newPipeChannel(srv, conn)
		_, err := ch.read(ch.receiveBuffer)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("ch.read() on (0, nil) err = %v, want %v", err, io.ErrUnexpectedEOF)
		}
	})
}

func TestHandleLatePublishRequestPreservesAckResults(t *testing.T) {
	srv := newForkUnitServer()
	session := newForkSession(srv, "late-ack")
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}
	sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 3, 0, true, 0)
	if err := srv.subscriptionManager.Add(sub); err != nil {
		t.Fatal(err)
	}
	defer sub.Delete()

	sub.Lock()
	sub.isLate = true
	sub.keepAliveCount = sub.maxKeepAliveCount
	sub.Unlock()

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	ch := newPipeChannel(srv, serverConn)
	ch.opened = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone

	session.SetSecureChannelId(ch.ChannelID())
	_ = clientConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	wantResults := []ua.StatusCode{ua.Good, ua.BadSequenceNumberUnknown, ua.BadSubscriptionIDInvalid}
	type lateRes struct {
		handled bool
		err     error
	}
	done := make(chan lateRes, 1)
	go func() {
		handled, err := sub.handleLatePublishRequest(ch, 99, &ua.PublishRequest{
			RequestHeader: ua.RequestHeader{
				AuthenticationToken: session.AuthenticationToken(),
				Timestamp:           time.Now(),
				RequestHandle:       99,
			},
		}, wantResults)
		done <- lateRes{handled, err}
	}()

	var resp ua.PublishResponse
	decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDPublishResponseEncodingDefaultBinary, &resp)
	if res := <-done; !res.handled || res.err != nil {
		t.Fatalf("handleLatePublishRequest = (%v, %v), want (true, nil)", res.handled, res.err)
	}
	if len(resp.Results) != len(wantResults) {
		t.Fatalf("resp.Results len = %d, want %d", len(resp.Results), len(wantResults))
	}
	for i := range wantResults {
		if resp.Results[i] != wantResults[i] {
			t.Fatalf("resp.Results[%d] = %s, want %s", i, resp.Results[i], wantResults[i])
		}
	}
}

func TestBrowsePathMaxDepthOperationLimitsAndNTPJumpClamp(t *testing.T) {
	srv := newForkUnitServer()
	srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
	srv.workerpool = workerpool.New(2)
	defer srv.workerpool.StopWait()
	srv.serverCapabilities.OperationLimits.MaxMonitoredItemsPerCall = 2

	session := newForkSession(srv, "limits-and-ntp")
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	ch := newPipeChannel(srv, serverConn)
	ch.opened = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone
	session.SetSecureChannelId(ch.ChannelID())

	t.Run("TranslateBrowsePathsToNodeIds rejects path deeper than 32", func(t *testing.T) {
		elems := make([]ua.RelativePathElement, maxBrowsePathDepth+1)
		for i := range elems {
			elems[i] = ua.RelativePathElement{TargetName: ua.NewQualifiedName(0, "Step")}
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.handleTranslateBrowsePathsToNodeIds(ch, 1, &ua.TranslateBrowsePathsToNodeIDsRequest{
				RequestHeader: ua.RequestHeader{AuthenticationToken: session.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 1},
				BrowsePaths:   []ua.BrowsePath{{StartingNode: ua.ObjectIDRootFolder, RelativePath: ua.RelativePath{Elements: elems}}},
			})
		}()
		var resp ua.TranslateBrowsePathsToNodeIDsResponse
		decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDTranslateBrowsePathsToNodeIDsResponseEncodingDefaultBinary, &resp)
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
		if len(resp.Results) != 1 || resp.Results[0].StatusCode != ua.BadTooManyOperations {
			t.Fatalf("deep browse path result = %#v, want BadTooManyOperations", resp.Results)
		}
	})

	t.Run("SetPublishingMode, DeleteSubscriptions, SetTriggering enforce operation limits", func(t *testing.T) {
		sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		if err := srv.subscriptionManager.Add(sub); err != nil {
			t.Fatal(err)
		}
		defer sub.Delete()

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.handleSetPublishingMode(ch, 2, &ua.SetPublishingModeRequest{
				RequestHeader:   ua.RequestHeader{AuthenticationToken: session.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 2},
				SubscriptionIDs: []uint32{1, 2, 3},
			})
		}()
		if fault := decodeServiceFaultFromPipe(t, clientConn); fault.ServiceResult != ua.BadTooManyOperations {
			t.Fatalf("SetPublishingMode limit fault = %s, want %s", fault.ServiceResult, ua.BadTooManyOperations)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}

		go func() {
			errCh <- srv.handleDeleteSubscriptions(ch, 3, &ua.DeleteSubscriptionsRequest{
				RequestHeader:   ua.RequestHeader{AuthenticationToken: session.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 3},
				SubscriptionIDs: []uint32{1, 2, 3},
			})
		}()
		if fault := decodeServiceFaultFromPipe(t, clientConn); fault.ServiceResult != ua.BadTooManyOperations {
			t.Fatalf("DeleteSubscriptions limit fault = %s, want %s", fault.ServiceResult, ua.BadTooManyOperations)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}

		go func() {
			errCh <- srv.handleSetTriggering(ch, 4, &ua.SetTriggeringRequest{
				RequestHeader:    ua.RequestHeader{AuthenticationToken: session.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 4},
				SubscriptionID:   sub.id,
				TriggeringItemID: 1,
				LinksToAdd:       []uint32{2, 3},
				LinksToRemove:    []uint32{4},
			})
		}()
		if fault := decodeServiceFaultFromPipe(t, clientConn); fault.ServiceResult != ua.BadTooManyOperations {
			t.Fatalf("SetTriggering limit fault = %s, want %s", fault.ServiceResult, ua.BadTooManyOperations)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("NTP forward and backward clock jumps clamp mi.ts without spinning", func(t *testing.T) {
		nodeID := ua.NewNodeIDString(2, "ntp-var")
		node := NewVariableNode(
			srv, nodeID, ua.NewQualifiedName(2, "ntp-var"), ua.NewLocalizedText("ntp", ""), ua.LocalizedText{}, nil, nil,
			ua.NewDataValue(uint32(1), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
			ua.AccessLevelsCurrentRead, 0, false, nil,
		)
		item := addSamplingMonitoredItem(t, srv, session, node)
		now := time.Now()

		// Forward jump of 10 hours: must clamp and return quickly instead of spinning ~144,000 iterations.
		item.Lock()
		item.monitoringMode = ua.MonitoringModeReporting
		item.ti = 250 * time.Millisecond
		item.ts = now.Add(-10 * time.Hour)
		item.Unlock()
		start := time.Now()
		_ = item.notificationsAvailable(now, false, false)
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("NTP forward jump took %v, expected bounded fast clamp", elapsed)
		}
		item.RLock()
		tsAfterForward := item.ts
		item.RUnlock()
		if !tsAfterForward.After(now) {
			t.Fatalf("ts after forward jump = %v, expected > %v", tsAfterForward, now)
		}

		// Backward jump of 10 hours: must clamp mi.ts back to now + ti.
		item.Lock()
		item.ts = now.Add(10 * time.Hour)
		item.Unlock()
		_ = item.notificationsAvailable(now, false, false)
		item.RLock()
		tsAfterBackward := item.ts
		item.RUnlock()
		if tsAfterBackward.Sub(now) > 2*item.ti {
			t.Fatalf("ts after backward jump = %v (delta %v), expected clamped near now", tsAfterBackward, tsAfterBackward.Sub(now))
		}
	})
}

func TestEventWhereClauseHardeningAndValidation(t *testing.T) {
	srv := newForkUnitServer()
	srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
	session := newForkSession(srv, "event-where-clause")
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}
	nodeID := ua.NewNodeIDNumeric(2, 5001)
	node := NewObjectNode(
		srv, nodeID, ua.NewQualifiedName(2, "EventSource"),
		ua.NewLocalizedText("EventSource", ""), ua.LocalizedText{},
		nil, nil, ua.EventNotifierSubscribeToEvents,
	)
	if err := srv.namespaceManager.AddNode(node); err != nil {
		t.Fatal(err)
	}
	sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
	if err := srv.subscriptionManager.Add(sub); err != nil {
		t.Fatal(err)
	}
	defer sub.Delete()

	evt := &ua.BaseEvent{
		EventID:   ua.ByteString([]byte{1, 2, 3}),
		EventType: ua.ObjectTypeIDBaseEventType,
		Time:      time.Now(),
	}

	newItemWithFilter := func(mode ua.MonitoringMode, ef ua.EventFilter) *EventMonitoredItem {
		return NewEventMonitoredItem(
			sub, node,
			ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDEventNotifier},
			mode,
			ua.MonitoringParameters{ClientHandle: 1, QueueSize: 4, DiscardOldest: true, Filter: ef},
		)
	}

	t.Run("disabled EventMonitoredItem ignores OnEvent", func(t *testing.T) {
		item := newItemWithFilter(ua.MonitoringModeDisabled, ua.EventFilter{})
		defer item.Delete()
		item.OnEvent(evt)
		item.RLock()
		qLen := item.queue.Len()
		item.RUnlock()
		if qLen != 0 {
			t.Fatalf("disabled event item enqueued %d events, want 0", qLen)
		}
	})

	t.Run("self-cycle and mutual cycle return false without stack overflow", func(t *testing.T) {
		selfCycle := ua.EventFilter{
			WhereClause: ua.ContentFilter{
				Elements: []ua.ContentFilterElement{{
					FilterOperator: ua.FilterOperatorEquals,
					FilterOperands: []ua.ExtensionObject{
						ua.ElementOperand{Index: 0},
						ua.LiteralOperand{Value: true},
					},
				}},
			},
		}
		item := newItemWithFilter(ua.MonitoringModeReporting, selfCycle)
		defer item.Delete()
		if got := item.whereClause(evt, 0); got != false {
			t.Fatalf("self-cycle whereClause = %#v, want false", got)
		}

		mutualCycle := ua.EventFilter{
			WhereClause: ua.ContentFilter{
				Elements: []ua.ContentFilterElement{
					{
						FilterOperator: ua.FilterOperatorEquals,
						FilterOperands: []ua.ExtensionObject{
							ua.ElementOperand{Index: 1},
							ua.LiteralOperand{Value: true},
						},
					},
					{
						FilterOperator: ua.FilterOperatorEquals,
						FilterOperands: []ua.ExtensionObject{
							ua.ElementOperand{Index: 0},
							ua.LiteralOperand{Value: true},
						},
					},
				},
			},
		}
		item2 := newItemWithFilter(ua.MonitoringModeReporting, mutualCycle)
		defer item2.Delete()
		if got := item2.whereClause(evt, 0); got != false {
			t.Fatalf("mutual-cycle whereClause = %#v, want false", got)
		}
	})

	t.Run("out-of-bounds indices, negative index, and missing operands do not panic", func(t *testing.T) {
		cases := []ua.EventFilter{
			{
				WhereClause: ua.ContentFilter{
					Elements: []ua.ContentFilterElement{{
						FilterOperator: ua.FilterOperatorEquals,
						FilterOperands: []ua.ExtensionObject{
							ua.ElementOperand{Index: 99},
							ua.LiteralOperand{Value: true},
						},
					}},
				},
			},
			{
				WhereClause: ua.ContentFilter{
					Elements: []ua.ContentFilterElement{{
						FilterOperator: ua.FilterOperatorEquals,
						FilterOperands: []ua.ExtensionObject{
							ua.ElementOperand{Index: math.MaxUint32},
							ua.LiteralOperand{Value: true},
						},
					}},
				},
			},
			{
				WhereClause: ua.ContentFilter{
					Elements: []ua.ContentFilterElement{{
						FilterOperator: ua.FilterOperatorEquals,
						FilterOperands: []ua.ExtensionObject{ua.LiteralOperand{Value: int32(1)}},
					}},
				},
			},
			{
				WhereClause: ua.ContentFilter{
					Elements: []ua.ContentFilterElement{{
						FilterOperator: ua.FilterOperatorOfType,
						FilterOperands: nil,
					}},
				},
			},
		}
		for i, ef := range cases {
			item := newItemWithFilter(ua.MonitoringModeReporting, ef)
			if got := item.whereClause(evt, 0); got != false {
				item.Delete()
				t.Fatalf("case %d whereClause(0) = %#v, want false", i, got)
			}
			if got := item.whereClause(evt, -1); got != false {
				item.Delete()
				t.Fatalf("case %d whereClause(-1) = %#v, want false", i, got)
			}
			item.Delete()
		}
	})

	t.Run("uncomparable slice Variants compare safely with DeepEqual", func(t *testing.T) {
		equalSlices := ua.EventFilter{
			WhereClause: ua.ContentFilter{
				Elements: []ua.ContentFilterElement{{
					FilterOperator: ua.FilterOperatorEquals,
					FilterOperands: []ua.ExtensionObject{
						ua.LiteralOperand{Value: []byte{1, 2, 3}},
						ua.LiteralOperand{Value: []byte{1, 2, 3}},
					},
				}},
			},
		}
		itemEq := newItemWithFilter(ua.MonitoringModeReporting, equalSlices)
		defer itemEq.Delete()
		if got := itemEq.whereClause(evt, 0); got != true {
			t.Fatalf("equal []byte whereClause = %#v, want true", got)
		}

		diffSlices := ua.EventFilter{
			WhereClause: ua.ContentFilter{
				Elements: []ua.ContentFilterElement{{
					FilterOperator: ua.FilterOperatorEquals,
					FilterOperands: []ua.ExtensionObject{
						ua.LiteralOperand{Value: []int32{1, 2}},
						ua.LiteralOperand{Value: []int32{1, 3}},
					},
				}},
			},
		}
		itemDiff := newItemWithFilter(ua.MonitoringModeReporting, diffSlices)
		defer itemDiff.Delete()
		if got := itemDiff.whereClause(evt, 0); got != false {
			t.Fatalf("different []int32 whereClause = %#v, want false", got)
		}
	})

	t.Run("deep chain exceeding maxWhereClauseDepth returns false", func(t *testing.T) {
		elems := make([]ua.ContentFilterElement, maxWhereClauseDepth+1)
		for i := 0; i < maxWhereClauseDepth; i++ {
			elems[i] = ua.ContentFilterElement{
				FilterOperator: ua.FilterOperatorEquals,
				FilterOperands: []ua.ExtensionObject{
					ua.ElementOperand{Index: uint32(i + 1)},
					ua.LiteralOperand{Value: true},
				},
			}
		}
		elems[maxWhereClauseDepth] = ua.ContentFilterElement{
			FilterOperator: ua.FilterOperatorEquals,
			FilterOperands: []ua.ExtensionObject{
				ua.LiteralOperand{Value: int32(1)},
				ua.LiteralOperand{Value: int32(1)},
			},
		}
		item := newItemWithFilter(ua.MonitoringModeReporting, ua.EventFilter{
			WhereClause: ua.ContentFilter{Elements: elems},
		})
		defer item.Delete()
		if got := item.whereClause(evt, 0); got != false {
			t.Fatalf("over-depth whereClause = %#v, want false", got)
		}
	})

	t.Run("CreateMonitoredItems and ModifyMonitoredItems reject invalid EventFilter", func(t *testing.T) {
		srv.rolePermissions = []ua.RolePermissionType{{
			RoleID:      ua.ObjectIDWellKnownRoleAnonymous,
			Permissions: ua.PermissionTypeBrowse | ua.PermissionTypeRead | ua.PermissionTypeReceiveEvents,
		}}
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		ch.opened = true
		ch.tokenID = 1
		ch.securityMode = ua.MessageSecurityModeNone
		session.SetSecureChannelId(ch.ChannelID())

		cyclicFilter := ua.EventFilter{
			WhereClause: ua.ContentFilter{
				Elements: []ua.ContentFilterElement{{
					FilterOperator: ua.FilterOperatorEquals,
					FilterOperands: []ua.ExtensionObject{
						ua.ElementOperand{Index: 0},
						ua.LiteralOperand{Value: true},
					},
				}},
			},
		}

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.handleCreateMonitoredItems(ch, 1, &ua.CreateMonitoredItemsRequest{
				RequestHeader: ua.RequestHeader{
					AuthenticationToken: session.AuthenticationToken(),
					Timestamp:           time.Now(),
					RequestHandle:       1,
				},
				SubscriptionID:     sub.id,
				TimestampsToReturn: ua.TimestampsToReturnBoth,
				ItemsToCreate: []ua.MonitoredItemCreateRequest{
					{
						ItemToMonitor:  ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDEventNotifier},
						MonitoringMode: ua.MonitoringModeReporting,
						RequestedParameters: ua.MonitoringParameters{
							ClientHandle: 1, QueueSize: 4, Filter: cyclicFilter,
						},
					},
					{
						ItemToMonitor:  ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDEventNotifier},
						MonitoringMode: ua.MonitoringModeReporting,
						RequestedParameters: ua.MonitoringParameters{
							ClientHandle: 2, QueueSize: 4, Filter: ua.EventFilter{},
						},
					},
				},
			})
		}()
		var createResp ua.CreateMonitoredItemsResponse
		decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDCreateMonitoredItemsResponseEncodingDefaultBinary, &createResp)
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
		if len(createResp.Results) != 2 || createResp.Results[0].StatusCode != ua.BadEventFilterInvalid || createResp.Results[1].StatusCode != ua.Good {
			t.Fatalf("CreateMonitoredItems results = %#v, want [BadEventFilterInvalid, Good]", createResp.Results)
		}

		// Modify the valid event item with an under-operand Equals filter -> BadEventFilterInvalid.
		go func() {
			errCh <- srv.handleModifyMonitoredItems(ch, 2, &ua.ModifyMonitoredItemsRequest{
				RequestHeader: ua.RequestHeader{
					AuthenticationToken: session.AuthenticationToken(),
					Timestamp:           time.Now(),
					RequestHandle:       2,
				},
				SubscriptionID:     sub.id,
				TimestampsToReturn: ua.TimestampsToReturnBoth,
				ItemsToModify: []ua.MonitoredItemModifyRequest{{
					MonitoredItemID: createResp.Results[1].MonitoredItemID,
					RequestedParameters: ua.MonitoringParameters{
						ClientHandle: 2,
						QueueSize:    4,
						Filter: ua.EventFilter{
							WhereClause: ua.ContentFilter{
								Elements: []ua.ContentFilterElement{{
									FilterOperator: ua.FilterOperatorEquals,
									FilterOperands: []ua.ExtensionObject{ua.LiteralOperand{Value: int32(1)}},
								}},
							},
						},
					},
				}},
			})
		}()
		var modResp ua.ModifyMonitoredItemsResponse
		decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDModifyMonitoredItemsResponseEncodingDefaultBinary, &modResp)
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
		if len(modResp.Results) != 1 || modResp.Results[0].StatusCode != ua.BadEventFilterInvalid {
			t.Fatalf("ModifyMonitoredItems results = %#v, want [BadEventFilterInvalid]", modResp.Results)
		}
	})
}

func TestX509PolicyEnforcementAndIssuedTokenPolicyMatch(t *testing.T) {
	srvKey, srvCert := generateTestRSACert(t, "x509-srv")
	userKey, userCert := generateTestRSACert(t, "x509-user")

	t.Run("configured None endpoint upgrades X509 UserTokenPolicy to Basic256Sha256", func(t *testing.T) {
		srv := &Server{
			endpointURL: "opc.tcp://localhost:4840",
			localDescription: ua.ApplicationDescription{
				ApplicationURI: "urn:test", ApplicationName: ua.NewLocalizedText("test", ""),
			},
			localCertificate:          srvCert,
			x509IdentityAuthenticator: AuthenticateX509IdentityFunc(func(ua.X509Identity, string, string) error { return nil }),
			endpointProfiles: []EndpointProfile{{
				SecurityPolicyURI: ua.SecurityPolicyURINone,
				SecurityMode:      ua.MessageSecurityModeNone,
				AllowX509:         true,
			}},
		}
		eds := srv.buildConfiguredEndpointDescriptions()
		if len(eds) != 1 || len(eds[0].UserIdentityTokens) != 1 {
			t.Fatalf("unexpected endpoints = %#v", eds)
		}
		tok := eds[0].UserIdentityTokens[0]
		if tok.TokenType != ua.UserTokenTypeCertificate || tok.SecurityPolicyURI != ua.SecurityPolicyURIBasic256Sha256 {
			t.Fatalf("X509 token policy on None endpoint = %#v, want Basic256Sha256", tok)
		}
	})

	t.Run("ActivateSession rejects X509 None/unknown policy without signature bypass", func(t *testing.T) {
		srv := newForkUnitServer()
		srv.localPrivateKey = srvKey
		srv.localCertificate = srvCert
		srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
		srv.x509IdentityAuthenticator = AuthenticateX509IdentityFunc(func(ua.X509Identity, string, string) error { return nil })
		srv.issuedIdentityAuthenticator = AuthenticateIssuedIdentityFunc(func(ua.IssuedIdentity, string, string) error { return nil })

		session := newForkSession(srv, "x509-sess")
		session.SetSessionNonce(ua.ByteString(bytes.Repeat([]byte{0x42}, nonceLength)))
		if err := srv.sessionManager.Add(session); err != nil {
			t.Fatal(err)
		}

		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		ch.opened = true
		ch.tokenID = 1
		ch.securityMode = ua.MessageSecurityModeNone
		ch.securityPolicyURI = ua.SecurityPolicyURINone
		ch.localEndpoint = ua.EndpointDescription{
			EndpointURL:       "opc.tcp://localhost:4840",
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			UserIdentityTokens: []ua.UserTokenPolicy{
				{PolicyID: "x509-none", TokenType: ua.UserTokenTypeCertificate, SecurityPolicyURI: ua.SecurityPolicyURINone},
				{PolicyID: "x509-unknown", TokenType: ua.UserTokenTypeCertificate, SecurityPolicyURI: "http://example.com/unknown-policy"},
				{PolicyID: "x509-sha256", TokenType: ua.UserTokenTypeCertificate, SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256},
				{PolicyID: "issued-1", TokenType: ua.UserTokenTypeIssuedToken, SecurityPolicyURI: ua.SecurityPolicyURINone},
			},
		}

		sendActivate := func(reqID uint32, token ua.ExtensionObject, sig ua.SignatureData) (ua.NodeID, []byte) {
			errCh := make(chan error, 1)
			go func() {
				errCh <- srv.handleActivateSession(ch, reqID, &ua.ActivateSessionRequest{
					RequestHeader: ua.RequestHeader{
						AuthenticationToken: session.AuthenticationToken(),
						Timestamp:           time.Now(),
						RequestHandle:       reqID,
					},
					UserIdentityToken:  token,
					UserTokenSignature: sig,
				})
			}()
			nodeID, body := readServiceResponseFromPipe(t, clientConn)
			if err := <-errCh; err != nil {
				t.Fatalf("handleActivateSession(%d) err = %v", reqID, err)
			}
			return nodeID, body
		}

		decodeFault := func(nodeID ua.NodeID, body []byte) ua.StatusCode {
			if nodeID != ua.ObjectIDServiceFaultEncodingDefaultBinary {
				t.Fatalf("response NodeID = %v, want ServiceFault", nodeID)
			}
			dec := ua.NewBinaryDecoder(bytes.NewReader(body), ua.NewEncodingContext())
			var unused ua.NodeID
			_ = dec.ReadNodeID(&unused)
			var fault ua.ServiceFault
			if err := dec.Decode(&fault); err != nil {
				t.Fatal(err)
			}
			return fault.ServiceResult
		}

		// 1. Policy None -> must be rejected with BadSecurityPolicyRejected (no empty-sig bypass!).
		nid, body := sendActivate(1, ua.X509IdentityToken{PolicyID: "x509-none", CertificateData: ua.ByteString(userCert)}, ua.SignatureData{})
		if st := decodeFault(nid, body); st != ua.BadSecurityPolicyRejected {
			t.Fatalf("X509 policy None fault = %s, want %s", st, ua.BadSecurityPolicyRejected)
		}

		// 2. Unknown policy -> must be rejected with BadSecurityPolicyRejected.
		nid, body = sendActivate(2, ua.X509IdentityToken{PolicyID: "x509-unknown", CertificateData: ua.ByteString(userCert)}, ua.SignatureData{})
		if st := decodeFault(nid, body); st != ua.BadSecurityPolicyRejected {
			t.Fatalf("X509 unknown policy fault = %s, want %s", st, ua.BadSecurityPolicyRejected)
		}

		// 3. Basic256Sha256 with empty/forged signature -> BadIdentityTokenRejected.
		nid, body = sendActivate(3, ua.X509IdentityToken{PolicyID: "x509-sha256", CertificateData: ua.ByteString(userCert)}, ua.SignatureData{})
		if st := decodeFault(nid, body); st != ua.BadIdentityTokenRejected {
			t.Fatalf("X509 missing signature fault = %s, want %s", st, ua.BadIdentityTokenRejected)
		}

		// 4. IssuedIdentityToken referencing X509 policy -> BadIdentityTokenInvalid (must NOT match UserTokenTypeCertificate!).
		nid, body = sendActivate(4, ua.IssuedIdentityToken{PolicyID: "x509-sha256", TokenData: ua.ByteString("tok")}, ua.SignatureData{})
		if st := decodeFault(nid, body); st != ua.BadIdentityTokenInvalid {
			t.Fatalf("IssuedIdentityToken using X509 policy fault = %s, want %s", st, ua.BadIdentityTokenInvalid)
		}

		// 5. IssuedIdentityToken referencing IssuedToken policy -> Good.
		nid, _ = sendActivate(5, ua.IssuedIdentityToken{PolicyID: "issued-1", TokenData: ua.ByteString("tok")}, ua.SignatureData{})
		if nid != ua.ObjectIDActivateSessionResponseEncodingDefaultBinary {
			t.Fatalf("valid IssuedIdentityToken NodeID = %v, want ActivateSessionResponse", nid)
		}

		// 6. Basic256Sha256 with valid RSA-SHA256 UserTokenSignature -> Good.
		h := crypto.SHA256.New()
		h.Write(srv.LocalCertificate())
		h.Write([]byte(session.SessionNonce()))
		sigBytes, err := rsa.SignPKCS1v15(rand.Reader, userKey, crypto.SHA256, h.Sum(nil))
		if err != nil {
			t.Fatal(err)
		}
		nid, _ = sendActivate(6, ua.X509IdentityToken{PolicyID: "x509-sha256", CertificateData: ua.ByteString(userCert)}, ua.SignatureData{
			Algorithm: ua.RsaSha256Signature,
			Signature: ua.ByteString(sigBytes),
		})
		if nid != ua.ObjectIDActivateSessionResponseEncodingDefaultBinary {
			t.Fatalf("valid X509 ActivateSession NodeID = %v, want ActivateSessionResponse", nid)
		}
	})
}

func TestActivateSessionVsDeletedSessionAndEvictionGrace(t *testing.T) {
	t.Run("concurrent delete during ActivateSession returns BadSessionIDInvalid without inverted event", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []SessionEvent

		authEntered := make(chan struct{})
		releaseAuth := make(chan struct{})

		srv := newForkUnitServer()
		srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
		srv.sessionEventHandler = func(ev SessionEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		}
		srv.anonymousIdentityAuthenticator = AuthenticateAnonymousIdentityFunc(func(ua.AnonymousIdentity, string, string) error {
			close(authEntered)
			<-releaseAuth
			return nil
		})

		session := newForkSession(srv, "race-delete-activate")
		if err := srv.sessionManager.Add(session); err != nil {
			t.Fatal(err)
		}

		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		ch.opened = true
		ch.tokenID = 1
		ch.securityMode = ua.MessageSecurityModeNone
		ch.securityPolicyURI = ua.SecurityPolicyURINone
		ch.localEndpoint = ua.EndpointDescription{
			EndpointURL: "opc.tcp://localhost:4840",
			UserIdentityTokens: []ua.UserTokenPolicy{{
				PolicyID:          "anon",
				TokenType:         ua.UserTokenTypeAnonymous,
				SecurityPolicyURI: ua.SecurityPolicyURINone,
			}},
		}

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.handleActivateSession(ch, 1, &ua.ActivateSessionRequest{
				RequestHeader: ua.RequestHeader{
					AuthenticationToken: session.AuthenticationToken(),
					Timestamp:           time.Now(),
					RequestHandle:       1,
				},
				UserIdentityToken: ua.AnonymousIdentityToken{PolicyID: "anon"},
			})
		}()

		<-authEntered
		// Evict / delete the session while ActivateSession is paused mid-flight.
		srv.sessionManager.DeleteWithReason(session, SessionCloseReasonTimeout)
		close(releaseAuth)

		fault := decodeServiceFaultFromPipe(t, clientConn)
		if err := <-errCh; err != nil {
			t.Fatalf("handleActivateSession err = %v", err)
		}
		if fault.ServiceResult != ua.BadSessionIDInvalid {
			t.Fatalf("ActivateSession on deleted session fault = %s, want %s", fault.ServiceResult, ua.BadSessionIDInvalid)
		}
		if session.Activated() {
			t.Fatal("deleted session was resurrected to activated=true")
		}
		eventsMu.Lock()
		defer eventsMu.Unlock()
		for _, ev := range events {
			if ev.Kind == SessionActivated || ev.Kind == SessionAttached {
				t.Fatalf("unexpected activation event emitted after close: %#v", events)
			}
		}
		if len(events) != 2 || events[0].Kind != SessionCreated || events[1].Kind != SessionClosed {
			t.Fatalf("events = %#v, want [Created, Closed]", events)
		}
	})

	t.Run("fresh unactivated session within grace period is not evicted prematurely", func(t *testing.T) {
		srv := newForkUnitServer()
		srv.maxSessionCount = 1
		srv.sessionManager = &SessionManager{
			server:          srv,
			sessionsByToken: make(map[ua.NodeID]*Session),
			maxSessionCount: 1,
		}
		fresh := newForkSession(srv, "fresh-handshake")
		if err := srv.sessionManager.Add(fresh); err != nil {
			t.Fatal(err)
		}
		second := newForkSession(srv, "challenger")
		if err := srv.sessionManager.Add(second); err != ua.BadTooManySessions {
			t.Fatalf("Add during grace period err = %v, want %s", err, ua.BadTooManySessions)
		}
		// Age fresh past grace period -> eviction succeeds cleanly.
		fresh.Lock()
		fresh.timeCreated = time.Now().Add(-unactivatedEvictGrace - time.Second)
		fresh.Unlock()
		if err := srv.sessionManager.Add(second); err != nil {
			t.Fatalf("Add after grace period err = %v, want nil", err)
		}
	})
}

func TestForceSampleSampleGenOverflowWritebackPrequeueCapAndNTPWallJump(t *testing.T) {
	t.Run("stale Poll read from previous route is discarded after ForceSample bumps sampleGen", func(t *testing.T) {
		srv := newForkUnitServer()
		var route atomic.Value
		route.Store("route-old")

		pollInRead := make(chan struct{})
		releasePoll := make(chan struct{})
		var blockedOnce sync.Once

		nodeID := ua.NewNodeIDString(2, "gen-route-var")
		node := NewVariableNode(
			srv, nodeID, ua.NewQualifiedName(2, "gen-route-var"), ua.NewLocalizedText("v", ""), ua.LocalizedText{}, nil, nil,
			ua.NewDataValue("init", ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDString, ua.ValueRankScalar, nil,
			ua.AccessLevelsCurrentRead, 0, false, nil,
		)
		node.SetReadValueHandler(func(*Session, ua.ReadValueID) ua.DataValue {
			cur := route.Load().(string)
			if cur == "route-old" {
				blockedOnce.Do(func() {
					close(pollInRead)
					<-releasePoll
				})
			}
			return ua.NewDataValue(cur, ua.Good, time.Now(), 0, time.Now(), 0)
		})
		if err := srv.namespaceManager.AddNode(node); err != nil {
			t.Fatal(err)
		}

		session := newForkSession(srv, "gen-sess")
		if err := srv.sessionManager.Add(session); err != nil {
			t.Fatal(err)
		}
		item := addSamplingMonitoredItem(t, srv, session, node)
		item.Lock()
		item.monitoringMode = ua.MonitoringModeReporting
		item.ti = 0
		item.Unlock()

		pollDone := make(chan struct{})
		go func() {
			item.Poll()
			close(pollDone)
		}()

		// Wait until Poll() has read "route-old" and is paused before locking mi.
		<-pollInRead

		// Switch route and run ForceSample() to completion.
		route.Store("route-new")
		item.ForceSample()

		// Release the stale Poll() returning "route-old".
		close(releasePoll)
		<-pollDone

		// Drain prequeue via notificationsAvailable; stale "route-old" must NOT have been pushed.
		_ = item.notificationsAvailable(time.Now(), false, false)
		notifs, more := item.notifications(10)
		if more || len(notifs) != 1 {
			t.Fatalf("notifications = %#v (more=%v), want single route-new sample", notifs, more)
		}
		dv := notifs[0].(ua.DataValue)
		if dv.Value != "route-new" {
			t.Fatalf("delivered value = %#v, want route-new (stale Poll overwrote route!)", dv.Value)
		}
	})

	t.Run("Overflow status bit is persisted back into queue on enqueue and setQueueSize", func(t *testing.T) {
		srv := newForkUnitServer()
		session := newForkSession(srv, "overflow-sess")
		sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 10, 0, true, 0)
		defer sub.Delete()

		wantMask := ua.StatusCode(ua.InfoTypeDataValue | ua.Overflow)

		// 1. enqueue with discardOldest = true -> front element gets Overflow bit persisted.
		itemOldest := &DataChangeMonitoredItem{
			sub:           sub,
			queueSize:     2,
			discardOldest: true,
		}
		itemOldest.enqueue(ua.NewDataValue(int32(1), ua.Good, time.Time{}, 0, time.Now(), 0))
		itemOldest.enqueue(ua.NewDataValue(int32(2), ua.Good, time.Time{}, 0, time.Now(), 0))
		itemOldest.enqueue(ua.NewDataValue(int32(3), ua.Good, time.Time{}, 0, time.Now(), 0))
		notifs, _ := itemOldest.notifications(10)
		if len(notifs) != 2 {
			t.Fatalf("discardOldest queue len = %d, want 2", len(notifs))
		}
		frontDV := notifs[0].(ua.DataValue)
		if frontDV.Value != int32(2) || (frontDV.StatusCode&wantMask) != wantMask {
			t.Fatalf("discardOldest front = %#v (status 0x%X), want value=2 with Overflow bit", frontDV, uint32(frontDV.StatusCode))
		}

		// 2. enqueue with discardOldest = false -> back element gets Overflow bit persisted.
		itemNewest := &DataChangeMonitoredItem{
			sub:           sub,
			queueSize:     2,
			discardOldest: false,
		}
		itemNewest.enqueue(ua.NewDataValue(int32(1), ua.Good, time.Time{}, 0, time.Now(), 0))
		itemNewest.enqueue(ua.NewDataValue(int32(2), ua.Good, time.Time{}, 0, time.Now(), 0))
		itemNewest.enqueue(ua.NewDataValue(int32(3), ua.Good, time.Time{}, 0, time.Now(), 0))
		notifs, _ = itemNewest.notifications(10)
		if len(notifs) != 2 {
			t.Fatalf("discardNewest queue len = %d, want 2", len(notifs))
		}
		backDV := notifs[1].(ua.DataValue)
		if backDV.Value != int32(3) || (backDV.StatusCode&wantMask) != wantMask {
			t.Fatalf("discardNewest back = %#v (status 0x%X), want value=3 with Overflow bit", backDV, uint32(backDV.StatusCode))
		}

		// 3. setQueueSize shrink persists Overflow bit for both discardOldest=true and false.
		itemShrink := &DataChangeMonitoredItem{sub: sub, queueSize: 4, discardOldest: true}
		for i := int32(1); i <= 4; i++ {
			itemShrink.enqueue(ua.NewDataValue(i, ua.Good, time.Time{}, 0, time.Now(), 0))
		}
		itemShrink.setQueueSize(2)
		notifs, _ = itemShrink.notifications(10)
		if len(notifs) != 2 || (notifs[0].(ua.DataValue).StatusCode&wantMask) != wantMask {
			t.Fatalf("setQueueSize(discardOldest=true) = %#v, want Overflow bit on front", notifs)
		}

		itemShrinkBack := &DataChangeMonitoredItem{sub: sub, queueSize: 4, discardOldest: false}
		for i := int32(1); i <= 4; i++ {
			itemShrinkBack.enqueue(ua.NewDataValue(i, ua.Good, time.Time{}, 0, time.Now(), 0))
		}
		itemShrinkBack.setQueueSize(2)
		notifs, _ = itemShrinkBack.notifications(10)
		if len(notifs) != 2 || (notifs[1].(ua.DataValue).StatusCode&wantMask) != wantMask {
			t.Fatalf("setQueueSize(discardOldest=false) = %#v, want Overflow bit on back", notifs)
		}
	})

	t.Run("prequeue is bounded and drops oldest when exceeded", func(t *testing.T) {
		item := &DataChangeMonitoredItem{queueSize: 2}
		item.Lock()
		for i := 1; i <= 1500; i++ {
			item.pushPrequeueLocked(ua.NewDataValue(int32(i), ua.Good, time.Time{}, 0, time.Now(), 0))
		}
		qLen := item.prequeue.Len()
		first := item.prequeue.Front().Value
		last := item.prequeue.Back().Value
		item.Unlock()
		if qLen != 1024 {
			t.Fatalf("prequeue len = %d, want 1024", qLen)
		}
		if first != int32(1500-1024+1) || last != int32(1500) {
			t.Fatalf("prequeue bounds = (%v..%v), want (477..1500)", first, last)
		}
	})

	t.Run("NTP wall-clock jump re-anchors mi.ts and drains prequeue", func(t *testing.T) {
		srv := newForkUnitServer()
		session := newForkSession(srv, "ntp-wall")
		nodeID := ua.NewNodeIDString(2, "ntp-wall-var")
		node := NewVariableNode(
			srv, nodeID, ua.NewQualifiedName(2, "ntp-wall-var"), ua.NewLocalizedText("ntp", ""), ua.LocalizedText{}, nil, nil,
			ua.NewDataValue(uint32(1), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
			ua.AccessLevelsCurrentRead, 0, false, nil,
		)
		item := addSamplingMonitoredItem(t, srv, session, node)
		base := time.Now().Round(0)
		jumped := base.Add(2 * time.Hour)
		item.Lock()
		item.monitoringMode = ua.MonitoringModeReporting
		item.ti = 250 * time.Millisecond
		item.ts = base
		item.pushPrequeueLocked(ua.NewDataValue(uint32(99), ua.Good, jumped, 0, jumped, 0))
		item.Unlock()

		if !item.notificationsAvailable(jumped, false, false) {
			t.Fatal("expected prequeue sample after NTP wall-clock jump to be drained and available")
		}
		notifs, _ := item.notifications(10)
		if len(notifs) != 1 || notifs[0].(ua.DataValue).Value != uint32(99) {
			t.Fatalf("notifications after NTP jump = %#v, want [99]", notifs)
		}
	})
}

func TestSubscriptionPublishDisabledRequeueLateEmptyAndSeqWrap(t *testing.T) {
	t.Run("publish re-queues PublishRequest when publishing disabled or nd empty and keepalive not due", func(t *testing.T) {
		srv := newForkUnitServer()
		session := newForkSession(srv, "requeue-pub")
		if err := srv.sessionManager.Add(session); err != nil {
			t.Fatal(err)
		}
		sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 5, 0, true, 0)
		if err := srv.subscriptionManager.Add(sub); err != nil {
			t.Fatal(err)
		}
		defer sub.Delete()

		nodeID := ua.NewNodeIDString(2, "requeue-var")
		node := NewVariableNode(
			srv, nodeID, ua.NewQualifiedName(2, "requeue-var"), ua.NewLocalizedText("v", ""), ua.LocalizedText{}, nil, nil,
			ua.NewDataValue(uint32(1), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
			ua.AccessLevelsCurrentRead, 0, false, nil,
		)
		item := NewDataChangeMonitoredItem(
			sub, node, ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDValue}, ua.MonitoringModeDisabled,
			ua.MonitoringParameters{ClientHandle: 1, SamplingInterval: 0, QueueSize: 2, DiscardOldest: true},
			ua.TimestampsToReturnBoth, 0,
		)
		if !sub.AppendItem(item) {
			t.Fatal("failed to append item")
		}
		item.Lock()
		item.monitoringMode = ua.MonitoringModeReporting
		item.enqueue(ua.NewDataValue(uint32(10), ua.Good, time.Now(), 0, time.Now(), 0))
		item.Unlock()

		// Pretend an initial publish already occurred and keepalive is not yet due.
		// Also set maxNotificationsPerPublish = 0? No, set publishingEnabled = true and simulate
		// a concurrent clear by setting maxNotificationsPerPublish = 0 via direct field so
		// notificationsAvailable() is true yet notifications(0) yields len(nd) == 0.
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		ch.opened = true
		ch.tokenID = 1
		ch.securityMode = ua.MessageSecurityModeNone

		ch.tokenExpiration = time.Now().Add(time.Minute)
		session.SetSecureChannelId(ch.ChannelID())
		if err := session.addPublishRequest(ch, 55, &ua.PublishRequest{
			RequestHeader: ua.RequestHeader{
				AuthenticationToken: session.AuthenticationToken(),
				Timestamp:           time.Now(),
				TimeoutHint:         60_000,
				RequestHandle:       55,
			},
		}, nil); err != nil {
			t.Fatal(err)
		}

		sub.Lock()
		sub.publishRequestCount = 1
		sub.keepAliveCount = 0
		sub.maxKeepAliveCount = 5
		sub.maxNotificationsPerPublish = 0 // forces len(nd) == 0 after removePublishRequest()
		sub.Unlock()

		// Must NOT write to ch (which has no reader on clientConn and would block if written!)
		// and MUST put the PublishRequest back onto session.publishRequests.
		if err := sub.publish(time.Now()); err != nil {
			t.Fatalf("sub.publish() err = %v", err)
		}
		if got := len(session.publishRequests); got != 1 {
			t.Fatalf("session.publishRequests len = %d, want 1 (request should be put back)", got)
		}
	})

	t.Run("handleLatePublishRequest skips retransmissionQueue and seq increment when nd empty", func(t *testing.T) {
		srv := newForkUnitServer()
		session := newForkSession(srv, "late-empty")
		if err := srv.sessionManager.Add(session); err != nil {
			t.Fatal(err)
		}
		sub := NewSubscription(srv.subscriptionManager, session, 250, 20, 3, 0, true, 0)
		if err := srv.subscriptionManager.Add(sub); err != nil {
			t.Fatal(err)
		}
		defer sub.Delete()

		nodeID := ua.NewNodeIDString(2, "late-empty-var")
		node := NewVariableNode(
			srv, nodeID, ua.NewQualifiedName(2, "late-empty-var"), ua.NewLocalizedText("v", ""), ua.LocalizedText{}, nil, nil,
			ua.NewDataValue(uint32(1), ua.Good, time.Time{}, 0, time.Now(), 0), ua.DataTypeIDUInt32, ua.ValueRankScalar, nil,
			ua.AccessLevelsCurrentRead, 0, false, nil,
		)
		item := NewDataChangeMonitoredItem(
			sub, node, ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDValue}, ua.MonitoringModeDisabled,
			ua.MonitoringParameters{ClientHandle: 1, SamplingInterval: 0, QueueSize: 2, DiscardOldest: true},
			ua.TimestampsToReturnBoth, 0,
		)
		if !sub.AppendItem(item) {
			t.Fatal("failed to append item")
		}
		item.Lock()
		item.monitoringMode = ua.MonitoringModeReporting
		item.enqueue(ua.NewDataValue(uint32(7), ua.Good, time.Now(), 0, time.Now(), 0))
		item.Unlock()

		sub.Lock()
		sub.isLate = true
		sub.maxNotificationsPerPublish = 0 // makes notifications(0) return empty nd
		sub.nextSequenceNumber = 5
		sub.Unlock()

		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newPipeChannel(srv, serverConn)
		ch.opened = true
		ch.tokenID = 1
		ch.securityMode = ua.MessageSecurityModeNone

		session.SetSecureChannelId(ch.ChannelID())
		_ = clientConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		done := make(chan error, 1)
		go func() {
			_, err := sub.handleLatePublishRequest(ch, 77, &ua.PublishRequest{
				RequestHeader: ua.RequestHeader{
					AuthenticationToken: session.AuthenticationToken(),
					Timestamp:           time.Now(),
					RequestHandle:       77,
				},
			}, nil)
			done <- err
		}()
		var resp ua.PublishResponse
		decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDPublishResponseEncodingDefaultBinary, &resp)
		if err := <-done; err != nil {
			t.Fatal(err)
		}

		sub.RLock()
		qLen := sub.retransmissionQueue.Len()
		nextSeq := sub.nextSequenceNumber
		sub.RUnlock()
		if qLen != 0 {
			t.Fatalf("retransmissionQueue len = %d, want 0 for empty late notification", qLen)
		}
		if nextSeq != 5 {
			t.Fatalf("nextSequenceNumber = %d, want 5 (must not advance on empty nd)", nextSeq)
		}
		if len(resp.AvailableSequenceNumbers) != 0 || len(resp.NotificationMessage.NotificationData) != 0 {
			t.Fatalf("unexpected late empty response: avail=%v data=%#v", resp.AvailableSequenceNumbers, resp.NotificationMessage.NotificationData)
		}
	})

	t.Run("advanceSequenceNumberLocked wraps MaxUint32 to 1 skipping 0", func(t *testing.T) {
		sub := &Subscription{nextSequenceNumber: math.MaxUint32}
		sub.advanceSequenceNumberLocked()
		if sub.nextSequenceNumber != 1 {
			t.Fatalf("wrapped nextSequenceNumber = %d, want 1", sub.nextSequenceNumber)
		}
	})
}

type serializedWriteConn struct {
	net.Conn
	inWrite        atomic.Int32
	overlap        atomic.Bool
	firstWriteHit  chan struct{}
	releaseFirst   chan struct{}
	firstWriteOnce sync.Once
	closed         atomic.Bool
}

func (c *serializedWriteConn) SetWriteDeadline(t time.Time) error {
	if c.inWrite.Add(1) > 1 {
		c.overlap.Store(true)
	}
	err := c.Conn.SetWriteDeadline(t)
	c.inWrite.Add(-1)
	return err
}

func (c *serializedWriteConn) Write(p []byte) (int, error) {
	if c.inWrite.Add(1) > 1 {
		c.overlap.Store(true)
	}
	defer c.inWrite.Add(-1)
	c.firstWriteOnce.Do(func() {
		close(c.firstWriteHit)
		<-c.releaseFirst
	})
	return c.Conn.Write(p)
}

func (c *serializedWriteConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func TestSecureChannelAbortSerializesWithWrite(t *testing.T) {
	srv := newForkUnitServer()
	rawServerConn, clientConn := net.Pipe()
	defer clientConn.Close()

	// Drain clientConn asynchronously so writes never block on pipe backpressure.
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_, _ = io.Copy(io.Discard, clientConn)
	}()

	tracked := &serializedWriteConn{
		Conn:          rawServerConn,
		firstWriteHit: make(chan struct{}),
		releaseFirst:  make(chan struct{}),
	}
	ch := newPipeChannel(srv, tracked)
	ch.opened = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- ch.Write(&ua.ServiceFault{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: 1,
				ServiceResult: ua.BadInternalError,
			},
		}, 1)
	}()

	<-tracked.firstWriteHit

	abortDone := make(chan error, 1)
	go func() {
		abortDone <- ch.Abort(ua.BadSecurityPolicyRejected, "aborted")
	}()

	// Give Abort a moment to contend on sendingSemaphore while Write holds it;
	// if Abort did not use sendingSemaphore, it would immediately enter Write/SetWriteDeadline and trip overlap.
	time.Sleep(25 * time.Millisecond)
	close(tracked.releaseFirst)

	if err := <-writeDone; err != nil {
		t.Fatalf("ch.Write err = %v", err)
	}
	if err := <-abortDone; err != nil {
		t.Fatalf("ch.Abort err = %v", err)
	}
	<-drainDone

	if tracked.overlap.Load() {
		t.Fatal("Abort() overlapped ch.Write() / SetWriteDeadline() without sendingSemaphore serialization")
	}
	if !tracked.closed.Load() {
		t.Fatal("Abort() did not close underlying connection")
	}
}

func TestServerServeProvidedListenerAndClose(t *testing.T) {
	srv := newForkUnitServer()
	srv.closing = make(chan struct{})
	srv.workerpool = workerpool.New(2)

	if err := srv.Serve(nil); err != ua.BadResourceUnavailable {
		t.Fatalf("Serve(nil) err = %v, want %s", err, ua.BadResourceUnavailable)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ln)
	}()

	// Verify the caller-provided listener is actively accepting connections.
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial Serve(ln) listener failed: %v", err)
	}
	_ = conn.Close()

	if err := srv.Close(); err != nil {
		t.Fatalf("Server.Close() err = %v", err)
	}

	select {
	case err := <-serveErr:
		if err != ua.BadServerHalted {
			t.Fatalf("Serve(ln) after Close() err = %v, want %s", err, ua.BadServerHalted)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve(ln) did not exit after Server.Close()")
	}

	// Second Serve call on a closed server must fail cleanly with BadInternalError.
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	if err := srv.Serve(ln2); err != ua.BadInternalError {
		t.Fatalf("Serve on closed server err = %v, want %s", err, ua.BadInternalError)
	}
}
