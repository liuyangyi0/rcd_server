use rcd_communicate::maintenance::Gate;
use serde_json::{json, Value};
fn request(gate: &Gate, id: &str, token: &str) -> Value {
    json!({
        "schema_version": 1,
        "expected_gateway_instance_id": gate.identity()["gateway_instance_id"],
        "expected_boot_id": gate.identity()["boot_id"],
        "deployment_id": id,
        "fencing_token": token
    })
}
#[test]
fn maintenance_drains_writes_persists_and_fences_old_boots() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("maintenance.json");
    let gate = Gate::open(path.clone(), "communication-test").unwrap();
    let input = gate.admit(false).unwrap();
    let port = gate.admit(true).unwrap();
    assert_eq!(
        gate.change(&request(&gate, "restart-a", "0"), true)
            .unwrap_err()
            .code,
        "invalid_request"
    );
    let enter = request(&gate, "restart-a", "1");
    let snapshot = gate.change(&enter, true).unwrap();
    assert_eq!(snapshot["drained"], false);
    assert!(gate.admit(false).is_err());
    assert_eq!(gate.change(&enter, false).unwrap_err().code, "busy");
    drop(input);
    drop(port);
    assert_eq!(gate.snapshot()["drained"], true);
    let release = request(&gate, "restart-a", "1");
    gate.check_owner(&release).unwrap();
    let restarted = Gate::open(path, "communication-test").unwrap();
    assert_ne!(restarted.identity()["boot_id"], gate.identity()["boot_id"]);
    assert_eq!(restarted.change(&release, false).unwrap_err().code, "conflict");
    restarted
        .change(&request(&restarted, "restart-a", "1"), false)
        .unwrap();
    assert!(restarted.admit(false).is_ok());
    let next = restarted
        .change(&request(&restarted, "restart-b", "2"), true)
        .unwrap();
    assert_eq!(next["fencing_token"], "2");
    assert_eq!(
        restarted
            .change(&request(&restarted, "restart-a", "1"), false)
            .unwrap_err()
            .code,
        "conflict"
    );
}
#[test]
fn maintenance_storage_failure_records_owner_blocks_io_and_allows_same_owner_recovery() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("maintenance.json");
    let gate = Gate::open(path.clone(), "communication-test").unwrap();
    std::fs::remove_file(&path).unwrap();
    std::fs::create_dir(&path).unwrap();
    let enter = request(&gate, "restart-a", "1");
    let err = gate.change(&enter, true).unwrap_err();
    assert_eq!(err.code, "persistence_failed");
    let snap = gate.snapshot();
    assert_eq!(snap["active"], true);
    assert_eq!(snap["durable"], false);
    assert_eq!(snap["admission_blocked"], true);
    assert_eq!(snap["drained"], false);
    assert!(gate.admit(true).is_err());
    // Different owner cannot take over; same owner cannot leave while unconfirmed.
    assert_eq!(
        gate.change(&request(&gate, "restart-b", "1"), true)
            .unwrap_err()
            .code,
        "conflict"
    );
    assert_eq!(gate.change(&enter, false).unwrap_err().code, "persistence_failed");
    assert!(Gate::open(path.clone(), "communication-test").is_err());

    // Once storage recovers, the same owner can re-enter to persist cleanly.
    std::fs::remove_dir(&path).unwrap();
    let recovered = gate.change(&enter, true).unwrap();
    assert_eq!(recovered["active"], true);
    assert_eq!(recovered["durable"], true);
    assert_eq!(recovered["drained"], true);
    assert_eq!(recovered["error"], "");
    gate.change(&enter, false).unwrap();
    assert!(gate.admit(true).is_ok());
}

#[test]
fn maintenance_enforces_schema_version_id_length_and_canonical_token() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("maintenance.json");
    let gate = Gate::open(path, "communication-test").unwrap();

    for bad_version in [json!(2), json!(-1), json!("1")] {
        let mut bad_schema = request(&gate, "restart-a", "1");
        bad_schema["schema_version"] = bad_version;
        assert_eq!(
            gate.change(&bad_schema, true).unwrap_err().code,
            "invalid_request"
        );
    }

    let too_long = "a".repeat(129);
    assert_eq!(
        gate.change(&request(&gate, &too_long, "1"), true)
            .unwrap_err()
            .code,
        "invalid_request"
    );
    for bad_token in ["0", "01", "+1", "abc"] {
        assert_eq!(
            gate.change(&request(&gate, "restart-a", bad_token), true)
                .unwrap_err()
                .code,
            "invalid_request"
        );
    }

    // Older callers omitting schema_version or passing 0 default to schema_version 1.
    let mut missing_schema = request(&gate, "restart-a", "1");
    missing_schema.as_object_mut().unwrap().remove("schema_version");
    assert!(gate.change(&missing_schema, true).is_ok());

    let mut zero_schema = request(&gate, "restart-a", "1");
    zero_schema["schema_version"] = json!(0);
    assert!(gate.check_owner(&zero_schema).is_ok());
    assert!(gate.change(&zero_schema, false).is_ok());

    let max_len = "a".repeat(128);
    assert!(gate.change(&request(&gate, &max_len, "2"), true).is_ok());
}

#[test]
fn maintenance_accepts_legacy_on_disk_deployment_ids_up_to_256_bytes() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("maintenance.json");
    let legacy_id = "d".repeat(200);
    std::fs::write(
        &path,
        serde_json::to_vec(&json!({
            "schema_version": 1,
            "gateway_instance_id": "communication-test",
            "fencing_token": 1,
            "deployment_id": legacy_id,
            "active": true
        }))
        .unwrap(),
    )
    .unwrap();

    let gate = Gate::open(path.clone(), "communication-test").unwrap();
    assert_eq!(gate.snapshot()["deployment_id"], legacy_id);
    assert_eq!(gate.snapshot()["active"], true);

    // Existing legacy owner can check_owner, idempotently re-enter, and cleanly leave.
    let legacy_req = request(&gate, &legacy_id, "1");
    gate.check_owner(&legacy_req).unwrap();
    gate.change(&legacy_req, true).unwrap();
    gate.change(&legacy_req, false).unwrap();
    assert_eq!(gate.snapshot()["active"], false);

    // A brand-new fence still enforces the 128-byte limit.
    let new_too_long = "e".repeat(129);
    assert_eq!(
        gate.change(&request(&gate, &new_too_long, "2"), true)
            .unwrap_err()
            .code,
        "invalid_request"
    );

    // On-disk deployment_id > 256 bytes is still rejected.
    let over_256 = "f".repeat(257);
    std::fs::write(
        &path,
        serde_json::to_vec(&json!({
            "schema_version": 1,
            "gateway_instance_id": "communication-test",
            "fencing_token": 2,
            "deployment_id": over_256,
            "active": false
        }))
        .unwrap(),
    )
    .unwrap();
    assert!(Gate::open(path, "communication-test").is_err());
}
