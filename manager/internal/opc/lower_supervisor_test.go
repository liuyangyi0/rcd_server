package opc

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	gu "github.com/gopcua/opcua/ua"

	"rcd_manager/internal/domain"
	"rcd_manager/internal/platform/pki"
)

type ackProbeSink struct{ samples chan domain.Sample }

func (s *ackProbeSink) OnLowerStatus(LowerStatus)      {}
func (s *ackProbeSink) OnCatalog(domain.SourceCatalog) {}
func (s *ackProbeSink) OnSample(_ string, _ domain.NodeKey, sample domain.Sample) {
	s.samples <- sample
}

type sequenceValueReader struct {
	mu        sync.Mutex
	responses []*gu.ReadResponse
	index     int
}

func (r *sequenceValueReader) Read(context.Context, *gu.ReadRequest) (*gu.ReadResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	index := r.index
	if index >= len(r.responses) {
		index = len(r.responses) - 1
	} else {
		r.index++
	}
	return r.responses[index], nil
}

func ackReadResponse(value string, timestamp time.Time) *gu.ReadResponse {
	return &gu.ReadResponse{Results: []*gu.DataValue{{
		EncodingMask: gu.DataValueValue | gu.DataValueStatusCode | gu.DataValueServerTimestamp,
		Value:        gu.MustVariant(value), Status: gu.StatusOK, ServerTimestamp: timestamp,
	}}}
}

func TestLowerSupervisorDefaultsProbeInsideRustSessionTimeout(t *testing.T) {
	supervisor, err := NewLowerSupervisor(LowerConfig{Source: domain.Source{
		ID: "source-a", GroupID: "group-a", Endpoint: "opc.tcp://127.0.0.1:4840",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if supervisor.cfg.SessionProbeInterval != DefaultSessionProbeInterval || supervisor.cfg.SessionProbeInterval >= time.Minute {
		t.Fatalf("session probe interval = %s", supervisor.cfg.SessionProbeInterval)
	}
}

func TestLowerSupervisorRejectsProbeAtOrBeyondRustSessionTimeout(t *testing.T) {
	_, err := NewLowerSupervisor(LowerConfig{
		Source:               domain.Source{ID: "source-a", GroupID: "group-a", Endpoint: "opc.tcp://127.0.0.1:4840"},
		SessionProbeInterval: time.Minute,
	}, nil)
	if err == nil {
		t.Fatal("expected the incompatible probe interval to be rejected")
	}
}

func TestLowerDialEndpointDoesNotFollowStaleServerAdvertisement(t *testing.T) {
	configured := "opc.tcp://192.168.10.46:4840"
	advertised := "opc.tcp://192.168.10.40:4840/"
	if got := lowerDialEndpoint(configured, advertised); got != configured {
		t.Fatalf("dial endpoint = %q, want configured endpoint %q", got, configured)
	}
	if got := lowerDialEndpoint("", advertised); got != advertised {
		t.Fatalf("fallback dial endpoint = %q, want advertised endpoint %q", got, advertised)
	}
}

func TestCommandAckProbeEmitsOnlyTimestampedTransitionsAndStopsAtTerminal(t *testing.T) {
	baseline := time.Now().UTC()
	sink := &ackProbeSink{samples: make(chan domain.Sample, 4)}
	supervisor := &LowerSupervisor{
		cfg:  LowerConfig{Source: domain.Source{ID: "source-a"}, OperationTimeout: time.Second},
		sink: sink,
	}
	supervisor.epoch.Store(7)
	reader := &sequenceValueReader{responses: []*gu.ReadResponse{
		ackReadResponse("3", baseline),
		ackReadResponse("2", baseline.Add(time.Millisecond)),
		ackReadResponse("3", baseline.Add(2*time.Millisecond)),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	supervisor.pollCommandAck(ctx, reader, gu.NewStringNodeID(2, "COM1_Send"),
		domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "COM1_Send"}, domain.DataTypeString, 7, baseline)

	first := <-sink.samples
	second := <-sink.samples
	if first.Value != "2" || second.Value != "3" || first.Epoch != 7 || second.Epoch != 7 {
		t.Fatalf("probed samples = %#v, %#v", first, second)
	}
	select {
	case unexpected := <-sink.samples:
		t.Fatalf("unexpected duplicate sample %#v", unexpected)
	default:
	}
}

func TestCommandAckProbeDoesNotReuseUnchangedTerminalValue(t *testing.T) {
	baseline := time.Now().UTC()
	sink := &ackProbeSink{samples: make(chan domain.Sample, 1)}
	supervisor := &LowerSupervisor{cfg: LowerConfig{Source: domain.Source{ID: "source-a"}}, sink: sink}
	supervisor.epoch.Store(9)
	reader := &sequenceValueReader{responses: []*gu.ReadResponse{ackReadResponse("3", baseline)}}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	supervisor.pollCommandAck(ctx, reader, gu.NewStringNodeID(2, "COM1_Send"),
		domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "COM1_Send"}, domain.DataTypeString, 9, baseline)
	select {
	case unexpected := <-sink.samples:
		t.Fatalf("stale terminal was reused: %#v", unexpected)
	default:
	}
}

func TestEmitObservedSampleAllowsSameTimestampValueOrStatusChange(t *testing.T) {
	ts := time.Now().UTC()
	sink := &ackProbeSink{samples: make(chan domain.Sample, 4)}
	supervisor := &LowerSupervisor{cfg: LowerConfig{Source: domain.Source{ID: "source-a"}}, sink: sink}
	supervisor.epoch.Store(3)
	key := domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "COM1_Send"}

	if !supervisor.emitObservedSample("ns=2;s=COM1_Send", key, domain.DataTypeString, &gu.DataValue{
		Value: gu.MustVariant("2"), Status: gu.StatusOK, ServerTimestamp: ts,
	}, 3) {
		t.Fatal("initial sample was dropped")
	}
	// Identical timestamp + value + status is deduplicated.
	if supervisor.emitObservedSample("ns=2;s=COM1_Send", key, domain.DataTypeString, &gu.DataValue{
		Value: gu.MustVariant("2"), Status: gu.StatusOK, ServerTimestamp: ts,
	}, 3) {
		t.Fatal("exact duplicate sample was not deduplicated")
	}
	// Same timestamp with a changed value must be emitted.
	if !supervisor.emitObservedSample("ns=2;s=COM1_Send", key, domain.DataTypeString, &gu.DataValue{
		Value: gu.MustVariant("1"), Status: gu.StatusOK, ServerTimestamp: ts,
	}, 3) {
		t.Fatal("same-timestamp changed value was dropped")
	}
	// Older timestamp must be dropped even if value differs.
	if supervisor.emitObservedSample("ns=2;s=COM1_Send", key, domain.DataTypeString, &gu.DataValue{
		Value: gu.MustVariant("3"), Status: gu.StatusOK, ServerTimestamp: ts.Add(-time.Millisecond),
	}, 3) {
		t.Fatal("older-timestamp sample was not dropped")
	}
}

func TestLowerApplicationURIMatchesCertificateSAN(t *testing.T) {
	pair, err := pki.Ensure(t.TempDir(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if got := lowerApplicationURI(pair.CertificatePath); got != pki.ApplicationURI {
		t.Fatalf("lowerApplicationURI(cert) = %q, want %q", got, pki.ApplicationURI)
	}
	if got := lowerApplicationURI(""); got != ApplicationNamespaceURI {
		t.Fatalf("lowerApplicationURI(empty) = %q, want %q", got, ApplicationNamespaceURI)
	}
}

func TestPollCommandAckWithBaselineAcceptsSameTimestampValueChangeAndIgnoresUnchanged(t *testing.T) {
	baseline := time.Now().UTC()
	sink := &ackProbeSink{samples: make(chan domain.Sample, 4)}
	supervisor := &LowerSupervisor{
		cfg:  LowerConfig{Source: domain.Source{ID: "source-a"}, OperationTimeout: time.Second},
		sink: sink,
	}
	supervisor.epoch.Store(11)
	// First read matches baseline timestamp & value ("0" -> ignored as non-ACK),
	// second read matches baseline timestamp & value ("2" -> same as baselineAck "2", ignored),
	// third read has SAME timestamp as baseline but changed ACK ("1" != "2") -> must emit and stop!
	reader := &sequenceValueReader{responses: []*gu.ReadResponse{
		ackReadResponse("2", baseline),
		ackReadResponse("1", baseline),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	supervisor.pollCommandAckWithBaseline(ctx, reader, gu.NewStringNodeID(2, "COM1_Send"),
		domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "COM1_Send"}, domain.DataTypeString, 11, baseline, "2", true)

	select {
	case sample := <-sink.samples:
		if sample.Value != "1" || sample.Epoch != 11 {
			t.Fatalf("probed sample = %#v, want value=1 epoch=11", sample)
		}
	case <-time.After(time.Second):
		t.Fatal("expected same-timestamp ACK transition to be emitted")
	}
	select {
	case extra := <-sink.samples:
		t.Fatalf("unexpected extra sample %#v", extra)
	default:
	}
}

func TestPollCommandAckWithBaselineIgnoresUnchangedSameTimestampBaseline(t *testing.T) {
	baseline := time.Now().UTC()
	sink := &ackProbeSink{samples: make(chan domain.Sample, 1)}
	supervisor := &LowerSupervisor{
		cfg:  LowerConfig{Source: domain.Source{ID: "source-a"}},
		sink: sink,
	}
	supervisor.epoch.Store(12)
	reader := &sequenceValueReader{responses: []*gu.ReadResponse{
		ackReadResponse("1", baseline),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	supervisor.pollCommandAckWithBaseline(ctx, reader, gu.NewStringNodeID(2, "COM1_Send"),
		domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "COM1_Send"}, domain.DataTypeString, 12, baseline, "1", true)

	select {
	case unexpected := <-sink.samples:
		t.Fatalf("unchanged same-timestamp baseline ACK was emitted: %#v", unexpected)
	default:
	}
}

func TestIsActiveSendCommandExcludesPassiveValues(t *testing.T) {
	for _, passive := range []any{"", "   ", "IDLE", "idle", "Idle", "0", "1", "2", "3", " 2 ", 123} {
		if isActiveSendCommand(passive) {
			t.Fatalf("isActiveSendCommand(%#v) = true, want false", passive)
		}
	}
	for _, active := range []any{"AABB", "0102", "RESET"} {
		if !isActiveSendCommand(active) {
			t.Fatalf("isActiveSendCommand(%#v) = false, want true", active)
		}
	}
}

func TestStartCommandAckProbeTracksPerConnectionWaitGroupAndCancelsWithConnCtx(t *testing.T) {
	connCtx, cancelConn := context.WithCancel(context.Background())
	var probeWg sync.WaitGroup
	supervisor := &LowerSupervisor{
		cfg: LowerConfig{
			Source:           domain.Source{ID: "source-a"},
			OperationTimeout: time.Second,
			AckProbeTimeout:  10 * time.Second,
		},
		sink:    NopLowerSink{},
		connCtx: connCtx,
		probeWg: &probeWg,
	}
	supervisor.epoch.Store(4)
	baseline := time.Now().UTC()
	reader := &sequenceValueReader{responses: []*gu.ReadResponse{ackReadResponse("0", baseline)}}

	supervisor.startCommandAckProbe(reader, gu.NewStringNodeID(2, "COM1_Send"),
		domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: "COM1_Send"}, domain.DataTypeString, 4, baseline, "0", true)

	waited := make(chan struct{})
	go func() {
		probeWg.Wait()
		close(waited)
	}()

	select {
	case <-waited:
		t.Fatal("probe exited before connCtx cancellation")
	case <-time.After(30 * time.Millisecond):
	}

	cancelConn()
	select {
	case <-waited:
	case <-time.After(time.Second):
		t.Fatal("probe did not exit promptly after connCtx cancellation")
	}
}

func TestLowerNilAndTypedNilGuards(t *testing.T) {
	ctx := context.Background()
	namespaces := map[string]uint16{BusinessNamespaceURI: 2}

	// 1. decodeCallMethodResult guards nil result and nil OutputArguments[0] on StatusOK.
	if _, status, err := decodeCallMethodResult(nil); err == nil || status != domain.StatusBadNoCommunication {
		t.Fatalf("decodeCallMethodResult(nil) = status=%#x err=%v, want error + StatusBadNoCommunication", status, err)
	}
	if _, status, err := decodeCallMethodResult(&gu.CallMethodResult{
		StatusCode:      gu.StatusOK,
		OutputArguments: []*gu.Variant{nil},
	}); err == nil || status != domain.StatusBadConfigurationError {
		t.Fatalf("decodeCallMethodResult(nil output arg) = status=%#x err=%v, want error + StatusBadConfigurationError", status, err)
	}
	if out, status, err := decodeCallMethodResult(&gu.CallMethodResult{
		StatusCode:      gu.StatusOK,
		OutputArguments: []*gu.Variant{gu.MustVariant("OK")},
	}); err != nil || status != domain.StatusGood || out != "OK" {
		t.Fatalf("decodeCallMethodResult(valid) = out=%q status=%#x err=%v", out, status, err)
	}

	// 2. dataTypeFromAttribute guards typed-nil (*gu.NodeID)(nil).
	typedNilVariant, err := gu.NewVariant((*gu.NodeID)(nil))
	if err != nil {
		t.Fatalf("NewVariant(typed-nil NodeID) error = %v", err)
	}
	if _, err := dataTypeFromAttribute(&gu.DataValue{Status: gu.StatusOK, Value: typedNilVariant}); err == nil {
		t.Fatal("dataTypeFromAttribute(typed-nil NodeID) unexpectedly succeeded")
	}

	// 3. discoverVariables guards nil ref, nil NodeID, nil ReadResponse, and nil BrowseName.
	if _, _, err := discoverVariables(ctx, &sequenceValueReader{}, domain.Source{ID: "s"}, namespaces, []*gu.ReferenceDescription{nil}); err == nil {
		t.Fatal("discoverVariables(nil ref) unexpectedly succeeded")
	}
	if _, _, err := discoverVariables(ctx, &sequenceValueReader{}, domain.Source{ID: "s"}, namespaces, []*gu.ReferenceDescription{
		{NodeID: &gu.ExpandedNodeID{NodeID: nil}},
	}); err == nil {
		t.Fatal("discoverVariables(nil NodeID) unexpectedly succeeded")
	}
	nilRespReader := &sequenceValueReader{responses: []*gu.ReadResponse{nil}}
	noBrowseNameRef := &gu.ReferenceDescription{
		NodeID: &gu.ExpandedNodeID{NodeID: gu.NewStringNodeID(2, "P1")},
	}
	if _, _, err := discoverVariables(ctx, nilRespReader, domain.Source{ID: "s"}, namespaces, []*gu.ReferenceDescription{noBrowseNameRef}); err == nil {
		t.Fatal("discoverVariables(nil ReadResponse) unexpectedly succeeded")
	}
	validAttrReader := &sequenceValueReader{responses: []*gu.ReadResponse{{
		Results: []*gu.DataValue{
			{Status: gu.StatusOK, Value: gu.MustVariant(gu.NewNumericNodeID(0, id.Double))},
			{Status: gu.StatusOK, Value: gu.MustVariant(int32(-1))},
			{Status: gu.StatusOK, Value: gu.MustVariant(uint8(gu.AccessLevelTypeCurrentRead))},
		},
	}}}
	nodes, _, err := discoverVariables(ctx, validAttrReader, domain.Source{ID: "s"}, namespaces, []*gu.ReferenceDescription{noBrowseNameRef})
	if err != nil || len(nodes) != 1 || nodes[0].BrowseName != "P1" || nodes[0].DataType != domain.DataTypeDouble {
		t.Fatalf("discoverVariables(nil BrowseName) = %#v err=%v", nodes, err)
	}

	// 4. discoverMethod guards nil ref & nil NodeID; readMethodPropertyArguments guards nil/incomplete ReadResponse without %!w(<nil>).
	if _, err := discoverMethod(ctx, nil, namespaces, nil); err == nil {
		t.Fatal("discoverMethod(nil ref) unexpectedly succeeded")
	}
	if _, err := discoverMethod(ctx, nil, namespaces, &gu.ReferenceDescription{NodeID: &gu.ExpandedNodeID{NodeID: nil}}); err == nil {
		t.Fatal("discoverMethod(nil NodeID) unexpectedly succeeded")
	}
	propRef := &gu.ReferenceDescription{
		NodeID:     &gu.ExpandedNodeID{NodeID: gu.NewStringNodeID(2, "COM1_In")},
		BrowseName: &gu.QualifiedName{Name: "InputArguments"},
	}
	if _, err := readMethodPropertyArguments(ctx, &sequenceValueReader{responses: []*gu.ReadResponse{nil}}, "COM1_SendCommand", propRef); err == nil || strings.Contains(err.Error(), "%!w(<nil>)") {
		t.Fatalf("readMethodPropertyArguments(nil response) err = %v", err)
	}
	if _, err := readMethodPropertyArguments(ctx, &sequenceValueReader{responses: []*gu.ReadResponse{{Results: nil}}}, "COM1_SendCommand", propRef); err == nil || strings.Contains(err.Error(), "%!w(<nil>)") {
		t.Fatalf("readMethodPropertyArguments(empty results) err = %v", err)
	}
}

func TestProbeCloseTimeoutBounded(t *testing.T) {
	if got := probeCloseTimeout(0); got != maxProbeCloseTimeout {
		t.Fatalf("probeCloseTimeout(0) = %s, want %s", got, maxProbeCloseTimeout)
	}
	if got := probeCloseTimeout(10 * time.Second); got != maxProbeCloseTimeout {
		t.Fatalf("probeCloseTimeout(10s) = %s, want %s", got, maxProbeCloseTimeout)
	}
	if got := probeCloseTimeout(500 * time.Millisecond); got != 500*time.Millisecond {
		t.Fatalf("probeCloseTimeout(500ms) = %s, want 500ms", got)
	}
}
