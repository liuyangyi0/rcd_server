package app

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"rcd_manager/internal/domain"
	adapter "rcd_manager/internal/opc"
	"rcd_manager/internal/platform/pki"
)

// Real upstream sessions with deterministic lower clients. This fixture opens
// only an ephemeral loopback listener and never connects to a field source.
func TestSynchronizationPermissionUnionOverOPCUsesSelectedSource(t *testing.T) {
	r, a, b, key := syncInputRuntime(t)
	setPermission := func(source string, writable bool) {
		t.Helper()
		node := testNode(key.Identifier)
		node.DataType, node.Writable = domain.DataTypeUInt32, writable
		r.OnCatalog(domain.SourceCatalog{SourceID: source, GroupID: "line", Nodes: []domain.CatalogNode{node}})
	}
	setPermission("source-a", false)
	pair, err := pki.Ensure(t.TempDir(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	endpoint := "opc.tcp://" + address
	server, err := adapter.NewUpstreamServer(adapter.UpstreamConfig{EndpointURL: endpoint, ListenAddress: address,
		CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath}, OPCBackend{Runtime: r})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.SetCatalogHandlers(server.ValidateCatalog, server.ReconcileCatalog); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	t.Cleanup(func() {
		_ = server.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("upstream fixture did not stop")
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var endpoints []*ua.EndpointDescription
	for i := 0; i < 50; i++ {
		endpoints, err = opcua.GetEndpoints(ctx, endpoint)
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	selected, err := opcua.SelectEndpoint(endpoints, ua.SecurityPolicyURINone, ua.MessageSecurityModeNone)
	if err != nil {
		t.Fatal(err)
	}
	clients := make([]*opcua.Client, 2)
	for i := range clients {
		client, err := opcua.NewClient(endpoint, opcua.SecurityFromEndpoint(selected, ua.UserTokenTypeAnonymous), opcua.AutoReconnect(false))
		if err != nil {
			t.Fatal(err)
		}
		if err := client.Connect(ctx); err != nil {
			t.Fatal(err)
		}
		defer client.Close(context.Background())
		clients[i] = client
	}
	id := ua.NewStringNodeID(2, domain.PublishedIdentifier(key))
	checkAccess := func(want uint8) {
		t.Helper()
		for _, client := range clients {
			result, err := client.Read(ctx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{NodeID: id, AttributeID: ua.AttributeIDAccessLevel}}})
			if err != nil || result == nil || len(result.Results) != 1 || result.Results[0].Status != ua.StatusOK ||
				result.Results[0].Value == nil || result.Results[0].Value.Value() != want {
				t.Fatalf("public access level: %+v, %v; want %d", result, err, want)
			}
		}
	}
	write := func(client *opcua.Client, value uint32, want ua.StatusCode) {
		t.Helper()
		result, err := client.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{NodeID: id, AttributeID: ua.AttributeIDValue,
			Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(value)}}}})
		if err != nil || result == nil || len(result.Results) != 1 || result.Results[0] != want {
			t.Fatalf("write %d: %+v, %v; want %v", value, result, err, want)
		}
	}
	checkAccess(3)
	write(clients[0], 2, ua.StatusBadConfigurationError)
	result, err := clients[0].Call(ctx, &ua.CallMethodRequest{ObjectID: ua.NewStringNodeID(3, "Groups/line"),
		MethodID:       ua.NewStringNodeID(3, "Groups/line/SelectSource"),
		InputArguments: []*ua.Variant{ua.MustVariant("source-b"), ua.MustVariant(uint64(1))}})
	if err != nil || result == nil || result.StatusCode != ua.StatusOK {
		t.Fatalf("select writable source: %+v, %v", result, err)
	}
	write(clients[0], 3, ua.StatusOK)
	write(clients[1], 4, ua.StatusBadConfigurationError)
	a.mu.Lock()
	aWrite := a.lastWrite
	a.mu.Unlock()
	b.mu.Lock()
	bWrite := b.lastWrite
	b.mu.Unlock()
	if aWrite != nil || bWrite != uint32(3) {
		t.Fatalf("source-specific permissions lost: a=%v b=%v", aWrite, bWrite)
	}

	// Withdraw the last writer, then grant the other source without replacing
	// the published NodeId or changing either client's existing selection.
	setPermission("source-b", false)
	checkAccess(1)
	write(clients[0], 5, ua.StatusBadNotWritable)
	setPermission("source-a", true)
	checkAccess(3)
	write(clients[0], 6, ua.StatusBadConfigurationError)
	write(clients[1], 7, ua.StatusOK)
	a.mu.Lock()
	aWrite = a.lastWrite
	a.mu.Unlock()
	b.mu.Lock()
	bWrite = b.lastWrite
	b.mu.Unlock()
	if aWrite != uint32(7) || bWrite != uint32(3) {
		t.Fatalf("hot permission change rewrote a Session route or dispatched a rejected write: a=%v b=%v", aWrite, bWrite)
	}
}
