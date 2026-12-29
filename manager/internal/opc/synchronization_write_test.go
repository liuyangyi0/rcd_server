package opc

import (
	"context"
	gu "github.com/gopcua/opcua/ua"
	"rcd_manager/internal/domain"
	"testing"
	"time"
)

type baselineCountingReader struct{ calls int }

func (r *baselineCountingReader) Read(context.Context, *gu.ReadRequest) (*gu.ReadResponse, error) {
	r.calls++
	return &gu.ReadResponse{Results: []*gu.DataValue{{ServerTimestamp: time.Now()}}}, nil
}
func TestSynchronizationWritesDoNotReadAckBaseline(t *testing.T) {
	reader := &baselineCountingReader{}
	for _, name := range []string{"RcdSync.sync.TX.Snapshot", "RcdSync.sync.TX.Header.detectorTemp3", "TransmitSnapshot", "DATA.Buildings.11UBE.Fire", "DATA.Buildings.11UBE.Fire_01", "DATA.PumpStationCtrl[0]"} {
		if !IsSynchronizationInput(domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: name}) {
			t.Fatalf("expected synchronization input for %q", name)
		}
		stamp, ok := commandWriteBaseline(context.Background(), reader, gu.NewStringNodeID(2, name), domain.NodeKey{Identifier: name})
		if ok || !stamp.IsZero() || reader.calls != 0 {
			t.Fatal("synchronization must not wait for ACK baseline")
		}
	}
	if IsSynchronizationInput(domain.NodeKey{NamespaceURI: ManagementNamespaceURI, Identifier: "DATA.Buildings.11UBE.Fire_01"}) {
		t.Fatal("wrong namespace accepted as synchronization input")
	}
	_, ok := commandWriteBaseline(context.Background(), reader, gu.NewStringNodeID(2, "tty_Send"), domain.NodeKey{Identifier: "tty_Send"})
	if !ok || reader.calls != 1 {
		t.Fatal("legacy command baseline removed")
	}
}
