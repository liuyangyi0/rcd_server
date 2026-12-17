package opc

import (
	"encoding/hex"
	"strconv"

	"rcd_manager/internal/domain"
)

// Diagnostics is an optional, read-only Operations extension. Validate the
// bounded snapshot before exposing it to the Web; never retry a failed call.
func validateCommunicationResult(r domain.OperationRequest, o operationResultObject) error {
	if err := operationTime(o, "captured_at", false); err != nil {
		return err
	}
	if r.Action == "communication_status" {
		var schema uint32
		if operationField(o, "schema_version", &schema) != nil || schema != 1 {
			return invalidOperationField("schema_version")
		}
		for _, key := range []string{"instance_id", "software_version", "generation"} {
			if _, err := operationString(o, key, 128, false); err != nil {
				return err
			}
		}
		ports, err := operationArray(o, "ports")
		if err != nil || len(ports) > 64 {
			return invalidOperationField("ports")
		}
		seen := map[string]bool{}
		for _, raw := range ports {
			p, err := operationObject(raw)
			if err != nil {
				return err
			}
			id, err := operationString(p, "port_id", 1024, false)
			if err != nil || seen[id] {
				return invalidOperationField("port_id")
			}
			seen[id] = true
			for _, key := range []string{"device", "parity", "receive_state", "last_error"} {
				if _, err := operationString(p, key, 4096, true); err != nil {
					return err
				}
			}
			var enabled bool
			if err := operationField(p, "enabled", &enabled); err != nil {
				return err
			}
			for _, key := range []string{"baud_rate", "data_bits", "stop_bits", "reconnects", "rejected_frames", "discarded_bytes", "partial_timeouts"} {
				var n uint64
				if err := operationField(p, key, &n); err != nil {
					return err
				}
			}
			var traffic operationResultObject
			if err := operationField(p, "traffic", &traffic); err != nil || traffic == nil {
				return invalidOperationField("traffic")
			}
			for _, key := range []string{"received_bytes", "completed_transmit_bytes", "decoded_frames", "decode_errors"} {
				var n uint64
				if err := operationField(traffic, key, &n); err != nil {
					return err
				}
			}
			for _, key := range []string{"last_byte_at", "last_decoded_at", "last_transmit_at"} {
				if err := operationTime(traffic, key, true); err != nil {
					return err
				}
			}
			tasks, err := operationArray(p, "tasks")
			if err != nil || len(tasks) > 256 {
				return invalidOperationField("tasks")
			}
			for _, raw := range tasks {
				t, err := operationObject(raw)
				if err != nil {
					return err
				}
				for _, key := range []string{"id", "protocol"} {
					if _, err := operationString(t, key, 1024, false); err != nil {
						return err
					}
				}
				if err := operationField(t, "enabled", &enabled); err != nil {
					return err
				}
			}
			if raw, ok := p["transmit"]; ok && string(raw) != "null" {
				tx, err := operationObject(raw)
				if err != nil {
					return err
				}
				if err := validateTransmitSnapshot(tx); err != nil {
					return err
				}
				for _, key := range []string{"transmit_enabled", "send_ready", "change_pending", "tx_result_unknown", "send_on_change", "input_expiry_enabled"} {
					var b bool
					if err := operationField(tx, key, &b); err != nil {
						return err
					}
				}
				policy, err := operationString(tx, "missing_input_policy", 32, false)
				if err != nil || (policy != "fill_normal" && policy != "require_complete") {
					return invalidOperationField("missing_input_policy")
				}
				for _, key := range []string{"transmit_state", "send_wait_reason", "last_send_error"} {
					if _, err := operationString(tx, key, 4096, true); err != nil {
						return err
					}
				}
				for _, key := range []string{"required_inputs", "received_inputs", "missing_inputs", "stale_inputs", "filled_inputs", "complete_writes"} {
					var n uint64
					if err := operationField(tx, key, &n); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	var total, offset, limit uint64
	for key, target := range map[string]*uint64{"total": &total, "offset": &offset, "limit": &limit} {
		if err := operationField(o, key, target); err != nil {
			return err
		}
	}
	expected := uint64(25)
	if r.Limit > 0 {
		expected = uint64(r.Limit)
	}
	start := uint64(0)
	if r.Offset != nil {
		start = uint64(*r.Offset)
	}
	items, err := operationArray(o, "items")
	if err != nil || limit != expected || offset != start || uint64(len(items)) > limit || (offset < total && uint64(len(items)) > total-offset) || (offset >= total && len(items) > 0) {
		return invalidOperationField("items/pagination")
	}
	if _, present := o["generation"]; r.Action == "communication_frames" || present || r.Generation != "" {
		generation, err := operationGeneration(o)
		if err != nil || (r.Generation != "" && generation != r.Generation) {
			return invalidOperationField("generation")
		}
	}
	if r.Action == "communication_frames" {
		upper, err := diagnosticSequence(o, "snapshot_sequence")
		if err != nil {
			return err
		}
		if r.BeforeSequence != "" {
			requested, _ := strconv.ParseUint(r.BeforeSequence, 10, 64)
			if requested > 0 && upper > requested {
				return invalidOperationField("snapshot_sequence")
			}
		}
		var capacity, evicted uint64
		if operationField(o, "capacity", &capacity) != nil || operationField(o, "evicted", &evicted) != nil || capacity != 128 || total > capacity {
			return invalidOperationField("capacity")
		}
		seen := map[uint64]bool{}
		for _, raw := range items {
			f, err := operationObject(raw)
			if err != nil {
				return err
			}
			id, err := diagnosticSequence(f, "id")
			if err != nil || id == 0 || id > upper || seen[id] {
				return invalidOperationField("id")
			}
			seen[id] = true
			if err := diagnosticTarget(r, f); err != nil {
				return err
			}
			state, err := operationString(f, "state", 32, false)
			if err != nil {
				return err
			}
			switch state {
			case "fragment", "decoded", "decode_error", "envelope_error", "ignored", "writing", "draining", "complete", "uncertain", "not_sent":
			default:
				return invalidOperationField("state")
			}
			for _, key := range []string{"wire_hex", "payload_hex"} {
				text, err := operationString(f, key, 8192, true)
				if err != nil {
					return err
				}
				if _, err = hex.DecodeString(text); err != nil {
					return invalidOperationField(key)
				}
			}
			for _, key := range []string{"wire_length", "payload_length"} {
				var n uint64
				if err := operationField(f, key, &n); err != nil || n > 65535 {
					return invalidOperationField(key)
				}
			}
			var truncated bool
			if err := operationField(f, "truncated", &truncated); err != nil {
				return err
			}
			if _, err := operationString(f, "error", 4096, true); err != nil {
				return err
			}
			if err := operationTime(f, "observed_at", false); err != nil {
				return err
			}
			if err := operationTime(f, "finished_at", true); err != nil {
				return err
			}
		}
		return nil
	}
	for _, raw := range items {
		p, err := operationObject(raw)
		if err != nil {
			return err
		}
		direction, err := operationString(p, "direction", 2, false)
		if err != nil || (direction != "rx" && direction != "tx") || (r.Direction != "" && r.Direction != direction) {
			return invalidOperationField("direction")
		}
		var writable bool
		// A TX point may be read-only while the port uses atomic submission.
		if operationField(p, "writable", &writable) != nil || (direction == "rx" && writable) {
			return invalidOperationField("writable")
		}
		for _, key := range []string{"name", "node_id", "description", "quality", "error"} {
			if _, err := operationString(p, key, 16384, true); err != nil {
				return err
			}
		}
		kind, err := operationString(p, "data_type", 16, false)
		if err != nil {
			return err
		}
		if err := operationTime(p, "source_timestamp", true); err != nil {
			return err
		}
		switch kind {
		case "Boolean":
			var v bool
			err = operationField(p, "value", &v)
		case "UInt32":
			var v uint32
			err = operationField(p, "value", &v)
		case "Float", "Double":
			var v float64
			err = operationField(p, "value", &v)
		case "String":
			_, err = operationString(p, "value", 16384, true)
		default:
			err = invalidOperationField("data_type")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func diagnosticTarget(r domain.OperationRequest, o operationResultObject) error {
	port, err := operationString(o, "port_id", 1024, false)
	if err != nil || port != r.PortID {
		return invalidOperationField("port_id")
	}
	direction, err := operationString(o, "direction", 2, false)
	if err != nil || (direction != "rx" && direction != "tx") || (r.Direction != "" && direction != r.Direction) {
		return invalidOperationField("direction")
	}
	return nil
}

// Older transmitters omit all four fields. Before the first complete frame
// the two completion counters are null, distinct from a frame with no fills.
func validateTransmitSnapshot(tx operationResultObject) error {
	var mode string
	if _, ok := tx["input_mode"]; ok {
		if operationField(tx, "input_mode", &mode) != nil || (mode != "atomic" && mode != "individual") {
			return invalidOperationField("input_mode")
		}
	}
	if _, ok := tx["single_write_allowed"]; ok {
		var allowed bool
		if operationField(tx, "single_write_allowed", &allowed) != nil || (allowed && mode == "atomic") {
			return invalidOperationField("single_write_allowed")
		}
	}
	for _, key := range []string{"last_complete_revision", "last_complete_filled_inputs"} {
		var value uint64
		if err := operationOptionalField(tx, key, &value); err != nil {
			return err
		}
	}
	return nil
}

func diagnosticSequence(o operationResultObject, key string) (uint64, error) {
	text, err := operationString(o, key, 20, false)
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseUint(text, 10, 64)
	if err != nil || strconv.FormatUint(v, 10) != text {
		return 0, invalidOperationField(key)
	}
	return v, nil
}
