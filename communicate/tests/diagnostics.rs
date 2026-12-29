use rcd_communicate::{
    config,
    diagnostics::{self, CAPTURE_BYTES, FRAME_CAPACITY},
    frame::{self, FrameDecoder, Limits},
    points::PointStore,
};

fn loaded() -> config::LoadedConfig {
    config::parse(
        include_str!("../examples/unit1-receiver.toml"),
        include_str!("../examples/unit1-receiver.csv"),
    )
    .unwrap()
}

#[test]
fn bounded_wire_window_preserves_original_bytes_and_marks_truncation() {
    let loaded = loaded();
    let store = PointStore::new(&loaded.config, &loaded.points);
    let d = &store.diagnostics;
    let wire = vec![0xab; CAPTURE_BYTES + 100];
    for _ in 0..FRAME_CAPACITY + 10 {
        d.record("sync", "rx", "decoded", &wire, &[9, 0], "");
    }
    let page = d.frames("sync", "rx", 0, 50, 0, "").unwrap();
    assert_eq!(page["total"], FRAME_CAPACITY);
    assert_eq!(page["evicted"], 10);
    assert_eq!(page["items"].as_array().unwrap().len(), 50);
    assert_eq!(page["items"][0]["wire_length"], wire.len());
    assert_eq!(
        page["items"][0]["wire_hex"].as_str().unwrap().len(),
        CAPTURE_BYTES * 2
    );
    assert_eq!(page["items"][0]["truncated"], true);
    let generation = page["generation"].as_str().unwrap();
    let upper = page["snapshot_sequence"].as_str().unwrap().parse().unwrap();
    d.record("sync", "rx", "decoded", &[1], &[1], "");
    let next = d.frames("sync", "rx", 1, 1, upper, generation).unwrap();
    assert_eq!(next["items"][0]["id"], page["items"][1]["id"]);
    assert!(d.frames("sync", "rx", 0, 25, 0, "old-process").is_err());
    assert!(d.frames("missing", "rx", 0, 25, 0, "").is_err());
}

#[test]
fn transmit_completion_does_not_count_driver_acceptance_or_eviction_as_success() {
    let loaded = loaded();
    let store = PointStore::new(&loaded.config, &loaded.points);
    let d = &store.diagnostics;
    let id = d.record("sync", "tx", "writing", &[1, 2, 3], &[1], "");
    d.finish_tx(&id, "sync", "draining", "");
    assert_eq!(d.traffic("sync").completed_transmit_bytes, 0);
    for _ in 0..FRAME_CAPACITY {
        d.record("sync", "rx", "fragment", &[1], &[], "");
    }
    d.finish_tx(&id, "sync", "complete", "");
    d.finish_tx(&id, "sync", "complete", "");
    assert_eq!(d.traffic("sync").completed_transmit_bytes, 3);
    let failed = d.record("sync", "tx", "writing", &[1; 20], &[], "");
    d.finish_tx(&failed, "sync", "uncertain", "driver timeout");
    d.finish_tx(&failed, "sync", "complete", "");
    assert_eq!(d.traffic("sync").completed_transmit_bytes, 3);
    assert_eq!(
        d.frames("sync", "tx", 0, 25, 0, "").unwrap()["items"][0]["state"],
        "uncertain"
    );
}

#[test]
fn runtime_status_and_point_pages_are_physical_read_only_and_keep_bad_quality() {
    let loaded = loaded();
    let store = PointStore::new(&loaded.config, &loaded.points);
    let status = diagnostics::status(&loaded.config, &store).unwrap();
    assert_eq!(status["ports"][0]["enabled"], false);
    assert_eq!(status["ports"][0]["receive_state"], "Disabled");
    let rx = diagnostics::points(&loaded.config, &store, "sync", "rx", "", 0, 25).unwrap();
    let tx = diagnostics::points(&loaded.config, &store, "sync", "tx", "", 0, 25).unwrap();
    assert_eq!(rx["total"], 26);
    assert_eq!(tx["total"], 74);
    assert!(rx["items"]
        .as_array()
        .unwrap()
        .iter()
        .all(|p| p["writable"] == false && p["quality"] == "OutOfService"));
    assert!(tx["items"]
        .as_array()
        .unwrap()
        .iter()
        .all(|p| p["writable"] == false && p["quality"] == "OutOfService"));
    assert_eq!(
        diagnostics::points(&loaded.config, &store, "sync", "tx", "missing-point", 0, 25).unwrap()
            ["total"],
        0
    );
    assert_eq!(
        diagnostics::points(&loaded.config, &store, "sync", "rx", "", 500, 25).unwrap()["items"],
        serde_json::json!([])
    );
}

#[test]
fn point_access_follows_snapshot_mode_and_search_accepts_both_names() {
    let mut loaded = loaded();
    let port = &mut loaded.config.ports[0];
    port.enabled = true;
    port.synchronization.as_mut().unwrap().transmit_enabled = true;
    let store = PointStore::new(&loaded.config, &loaded.points);
    let find =
        |query| diagnostics::points(&loaded.config, &store, "sync", "tx", query, 0, 25).unwrap();
    let name = "DATA.Buildings.11UBE.Fire";
    let extra_name = "DATA.Buildings.11UBE.Fire_01";
    let row = find(name)["items"][0].clone();
    assert_eq!(row["name"], name);
    assert_eq!(row["writable"], true);
    assert_eq!(find("DATA_Buildings_11UBE_Fire")["items"][0], row);
    let extra_row = find(extra_name)["items"][0].clone();
    assert_eq!(extra_row["name"], extra_name);
    assert_eq!(extra_row["writable"], true);
    assert_eq!(find("DATA_Buildings_11UBE_Fire_01")["items"][0], extra_row);
    let payload = rcd_communicate::unit_report::Layout::Unit1To9.default_transmit_payload();
    store.synchronization.submit("sync", 0, &payload).unwrap();
    assert_eq!(find(name)["items"][0]["writable"], false);
    assert_eq!(find(extra_name)["items"][0]["writable"], false);
    let status = diagnostics::status(&loaded.config, &store).unwrap();
    let tx = &status["ports"][0]["transmit"];
    assert_eq!(tx["single_write_allowed"], false);
    assert_eq!(tx["input_mode"], "atomic");
    assert!(tx["last_complete_filled_inputs"].is_null());
}

#[test]
fn maintenance_blocks_diagnostic_write_access_without_consuming_admissions() {
    let mut loaded = loaded();
    let port = &mut loaded.config.ports[0];
    port.enabled = true;
    port.synchronization.as_mut().unwrap().transmit_enabled = true;
    let store = PointStore::new(&loaded.config, &loaded.points);
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("maintenance.json");
    let gate = rcd_communicate::maintenance::Gate::open(path.clone(), "sync").unwrap();
    store.synchronization.set_maintenance(gate.clone());
    let mut request = serde_json::json!({
        "schema_version": 1,
        "expected_gateway_instance_id": "sync",
        "expected_boot_id": gate.identity()["boot_id"],
        "deployment_id": "test", "fencing_token": "1"
    });
    let check = |allowed: bool| {
        let status = diagnostics::status(&loaded.config, &store).unwrap();
        let tx = &status["ports"][0]["transmit"];
        assert_eq!(tx["single_write_allowed"], allowed);
        assert_eq!(tx["send_ready"], allowed);
        assert_eq!(
            tx["send_wait_reason"],
            if allowed { "" } else { "maintenance" }
        );
        let page = diagnostics::points(&loaded.config, &store, "sync", "tx", "", 0, 25).unwrap();
        assert_eq!(page["items"][0]["writable"], allowed);
        if !allowed {
            assert_eq!(tx["change_pending"], false);
            assert_eq!(tx["filled_inputs"], 0);
            assert!(store.synchronization.admit_transmit().is_err());
        }
        assert_eq!(gate.snapshot()["pending_admissions"], 0);
    };
    check(true);
    let in_flight = store.synchronization.admit_transmit().unwrap().unwrap();
    gate.change(&request, true).unwrap();
    check(false);
    assert_eq!(gate.snapshot()["pending_port_operations"], 1);
    drop(in_flight);
    check(false);
    assert_eq!(gate.snapshot()["drained"], true);
    gate.change(&request, false).unwrap();
    check(true);

    // Failed persistence records the in-memory owner and blocks new I/O until recovered.
    std::fs::remove_file(&path).unwrap();
    std::fs::create_dir(&path).unwrap();
    request["fencing_token"] = serde_json::json!("2");
    assert_eq!(
        gate.change(&request, true).unwrap_err().code,
        "persistence_failed"
    );
    assert_eq!(gate.snapshot()["active"], true);
    assert_eq!(gate.snapshot()["durable"], false);
    assert_eq!(gate.snapshot()["drained"], false);
    check(false);
}

#[test]
fn frame_traces_retain_received_envelope_and_do_not_weaken_crc_or_business_layout() {
    let limits = Limits {
        frame: 4096,
        payload: 4096,
    };
    let payload = rcd_communicate::unit_report::Layout::Unit9To1.default_transmit_payload();
    let wire = frame::encode(&payload, limits).unwrap();
    let mut bad = wire.clone();
    bad[7] ^= 0x80;
    let mut decoder = FrameDecoder::new(limits).unwrap();
    let mut incoming = bad;
    incoming.extend_from_slice(&wire);
    let result = decoder.feed(&incoming).unwrap();
    assert_eq!(result.payloads, vec![payload]);
    assert!(result.traces.iter().any(|t| t.error.is_some()));
    assert_eq!(
        result
            .traces
            .iter()
            .find(|t| t.error.is_none())
            .unwrap()
            .wire,
        wire
    );
}

#[test]
fn all_five_serial_parity_choices_parse_without_enabling_ports() {
    let mut cfg: toml::Value =
        toml::from_str(include_str!("../examples/unit1-receiver.toml")).unwrap();
    for parity in ["none", "odd", "even", "mark", "space", "invalid"] {
        cfg["ports"][0]["parity"] = toml::Value::String(parity.to_owned());
        let parsed = config::parse(
            &toml::to_string(&cfg).unwrap(),
            include_str!("../examples/unit1-receiver.csv"),
        );
        if parity == "invalid" {
            assert!(parsed.is_err());
        } else {
            assert!(!parsed.unwrap().config.ports[0].enabled);
        }
    }
}

#[test]
fn captured_real_9_to_2_frame_decodes_envelope_but_cannot_publish_wrong_direction_points() {
    let hex = include_str!("fixtures/unit9-to2-received-20261030.hex").trim();
    let bytes: Vec<u8> = (0..hex.len())
        .step_by(2)
        .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap())
        .collect();
    let limits = Limits {
        frame: 4096,
        payload: 4096,
    };
    let payload = frame::decode(&bytes, limits).unwrap();
    assert_eq!(payload.len(), 100);
    assert_eq!(&payload[..2], &[9, 0]);
    use rcd_communicate::unit_report::Layout;
    assert!(Layout::Unit1To9
        .decode("rx9", &payload)
        .unwrap_err()
        .to_string()
        .contains("expected 1156"));
    assert!(Layout::Unit9To1
        .decode("rx9", &payload)
        .unwrap_err()
        .to_string()
        .contains("expected 105"));
    // Observed Linux INPCK replacement must not be accepted as real zero values.
    let mut nul_replaced = bytes.clone();
    for byte in nul_replaced.iter_mut().skip(1) {
        if byte.count_ones() % 2 == 1 {
            *byte = 0;
        }
    }
    assert!(frame::decode(&nul_replaced, limits).is_err());
}
