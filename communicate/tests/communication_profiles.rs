use rcd_communicate::{config, operations::Operations};
use serde_json::{json, Value};
fn setup() -> (tempfile::TempDir, Operations) {
    let t = tempfile::tempdir().unwrap();
    std::fs::write(
        t.path().join("config.toml"),
        include_str!("../examples/unit1-receiver.toml"),
    )
    .unwrap();
    std::fs::write(
        t.path().join("unit1-receiver.csv"),
        include_str!("../examples/unit1-receiver.csv"),
    )
    .unwrap();
    let c = config::load(&t.path().join("config.toml")).unwrap();
    let o = Operations::open(&t.path().join("config.toml"), &t.path().join("state"), &c).unwrap();
    (t, o)
}

#[test]
fn header_gap_form_roundtrip_exposes_default_and_rejects_invalid_save() {
    let (t, o) = setup();
    // Old configurations omit the key; the form must still expose its runtime default.
    let path = t.path().join("config.toml");
    let text = std::fs::read_to_string(&path).unwrap();
    std::fs::write(
        &path,
        text.lines()
            .filter(|l| !l.starts_with("first_byte_gap_ms ="))
            .collect::<Vec<_>>()
            .join("\n"),
    )
    .unwrap();
    let original = o
        .execute(&json!({"action":"read_config","name":"configuration-set.toml"}))
        .unwrap();
    let form = o.execute(&json!({"action":"prepare_config","name":"configuration-set.toml","content":original["content"]})).unwrap();
    let field = form["fields"]
        .as_array()
        .unwrap()
        .iter()
        .find(|f| f["key"].as_str().unwrap().ends_with("first_byte_gap_ms"))
        .unwrap();
    assert_eq!(field["value"], 50);
    assert_eq!(field["inherited"], true);
    for (gap, valid) in [(80, true), (4, false), (501, false)] {
        let next = o.execute(&json!({"action":"prepare_config","name":"configuration-set.toml","content":original["content"],"edits":[{"path":["ports",0,"synchronization","first_byte_gap_ms"],"value":gap}]})).unwrap();
        let checked = o.execute(&json!({"action":"validate_config","name":"configuration-set.toml","content":next["content"]})).unwrap();
        assert_eq!(checked["valid"], valid);
        if !valid {
            assert!(o.execute(&json!({"action":"write_config","name":"configuration-set.toml","content":next["content"],"expected_revision":original["revision"]})).is_err());
        }
        assert_eq!(
            o.execute(&json!({"action":"read_config","name":"configuration-set.toml"}))
                .unwrap()["revision"],
            original["revision"]
        );
    }
    let next = o.execute(&json!({"action":"prepare_config","name":"configuration-set.toml","content":original["content"],"edits":[{"path":["ports",0,"synchronization","first_byte_gap_ms"],"value":80}]})).unwrap();
    let save = json!({"action":"write_config","name":"configuration-set.toml","content":next["content"],"expected_revision":original["revision"]});
    assert_eq!(o.execute(&save).unwrap()["restart_required"], true);
    assert_eq!(
        config::load(&path).unwrap().config.ports[0]
            .synchronization
            .as_ref()
            .unwrap()
            .first_byte_gap_ms,
        80
    );
    assert!(
        o.execute(&save).is_err(),
        "stale revision must not overwrite saved configuration"
    );
}

#[test]
fn diagnostics_capability_is_declared_only_with_runtime_store_and_requests_are_read_only() {
    let (t, old) = setup();
    assert!(!old.published_capabilities()["features"]
        .as_array()
        .unwrap()
        .iter()
        .any(|v| v == "communication_diagnostics"));
    let loaded = config::load(&t.path().join("config.toml")).unwrap();
    let store = std::sync::Arc::new(rcd_communicate::points::PointStore::new(
        &loaded.config,
        &loaded.points,
    ));
    let enabled = old.with_diagnostics(loaded.config.clone(), store);
    let before = std::fs::read(t.path().join("config.toml")).unwrap();
    assert!(enabled.published_capabilities()["features"]
        .as_array()
        .unwrap()
        .iter()
        .any(|v| v == "communication_diagnostics"));
    assert_eq!(
        enabled
            .execute(&json!({"action":"communication_status"}))
            .unwrap()["ports"][0]["enabled"],
        false
    );
    assert_eq!(
        enabled
            .execute(&json!({"action":"communication_points","port_id":"sync","direction":"rx"}))
            .unwrap()["total"],
        26
    );
    for request in [
        json!({"action":"communication_frames","port_id":"sync","limit":10000}),
        json!({"action":"communication_frames","port_id":"sync","direction":"other"}),
        json!({"action":"communication_points","port_id":"missing"}),
        json!({"action":"communication_points","port_id":"sync","offset":-1}),
        json!({"action":"communication_frames","port_id":"sync","generation":"old-boot"}),
    ] {
        assert!(enabled.execute(&request).is_err(), "accepted {request}");
    }
    assert_eq!(
        enabled
            .execute(&json!({"action":"communication_points","port_id":"sync","generation":"old-boot"}))
            .unwrap_err()
            .code,
        "conflict"
    );
    assert_eq!(
        enabled
            .execute(&json!({"action":"communication_frames","port_id":"sync","generation":"old-boot"}))
            .unwrap_err()
            .code,
        "conflict"
    );
    assert_eq!(std::fs::read(t.path().join("config.toml")).unwrap(), before);
}
#[test]
fn role_preparation_regenerates_points_preserves_paths_and_does_not_save() {
    let (_t, o) = setup();
    let original = o
        .execute(&json!({"action":"read_config","name":"configuration-set.toml"}))
        .unwrap();
    let next=o.execute(&json!({"action":"prepare_config","name":"configuration-set.toml","content":original["content"],"edits":[{"path":["communication_role"],"value":"unit9"},{"path":["ports",0,"baud_rate"],"value":28800}]})).unwrap();
    let set: Value = serde_json::to_value(
        toml::from_str::<toml::Value>(next["content"].as_str().unwrap()).unwrap(),
    )
    .unwrap();
    let c = config::parse(
        set["config_toml"].as_str().unwrap(),
        set["points_csv"].as_str().unwrap(),
    )
    .unwrap();
    assert_eq!(c.points.len(), 75);
    assert_eq!(c.config.ports[0].baud_rate, 28800);
    assert!(c.config.ports[0].enabled);
    assert!(c.config.ports[0].tasks[0].enabled);
    assert!(
        c.config.ports[0]
            .synchronization
            .as_ref()
            .unwrap()
            .transmit_enabled
    );
    assert_eq!(c.config.instance_id, "unit1-receiver");
    assert_eq!(c.config.points_file.to_str().unwrap(), "unit1-receiver.csv");
    assert_eq!(
        o.execute(&json!({"action":"read_config","name":"configuration-set.toml"}))
            .unwrap()["revision"],
        original["revision"]
    );
    let valid=o.execute(&json!({"action":"validate_config","name":"configuration-set.toml","content":next["content"]})).unwrap();
    assert_eq!(valid["valid"], true);
    let saved=o.execute(&json!({"action":"write_config","name":"configuration-set.toml","content":next["content"],"expected_revision":original["revision"]})).unwrap();
    assert_eq!(saved["restart_required"], true);
    assert!(o.execute(&json!({"action":"write_config","name":"configuration-set.toml","content":next["content"],"expected_revision":original["revision"]})).is_err());
}
#[test]
fn role_defaults_only_apply_on_a_real_switch_and_allow_an_explicit_stop() {
    let (_temp, ops) = setup();
    let name = "configuration-set.toml";
    let original = ops.execute(&json!({"action":"read_config","name":name})).unwrap();
    let prepare = |content: &Value, edits: Value| {
        ops.execute(&json!({"action":"prepare_config","name":name,"content":content,"edits":edits})).unwrap()
    };
    let role = |value| json!({"path":["communication_role"],"value":value});
    let switches = |document: &Value| {
        let set: toml::Value = toml::from_str(document["content"].as_str().unwrap()).unwrap();
        let cfg: config::Config = toml::from_str(set["config_toml"].as_str().unwrap()).unwrap();
        let port = &cfg.ports[0];
        (port.enabled, port.tasks[0].enabled, port.synchronization.as_ref().unwrap().transmit_enabled)
    };
    let same = prepare(&original["content"], json!([role("unit1")]));
    assert_eq!(switches(&same), (false, false, false));
    let other = prepare(&same["content"], json!([
        {"path":["ports",0,"synchronization","transmit_enabled"],"value":false}, role("unit9")
    ]));
    assert_eq!(switches(&other), (true, true, false));
    let back = prepare(&other["content"], json!([role("unit1")]));
    assert_eq!(switches(&back), (true, true, true));
}

#[test]
fn configuration_guard_blocks_restart_after_external_change() {
    let (_t, o) = setup();
    let current = o
        .execute(&json!({"action":"read_config","name":"configuration-set.toml"}))
        .unwrap();
    let identity = o
        .execute(&json!({"action":"maintenance_identity"}))
        .unwrap();
    let mut request = json!({"schema_version":1,"action":"enter_maintenance","expected_gateway_instance_id":identity["gateway_instance_id"],"expected_boot_id":identity["boot_id"],"deployment_id":"restart-test","fencing_token":"1"});
    o.execute(&request).unwrap();
    request["action"] = json!("validate_maintenance_configs");
    request["fencing_token"] = json!("1");
    request["expected_config_revisions"] = json!({"configuration-set.toml":current["revision"]});
    o.execute(&request).unwrap();
    request["expected_config_revisions"] = json!({"configuration-set.toml":"0000000000000000000000000000000000000000000000000000000000000000"});
    assert!(o.execute(&request).is_err());
    assert!(o.execute(&json!({"action":"write_config","name":"configuration-set.toml","content":current["content"],"expected_revision":current["revision"]})).is_err());
}

#[test]
fn unconfirmed_role_and_invalid_serial_parameters_never_save() {
    let (_t, o) = setup();
    let original = o
        .execute(&json!({"action":"read_config","name":"configuration-set.toml"}))
        .unwrap();
    let form=o.execute(&json!({"action":"prepare_config","name":"configuration-set.toml","content":original["content"]})).unwrap();
    assert_eq!(
        form["fields"][0]["options"],
        json!(["unit1", "unit9", "unit2"])
    );
    assert_eq!(form["fields"][0]["disabled_options"], json!(["unit2"]));
    assert!(o.execute(&json!({"action":"prepare_config","name":"configuration-set.toml","content":original["content"],"edits":[{"path":["communication_role"],"value":"unit2"}]})).is_err());
    let candidate=o.execute(&json!({"action":"prepare_config","name":"configuration-set.toml","content":original["content"],"edits":[{"path":["ports",0,"baud_rate"],"value":0}]})).unwrap();
    assert_eq!(o.execute(&json!({"action":"validate_config","name":"configuration-set.toml","content":candidate["content"]})).unwrap()["valid"],false);
    assert!(o.execute(&json!({"action":"write_config","name":"configuration-set.toml","content":candidate["content"],"expected_revision":original["revision"]})).is_err());
    assert_eq!(
        o.execute(&json!({"action":"read_config","name":"configuration-set.toml"}))
            .unwrap()["revision"],
        original["revision"]
    );
    let unit9=o.execute(&json!({"action":"prepare_config","name":"configuration-set.toml","content":original["content"],"edits":[{"path":["communication_role"],"value":"unit9"}]})).unwrap();
    let unit1=o.execute(&json!({"action":"prepare_config","name":"configuration-set.toml","content":unit9["content"],"edits":[{"path":["communication_role"],"value":"unit1"}]})).unwrap();
    let set: toml::Value = toml::from_str(unit1["content"].as_str().unwrap()).unwrap();
    assert_eq!(
        config::parse(
            set["config_toml"].as_str().unwrap(),
            set["points_csv"].as_str().unwrap()
        )
        .unwrap()
        .points
        .len(),
        26
    );
}

#[test]
fn fixed_opc_binding_is_readonly_and_cannot_be_changed_by_raw_save_or_restart() {
    for (field, replacement) in [
        ("port", toml::Value::Integer(15842)),
        ("bind_ip", toml::Value::String("192.0.2.1".into())),
        ("advertised_host", toml::Value::String("other-host".into())),
        ("allow_anonymous_none", toml::Value::Boolean(false)),
        ("allow_anonymous_secure", toml::Value::Boolean(false)),
        ("trust_client_certificates", toml::Value::Boolean(false)),
    ] {
        let (temp, ops) = setup();
        let original = ops
            .execute(&json!({"action":"read_config","name":"config.toml"}))
            .unwrap();
        let form = ops.execute(&json!({"action":"prepare_config","name":"config.toml","content":original["content"]})).unwrap();
        let fields = form["fields"].as_array().unwrap();
        assert!(fields
            .iter()
            .filter(|f| f["key"].as_str().unwrap().starts_with("opc."))
            .all(|f| f["readonly"] == true));
        assert!(ops.execute(&json!({"action":"prepare_config","name":"config.toml","content":original["content"],"edits":[{"path":["opc",field],"value":serde_json::to_value(&replacement).unwrap()}]})).is_err());
        let mut candidate: toml::Value =
            toml::from_str(original["content"].as_str().unwrap()).unwrap();
        candidate["opc"][field] = replacement;
        let text = toml::to_string(&candidate).unwrap();
        assert_eq!(
            ops.execute(&json!({"action":"validate_config","name":"config.toml","content":text}))
                .unwrap()["valid"],
            false,
            "{field}"
        );
        assert!(ops.execute(&json!({"action":"write_config","name":"config.toml","content":text,"expected_revision":original["revision"]})).is_err());
        assert_eq!(
            std::fs::read_to_string(temp.path().join("config.toml")).unwrap(),
            original["content"].as_str().unwrap()
        );
        // Host edits bypass the Web form; the maintenance precondition must still
        // reject an incompatible binding even when its exact new hash is supplied.
        std::fs::write(temp.path().join("config.toml"), &text).unwrap();
        let current = ops
            .execute(&json!({"action":"read_config","name":"config.toml"}))
            .unwrap();
        let identity = ops
            .execute(&json!({"action":"maintenance_identity"}))
            .unwrap();
        let mut req = json!({"schema_version":1,"action":"enter_maintenance","expected_gateway_instance_id":identity["gateway_instance_id"],"expected_boot_id":identity["boot_id"],"deployment_id":"binding-test","fencing_token":"1"});
        ops.execute(&req).unwrap();
        req["action"] = json!("validate_maintenance_configs");
        req["expected_config_revisions"] = json!({"config.toml":current["revision"]});
        assert!(
            ops.execute(&req).is_err(),
            "{field} restart should fail before stop"
        );
    }
}

#[test]
fn pending_configuration_intent_blocks_guard_even_when_old_hash_still_matches() {
    let (temp, ops) = setup();
    let original = ops
        .execute(&json!({"action":"read_config","name":"configuration-set.toml"}))
        .unwrap();
    let before: toml::Value = toml::from_str(original["content"].as_str().unwrap()).unwrap();
    let mut after = before.clone();
    after["config_toml"] = toml::Value::String(
        before["config_toml"]
            .as_str()
            .unwrap()
            .replace("baud_rate = 28800", "baud_rate = 57600"),
    );
    let identity = ops
        .execute(&json!({"action":"maintenance_identity"}))
        .unwrap();
    // This is the durable boundary after an admitted concurrent save wrote its
    // intent but failed before replacing either physical file.
    std::fs::write(
        temp.path().join(".rcd-config-set.pending.json"),
        serde_json::to_vec(&json!({"version":1,"before":before,"after":after})).unwrap(),
    )
    .unwrap();
    let mut req = json!({"schema_version":1,"action":"enter_maintenance","expected_gateway_instance_id":identity["gateway_instance_id"],"expected_boot_id":identity["boot_id"],"deployment_id":"pending-test","fencing_token":"1"});
    ops.execute(&req).unwrap();
    req["action"] = json!("validate_maintenance_configs");
    req["expected_config_revisions"] = json!({"configuration-set.toml":original["revision"]});
    let error = ops.execute(&req).unwrap_err();
    assert_eq!(error.code, "conflict");
    assert!(error.message.contains("尚未完成"));
    assert!(std::fs::read_to_string(temp.path().join("config.toml"))
        .unwrap()
        .contains("baud_rate = 28800"));
    assert!(temp.path().join(".rcd-config-set.pending.json").exists());
}
