package rcd

import "testing"

func TestReleaseOrderFollowsStableHostAliases(t *testing.T) {
	targets := []ReleaseTarget{
		{DeviceID: "z", HostAlias: "other", Address: "192.168.10.46"},
		{DeviceID: "b", HostAlias: "rcd46", Address: "192.168.10.31"},
		{DeviceID: "c", HostAlias: "rcd58", Address: "192.168.10.30"},
		{DeviceID: "a", HostAlias: "rcd30", Address: "192.168.10.58"},
		{DeviceID: "d", HostAlias: "new", Address: "192.168.10.10"},
	}
	sortReleaseTargets(targets)
	for i, want := range []string{"a", "c", "b", "d", "z"} {
		if targets[i].DeviceID != want {
			t.Fatalf("position %d expected %s, got %+v", i, want, targets[i])
		}
	}
}
