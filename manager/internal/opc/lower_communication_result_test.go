package opc

import (
	"encoding/json"
	"rcd_manager/internal/domain"
	"testing"
)

func TestCommunicationResultValidation(t *testing.T) {
	const at = "2026-10-30T03:00:00Z"
	point := map[string]any{"name": "DATA.Buildings.91UBH.Fire", "node_id": "ns=2;s=DATA.Buildings.91UBH.Fire", "direction": "rx", "writable": false, "description": "fire", "data_type": "UInt32", "value": 10, "quality": "Good", "source_timestamp": at, "error": ""}
	fireExtra := map[string]any{"name": "DATA.Buildings.91UBH.Fire_01", "node_id": "ns=2;s=DATA.Buildings.91UBH.Fire_01", "direction": "rx", "writable": false, "description": SynchronizationFireExtraDescription, "data_type": "UInt32", "value": uint32(0x85000600), "quality": "Good", "source_timestamp": at, "error": ""}
	frame := map[string]any{"id": "2", "port_id": "sync", "direction": "rx", "state": "decode_error", "wire_hex": "3200", "payload_hex": "0900", "wire_length": 50, "payload_length": 100, "truncated": false, "observed_at": at, "finished_at": nil, "error": "wrong layout"}
	for _, action := range []string{"communication_points", "communication_frames"} {
		item := point
		if action == "communication_frames" {
			item = frame
		}
		page := map[string]any{"captured_at": at, "items": []any{item}, "total": 1, "offset": 0, "limit": 25, "generation": "test-boot", "snapshot_sequence": "2", "capacity": 128, "evicted": 0}
		request := domain.OperationRequest{Action: action, PortID: "sync", Direction: "rx"}
		encoded, _ := json.Marshal(page)
		if err := validateOperationResult(request, encoded); err != nil {
			t.Fatalf("valid %s: %v", action, err)
		}
		mismatch := request
		mismatch.Generation = "other-boot"
		if validateOperationResult(mismatch, encoded) == nil {
			t.Fatal("stale process accepted")
		}
		delete(page, "generation")
		incomplete, _ := json.Marshal(page)
		if validateOperationResult(mismatch, incomplete) == nil {
			t.Fatal("missing generation accepted")
		}
		page["generation"] = "test-boot"
		for _, field := range []string{"items", "captured_at", "limit"} {
			old := page[field]
			page[field] = nil
			encoded, _ = json.Marshal(page)
			if validateOperationResult(request, encoded) == nil {
				t.Fatalf("accepted null %s in %s", field, action)
			}
			page[field] = old
		}
		field := "writable"
		bad := any(true)
		if action == "communication_frames" {
			field = "port_id"
			bad = "wrong-port"
		}
		old := item[field]
		item[field] = bad
		encoded, _ = json.Marshal(page)
		if validateOperationResult(request, encoded) == nil {
			t.Fatalf("accepted wrong %s", field)
		}
		item[field] = old
	}
	fireExtraPage, _ := json.Marshal(map[string]any{"captured_at": at, "items": []any{point, fireExtra}, "total": 2, "offset": 0, "limit": 25, "generation": "test-boot"})
	if err := validateOperationResult(domain.OperationRequest{Action: "communication_points", PortID: "sync", Direction: "rx"}, fireExtraPage); err != nil {
		t.Fatalf("valid Fire/Fire_01 rx pair: %v", err)
	}
	point["direction"] = "tx"
	fireExtra["direction"] = "tx"
	fireExtra["writable"] = true
	for _, writable := range []any{false, true, nil, "false"} {
		point["writable"] = writable
		page, _ := json.Marshal(map[string]any{"captured_at": at, "items": []any{point, fireExtra}, "total": 2, "offset": 0, "limit": 25})
		err := validateOperationResult(domain.OperationRequest{Action: "communication_points", Direction: "tx"}, page)
		if _, valid := writable.(bool); valid != (err == nil) {
			t.Fatalf("tx writable=%#v: %v", writable, err)
		}
	}
	status := map[string]any{"schema_version": 1, "captured_at": at, "instance_id": "fixture", "software_version": "test", "generation": "test-boot", "ports": []any{}}
	encoded, _ := json.Marshal(status)
	if err := validateOperationResult(domain.OperationRequest{Action: "communication_status"}, encoded); err != nil {
		t.Fatal(err)
	}
	status["ports"] = nil
	encoded, _ = json.Marshal(status)
	if validateOperationResult(domain.OperationRequest{Action: "communication_status"}, encoded) == nil {
		t.Fatal("accepted null ports")
	}
}

func TestTransmitSnapshotModes(t *testing.T) {
	for raw, valid := range map[string]bool{
		`{}`: true,
		`{"input_mode":"atomic","single_write_allowed":false,"last_complete_revision":null,"last_complete_filled_inputs":null}`: true,
		`{"input_mode":"individual","single_write_allowed":false,"last_complete_revision":1,"last_complete_filled_inputs":0}`:   true,
		`{"input_mode":"atomic","single_write_allowed":true}`:                                                                   false,
		`{"input_mode":"invalid"}`:           false,
		`{"single_write_allowed":null}`:      false,
		`{"last_complete_filled_inputs":-1}`: false,
		`{"last_complete_revision":"1"}`:     false,
	} {
		var tx operationResultObject
		if err := json.Unmarshal([]byte(raw), &tx); err != nil {
			t.Fatal(err)
		}
		if err := validateTransmitSnapshot(tx); (err == nil) != valid {
			t.Fatalf("snapshot %s: %v", raw, err)
		}
	}
}
