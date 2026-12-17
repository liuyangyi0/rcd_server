package processagent

import "testing"

func TestMaintenanceLoopbackPreservesDurableEndpoint(t *testing.T) {
	c := Config{MaintenanceEndpoint: "opc.tcp://192.0.2.123:4842", ReadyAddress: "192.0.2.123:4842", MaintenanceLoopback: true}
	if c.maintenanceDialEndpoint() != "opc.tcp://127.0.0.1:4842" || c.readinessDialAddress() != "127.0.0.1:4842" {
		t.Fatal("local transport not used")
	}
	if c.MaintenanceEndpoint != "opc.tcp://192.0.2.123:4842" {
		t.Fatal("durable identity changed")
	}
	c.MaintenanceLoopback = false
	if c.maintenanceDialEndpoint() != c.MaintenanceEndpoint {
		t.Fatal("implicit remote override")
	}
}
