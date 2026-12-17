package localnet

import "testing"

func TestBindingsUseIdentityAndRejectRemoteTargets(t *testing.T) {
	b := Bindings{SchemaVersion: 1, Sources: map[string]string{"rcd-58": "opc.tcp://127.0.0.1:4841"}, Agents: map[string]string{"rcd92-58": "http://127.0.0.1:8090"}}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"opc.tcp://192.168.10.58:4841", "opc.tcp://127.0.0.1:0", "opc.tcp://127.0.0.1:65536", "opc.tcp://localhost:4841", "opc.tcp://127.0.0.1:4841?"} {
		b.Sources["rcd-58"] = endpoint
		if b.Validate() == nil {
			t.Errorf("accepted %s", endpoint)
		}
	}
}
