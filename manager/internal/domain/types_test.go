package domain

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

func TestSampleEffectiveTimestampAndMarshalJSON(t *testing.T) {
	sourceTime := time.Date(2026, 12, 16, 10, 0, 1, 0, time.UTC)
	serverTime := time.Date(2026, 12, 16, 10, 0, 2, 0, time.UTC)
	receivedAt := time.Date(2026, 12, 16, 10, 0, 3, 0, time.UTC)

	if got := (Sample{SourceTimestamp: sourceTime, ServerTimestamp: serverTime, ReceivedAt: receivedAt}).EffectiveTimestamp(); !got.Equal(sourceTime) {
		t.Fatalf("EffectiveTimestamp with all three = %v, want sourceTime", got)
	}
	if got := (Sample{ServerTimestamp: serverTime, ReceivedAt: receivedAt}).EffectiveTimestamp(); !got.Equal(serverTime) {
		t.Fatalf("EffectiveTimestamp without SourceTimestamp = %v, want serverTime", got)
	}
	if got := (Sample{ReceivedAt: receivedAt}).EffectiveTimestamp(); !got.Equal(receivedAt) {
		t.Fatalf("EffectiveTimestamp with only ReceivedAt = %v, want receivedAt", got)
	}
	if got := (Sample{}).EffectiveTimestamp(); !got.IsZero() {
		t.Fatalf("EffectiveTimestamp for zero sample = %v, want zero", got)
	}

	// Zero timestamps must be omitted from JSON; non-zero ServerTimestamp and ReceivedAt must serialize cleanly.
	zeroSample := Sample{Type: DataTypeDouble, Value: math.NaN(), StatusCode: StatusGood, Epoch: 1}
	encodedZero, err := json.Marshal(zeroSample)
	if err != nil {
		t.Fatal(err)
	}
	var rawZero map[string]any
	if err := json.Unmarshal(encodedZero, &rawZero); err != nil {
		t.Fatal(err)
	}
	for _, omitted := range []string{"source_timestamp", "server_timestamp", "received_at"} {
		if _, exists := rawZero[omitted]; exists {
			t.Fatalf("zero field %q unexpectedly present in %s", omitted, encodedZero)
		}
	}
	if rawZero["value"] != "NaN" {
		t.Fatalf("non-finite value not sanitized: %s", encodedZero)
	}

	prodSample := Sample{
		Type:            DataTypeDouble,
		Value:           23.5,
		StatusCode:      StatusGood,
		ServerTimestamp: serverTime,
		ReceivedAt:      receivedAt,
		Epoch:           4,
	}
	encodedProd, err := json.Marshal(prodSample)
	if err != nil {
		t.Fatal(err)
	}
	var rawProd map[string]any
	if err := json.Unmarshal(encodedProd, &rawProd); err != nil {
		t.Fatal(err)
	}
	if _, exists := rawProd["source_timestamp"]; exists {
		t.Fatalf("zero source_timestamp unexpectedly serialized: %s", encodedProd)
	}
	if rawProd["server_timestamp"] != serverTime.Format(time.RFC3339Nano) {
		t.Fatalf("server_timestamp = %v, want %s", rawProd["server_timestamp"], serverTime.Format(time.RFC3339Nano))
	}
	if rawProd["received_at"] != receivedAt.Format(time.RFC3339Nano) {
		t.Fatalf("received_at = %v, want %s", rawProd["received_at"], receivedAt.Format(time.RFC3339Nano))
	}
}
