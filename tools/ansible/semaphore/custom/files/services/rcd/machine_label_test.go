package rcd

import "testing"

func TestDisplayNameOnlyRequiresUnchangedIdentityAndTransport(t *testing.T) {
	d := Device{DeviceBinding: DeviceBinding{AgentInstanceID: "agent", GatewayInstanceID: "gateway", ManagerInstanceID: "manager", OPCEndpoint: "opc.tcp://192.0.2.1:4841", AgentURL: "http://192.0.2.1:8090"}}
	m := MachineBinding{Name: "新名称", AgentInstanceID: d.AgentInstanceID, GatewayInstanceID: d.GatewayInstanceID, ManagerInstanceID: d.ManagerInstanceID, OPCEndpoint: d.OPCEndpoint, AgentURL: d.AgentURL}
	if !m.DisplayNameOnly(d) {
		t.Fatal("label edit requires online probe")
	}
	m.AgentURL = "http://192.0.2.2:8090"
	if m.DisplayNameOnly(d) {
		t.Fatal("address edit bypasses identity verification")
	}
	m.AgentURL = d.AgentURL
	m.GatewayInstanceID = "other"
	if m.DisplayNameOnly(d) {
		t.Fatal("identity edit bypasses verification")
	}
}
