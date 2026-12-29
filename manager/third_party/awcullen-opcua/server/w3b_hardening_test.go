package server

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"math"
	"math/big"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awcullen/opcua/ua"
	"github.com/gammazero/workerpool"
)

type countingPollListener struct {
	polls atomic.Int32
	hit   chan struct{}
	once  sync.Once
}

func (l *countingPollListener) Poll() {
	l.polls.Add(1)
	if l.hit != nil {
		l.once.Do(func() { close(l.hit) })
	}
}

func TestPollGroupSubscribeRecoversAfterTOCTOUStopAndLazilyStarts(t *testing.T) {
	srv := newForkUnitServer()
	srv.closing = make(chan struct{})
	defer close(srv.closing)
	s := NewScheduler(srv)

	// Unused GetPollGroup must NOT launch a background goroutine.
	g := s.GetPollGroup(100 * time.Millisecond)
	g.Lock()
	started := g.running
	g.Unlock()
	if started {
		t.Fatal("GetPollGroup started a background goroutine before any subscriber attached")
	}

	// Simulate TOCTOU: listener1 subscribes and unsubscribes, stopping g while caller2 still holds g.
	l1 := &countingPollListener{}
	g.Subscribe(l1)
	g.Unsubscribe(l1)
	g.Lock()
	stopped := g.stopped
	g.Unlock()
	if !stopped {
		t.Fatal("expected PollGroup to stop after last subscriber unsubscribed")
	}

	// Caller2 subscribes via the stale stopped handle g; scheduler must transparently
	// re-acquire a live bucket and deliver Poll() callbacks.
	l2 := &countingPollListener{hit: make(chan struct{})}
	g.Subscribe(l2)
	select {
	case <-l2.hit:
	case <-time.After(time.Second):
		t.Fatal("subscriber attached to stale stopped PollGroup never received Poll()")
	}

	// Unsubscribing via the same handle g must remove l2 from the live bucket and stop it.
	g.Unsubscribe(l2)
	s.Lock()
	remaining := len(s.tickers)
	s.Unlock()
	if remaining != 0 {
		t.Fatalf("scheduler still has %d active buckets after Unsubscribe", remaining)
	}
}

func TestEqualDeadbandAbsoluteArraysUnsignedAndSignedOverflow(t *testing.T) {
	// Slices and fixed arrays must recurse on element values (not reflect.Value).
	if !equalDeadbandAbsolute([]float64{10.0, 20.0}, []float64{10.4, 19.6}, 0.5) {
		t.Fatal("[]float64 within deadband returned false")
	}
	if equalDeadbandAbsolute([]float64{10.0, 20.0}, []float64{10.0, 21.0}, 0.5) {
		t.Fatal("[]float64 outside deadband returned true")
	}
	if !equalDeadbandAbsolute([2]int32{10, -5}, [2]int32{12, -3}, 2.0) {
		t.Fatal("[2]int32 within deadband returned false")
	}
	if equalDeadbandAbsolute([2]int32{10, -5}, [2]int32{15, -5}, 2.0) {
		t.Fatal("[2]int32 outside deadband returned true")
	}
	if !equalDeadbandAbsolute([]uint8{5, 20}, []uint8{10, 18}, 5.0) {
		t.Fatal("[]uint8 within deadband returned false")
	}
	if equalDeadbandAbsolute([]uint8{5, 20}, []uint8{11, 20}, 5.0) {
		t.Fatal("[]uint8 outside deadband returned true")
	}

	// Unsigned subtraction must not underflow when current < previous.
	if !equalDeadbandAbsolute(uint8(5), uint8(10), 5.0) {
		t.Fatal("uint8(5) vs uint8(10) deadband=5 underflowed")
	}
	if !equalDeadbandAbsolute(uint16(100), uint16(105), 5.0) {
		t.Fatal("uint16(100) vs uint16(105) deadband=5 underflowed")
	}
	if !equalDeadbandAbsolute(uint32(10), uint32(14), 4.0) {
		t.Fatal("uint32(10) vs uint32(14) deadband=4 underflowed")
	}
	if !equalDeadbandAbsolute(uint64(1), uint64(4), 3.0) {
		t.Fatal("uint64(1) vs uint64(4) deadband=3 underflowed")
	}
	if equalDeadbandAbsolute(uint64(1), uint64(4), 2.0) {
		t.Fatal("uint64(1) vs uint64(4) deadband=2 unexpectedly returned true")
	}

	// Signed subtraction must not overflow on math.MinInt64 / math.MaxInt64.
	if equalDeadbandAbsolute(int64(math.MinInt64), int64(10), 100.0) {
		t.Fatal("MinInt64 vs 10 overflowed signed subtraction")
	}
	if equalDeadbandAbsolute(int64(math.MaxInt64), int64(math.MinInt64), 1e18) {
		t.Fatal("MaxInt64 vs MinInt64 overflowed signed subtraction")
	}
	if !equalDeadbandAbsolute(int64(math.MinInt64), int64(math.MinInt64+5), 5.0) {
		t.Fatal("MinInt64 vs MinInt64+5 within deadband=5 returned false")
	}
	if equalDeadbandAbsolute(int64(10), int64(10), -1.0) || equalDeadbandAbsolute(int64(10), int64(10), math.NaN()) {
		t.Fatal("negative or NaN deadband unexpectedly returned true")
	}
}

func TestNamespaceManagerGraphTraversalDeleteChildrenAndDefensiveClones(t *testing.T) {
	srv := newForkUnitServer()
	nm := NewNamespaceManager(srv)

	// 1. GetSubTypes must follow ref.TargetID and handle cycles without infinite loop.
	t0ID := ua.NewNodeIDString(1, "Type0")
	t1ID := ua.NewNodeIDString(1, "Type1")
	t2ID := ua.NewNodeIDString(1, "Type2")
	t0 := NewObjectTypeNode(srv, t0ID, ua.NewQualifiedName(1, "Type0"), ua.NewLocalizedText("Type0", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasSubtype, IsInverse: false, TargetID: ua.NewExpandedNodeID(t1ID)},
	}, false)
	t1 := NewObjectTypeNode(srv, t1ID, ua.NewQualifiedName(1, "Type1"), ua.NewLocalizedText("Type1", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasSubtype, IsInverse: false, TargetID: ua.NewExpandedNodeID(t2ID)},
	}, false)
	t2 := NewObjectTypeNode(srv, t2ID, ua.NewQualifiedName(1, "Type2"), ua.NewLocalizedText("Type2", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasSubtype, IsInverse: false, TargetID: ua.NewExpandedNodeID(t0ID)},
	}, false)
	if err := nm.AddNodes(t0, t1, t2); err != nil {
		t.Fatal(err)
	}
	subtypes := nm.GetSubTypes(t0)
	if len(subtypes) != 2 || subtypes[0].NodeID() != t1ID || subtypes[1].NodeID() != t2ID {
		t.Fatalf("GetSubTypes(t0) = %v, want [Type1, Type2]", subtypes)
	}

	// 2. GetChildren must be cycle-safe and DeleteNode must respect deleteChildren == false.
	parentID := ua.NewNodeIDString(1, "ParentObj")
	childID := ua.NewNodeIDString(1, "ChildObj")
	parent := NewObjectNode(srv, parentID, ua.NewQualifiedName(1, "ParentObj"), ua.NewLocalizedText("Parent", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasComponent, IsInverse: false, TargetID: ua.NewExpandedNodeID(childID)},
	}, 0)
	child := NewObjectNode(srv, childID, ua.NewQualifiedName(1, "ChildObj"), ua.NewLocalizedText("Child", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasComponent, IsInverse: false, TargetID: ua.NewExpandedNodeID(parentID)},
	}, 0)
	if err := nm.AddNodes(parent, child); err != nil {
		t.Fatal(err)
	}
	children := nm.GetChildren(parent, nil, hasChildandSubtypes)
	if len(children) != 1 || children[0].NodeID() != childID {
		t.Fatalf("GetChildren(parent) = %v, want [ChildObj]", children)
	}

	if err := nm.DeleteNode(parent, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := nm.FindNode(parentID); ok {
		t.Fatal("parent was not deleted")
	}
	if _, ok := nm.FindNode(childID); !ok {
		t.Fatal("child was deleted despite deleteChildren == false")
	}

	// Verify deleteChildren == true deletes children as well.
	p2ID := ua.NewNodeIDString(1, "Parent2")
	c2ID := ua.NewNodeIDString(1, "Child2")
	p2 := NewObjectNode(srv, p2ID, ua.NewQualifiedName(1, "Parent2"), ua.NewLocalizedText("P2", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasComponent, IsInverse: false, TargetID: ua.NewExpandedNodeID(c2ID)},
	}, 0)
	c2 := NewObjectNode(srv, c2ID, ua.NewQualifiedName(1, "Child2"), ua.NewLocalizedText("C2", ""), ua.LocalizedText{}, nil, nil, 0)
	if err := nm.AddNodes(p2, c2); err != nil {
		t.Fatal(err)
	}
	if err := nm.DeleteNode(p2, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := nm.FindNode(c2ID); ok {
		t.Fatal("child was not deleted when deleteChildren == true")
	}

	// 3. FindVariantType and OnEvent must terminate on cycles.
	dtAID := ua.NewNodeIDString(1, "CycleDT_A")
	dtBID := ua.NewNodeIDString(1, "CycleDT_B")
	dtA := NewDataTypeNode(srv, dtAID, ua.NewQualifiedName(1, "CycleDT_A"), ua.NewLocalizedText("A", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasSubtype, IsInverse: true, TargetID: ua.NewExpandedNodeID(dtBID)},
	}, false, nil)
	dtB := NewDataTypeNode(srv, dtBID, ua.NewQualifiedName(1, "CycleDT_B"), ua.NewLocalizedText("B", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasSubtype, IsInverse: true, TargetID: ua.NewExpandedNodeID(dtAID)},
	}, false, nil)
	if err := nm.AddNodes(dtA, dtB); err != nil {
		t.Fatal(err)
	}
	if vt := nm.FindVariantType(dtAID); vt != ua.VariantTypeNull {
		t.Fatalf("FindVariantType(cycle) = %d, want VariantTypeNull", vt)
	}

	evAID := ua.NewNodeIDString(1, "EvA")
	evBID := ua.NewNodeIDString(1, "EvB")
	evA := NewObjectNode(srv, evAID, ua.NewQualifiedName(1, "EvA"), ua.NewLocalizedText("EvA", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasNotifier, IsInverse: true, TargetID: ua.NewExpandedNodeID(evBID)},
	}, 1)
	evB := NewObjectNode(srv, evBID, ua.NewQualifiedName(1, "EvB"), ua.NewLocalizedText("EvB", ""), ua.LocalizedText{}, nil, []ua.Reference{
		{ReferenceTypeID: ua.ReferenceTypeIDHasNotifier, IsInverse: true, TargetID: ua.NewExpandedNodeID(evAID)},
	}, 1)
	if err := nm.AddNodes(evA, evB); err != nil {
		t.Fatal(err)
	}
	if err := nm.OnEvent(evA, &ua.BaseEvent{}); err != nil {
		t.Fatalf("OnEvent(cycle) err = %v", err)
	}

	// 4. Exported slice getters return defensive copies.
	uris := nm.NamespaceUris()
	orig0 := uris[0]
	uris[0] = "mutated"
	if nm.NamespaceUris()[0] != orig0 {
		t.Fatal("mutating NamespaceUris() modified internal slice")
	}

	srvUris := srv.ServerUris()
	if len(srvUris) > 0 {
		origSrv0 := srvUris[0]
		srvUris[0] = "mutated"
		if srv.ServerUris()[0] != origSrv0 {
			t.Fatal("mutating Server.ServerUris() modified internal slice")
		}
	}
	rps := srv.RolePermissions()
	if len(rps) > 0 {
		origPerm := rps[0].Permissions
		rps[0].Permissions = 0
		if srv.RolePermissions()[0].Permissions != origPerm {
			t.Fatal("mutating Server.RolePermissions() modified internal slice")
		}
	}
}

func TestRulesBasedRolesProviderContinuesPastNonMatchingRulesAndDeduplicates(t *testing.T) {
	provider := NewRulesBasedRolesProvider([]IdentityMappingRule{
		{
			// Rule 1 fails Application check (should continue, NOT break!)
			NodeID:              ua.ObjectIDWellKnownRoleSecurityAdmin,
			ApplicationsExclude: false,
			Applications:        []string{"urn:other-app"},
			EndpointsExclude:    true,
			Identities:          []ua.IdentityMappingRuleType{{CriteriaType: ua.IdentityCriteriaTypeAuthenticatedUser}},
		},
		{
			// Rule 2 fails Endpoint check (should continue, NOT break!)
			NodeID:              ua.ObjectIDWellKnownRoleConfigureAdmin,
			ApplicationsExclude: true,
			EndpointsExclude:    false,
			Endpoints: []struct {
				EndpointUrl         string
				SecurityMode        string
				SecurityPolicyURI   string
				TransportProfileUri string
			}{{EndpointUrl: "opc.tcp://other:4840"}},
			Identities: []ua.IdentityMappingRuleType{{CriteriaType: ua.IdentityCriteriaTypeAuthenticatedUser}},
		},
		{
			// Rule 3 matches BOTH identities -> role must appear only once!
			NodeID:              ua.ObjectIDWellKnownRoleOperator,
			ApplicationsExclude: true,
			EndpointsExclude:    true,
			Identities: []ua.IdentityMappingRuleType{
				{CriteriaType: ua.IdentityCriteriaTypeAuthenticatedUser},
				{CriteriaType: ua.IdentityCriteriaTypeUserName, Criteria: "alice"},
			},
		},
		{
			// Rule 4 duplicates RoleOperator
			NodeID:              ua.ObjectIDWellKnownRoleOperator,
			ApplicationsExclude: true,
			EndpointsExclude:    true,
			Identities:          []ua.IdentityMappingRuleType{{CriteriaType: ua.IdentityCriteriaTypeUserName, Criteria: "alice"}},
		},
		{
			// Rule 5 adds RoleEngineer
			NodeID:              ua.ObjectIDWellKnownRoleEngineer,
			ApplicationsExclude: true,
			EndpointsExclude:    true,
			Identities:          []ua.IdentityMappingRuleType{{CriteriaType: ua.IdentityCriteriaTypeUserName, Criteria: "alice"}},
		},
	})

	roles, err := provider.GetRoles(ua.UserNameIdentity{UserName: "alice"}, "urn:my-client", "opc.tcp://server:4840")
	if err != nil {
		t.Fatalf("GetRoles() err = %v", err)
	}
	if len(roles) != 2 || roles[0] != ua.ObjectIDWellKnownRoleOperator || roles[1] != ua.ObjectIDWellKnownRoleEngineer {
		t.Fatalf("GetRoles() = %v, want [Operator, Engineer]", roles)
	}
}

func TestHandlePublishChecksSessionSubscriptionsNotGlobal(t *testing.T) {
	srv := newForkUnitServer()
	sessionA := newForkSession(srv, "sess-with-sub")
	sessionB := newForkSession(srv, "sess-without-sub")
	if err := srv.sessionManager.Add(sessionA); err != nil {
		t.Fatal(err)
	}
	if err := srv.sessionManager.Add(sessionB); err != nil {
		t.Fatal(err)
	}

	subA := NewSubscription(srv.subscriptionManager, sessionA, 250, 20, 5, 0, true, 0)
	if err := srv.subscriptionManager.Add(subA); err != nil {
		t.Fatal(err)
	}
	defer subA.Delete()

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	ch := newPipeChannel(srv, serverConn)
	ch.opened = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone
	sessionB.SetSecureChannelId(ch.ChannelID())

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.handlePublish(ch, 11, &ua.PublishRequest{
			RequestHeader: ua.RequestHeader{
				AuthenticationToken: sessionB.AuthenticationToken(),
				Timestamp:           time.Now(),
				RequestHandle:       11,
				TimeoutHint:         5000,
			},
		})
	}()
	fault := decodeServiceFaultFromPipe(t, clientConn)
	if err := <-errCh; err != nil {
		t.Fatalf("handlePublish err = %v", err)
	}
	if fault.ServiceResult != ua.BadNoSubscription {
		t.Fatalf("Publish on session without subscriptions fault = %s, want %s", fault.ServiceResult, ua.BadNoSubscription)
	}
}

func TestWriteRangeTypeMismatchReturnsBadTypeMismatchWithoutPanic(t *testing.T) {
	cases := []struct {
		name   string
		source ua.DataValue
		write  ua.DataValue
		rng    string
	}{
		{
			name:   "string source with int32 value",
			source: ua.NewDataValue("hello", ua.Good, time.Time{}, 0, time.Time{}, 0),
			write:  ua.NewDataValue(int32(42), ua.Good, time.Time{}, 0, time.Time{}, 0),
			rng:    "0:1",
		},
		{
			name:   "ByteString source with string value",
			source: ua.NewDataValue(ua.ByteString("abcd"), ua.Good, time.Time{}, 0, time.Time{}, 0),
			write:  ua.NewDataValue("xy", ua.Good, time.Time{}, 0, time.Time{}, 0),
			rng:    "0:1",
		},
		{
			name:   "[]int32 source with []string value",
			source: ua.NewDataValue([]int32{1, 2, 3}, ua.Good, time.Time{}, 0, time.Time{}, 0),
			write:  ua.NewDataValue([]string{"a"}, ua.Good, time.Time{}, 0, time.Time{}, 0),
			rng:    "0",
		},
		{
			name:   "[]float64 source with nil value",
			source: ua.NewDataValue([]float64{1.0, 2.0}, ua.Good, time.Time{}, 0, time.Time{}, 0),
			write:  ua.NewDataValue(nil, ua.Good, time.Time{}, 0, time.Time{}, 0),
			rng:    "0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, status := writeRange(tc.source, tc.write, tc.rng)
			if status != ua.BadTypeMismatch {
				t.Fatalf("writeRange(%s) status = %s, want %s", tc.name, status, ua.BadTypeMismatch)
			}
		})
	}
}

func TestSessionRemovePublishRequestUsesServerReceivedAtAndZeroTimeoutHint(t *testing.T) {
	srv := newForkUnitServer()
	session := newForkSession(srv, "pub-timeout")
	active, _ := newPublishTestChannel(srv)
	session.SetSecureChannelId(active.ChannelID())

	// 1. Skewed client Timestamp (2 hours in the past) must NOT expire a freshly received request.
	skewedReq := &ua.PublishRequest{
		RequestHeader: ua.RequestHeader{
			Timestamp:     time.Now().Add(-2 * time.Hour),
			RequestHandle: 1,
			TimeoutHint:   5000,
		},
	}
	if err := session.addPublishRequest(active, 1, skewedReq, nil); err != nil {
		t.Fatal(err)
	}
	_, rid, req, _, ok, err := session.removePublishRequest()
	if err != nil || !ok || rid != 1 || req != skewedReq {
		t.Fatalf("removePublishRequest(skewed client clock) = (rid=%d, ok=%v, err=%v), want rid=1 ok=true", rid, ok, err)
	}

	// 2. TimeoutHint == 0 means no timeout hint (must NOT expire immediately).
	zeroHintReq := &ua.PublishRequest{
		RequestHeader: ua.RequestHeader{
			Timestamp:     time.Now().Add(-time.Hour),
			RequestHandle: 2,
			TimeoutHint:   0,
		},
	}
	if err := session.addPublishRequest(active, 2, zeroHintReq, nil); err != nil {
		t.Fatal(err)
	}
	_, rid, req, _, ok, err = session.removePublishRequest()
	if err != nil || !ok || rid != 2 || req != zeroHintReq {
		t.Fatalf("removePublishRequest(TimeoutHint=0) = (rid=%d, ok=%v, err=%v), want rid=2 ok=true", rid, ok, err)
	}

	// 3. Positive TimeoutHint that genuinely elapsed server-side expires and writes BadTimeout.
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	ch := newPipeChannel(srv, serverConn)
	ch.opened = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone

	ch.tokenExpiration = time.Now().Add(time.Minute)
	session.SetSecureChannelId(ch.ChannelID())
	expiringReq := &ua.PublishRequest{
		RequestHeader: ua.RequestHeader{
			Timestamp:     time.Now().Add(time.Hour), // client clock far in future must not prevent server-side expiry
			RequestHandle: 3,
			TimeoutHint:   1,
		},
	}
	if err := session.addPublishRequest(ch, 3, expiringReq, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)

	done := make(chan struct {
		ok  bool
		err error
	}, 1)
	go func() {
		_, _, _, _, ok, err := session.removePublishRequest()
		done <- struct {
			ok  bool
			err error
		}{ok: ok, err: err}
	}()
	fault := decodeServiceFaultFromPipe(t, clientConn)
	res := <-done
	if res.err != nil || res.ok {
		t.Fatalf("removePublishRequest(expired) = (ok=%v, err=%v), want (false, nil)", res.ok, res.err)
	}
	if fault.ServiceResult != ua.BadTimeout {
		t.Fatalf("expired PublishRequest fault = %s, want %s", fault.ServiceResult, ua.BadTimeout)
	}
}

func TestVariableNodeNilHistorianAndSynchronizedHandlers(t *testing.T) {
	srv := newForkUnitServer()
	v := NewVariableNode(
		srv, ua.NewNodeIDString(2, "hist"), ua.NewQualifiedName(2, "hist"),
		ua.NewLocalizedText("hist", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue(int32(0), ua.Good, time.Now(), 0, time.Now(), 0),
		ua.DataTypeIDInt32, ua.ValueRankScalar, nil, ua.AccessLevelsCurrentRead|ua.AccessLevelsCurrentWrite, 0,
		true, nil, // historizing=true with nil historian must not panic
	)
	v.SetValue(ua.NewDataValue(int32(7), ua.Good, time.Now(), 0, time.Now(), 0))
	if got := v.Value().Value; got != int32(7) {
		t.Fatalf("VariableNode.Value() = %v, want 7", got)
	}

	m := NewMethodNode(srv, ua.NewNodeIDString(2, "m"), ua.NewQualifiedName(2, "m"), ua.NewLocalizedText("m", ""), ua.LocalizedText{}, nil, nil, true)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			v.SetReadValueHandler(func(*Session, ua.ReadValueID) ua.DataValue { return ua.DataValue{} })
			v.SetWriteValueHandler(func(*Session, ua.WriteValue) (ua.DataValue, ua.StatusCode) { return ua.DataValue{}, ua.Good })
			m.SetCallMethodHandler(func(*Session, ua.CallMethodRequest) ua.CallMethodResult { return ua.CallMethodResult{} })
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = v.ReadValueHandler()
			_ = v.WriteValueHandler()
			_ = m.CallMethodHandler()
		}
	}()
	wg.Wait()
}

func TestServerSecureChannelEmptyDiscoveryURLsAndShortClientNonce(t *testing.T) {
	t.Run("discovery-only channel tolerates empty DiscoveryURLs", func(t *testing.T) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1),
			Subject:      pkix.Name{CommonName: "Server"},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
		}
		certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		srv := newForkUnitServer()
		srv.localDescription = ua.ApplicationDescription{
			ApplicationURI: "urn:test:server",
			DiscoveryURLs:  nil, // intentionally empty
		}
		srv.endpointURL = "opc.tcp://127.0.0.1:4840"
		srv.localCertificate = certDER
		srv.localPrivateKey = key
		srv.endpointProfiles = []EndpointProfile{{
			SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256,
			SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
			AllowAnonymous:    true,
		}}

		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()

		ch := newServerSecureChannel(srv, serverConn, false)
		openErr := make(chan error, 1)
		go func() {
			openErr <- ch.Open()
		}()

		// Send HEL frame
		var helBuf bytes.Buffer
		helEnc := ua.NewBinaryEncoder(&helBuf, ua.NewEncodingContext())
		_ = helEnc.WriteUInt32(ua.MessageTypeHello)
		_ = helEnc.WriteUInt32(uint32(32 + len("opc.tcp://127.0.0.1:4840")))
		_ = helEnc.WriteUInt32(0)
		_ = helEnc.WriteUInt32(65536)
		_ = helEnc.WriteUInt32(65536)
		_ = helEnc.WriteUInt32(65536)
		_ = helEnc.WriteUInt32(16)
		_ = helEnc.WriteString("opc.tcp://127.0.0.1:4840")
		if _, err := clientConn.Write(helBuf.Bytes()); err != nil {
			t.Fatal(err)
		}
		// Read ACK frame (28 bytes)
		ack := make([]byte, 28)
		if _, err := clientConn.Read(ack); err != nil {
			t.Fatal(err)
		}

		// Send OPN with SecurityPolicy#None & Mode=None (triggers discoveryOnly fallback).
		var body bytes.Buffer
		bodyEnc := ua.NewBinaryEncoder(&body, ua.NewEncodingContext())
		_ = bodyEnc.WriteNodeID(ua.ObjectIDOpenSecureChannelRequestEncodingDefaultBinary)
		_ = bodyEnc.Encode(&ua.OpenSecureChannelRequest{
			RequestHeader:     ua.RequestHeader{Timestamp: time.Now(), RequestHandle: 1},
			RequestType:       ua.SecurityTokenRequestTypeIssue,
			SecurityMode:      ua.MessageSecurityModeNone,
			RequestedLifetime: 60000,
		})
		var opn bytes.Buffer
		opnEnc := ua.NewBinaryEncoder(&opn, ua.NewEncodingContext())
		_ = opnEnc.WriteUInt32(ua.MessageTypeOpenFinal)
		_ = opnEnc.WriteUInt32(0) // placeholder length
		_ = opnEnc.WriteUInt32(0) // channelID
		_ = opnEnc.WriteString(ua.SecurityPolicyURINone)
		_ = opnEnc.WriteByteArray(nil)
		_ = opnEnc.WriteByteArray(nil)
		_ = opnEnc.WriteUInt32(1) // seq
		_ = opnEnc.WriteUInt32(1) // reqID
		opnBytes := append(opn.Bytes(), body.Bytes()...)
		binary.LittleEndian.PutUint32(opnBytes[4:8], uint32(len(opnBytes)))
		if _, err := clientConn.Write(opnBytes); err != nil {
			t.Fatal(err)
		}

		// Read OpenSecureChannelResponse chunk so ch.Write unblocks.
		respHdr := make([]byte, 8)
		if _, err := clientConn.Read(respHdr); err != nil {
			t.Fatal(err)
		}
		respLen := int(binary.LittleEndian.Uint32(respHdr[4:8]))
		if respLen > 8 {
			rest := make([]byte, respLen-8)
			if _, err := clientConn.Read(rest); err != nil {
				t.Fatal(err)
			}
		}

		if err := <-openErr; err != nil {
			t.Fatalf("discovery-only Open() with empty DiscoveryURLs err = %v", err)
		}
		if !ch.discoveryOnly || ch.localEndpoint.EndpointURL != "opc.tcp://127.0.0.1:4840" {
			t.Fatalf("discoveryOnly=%v endpointURL=%q", ch.discoveryOnly, ch.localEndpoint.EndpointURL)
		}
	})

	t.Run("renewal rejects short ClientNonce on encrypted channel", func(t *testing.T) {
		srv := newForkUnitServer()
		ch := &serverSecureChannel{
			srv:               srv,
			securityPolicyURI: ua.SecurityPolicyURIBasic256Sha256,
			securityPolicy:    new(ua.SecurityPolicyBasic256Sha256),
			securityMode:      ua.MessageSecurityModeSignAndEncrypt,
		}
		err := ch.handleOpenSecureChannel(2, &ua.OpenSecureChannelRequest{
			RequestType:       ua.SecurityTokenRequestTypeRenew,
			SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
			ClientNonce:       ua.ByteString(bytes.Repeat([]byte{0xAB}, 16)), // < 32 bytes
			RequestedLifetime: 60000,
		})
		if err != ua.BadNonceInvalid {
			t.Fatalf("handleOpenSecureChannel(short nonce) err = %v, want %s", err, ua.BadNonceInvalid)
		}
	})

	t.Run("initial Open rejects short ClientNonce on encrypted channel", func(t *testing.T) {
		srvKey, srvCert := generateTestRSACert(t, "nonce-server")
		cliKey, cliCert := generateTestRSACert(t, "nonce-client")
		srv := newForkUnitServer()
		srv.endpointURL = "opc.tcp://127.0.0.1:4840"
		srv.localCertificate = srvCert
		srv.localPrivateKey = srvKey
		srv.suppressCertificateChainIncomplete = true
		srv.suppressCertificateRevocationUnknown = true
		srv.endpointProfiles = []EndpointProfile{{
			SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256,
			SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
			AllowAnonymous:    true,
		}}

		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		ch := newServerSecureChannel(srv, serverConn, false)

		openErr := make(chan error, 1)
		go func() {
			openErr <- ch.Open()
		}()

		// Send HEL and read ACK.
		var helBuf bytes.Buffer
		helEnc := ua.NewBinaryEncoder(&helBuf, ua.NewEncodingContext())
		_ = helEnc.WriteUInt32(ua.MessageTypeHello)
		_ = helEnc.WriteUInt32(uint32(32 + len(srv.endpointURL)))
		_ = helEnc.WriteUInt32(0)
		_ = helEnc.WriteUInt32(65536)
		_ = helEnc.WriteUInt32(65536)
		_ = helEnc.WriteUInt32(65536)
		_ = helEnc.WriteUInt32(16)
		_ = helEnc.WriteString(srv.endpointURL)
		if _, err := clientConn.Write(helBuf.Bytes()); err != nil {
			t.Fatal(err)
		}
		ack := make([]byte, 28)
		if _, err := clientConn.Read(ack); err != nil {
			t.Fatal(err)
		}

		// Build signed & encrypted Basic256Sha256 OPN with a 16-byte (< 32) ClientNonce.
		policy := new(ua.SecurityPolicyBasic256Sha256)
		var body bytes.Buffer
		bodyEnc := ua.NewBinaryEncoder(&body, ua.NewEncodingContext())
		_ = bodyEnc.WriteNodeID(ua.ObjectIDOpenSecureChannelRequestEncodingDefaultBinary)
		_ = bodyEnc.Encode(&ua.OpenSecureChannelRequest{
			RequestHeader:     ua.RequestHeader{Timestamp: time.Now(), RequestHandle: 1},
			RequestType:       ua.SecurityTokenRequestTypeIssue,
			SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
			ClientNonce:       ua.ByteString(bytes.Repeat([]byte{0xCD}, 16)),
			RequestedLifetime: 60000,
		})
		// Asymmetric header
		srvThumb := sha1.Sum(srvCert)
		var plain bytes.Buffer
		plainEnc := ua.NewBinaryEncoder(&plain, ua.NewEncodingContext())
		_ = plainEnc.WriteUInt32(ua.MessageTypeOpenFinal)
		_ = plainEnc.WriteUInt32(0) // length placeholder
		_ = plainEnc.WriteUInt32(0) // channelID
		_ = plainEnc.WriteString(ua.SecurityPolicyURIBasic256Sha256)
		_ = plainEnc.WriteByteArray(cliCert)
		_ = plainEnc.WriteByteArray(srvThumb[:])
		plainHeaderSize := plain.Len()

		_ = plainEnc.WriteUInt32(1) // seq
		_ = plainEnc.WriteUInt32(1) // reqID
		_, _ = plain.Write(body.Bytes())

		sigSize := cliKey.Size()
		cipherBlock := srvKey.Size()
		plainBlock := cipherBlock - policy.RSAPaddingSize()
		padHeader := 1
		if cipherBlock > 256 {
			padHeader = 2
		}
		payloadLen := (plain.Len() - plainHeaderSize) + padHeader + sigSize
		padSize := (plainBlock - (payloadLen % plainBlock)) % plainBlock
		padByte := byte(padSize & 0xFF)
		_ = plainEnc.WriteByte(padByte)
		for i := 0; i < padSize; i++ {
			_ = plainEnc.WriteByte(padByte)
		}
		if padHeader == 2 {
			_ = plainEnc.WriteByte(byte((padSize >> 8) & 0xFF))
		}
		chunkSize := plainHeaderSize + ((plain.Len()-plainHeaderSize+sigSize)/plainBlock)*cipherBlock
		raw := plain.Bytes()
		binary.LittleEndian.PutUint32(raw[4:8], uint32(chunkSize))
		sig, err := policy.RSASign(cliKey, raw)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, sig...)

		out := make([]byte, 0, chunkSize)
		out = append(out, raw[:plainHeaderSize]...)
		for off := plainHeaderSize; off < len(raw); off += plainBlock {
			ct, err := policy.RSAEncrypt(&srvKey.PublicKey, raw[off:off+plainBlock])
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, ct...)
		}
		if _, err := clientConn.Write(out); err != nil {
			t.Fatal(err)
		}

		if err := <-openErr; err != ua.BadNonceInvalid {
			t.Fatalf("initial Open(short ClientNonce) err = %v, want %s", err, ua.BadNonceInvalid)
		}
	})
}

func TestServerNewFailureDoesNotLeakGoroutines(t *testing.T) {
	runtime.GC()
	before := runtime.NumGoroutine()
	for i := 0; i < 5; i++ {
		_, err := New(
			ua.ApplicationDescription{ApplicationURI: "urn:test:leak"},
			"nonexistent-cert.pem",
			"nonexistent-key.pem",
			"opc.tcp://127.0.0.1:0",
		)
		if err == nil {
			t.Fatal("New() with missing cert/key unexpectedly succeeded")
		}
	}
	runtime.GC()
	after := runtime.NumGoroutine()
	if after > before+1 {
		t.Fatalf("goroutine count grew from %d to %d after failed server.New() calls", before, after)
	}
}

type deadlineTrackingConn struct {
	net.Conn
	setDeadlineCalls     atomic.Int32
	setReadDeadlineCalls atomic.Int32
}

func (c *deadlineTrackingConn) SetDeadline(t time.Time) error {
	c.setDeadlineCalls.Add(1)
	return c.Conn.SetDeadline(t)
}

func (c *deadlineTrackingConn) SetReadDeadline(t time.Time) error {
	c.setReadDeadlineCalls.Add(1)
	return c.Conn.SetReadDeadline(t)
}

func buildSignedEncryptedSymFrame(t *testing.T, policy ua.SecurityPolicy, channelID, tokenID, seq, reqID uint32, localNonce, remoteNonce, body []byte, corruptHMAC bool) []byte {
	t.Helper()
	sigKeySize := policy.SymSignatureKeySize()
	encKeySize := policy.SymEncryptionKeySize()
	ivSize := policy.SymEncryptionBlockSize()
	keyMaterial := calculatePSHA(localNonce, remoteNonce, sigKeySize+encKeySize+ivSize, policy.PolicyURI())
	signKey := keyMaterial[:sigKeySize]
	encKey := keyMaterial[sigKeySize : sigKeySize+encKeySize]
	iv := keyMaterial[sigKeySize+encKeySize:]

	mac := policy.SymHMACFactory(signKey)
	block, err := aes.NewCipher(encKey)
	if err != nil {
		t.Fatal(err)
	}
	sigSize := policy.SymSignatureSize()
	plainHeaderSize := 16
	padHeader := 1
	unpadded := sequenceHeaderSize + len(body) + padHeader + sigSize
	padSize := (ivSize - (unpadded % ivSize)) % ivSize
	chunkSize := plainHeaderSize + unpadded + padSize

	var buf bytes.Buffer
	enc := ua.NewBinaryEncoder(&buf, ua.NewEncodingContext())
	_ = enc.WriteUInt32(ua.MessageTypeFinal)
	_ = enc.WriteUInt32(uint32(chunkSize))
	_ = enc.WriteUInt32(channelID)
	_ = enc.WriteUInt32(tokenID)
	_ = enc.WriteUInt32(seq)
	_ = enc.WriteUInt32(reqID)
	_, _ = buf.Write(body)
	for i := 0; i <= padSize; i++ {
		_ = enc.WriteByte(byte(padSize))
	}
	raw := buf.Bytes()
	mac.Reset()
	_, _ = mac.Write(raw)
	sig := mac.Sum(nil)
	if corruptHMAC {
		sig[0] ^= 0xFF
	}
	raw = append(raw, sig...)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(raw[plainHeaderSize:], raw[plainHeaderSize:])
	return raw
}

func TestServerSecureChannelTokenRenewalCommitsOnlyAfterHMACAndUsesSetReadDeadline(t *testing.T) {
	srv := newForkUnitServer()
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	tracked := &deadlineTrackingConn{Conn: serverConn}

	ch := newPipeChannel(srv, tracked)
	ch.opened = true
	ch.securityPolicyURI = ua.SecurityPolicyURIBasic256Sha256
	ch.securityPolicy = new(ua.SecurityPolicyBasic256Sha256)
	ch.securityMode = ua.MessageSecurityModeSignAndEncrypt
	ch.localNonce = bytes.Repeat([]byte{0x11}, 32)
	ch.remoteNonce = bytes.Repeat([]byte{0x22}, 32)
	ch.tokenID = 1
	ch.pendingTokenID = 2
	origExp := time.Now().Add(time.Minute)
	newExp := time.Now().Add(10 * time.Minute)
	ch.tokenExpiration = origExp
	ch.pendingTokenExpiration = newExp

	var reqBody bytes.Buffer
	reqEnc := ua.NewBinaryEncoder(&reqBody, ua.NewEncodingContext())
	_ = reqEnc.WriteNodeID(ua.ObjectIDGetEndpointsRequestEncodingDefaultBinary)
	_ = reqEnc.Encode(&ua.GetEndpointsRequest{RequestHeader: ua.RequestHeader{Timestamp: time.Now(), RequestHandle: 7}})

	// 1. Forged HMAC on pendingTokenID must NOT mutate tokenID, tokenExpiration, or deadlines.
	badFrame := buildSignedEncryptedSymFrame(t, ch.securityPolicy, ch.channelID, 2, 1, 1, ch.localNonce, ch.remoteNonce, reqBody.Bytes(), true)
	go func() { _, _ = clientConn.Write(badFrame) }()
	if _, _, err := ch.readRequest(); err != ua.BadSecurityChecksFailed {
		t.Fatalf("corrupt renewal frame err = %v, want %s", err, ua.BadSecurityChecksFailed)
	}
	if ch.tokenID != 1 || !ch.tokenExpiration.Equal(origExp) {
		t.Fatalf("forged frame mutated channel state: tokenID=%d exp=%v", ch.tokenID, ch.tokenExpiration)
	}
	if tracked.setDeadlineCalls.Load() != 0 {
		t.Fatalf("SetDeadline called %d times, want 0", tracked.setDeadlineCalls.Load())
	}

	// 2. Valid HMAC commits tokenID atomically and updates SetReadDeadline (never SetDeadline).
	goodFrame := buildSignedEncryptedSymFrame(t, ch.securityPolicy, ch.channelID, 2, 1, 1, ch.localNonce, ch.remoteNonce, reqBody.Bytes(), false)
	go func() { _, _ = clientConn.Write(goodFrame) }()
	req, _, err := ch.readRequest()
	if err != nil {
		t.Fatalf("valid renewal frame err = %v", err)
	}
	if _, ok := req.(*ua.GetEndpointsRequest); !ok {
		t.Fatalf("decoded request = %T, want *ua.GetEndpointsRequest", req)
	}
	if ch.tokenID != 2 || !ch.tokenExpiration.Equal(newExp) {
		t.Fatalf("valid renewal did not commit tokenID/expiration: tokenID=%d exp=%v", ch.tokenID, ch.tokenExpiration)
	}
	if tracked.setDeadlineCalls.Load() != 0 || tracked.setReadDeadlineCalls.Load() == 0 {
		t.Fatalf("deadline calls: SetDeadline=%d SetReadDeadline=%d, want 0 and >0", tracked.setDeadlineCalls.Load(), tracked.setReadDeadlineCalls.Load())
	}
}

func TestServerSecureChannelSequenceNumberReplayAndWraparound(t *testing.T) {
	ch := &serverSecureChannel{}
	if !ch.validateRemoteSequenceNumber(10) {
		t.Fatal("initial sequence rejected")
	}
	if !ch.validateRemoteSequenceNumber(11) {
		t.Fatal("consecutive sequence rejected")
	}
	if ch.validateRemoteSequenceNumber(11) {
		t.Fatal("replayed sequence accepted")
	}
	if ch.validateRemoteSequenceNumber(10) {
		t.Fatal("older sequence accepted")
	}
	if ch.validateRemoteSequenceNumber(1) {
		t.Fatal("early wraparound accepted")
	}

	// OPC UA Part 6 §6.7.2.4 wraparound from > MaxUint32-1024 to < 1024.
	ch.remoteSequenceNumber = math.MaxUint32 - 1023
	if !ch.validateRemoteSequenceNumber(1) {
		t.Fatal("valid Part 6 wraparound rejected")
	}
	ch.remoteSequenceNumber = math.MaxUint32
	if ch.validateRemoteSequenceNumber(1024) {
		t.Fatal("wraparound target >= 1024 accepted")
	}
	if !ch.validateRemoteSequenceNumber(0) {
		t.Fatal("wraparound from MaxUint32 to 0 rejected")
	}

	// End-to-end replay rejection inside readRequest.
	srv := newForkUnitServer()
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	wireCh := newPipeChannel(srv, serverConn)
	wireCh.opened = true
	wireCh.tokenID = 1
	wireCh.securityMode = ua.MessageSecurityModeNone

	buildNoneMsg := func(seq uint32) []byte {
		var body bytes.Buffer
		enc := ua.NewBinaryEncoder(&body, ua.NewEncodingContext())
		_ = enc.WriteNodeID(ua.ObjectIDGetEndpointsRequestEncodingDefaultBinary)
		_ = enc.Encode(&ua.GetEndpointsRequest{RequestHeader: ua.RequestHeader{Timestamp: time.Now(), RequestHandle: 1}})
		var frame bytes.Buffer
		fenc := ua.NewBinaryEncoder(&frame, ua.NewEncodingContext())
		_ = fenc.WriteUInt32(ua.MessageTypeFinal)
		_ = fenc.WriteUInt32(uint32(24 + body.Len()))
		_ = fenc.WriteUInt32(wireCh.channelID)
		_ = fenc.WriteUInt32(1)
		_ = fenc.WriteUInt32(seq)
		_ = fenc.WriteUInt32(1)
		_, _ = frame.Write(body.Bytes())
		return frame.Bytes()
	}

	frame1 := buildNoneMsg(5)
	go func() {
		_, _ = clientConn.Write(frame1)
		_, _ = clientConn.Write(frame1) // replay same seq
	}()
	if _, _, err := wireCh.readRequest(); err != nil {
		t.Fatalf("first message err = %v", err)
	}
	if _, _, err := wireCh.readRequest(); err != ua.BadSecurityChecksFailed {
		t.Fatalf("replayed message err = %v, want %s", err, ua.BadSecurityChecksFailed)
	}
}

func TestServerSecureChannelCapabilitiesDiscoveryOnlyAndShortRSAKey(t *testing.T) {
	srv := newForkUnitServer()
	srv.serverCapabilities.MaxStringLength = 1234
	srv.serverCapabilities.MaxByteStringLength = 2345
	srv.serverCapabilities.MaxArrayLength = 3456

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	ch := newPipeChannel(srv, serverConn)
	if ch.MaxStringLength() != 1234 || ch.MaxByteStringLength() != 2345 || ch.MaxArrayLength() != 3456 {
		t.Fatalf("forwarded caps = (%d,%d,%d), want (1234,2345,3456)", ch.MaxStringLength(), ch.MaxByteStringLength(), ch.MaxArrayLength())
	}

	// discoveryOnly rejects non-discovery AddNodesRequest before full decoding.
	ch.opened = true
	ch.discoveryOnly = true
	ch.tokenID = 1
	ch.securityMode = ua.MessageSecurityModeNone
	var body bytes.Buffer
	benc := ua.NewBinaryEncoder(&body, ua.NewEncodingContext())
	_ = benc.WriteNodeID(ua.ObjectIDAddNodesRequestEncodingDefaultBinary)
	_ = benc.WriteInt32(0x7fffffff) // malformed/huge remainder never decoded
	var frame bytes.Buffer
	fenc := ua.NewBinaryEncoder(&frame, ua.NewEncodingContext())
	_ = fenc.WriteUInt32(ua.MessageTypeFinal)
	_ = fenc.WriteUInt32(uint32(24 + body.Len()))
	_ = fenc.WriteUInt32(ch.channelID)
	_ = fenc.WriteUInt32(1)
	_ = fenc.WriteUInt32(1)
	_ = fenc.WriteUInt32(1)
	_, _ = frame.Write(body.Bytes())

	go func() {
		_, _ = clientConn.Write(frame.Bytes())
		// Drain server Abort ERR chunk so ch.Abort does not stall.
		buf := make([]byte, 256)
		_, _ = clientConn.Read(buf)
	}()
	if _, _, err := ch.readRequest(); err != ua.BadSecurityPolicyRejected {
		t.Fatalf("discoveryOnly AddNodes err = %v, want %s", err, ua.BadSecurityPolicyRejected)
	}

	// Short 528-bit RSA public key under Aes256_Sha256_RsaPss must return error without divide-by-zero panic.
	shortKey, err := rsa.GenerateKey(rand.Reader, 528)
	if err != nil {
		t.Fatal(err)
	}
	srvKey, srvCert := generateTestRSACert(t, "pss-server")
	pssCh := newPipeChannel(srv, nil)
	pssCh.securityPolicyURI = ua.SecurityPolicyURIAes256Sha256RsaPss
	pssCh.securityPolicy = new(ua.SecurityPolicyAes256Sha256RsaPss)
	pssCh.securityMode = ua.MessageSecurityModeSignAndEncrypt
	pssCh.localCertificate = srvCert
	pssCh.localPrivateKey = srvKey
	pssCh.remotePublicKey = &shortKey.PublicKey
	err = pssCh.sendOpenSecureChannelResponse(&ua.OpenSecureChannelResponse{}, 1)
	if err != ua.BadSecurityChecksFailed {
		t.Fatalf("short RSA key sendOpenSecureChannelResponse err = %v, want %s", err, ua.BadSecurityChecksFailed)
	}
}

func TestHandleCallOwnershipMonitoredItemCapsMonitoringModeBrowsePermAnd2DWriteRange(t *testing.T) {
	srv := newForkUnitServer()
	srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
	srv.workerpool = workerpool.New(2)
	defer srv.workerpool.StopWait()
	srv.rolePermissions = []ua.RolePermissionType{{
		RoleID:      ua.ObjectIDWellKnownRoleAnonymous,
		Permissions: ua.PermissionTypeBrowse | ua.PermissionTypeRead | ua.PermissionTypeWrite | ua.PermissionTypeCall,
	}}
	session := newForkSession(srv, "service-hardening")
	if err := srv.sessionManager.Add(session); err != nil {
		t.Fatal(err)
	}

	// 1. handleCall enforces HasComponent ownership (direct & via ObjectType).
	typeID := ua.NewNodeIDString(2, "ObjType")
	typeMethodID := ua.NewNodeIDString(2, "TypeMethod")
	objAID := ua.NewNodeIDString(2, "ObjA")
	objBID := ua.NewNodeIDString(2, "ObjB")
	methodAID := ua.NewNodeIDString(2, "MethodA")
	objType := NewObjectTypeNode(srv, typeID, ua.NewQualifiedName(2, "ObjType"), ua.NewLocalizedText("ObjType", ""), ua.LocalizedText{}, nil, nil, false)
	typeMethod := NewMethodNode(srv, typeMethodID, ua.NewQualifiedName(2, "TypeMethod"), ua.NewLocalizedText("TypeMethod", ""), ua.LocalizedText{}, nil, []ua.Reference{
		ua.NewReference(ua.ReferenceTypeIDHasComponent, true, ua.NewExpandedNodeID(typeID)),
	}, true)
	typeMethod.SetCallMethodHandler(func(*Session, ua.CallMethodRequest) ua.CallMethodResult {
		return ua.CallMethodResult{StatusCode: ua.Good}
	})
	objA := NewObjectNode(srv, objAID, ua.NewQualifiedName(2, "ObjA"), ua.NewLocalizedText("ObjA", ""), ua.LocalizedText{}, nil, []ua.Reference{
		ua.NewReference(ua.ReferenceTypeIDHasTypeDefinition, false, ua.NewExpandedNodeID(typeID)),
	}, 0)
	objB := NewObjectNode(srv, objBID, ua.NewQualifiedName(2, "ObjB"), ua.NewLocalizedText("ObjB", ""), ua.LocalizedText{}, nil, nil, 0)
	methodA := NewMethodNode(srv, methodAID, ua.NewQualifiedName(2, "MethodA"), ua.NewLocalizedText("MethodA", ""), ua.LocalizedText{}, nil, []ua.Reference{
		ua.NewReference(ua.ReferenceTypeIDHasComponent, true, ua.NewExpandedNodeID(objAID)),
	}, true)
	methodA.SetCallMethodHandler(func(*Session, ua.CallMethodRequest) ua.CallMethodResult {
		return ua.CallMethodResult{StatusCode: ua.Good}
	})
	if err := srv.namespaceManager.AddNodes(objType, typeMethod, objA, objB, methodA); err != nil {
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

	callErrCh := make(chan error, 1)
	go func() {
		callErrCh <- srv.handleCall(ch, 1, &ua.CallRequest{
			RequestHeader: ua.RequestHeader{AuthenticationToken: session.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 1},
			MethodsToCall: []ua.CallMethodRequest{
				{ObjectID: objAID, MethodID: methodAID},    // direct HasComponent -> Good
				{ObjectID: objAID, MethodID: typeMethodID}, // via ObjectType -> Good
				{ObjectID: objBID, MethodID: methodAID},    // unrelated object -> BadMethodInvalid
			},
		})
	}()
	var callResp ua.CallResponse
	decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDCallResponseEncodingDefaultBinary, &callResp)
	if err := <-callErrCh; err != nil {
		t.Fatal(err)
	}
	if len(callResp.Results) != 3 || callResp.Results[0].StatusCode != ua.Good || callResp.Results[1].StatusCode != ua.Good || callResp.Results[2].StatusCode != ua.BadMethodInvalid {
		t.Fatalf("handleCall results = %#v, want [Good, Good, BadMethodInvalid]", callResp.Results)
	}

	// 2. MonitoredItem per-subscription & global caps + MonitoringMode validation.
	srv.subscriptionManager.maxMonitoredItemsPerSubscription = 2
	srv.subscriptionManager.maxMonitoredItems = 3
	varID := ua.NewNodeIDString(2, "CapVar")
	varNode := NewVariableNode(srv, varID, ua.NewQualifiedName(2, "CapVar"), ua.NewLocalizedText("CapVar", ""), ua.LocalizedText{}, nil, nil,
		ua.NewDataValue(int32(1), ua.Good, time.Now(), 0, time.Now(), 0), ua.DataTypeIDInt32, ua.ValueRankScalar, nil, ua.AccessLevelsCurrentRead, 0, false, nil)
	if err := srv.namespaceManager.AddNode(varNode); err != nil {
		t.Fatal(err)
	}
	sub1 := NewSubscription(srv.subscriptionManager, session, 250, 20, 5, 0, true, 0)
	sub2 := NewSubscription(srv.subscriptionManager, session, 250, 20, 5, 0, true, 0)
	if err := srv.subscriptionManager.Add(sub1); err != nil {
		t.Fatal(err)
	}
	if err := srv.subscriptionManager.Add(sub2); err != nil {
		t.Fatal(err)
	}
	defer sub1.Delete()
	defer sub2.Delete()

	createReq := func(subID uint32, modes ...ua.MonitoringMode) ua.CreateMonitoredItemsResponse {
		items := make([]ua.MonitoredItemCreateRequest, len(modes))
		for i, m := range modes {
			items[i] = ua.MonitoredItemCreateRequest{
				ItemToMonitor:  ua.ReadValueID{NodeID: varID, AttributeID: ua.AttributeIDValue},
				MonitoringMode: m,
			}
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.handleCreateMonitoredItems(ch, 2, &ua.CreateMonitoredItemsRequest{
				RequestHeader:      ua.RequestHeader{AuthenticationToken: session.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 2},
				SubscriptionID:     subID,
				TimestampsToReturn: ua.TimestampsToReturnBoth,
				ItemsToCreate:      items,
			})
		}()
		var resp ua.CreateMonitoredItemsResponse
		decodeServiceResponseFromPipe(t, clientConn, ua.ObjectIDCreateMonitoredItemsResponseEncodingDefaultBinary, &resp)
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
		return resp
	}
	r1 := createReq(sub1.id, ua.MonitoringMode(99), ua.MonitoringModeReporting, ua.MonitoringModeReporting, ua.MonitoringModeReporting)
	if len(r1.Results) != 4 || r1.Results[0].StatusCode != ua.BadMonitoringModeInvalid || r1.Results[1].StatusCode != ua.Good || r1.Results[2].StatusCode != ua.Good || r1.Results[3].StatusCode != ua.BadTooManyMonitoredItems {
		t.Fatalf("sub1 CreateMonitoredItems = %#v, want [BadMonitoringModeInvalid, Good, Good, BadTooManyMonitoredItems]", r1.Results)
	}
	// Global cap is 3 (2 already in sub1): sub2 allows 1, rejects 2nd.
	r2 := createReq(sub2.id, ua.MonitoringModeReporting, ua.MonitoringModeReporting)
	if len(r2.Results) != 2 || r2.Results[0].StatusCode != ua.Good || r2.Results[1].StatusCode != ua.BadTooManyMonitoredItems {
		t.Fatalf("sub2 CreateMonitoredItems = %#v, want [Good, BadTooManyMonitoredItems]", r2.Results)
	}
	// Deleting an item from sub1 releases global capacity for sub2.
	if !sub1.DeleteItem(r1.Results[2].MonitoredItemID) {
		t.Fatal("failed to delete monitored item from sub1")
	}
	r3 := createReq(sub2.id, ua.MonitoringModeReporting)
	if len(r3.Results) != 1 || r3.Results[0].StatusCode != ua.Good {
		t.Fatalf("sub2 CreateMonitoredItems after delete = %#v, want [Good]", r3.Results)
	}
	// SetMonitoringMode rejects invalid mode with ServiceFault BadMonitoringModeInvalid.
	modeErrCh := make(chan error, 1)
	go func() {
		modeErrCh <- srv.handleSetMonitoringMode(ch, 3, &ua.SetMonitoringModeRequest{
			RequestHeader:    ua.RequestHeader{AuthenticationToken: session.AuthenticationToken(), Timestamp: time.Now(), RequestHandle: 3},
			SubscriptionID:   sub1.id,
			MonitoringMode:   ua.MonitoringMode(5),
			MonitoredItemIDs: []uint32{r1.Results[1].MonitoredItemID},
		})
	}()
	modeFault := decodeServiceFaultFromPipe(t, clientConn)
	if err := <-modeErrCh; err != nil {
		t.Fatal(err)
	}
	if modeFault.ServiceResult != ua.BadMonitoringModeInvalid {
		t.Fatalf("SetMonitoringMode invalid mode fault = %s, want %s", modeFault.ServiceResult, ua.BadMonitoringModeInvalid)
	}

	// 3. TranslateBrowsePathsToNodeIds enforces PermissionTypeBrowse.
	secretID := ua.NewNodeIDString(2, "SecretTarget")
	secretNode := NewObjectNode(srv, secretID, ua.NewQualifiedName(2, "Secret"), ua.NewLocalizedText("Secret", ""), ua.LocalizedText{}, []ua.RolePermissionType{{
		RoleID:      ua.ObjectIDWellKnownRoleSecurityAdmin,
		Permissions: ua.PermissionTypeBrowse,
	}}, []ua.Reference{
		ua.NewReference(ua.ReferenceTypeIDHasComponent, true, ua.NewExpandedNodeID(objAID)),
	}, 0)
	if err := srv.namespaceManager.AddNode(secretNode); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.follow(ua.AnonymousIdentity{}, objAID, []ua.RelativePathElement{{
		ReferenceTypeID: ua.ReferenceTypeIDHasComponent,
		TargetName:      ua.NewQualifiedName(2, "Secret"),
	}}); err != ua.BadNoMatch {
		t.Fatalf("follow unbrowsable target err = %v, want %s", err, ua.BadNoMatch)
	}

	// 4. 2D IndexRange write patches inner runes/bytes on []string and []ByteString.
	strOut, status := writeRange(
		ua.NewDataValue([]string{"abcdef", "ghijkl"}, ua.Good, time.Time{}, 0, time.Time{}, 0),
		ua.NewDataValue([]string{"XY"}, ua.Good, time.Time{}, 0, time.Time{}, 0),
		"1,2:3",
	)
	if status != ua.Good {
		t.Fatalf("writeRange []string 2D status = %s", status)
	}
	gotStrings := strOut.Value.([]string)
	if gotStrings[0] != "abcdef" || gotStrings[1] != "ghXYkl" {
		t.Fatalf("writeRange []string 2D = %#v, want [abcdef ghXYkl]", gotStrings)
	}
	bsOut, status := writeRange(
		ua.NewDataValue([]ua.ByteString{ua.ByteString("0123"), ua.ByteString("4567")}, ua.Good, time.Time{}, 0, time.Time{}, 0),
		ua.NewDataValue([]ua.ByteString{ua.ByteString("ZZ")}, ua.Good, time.Time{}, 0, time.Time{}, 0),
		"0,1:2",
	)
	if status != ua.Good {
		t.Fatalf("writeRange []ByteString 2D status = %s", status)
	}
	gotBS := bsOut.Value.([]ua.ByteString)
	if string(gotBS[0]) != "0ZZ3" || string(gotBS[1]) != "4567" {
		t.Fatalf("writeRange []ByteString 2D = %q, %q, want 0ZZ3, 4567", gotBS[0], gotBS[1])
	}
}

func TestSessionSecurityDiagnosticsReadsTargetSessionNotCaller(t *testing.T) {
	srv := newForkUnitServer()
	srv.serverDiagnosticsSummary = &ua.ServerDiagnosticsSummaryDataType{}
	srv.rolePermissions = append(srv.rolePermissions, ua.RolePermissionType{
		RoleID:      ua.ObjectIDWellKnownRoleAuthenticatedUser,
		Permissions: ua.PermissionTypeBrowse | ua.PermissionTypeRead,
	})
	srv.rolesProvider = GetRolesFunc(func(userIdentity any, _, _ string) ([]ua.NodeID, error) {
		return []ua.NodeID{ua.ObjectIDWellKnownRoleAuthenticatedUser}, nil
	})
	caller := newForkSession(srv, "caller")
	caller.SetInitialSecurity(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt)
	caller.clientCertificate = ua.ByteString("caller-cert")

	target := newForkSession(srv, "target")
	target.SetInitialSecurity(ua.SecurityPolicyURIAes128Sha256RsaOaep, ua.MessageSecurityModeSign)
	target.clientCertificate = ua.ByteString("target-cert")
	srv.sessionManager.addDiagnosticsNode(target)

	diagObj, ok := srv.namespaceManager.FindNode(target.SessionId())
	if !ok {
		t.Fatal("target session diagnostics object missing")
	}
	secVar, ok := srv.namespaceManager.FindComponent(diagObj, ua.NewQualifiedName(0, "SessionSecurityDiagnostics"))
	if !ok {
		t.Fatal("SessionSecurityDiagnostics missing")
	}
	dv := srv.readValue(caller, ua.ReadValueID{NodeID: secVar.NodeID(), AttributeID: ua.AttributeIDValue})
	if dv.StatusCode.IsBad() {
		t.Fatalf("read SessionSecurityDiagnostics status = %s", dv.StatusCode)
	}
	got := dv.Value.(ua.SessionSecurityDiagnosticsDataType)
	if got.SecurityMode != ua.MessageSecurityModeSign || got.SecurityPolicyURI != ua.SecurityPolicyURIAes128Sha256RsaOaep || string(got.ClientCertificate) != "target-cert" {
		t.Fatalf("SessionSecurityDiagnostics leaked caller fields: %+v", got)
	}
	modeNode, ok := srv.namespaceManager.FindComponent(secVar, ua.NewQualifiedName(0, "SecurityMode"))
	if !ok || srv.readValue(caller, ua.ReadValueID{NodeID: modeNode.NodeID(), AttributeID: ua.AttributeIDValue}).Value != int32(ua.MessageSecurityModeSign) {
		t.Fatal("SecurityMode child node did not read target session")
	}
	policyNode, ok := srv.namespaceManager.FindComponent(secVar, ua.NewQualifiedName(0, "SecurityPolicyURI"))
	if !ok || srv.readValue(caller, ua.ReadValueID{NodeID: policyNode.NodeID(), AttributeID: ua.AttributeIDValue}).Value != ua.SecurityPolicyURIAes128Sha256RsaOaep {
		t.Fatal("SecurityPolicyURI child node did not read target session")
	}
	certNode, ok := srv.namespaceManager.FindComponent(secVar, ua.NewQualifiedName(0, "ClientCertificate"))
	if !ok || string(srv.readValue(caller, ua.ReadValueID{NodeID: certNode.NodeID(), AttributeID: ua.AttributeIDValue}).Value.(ua.ByteString)) != "target-cert" {
		t.Fatal("ClientCertificate child node did not read target session")
	}
}
