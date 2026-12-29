package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestConfigurationGuardIncludesCommunicationFilesAndRejectsPaths(t *testing.T) {
	for _, name := range []string{"config.toml", "points.csv", "configuration-set.toml", "rcd_01.csv"} {
		raw, _ := json.Marshal(map[string]string{name: strings.Repeat("a", 64)})
		if _, err := ParseConfigurationGuard(string(raw)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"../points.csv", "C:/points.csv", "/tmp/config.toml", "other.toml"} {
		raw, _ := json.Marshal(map[string]string{name: strings.Repeat("a", 64)})
		if _, err := ParseConfigurationGuard(string(raw)); err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
}

func TestProcessBindingValidatesFixedAgentIdentity(t *testing.T) {
	for _, binding := range []ProcessBinding{
		{}, {AgentURL: "http://127.0.0.1:8086", InstanceID: "lower-a"}, {AgentURL: "https://agent.local/", InstanceID: "instance:1"},
	} {
		if err := binding.Validate(); err != nil {
			t.Fatalf("%+v: %v", binding, err)
		}
	}
	for _, binding := range []ProcessBinding{
		{AgentURL: "http://agent"}, {InstanceID: "only-id"}, {AgentURL: "file:///tmp/rcd", InstanceID: "x"},
		{AgentURL: "http://user:password@agent", InstanceID: "x"}, {AgentURL: "http://agent/path", InstanceID: "x"},
		{AgentURL: "http://agent?target=other", InstanceID: "x"}, {AgentURL: "http://agent#fragment", InstanceID: "x"},
		{AgentURL: "http://agent", InstanceID: "bad id"},
	} {
		if binding.Validate() == nil {
			t.Fatalf("accepted %+v", binding)
		}
	}
}

func TestProcessActionRequiresExactStableTokens(t *testing.T) {
	valid := ProcessActionRequest{RequestID: "req-1", InstanceID: "lower-a", Action: "restart", ExpectedRevision: "epoch:3"}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*ProcessActionRequest){
		func(r *ProcessActionRequest) { r.RequestID = "" }, func(r *ProcessActionRequest) { r.RequestID = ".." },
		func(r *ProcessActionRequest) { r.RequestID = "../late" }, func(r *ProcessActionRequest) { r.InstanceID = "" },
		func(r *ProcessActionRequest) { r.Action = "reboot" }, func(r *ProcessActionRequest) { r.ExpectedRevision = "*" },
		func(r *ProcessActionRequest) { r.ExpectedRevision = strings.Repeat("x", 129) },
	} {
		candidate := valid
		mutate(&candidate)
		if candidate.Validate() == nil {
			t.Fatalf("accepted %+v", candidate)
		}
	}
}

func TestProcessOperationOnlyConfirmedTargetStateIsSuccess(t *testing.T) {
	now := time.Now().UTC()
	request := ProcessActionRequest{RequestID: "req", InstanceID: "lower", Action: "restart", ExpectedRevision: "1"}
	valid := ProcessOperation{RequestID: "req", InstanceID: "lower", Action: "restart", State: "succeeded", CreatedAt: now, UpdatedAt: now,
		Snapshot: &ProcessSnapshot{InstanceID: "lower", Revision: "2", State: "running", DesiredState: "running", PID: 99}}
	if err := valid.Validate(request); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*ProcessOperation){
		func(o *ProcessOperation) { o.InstanceID = "other" }, func(o *ProcessOperation) { o.RequestID = "other" },
		func(o *ProcessOperation) { o.Action = "start" }, func(o *ProcessOperation) { o.State = "done" },
		func(o *ProcessOperation) { o.Snapshot = nil }, func(o *ProcessOperation) { o.Snapshot.State = "starting" },
		func(o *ProcessOperation) { o.Snapshot.DesiredState = "stopped" }, func(o *ProcessOperation) { o.Snapshot.PID = 0 },
		func(o *ProcessOperation) { o.Snapshot.SchemaVersion = 99 }, func(o *ProcessOperation) { o.Snapshot.InstanceID = "other" },
		func(o *ProcessOperation) { o.Snapshot.Revision = "" }, func(o *ProcessOperation) { o.UpdatedAt = now.Add(-time.Second) },
		func(o *ProcessOperation) { o.Error = strings.Repeat("x", 16385) },
	} {
		candidate := valid
		snapshot := *valid.Snapshot
		candidate.Snapshot = &snapshot
		mutate(&candidate)
		if candidate.Validate(request) == nil {
			t.Fatalf("accepted %+v", candidate)
		}
	}
	for _, state := range []string{"accepted", "running", "unknown"} {
		candidate := valid
		candidate.State = state
		candidate.Snapshot = nil
		if candidate.Terminal() || candidate.Validate(request) != nil {
			t.Fatalf("pending %s", state)
		}
	}
	valid.State = "failed"
	valid.Snapshot = nil
	valid.Forced = true
	if !valid.Terminal() || valid.Validate(request) != nil {
		t.Fatal("forced failed result must remain inspectable")
	}
	request.Action = "stop"
	valid.Action = "stop"
	valid.State = "succeeded"
	valid.Snapshot = &ProcessSnapshot{InstanceID: "lower", Revision: "3", State: "stopped", DesiredState: "stopped"}
	if err := valid.Validate(request); err != nil {
		t.Fatal(err)
	}
}

func TestSourcePendingCountIncludesQueuedCommands(t *testing.T) {
	groups := []Group{{ID: "line", Name: "Line", DefaultSourceID: "source-a", Revision: 1}}
	sources := []Source{{ID: "source-a", GroupID: "line", Name: "A", Endpoint: "opc.tcp://a:4840", Enabled: true, CatalogState: CatalogReady, Revision: 1}}
	routes, err := NewRouteTable(groups, sources)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := routes.OpenSession("session-1"); err != nil {
		t.Fatal(err)
	}
	first, err := routes.EnqueueWrite("session-1", "line", "COM1", "COM1_Send", "01 06 00 01")
	if err != nil {
		t.Fatal(err)
	}
	if got := routes.SourcePendingCount("source-a"); got != 1 {
		t.Fatalf("SourcePendingCount with 1 queued command = %d, want 1", got)
	}
	second, err := routes.EnqueueWrite("session-1", "line", "COM1", "COM1_Send", "01 06 00 02")
	if err != nil {
		t.Fatal(err)
	}
	if got := routes.SourcePendingCount("source-a"); got != 2 {
		t.Fatalf("SourcePendingCount with 2 queued commands = %d, want 2", got)
	}
	if _, err := routes.ActivateQueued(first.ID); err != nil {
		t.Fatal(err)
	}
	if got := routes.SourcePendingCount("source-a"); got != 2 {
		t.Fatalf("SourcePendingCount with 1 active + 1 queued = %d, want 2", got)
	}
	if _, err := routes.PrepareCommandFinish(first.ID, CommandReceived, StatusGood, "", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := routes.CommitCommandFinishWithQueue(first.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := routes.SourcePendingCount("source-a"); got != 1 {
		t.Fatalf("SourcePendingCount with 1 remaining queued command = %d, want 1", got)
	}
	if _, err := routes.ActivateQueued(second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := routes.FinishCommand(second.ID, CommandReceived, StatusGood, ""); err != nil {
		t.Fatal(err)
	}
	if got := routes.SourcePendingCount("source-a"); got != 0 {
		t.Fatalf("SourcePendingCount after all finished = %d, want 0", got)
	}
}

func TestSweepAndExpiredPendingExemptSynchronizationInputs(t *testing.T) {
	now := time.Date(2026, time.September, 1, 10, 0, 0, 0, time.UTC)
	groups := []Group{{ID: "line", Name: "Line", DefaultSourceID: "source-a", Revision: 1}}
	sources := []Source{{ID: "source-a", GroupID: "line", Name: "A", Endpoint: "opc.tcp://a:4840", Enabled: true, CatalogState: CatalogReady, Revision: 1}}
	routes, err := NewRouteTable(groups, sources)
	if err != nil {
		t.Fatal(err)
	}
	routes.clock = func() time.Time { return now }
	if _, err := routes.OpenSession("session-1"); err != nil {
		t.Fatal(err)
	}
	syncCmd, err := routes.BeginCommandWithDetails("session-1", "line", "sync-input:DATA.Buildings.11UBE.Fire", CommandKindSynchronizationInput, "DATA.Buildings.11UBE.Fire", "")
	if err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Minute)
	if expired := routes.ExpiredPending(later, 5*time.Second); len(expired) != 0 {
		t.Fatalf("ExpiredPending unexpectedly included synchronization input: %+v", expired)
	}
	if swept := routes.SweepExpired(later, 5*time.Second); len(swept) != 0 {
		t.Fatalf("SweepExpired unexpectedly expired synchronization input: %+v", swept)
	}
	if routes.PendingCount("line") != 1 || routes.SourcePendingCount("source-a") != 1 {
		t.Fatalf("synchronization input lock released prematurely: group=%d source=%d", routes.PendingCount("line"), routes.SourcePendingCount("source-a"))
	}
	if _, err := routes.CommitCommandFinish(syncCmd.ID); err != nil {
		t.Fatal(err)
	}
	if routes.PendingCount("line") != 0 || routes.SourcePendingCount("source-a") != 0 {
		t.Fatalf("synchronization input lock leaked after finish")
	}
}
