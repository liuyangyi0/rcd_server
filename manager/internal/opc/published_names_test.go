package opc

import (
	"testing"
	"time"

	awserver "github.com/awcullen/opcua/server"
	awu "github.com/awcullen/opcua/ua"

	"rcd_manager/internal/domain"
	"rcd_manager/internal/platform/pki"
)

type publishedNameBackend struct {
	fakeBackend
	readKey domain.NodeKey
}

func (b *publishedNameBackend) ReadSample(_ string, key domain.NodeKey) domain.Sample {
	b.readKey = key
	return domain.Sample{Type: domain.DataTypeUInt32, Value: uint32(3), StatusCode: domain.StatusGood}
}

func TestPublishedCommunicationNamePreservesLowerRouting(t *testing.T) {
	pair, err := pki.Ensure(t.TempDir(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	backend := &publishedNameBackend{}
	s, err := NewUpstreamServer(UpstreamConfig{EndpointURL: "opc.tcp://127.0.0.1:4840", CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath}, backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	const original = "DATA.Buildings.91UBH.Fire"
	const published = "DATA_Buildings_91UBH_Fire"
	spec := legacyVariable(original, domain.DataTypeUInt32, true)
	catalog := domain.CatalogUnion{Groups: map[string]map[string]domain.CatalogNode{"sync": {original: spec}}}
	if err := s.ReconcileCatalog(catalog, nil, nil); err != nil {
		t.Fatal(err)
	}
	entry := s.business[original]
	node := entry.node.(*awserver.VariableNode)
	if node.NodeID() != awu.NewNodeIDString(2, published) || node.BrowseName().Name != published || node.DisplayName().Text != published {
		t.Fatal("public names not normalized")
	}
	if _, found := s.server.NamespaceManager().FindNode(awu.NewNodeIDString(2, original)); found {
		t.Fatal("old dotted NodeId still published")
	}
	value := node.ReadValueHandler()(nil, awu.ReadValueID{})
	if value.Value != uint32(3) || backend.readKey != spec.Key {
		t.Fatal("read no longer uses original key")
	}
	_, status := node.WriteValueHandler()(nil, awu.WriteValue{Value: awu.NewDataValue(uint32(2), awu.Good, time.Time{}, 0, time.Now(), 0)})
	if status != awu.Good || len(backend.records) != 1 || backend.records[0].key != spec.Key {
		t.Fatal("write no longer uses original key")
	}
	if ids := s.groupNodeIDs["sync"]; len(ids) != 1 || ids[0] != node.NodeID() {
		t.Fatal("refresh does not target public NodeId")
	}
	// A removed node remains reserved and must not be captured by a new alias.
	other := legacyVariable(published, domain.DataTypeUInt32, true)
	conflict := domain.CatalogUnion{Groups: map[string]map[string]domain.CatalogNode{"sync": {published: other}}}
	if err := s.ReconcileCatalog(conflict, nil, nil); err == nil {
		t.Fatal("retired alias collision accepted")
	}
	if entry.retired.Load() {
		t.Fatal("failed validation mutated existing node")
	}
}

func TestPublishedCommunicationNamesRejectCollisions(t *testing.T) {
	for _, names := range [][2]string{{"DATA.A.B", "DATA_A_B"}, {"DATA.A_B.C", "DATA.A.B_C"}} {
		s := &UpstreamServer{business: map[string]*businessEntry{}}
		a := legacyVariable(names[0], domain.DataTypeUInt32, true)
		b := legacyVariable(names[1], domain.DataTypeUInt32, true)
		if err := s.validatePublishedNamesLocked(map[string]domain.CatalogNode{names[0]: a, names[1]: b}); err == nil {
			t.Fatalf("collision accepted: %v", names)
		}
	}
	ids := publishedPointIdentifiers([]string{"DATA.A.B", "KKS", "RcdSync.p.TX.A"})
	if ids[0] != "DATA_A_B" || ids[1] != "KKS" || ids[2] != "RcdSync_p_TX_A" {
		t.Fatal(ids)
	}
}
