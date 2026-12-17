use rcd_communicate::maintenance::Gate;
use serde_json::{json, Value};
fn request(gate: &Gate, id: &str, token: &str) -> Value {
    json!({"expected_gateway_instance_id":gate.identity()["gateway_instance_id"],"expected_boot_id":gate.identity()["boot_id"],"deployment_id":id,"fencing_token":token})
}
#[test]
fn maintenance_drains_writes_persists_and_fences_old_boots() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("maintenance.json");
    let gate = Gate::open(path.clone(), "communication-test").unwrap();
    let input = gate.admit(false).unwrap();
    let port = gate.admit(true).unwrap();
    assert!(gate
        .change(&request(&gate, "restart-a", "0"), true)
        .is_err());
    let enter = request(&gate, "restart-a", "1");
    let snapshot = gate.change(&enter, true).unwrap();
    assert_eq!(snapshot["drained"], false);
    assert!(gate.admit(false).is_err());
    drop(input);
    drop(port);
    assert_eq!(gate.snapshot()["drained"], true);
    let release = request(&gate, "restart-a", "1");
    gate.check_owner(&release).unwrap();
    let restarted = Gate::open(path, "communication-test").unwrap();
    assert_ne!(restarted.identity()["boot_id"], gate.identity()["boot_id"]);
    assert!(restarted.change(&release, false).is_err());
    restarted
        .change(&request(&restarted, "restart-a", "1"), false)
        .unwrap();
    assert!(restarted.admit(false).is_ok());
    let next = restarted
        .change(&request(&restarted, "restart-b", "2"), true)
        .unwrap();
    assert_eq!(next["fencing_token"], "2");
    assert!(restarted
        .change(&request(&restarted, "restart-a", "1"), false)
        .is_err());
}
#[test]
fn maintenance_storage_failure_does_not_allow_new_io() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("maintenance.json");
    let gate = Gate::open(path.clone(), "communication-test").unwrap();
    std::fs::remove_file(&path).unwrap();
    std::fs::create_dir(&path).unwrap();
    assert!(gate
        .change(&request(&gate, "restart-a", "1"), true)
        .is_err());
    assert_eq!(gate.snapshot()["durable"], false);
    assert!(gate.admit(true).is_err());
    assert!(Gate::open(path, "communication-test").is_err());
}
