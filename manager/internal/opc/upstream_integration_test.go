package opc

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	awu "github.com/awcullen/opcua/ua"
	gopcua "github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/monitor"
	gu "github.com/gopcua/opcua/ua"

	"rcd_manager/internal/domain"
	"rcd_manager/internal/platform/pki"
)

type sessionIsolationBackend struct {
	mu       sync.RWMutex
	order    []string
	sessions map[string]domain.Session
	groups   []domain.Group
	sources  []domain.Source
	commands []commandRecord
}

func newSessionIsolationBackend() *sessionIsolationBackend {
	return &sessionIsolationBackend{
		sessions: make(map[string]domain.Session),
		groups:   []domain.Group{{ID: "g", DefaultSourceID: "a", Revision: 1}},
		sources:  []domain.Source{{ID: "a", GroupID: "g", Enabled: true, CatalogState: domain.CatalogReady}},
	}
}

func (b *sessionIsolationBackend) OpenSession(id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.sessions[id]; !exists {
		b.order = append(b.order, id)
		b.sessions[id] = domain.Session{ID: id, Routes: map[string]domain.GroupRoute{
			"g": {GroupID: "g", SourceID: "a", Revision: 1},
		}}
	}
	return nil
}
func (b *sessionIsolationBackend) CloseSession(id string) {
	b.mu.Lock()
	delete(b.sessions, id)
	b.mu.Unlock()
}
func (b *sessionIsolationBackend) TouchSession(string) error { return nil }
func (b *sessionIsolationBackend) ReadSample(id string, _ domain.NodeKey) domain.Sample {
	b.mu.RLock()
	defer b.mu.RUnlock()
	value := uint32(0)
	for index, candidate := range b.order {
		if candidate == id {
			value = uint32(index + 1)
			break
		}
	}
	return domain.Sample{Type: domain.DataTypeUInt32, Value: value, StatusCode: domain.StatusGood, SourceTimestamp: time.Now().UTC()}
}

func (b *sessionIsolationBackend) WriteCommand(_ context.Context, sid string, key domain.NodeKey, value any) (domain.StatusCode, error) {
	b.mu.Lock()
	b.commands = append(b.commands, commandRecord{sessionID: sid, key: key, value: value})
	b.mu.Unlock()
	return domain.StatusGood, nil
}
func (b *sessionIsolationBackend) CallCommand(_ context.Context, sid string, key domain.NodeKey, hexData string) (string, domain.StatusCode, error) {
	b.mu.Lock()
	b.commands = append(b.commands, commandRecord{sessionID: sid, key: key, hexData: hexData})
	b.mu.Unlock()
	return "queued", domain.StatusGood, nil
}
func (b *sessionIsolationBackend) SelectSource(string, string, string, uint64) (domain.GroupRoute, error) {
	return domain.GroupRoute{}, nil
}
func (b *sessionIsolationBackend) SetDefaultSource(string, string, uint64) (domain.Group, error) {
	return domain.Group{}, nil
}
func (b *sessionIsolationBackend) Session(id string) (domain.Session, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	session, ok := b.sessions[id]
	if !ok {
		return domain.Session{}, domain.ErrSessionClosed
	}
	return session, nil
}
func (b *sessionIsolationBackend) Groups() []domain.Group                 { return b.groups }
func (b *sessionIsolationBackend) Sources() []domain.Source               { return b.sources }
func (b *sessionIsolationBackend) LowerStatus(string) (LowerStatus, bool) { return LowerStatus{}, true }
func (b *sessionIsolationBackend) SourcePointStatistics(string) PointStatistics {
	return PointStatistics{}
}
func (b *sessionIsolationBackend) GroupForNode(string) (string, bool) { return "g", true }
func (b *sessionIsolationBackend) PendingCount(string) int            { return 0 }

func TestUpstreamServerReturnsDifferentValuesForSameNodeBySession(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	endpoint := fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
	pair, err := pki.Ensure(t.TempDir(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	backend := newSessionIsolationBackend()
	server, err := NewUpstreamServer(UpstreamConfig{
		EndpointURL: endpoint, CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath,
		InsecureSkipVerify: true,
	}, backend)
	if err != nil {
		t.Fatal(err)
	}
	catalog := domain.CatalogUnion{Groups: map[string]map[string]domain.CatalogNode{
		"g": {
			"KKS": {
				Key:        domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "KKS"},
				BrowseName: "KKS", ParentPath: "Objects/Devices", Class: domain.NodeClassVariable,
				DataType: domain.DataTypeUInt32, ValueRank: -1,
			},
			"COM1_Send": {
				Key:        domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "COM1_Send"},
				BrowseName: "COM1_Send", ParentPath: "Objects/Devices", Class: domain.NodeClassVariable,
				DataType: domain.DataTypeString, ValueRank: -1, Writable: true,
			},
			"COM1_SendCommand": {
				Key:        domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "COM1_SendCommand"},
				BrowseName: "COM1_SendCommand", ParentPath: "Objects/Methods", Class: domain.NodeClassMethod,
				ValueRank:       -1,
				InputArguments:  []domain.Argument{{Name: "HexData", DataType: domain.DataTypeString, ValueRank: -1}},
				OutputArguments: []domain.Argument{{Name: "Result", DataType: domain.DataTypeString, ValueRank: -1}},
			},
		},
	}}
	if err := server.ReconcileCatalog(catalog, backend.groups, backend.sources); err != nil {
		t.Fatal(err)
	}
	largePointIDs := make([]string, 5300)
	for i := range largePointIDs {
		largePointIDs[i] = fmt.Sprintf("KKS_%04d", i)
	}
	if err := server.addManagementVariableLocked(server.groupsRootID, "Tests/LargePointNodeIds", managementVariable{
		name: "LargePointNodeIds", dataType: awu.DataTypeIDString, valueRank: awu.ValueRankOneDimension,
		minimumSamplingInterval: 1000, read: staticStringSliceManagementValue(largePointIDs),
	}); err != nil {
		t.Fatal(err)
	}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.ListenAndServe() }()
	serverClosed := false
	t.Cleanup(func() {
		if serverClosed {
			return
		}
		_ = server.Close()
		select {
		case <-serverDone:
		case <-time.After(5 * time.Second):
			t.Errorf("server did not stop in cleanup")
		}
	})

	clientOne := connectAnonymousClient(t, endpoint)
	clientTwo := connectAnonymousClient(t, endpoint)
	namespaces := clientOne.Namespaces()
	if len(namespaces) < 4 || namespaces[2] != BusinessNamespaceURI || namespaces[3] != ManagementNamespaceURI {
		t.Fatalf("namespace order = %#v", namespaces)
	}
	capability, err := clientOne.Read(context.Background(), &gu.ReadRequest{NodesToRead: []*gu.ReadValueID{{
		NodeID: gu.NewNumericNodeID(0, id.Server_ServerCapabilities_MaxArrayLength), AttributeID: gu.AttributeIDValue,
	}}})
	if err != nil || capability == nil || len(capability.Results) != 1 || capability.Results[0] == nil || capability.Results[0].Status != gu.StatusOK || capability.Results[0].Value == nil || capability.Results[0].Value.Value() != uint32(managementMaxArrayLength) {
		t.Fatalf("published MaxArrayLength: response=%#v err=%v", capability, err)
	}
	readLarge := func(indexRange string) []string {
		t.Helper()
		response, readErr := clientOne.Read(context.Background(), &gu.ReadRequest{NodesToRead: []*gu.ReadValueID{{
			NodeID: gu.NewStringNodeID(3, "Tests/LargePointNodeIds"), AttributeID: gu.AttributeIDValue, IndexRange: indexRange,
		}}})
		if readErr != nil || response == nil || len(response.Results) != 1 || response.Results[0].Status != gu.StatusOK || response.Results[0].Value == nil {
			t.Fatalf("read 5300-point management array range %q: response=%#v err=%v", indexRange, response, readErr)
		}
		items, stringsOK := response.Results[0].Value.Value().([]string)
		if !stringsOK {
			t.Fatalf("large management value type=%T", response.Results[0].Value.Value())
		}
		return items
	}
	if items := readLarge(""); len(items) != 5300 {
		t.Fatalf("full management array length=%d, want 5300", len(items))
	} else if items[0] != "KKS_0000" || items[5299] != "KKS_5299" {
		t.Fatalf("full 5300-point management array boundaries=%#v/%#v", items[0], items[5299])
	}
	if items := readLarge("5000:5299"); len(items) != 300 || items[0] != "KKS_5000" || items[299] != "KKS_5299" {
		t.Fatalf("ranged management array=%#v", items)
	}
	if items := readLarge("5299:5299"); len(items) != 1 || items[0] != "KKS_5299" {
		t.Fatalf("single-element management array range=%#v", items)
	}
	pointIDs, err := clientOne.Read(context.Background(), &gu.ReadRequest{NodesToRead: []*gu.ReadValueID{{
		NodeID: gu.NewStringNodeID(3, "Groups/g/PointNodeIds"), AttributeID: gu.AttributeIDValue,
	}}})
	if err != nil || pointIDs == nil || len(pointIDs.Results) != 1 || pointIDs.Results[0] == nil || pointIDs.Results[0].Status != gu.StatusOK || pointIDs.Results[0].Value == nil {
		t.Fatalf("read group point identifiers: response=%#v err=%v", pointIDs, err)
	}
	identifiers, ok := pointIDs.Results[0].Value.Value().([]string)
	if !ok || len(identifiers) != 1 || identifiers[0] != "KKS" {
		t.Fatalf("group PointNodeIds=%#v (%T), want [KKS] without commands/methods", pointIDs.Results[0].Value.Value(), pointIDs.Results[0].Value.Value())
	}
	deviceRefs, err := clientOne.Node(gu.NewStringNodeID(2, "Devices")).References(
		context.Background(), id.HasComponent, gu.BrowseDirectionForward, gu.NodeClassVariable, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(deviceRefs) != 2 {
		t.Fatalf("Devices HasComponent refs = %#v", deviceRefs)
	}
	discovered, _, err := discoverCatalog(
		context.Background(), clientOne,
		domain.Source{ID: "loopback", GroupID: "g", Endpoint: endpoint}, namespaceIndex(namespaces),
	)
	if err != nil {
		t.Fatalf("loopback catalog discovery: %v", err)
	}
	if len(discovered.Nodes) != 3 {
		t.Fatalf("loopback catalog nodes = %#v", discovered.Nodes)
	}
	var discoveredMethod *domain.CatalogNode
	for i := range discovered.Nodes {
		if discovered.Nodes[i].Key.Identifier == "COM1_SendCommand" {
			discoveredMethod = &discovered.Nodes[i]
		}
	}
	if discoveredMethod == nil || len(discoveredMethod.InputArguments) != 1 || len(discoveredMethod.OutputArguments) != 1 {
		t.Fatalf("method signature = %#v", discoveredMethod)
	}
	read := func(client *gopcua.Client) uint32 {
		res, err := client.Read(context.Background(), &gu.ReadRequest{
			TimestampsToReturn: gu.TimestampsToReturnBoth,
			NodesToRead:        []*gu.ReadValueID{{NodeID: gu.NewStringNodeID(2, "KKS"), AttributeID: gu.AttributeIDValue}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Results) != 1 || res.Results[0].Status != gu.StatusOK {
			t.Fatalf("read = %#v", res)
		}
		value, ok := res.Results[0].Value.Value().(uint32)
		if !ok {
			t.Fatalf("value = %T", res.Results[0].Value.Value())
		}
		return value
	}
	if left, right := read(clientOne), read(clientTwo); left != 1 || right != 2 {
		t.Fatalf("session-specific values = %d, %d", left, right)
	}
	writeValue := gu.MustVariant("AABB")
	writeResponse, err := clientOne.Write(context.Background(), &gu.WriteRequest{NodesToWrite: []*gu.WriteValue{{
		NodeID: gu.NewStringNodeID(2, "COM1_Send"), AttributeID: gu.AttributeIDValue,
		Value: &gu.DataValue{EncodingMask: gu.DataValueValue, Value: writeValue},
	}}})
	if err != nil || len(writeResponse.Results) != 1 || writeResponse.Results[0] != gu.StatusOK {
		t.Fatalf("write response=%#v err=%v", writeResponse, err)
	}
	callArg := gu.MustVariant("0102")
	callResponse, err := clientOne.Call(context.Background(), &gu.CallMethodRequest{
		ObjectID: gu.NewStringNodeID(2, "Methods"), MethodID: gu.NewStringNodeID(2, "COM1_SendCommand"),
		InputArguments: []*gu.Variant{callArg},
	})
	if err != nil || callResponse.StatusCode != gu.StatusOK || len(callResponse.OutputArguments) != 1 || callResponse.OutputArguments[0].Value() != "queued" {
		t.Fatalf("call response=%#v err=%v", callResponse, err)
	}
	backend.mu.RLock()
	commandCount := len(backend.commands)
	backend.mu.RUnlock()
	if commandCount != 2 {
		t.Fatalf("proxied command count = %d", commandCount)
	}
	infos := server.SessionInfos()
	if len(infos) != 2 {
		t.Fatalf("SessionInfos len = %d, want 2", len(infos))
	}
	for _, info := range infos {
		if !info.Attached || info.SecurityPolicy != "None" || info.SecurityMode != "None" ||
			info.AuthMechanism != "Anonymous" || info.UserID != "<anonymous>" || info.TimeoutMs <= 0 {
			t.Fatalf("unexpected SessionInfo = %#v", info)
		}
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = clientOne.Close(closeCtx)
	_ = clientTwo.Close(closeCtx)
	cancel()
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	serverClosed = true
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
}

func TestUpstreamListenAddressIsIndependentFromAdvertisedEndpoint(t *testing.T) {
	reservation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listenAddress := reservation.Addr().String()
	_ = reservation.Close()
	advertisedEndpoint := "opc.tcp://manager.example:4840"
	actualEndpoint := "opc.tcp://" + listenAddress
	pair, err := pki.Ensure(t.TempDir(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewUpstreamServer(UpstreamConfig{
		EndpointURL: advertisedEndpoint, ListenAddress: listenAddress,
		CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath,
		InsecureSkipVerify: true,
	}, newSessionIsolationBackend())
	if err != nil {
		t.Fatal(err)
	}
	if server.server.EndpointURL() != advertisedEndpoint || server.server.ListenAddress() != listenAddress {
		t.Fatalf("endpoint=%q listen=%q", server.server.EndpointURL(), server.server.ListenAddress())
	}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	t.Cleanup(func() {
		_ = server.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("server bound to %s did not stop", listenAddress)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var endpoints []*gu.EndpointDescription
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		endpoints, err = gopcua.GetEndpoints(ctx, actualEndpoint)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("server did not bind %s independently of %s: %v", listenAddress, advertisedEndpoint, err)
	}
	if len(endpoints) != 2 {
		t.Fatalf("endpoint count = %d, want exact whitelist of 2", len(endpoints))
	}
}

func TestUpstreamSecureEndpointSupportsAnonymousAndUsername(t *testing.T) {
	reservation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listenAddress := reservation.Addr().String()
	_ = reservation.Close()
	endpoint := "opc.tcp://" + listenAddress
	pair, err := pki.Ensure(t.TempDir(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewUpstreamServer(UpstreamConfig{
		EndpointURL: endpoint, ListenAddress: listenAddress,
		CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath,
		Username: "operator", Password: "secret", InsecureSkipVerify: true,
	}, newSessionIsolationBackend())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	t.Cleanup(func() {
		_ = server.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("secure server did not stop")
		}
	})

	anonymous := connectSecureClient(t, endpoint, pair, "", "")
	username := connectSecureClient(t, endpoint, pair, "operator", "secret")
	for label, client := range map[string]*gopcua.Client{"anonymous": anonymous, "username": username} {
		namespaces := client.Namespaces()
		if len(namespaces) != 4 || namespaces[2] != BusinessNamespaceURI || namespaces[3] != ManagementNamespaceURI {
			t.Fatalf("%s secure NamespaceArray = %#v", label, namespaces)
		}
	}

	// Reconcile two variables so we can attach a real subscription with 2 monitored items
	// and verify SessionInfos() (via Subscription.ItemCount()) and SessionClientInfo().
	if err := server.ReconcileCatalog(domain.CatalogUnion{Groups: map[string]map[string]domain.CatalogNode{
		"g": {
			"KKS1": {
				Key: domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "KKS1"}, BrowseName: "KKS1",
				ParentPath: "Objects/Devices", Class: domain.NodeClassVariable, DataType: domain.DataTypeUInt32, ValueRank: -1,
			},
			"KKS2": {
				Key: domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "KKS2"}, BrowseName: "KKS2",
				ParentPath: "Objects/Devices", Class: domain.NodeClassVariable, DataType: domain.DataTypeUInt32, ValueRank: -1,
			},
		},
	}}, []domain.Group{{ID: "g", DefaultSourceID: "a", Revision: 1}}, []domain.Source{{ID: "a", GroupID: "g", Enabled: true, CatalogState: domain.CatalogReady}}); err != nil {
		t.Fatal(err)
	}
	mon, err := monitor.NewNodeMonitor(username)
	if err != nil {
		t.Fatal(err)
	}
	subCtx, subCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer subCancel()
	sub, err := mon.Subscribe(subCtx, &gopcua.SubscriptionParameters{
		Interval: 250 * time.Millisecond, LifetimeCount: 60, MaxKeepAliveCount: 10,
	}, func(_ *monitor.Subscription, _ *monitor.DataChangeMessage) {})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer func() {
		unsubCtx, unsubCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer unsubCancel()
		_ = sub.Unsubscribe(unsubCtx)
	}()
	if _, err := sub.AddMonitorItems(subCtx,
		monitor.Request{NodeID: gu.NewStringNodeID(2, "KKS1"), MonitoringMode: gu.MonitoringModeReporting, MonitoringParameters: &gu.MonitoringParameters{SamplingInterval: 250, QueueSize: 1}},
		monitor.Request{NodeID: gu.NewStringNodeID(2, "KKS2"), MonitoringMode: gu.MonitoringModeReporting, MonitoringParameters: &gu.MonitoringParameters{SamplingInterval: 250, QueueSize: 1}},
	); err != nil {
		t.Fatalf("AddMonitorItems: %v", err)
	}

	infos := server.SessionInfos()
	if len(infos) != 2 {
		t.Fatalf("SessionInfos len = %d, want 2", len(infos))
	}
	byMech := make(map[string]UpstreamSessionInfo, len(infos))
	for _, info := range infos {
		byMech[info.AuthMechanism] = info
		sid := fmt.Sprint(info.Snapshot.SessionID)
		name, addr, ok := server.SessionClientInfo(sid)
		if !ok || name != info.Snapshot.SessionName || addr != info.Snapshot.RemoteAddress || addr == "" {
			t.Fatalf("SessionClientInfo(%q) = (%q, %q, %v), want (%q, %q, true)", sid, name, addr, ok, info.Snapshot.SessionName, info.Snapshot.RemoteAddress)
		}
	}
	anonInfo, okAnon := byMech["Anonymous"]
	userInfo, okUser := byMech["UserName"]
	if !okAnon || !anonInfo.Attached || anonInfo.UserID != "<anonymous>" || anonInfo.SubscriptionCount != 0 || anonInfo.MonitoredItemCount != 0 {
		t.Fatalf("anonymous SessionInfo = %#v", anonInfo)
	}
	if !okUser || !userInfo.Attached || userInfo.UserID != "operator" || userInfo.SubscriptionCount != 1 || userInfo.MonitoredItemCount != 2 {
		t.Fatalf("username SessionInfo = %#v", userInfo)
	}
	if _, _, ok := server.SessionClientInfo("missing-session"); ok {
		t.Fatal("SessionClientInfo returned ok for missing session")
	}
	if _, _, ok := server.SessionClientInfo(""); ok {
		t.Fatal("SessionClientInfo returned ok for empty session")
	}
}

func connectAnonymousClient(t *testing.T, endpoint string) *gopcua.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var endpoints []*gu.EndpointDescription
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		endpoints, err = gopcua.GetEndpoints(ctx, endpoint)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("get endpoints: %v", err)
	}
	ep, err := gopcua.SelectEndpoint(endpoints, "None", gu.MessageSecurityModeNone)
	if err != nil {
		t.Fatal(err)
	}
	client, err := gopcua.NewClient(endpoint,
		gopcua.SecurityFromEndpoint(ep, gu.UserTokenTypeAnonymous),
		gopcua.AuthAnonymous(), gopcua.AutoReconnect(false),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer closeCancel()
		_ = client.Close(closeCtx)
	})
	return client
}

func connectSecureClient(t *testing.T, endpoint string, pair pki.Pair, username, password string) *gopcua.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var endpoints []*gu.EndpointDescription
	var err error
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		endpoints, err = gopcua.GetEndpoints(ctx, endpoint)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("get secure endpoints: %v", err)
	}
	authType := gu.UserTokenTypeAnonymous
	if username != "" {
		authType = gu.UserTokenTypeUserName
	}
	selected, err := gopcua.SelectEndpoint(endpoints, "Basic256Sha256", gu.MessageSecurityModeSignAndEncrypt)
	if err != nil {
		t.Fatal(err)
	}
	options := []gopcua.Option{
		gopcua.SecurityFromEndpoint(selected, authType),
		gopcua.CertificateFile(pair.CertificatePath),
		gopcua.PrivateKeyFile(pair.PrivateKeyPath),
		gopcua.ApplicationURI(pki.ApplicationURI),
		gopcua.AutoReconnect(false),
	}
	if username == "" {
		options = append(options, gopcua.AuthAnonymous())
	} else {
		options = append(options, gopcua.AuthUsername(username, password))
	}
	client, err := gopcua.NewClient(endpoint, options...)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("connect secure endpoint as %v: %v", authType, err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer closeCancel()
		_ = client.Close(closeCtx)
	})
	return client
}

func TestUpstreamServerListenAndServeSplitBind(t *testing.T) {
	pair, err := pki.Ensure(t.TempDir(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	backend := newSessionIsolationBackend()

	// 1. Listen() fails immediately when the target port is already occupied.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	occupiedPort := occupied.Addr().(*net.TCPAddr).Port
	blockedSrv, err := NewUpstreamServer(UpstreamConfig{
		EndpointURL:        fmt.Sprintf("opc.tcp://127.0.0.1:%d", occupiedPort),
		ListenAddress:      occupied.Addr().String(),
		CertificateFile:    pair.CertificatePath,
		PrivateKeyFile:     pair.PrivateKeyPath,
		InsecureSkipVerify: true,
	}, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer blockedSrv.Close()
	if ln, err := blockedSrv.Listen(); err == nil {
		_ = ln.Close()
		t.Fatal("Listen() unexpectedly succeeded on an occupied port")
	}

	// 2. Listen() + Serve(ctx, ln) binds synchronously and stops cleanly on context cancellation.
	srv, err := NewUpstreamServer(UpstreamConfig{
		EndpointURL:        "opc.tcp://127.0.0.1:0",
		ListenAddress:      "127.0.0.1:0",
		CertificateFile:    pair.CertificatePath,
		PrivateKeyFile:     pair.PrivateKeyPath,
		InsecureSkipVerify: true,
	}, backend)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := srv.Listen()
	if err != nil {
		_ = srv.Close()
		t.Fatalf("Listen() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(ctx, ln)
	}()

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		cancel()
		t.Fatalf("dial bound OPC listener failed: %v", err)
	}
	_ = conn.Close()

	cancel()
	select {
	case <-serveDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve(ctx, ln) did not exit after context cancellation")
	}
}
