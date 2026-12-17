package server

import (
	"bytes"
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
