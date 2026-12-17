package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"rcd_manager/internal/domain"
)

func openTestRepository(t *testing.T) *Repository {
	t.Helper()
	repository, err := Open(context.Background(), "file:"+t.Name()+"?mode=memory&cache=shared", PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	return repository
}

func TestRepositoryCRUDAndOptimisticRevision(t *testing.T) {
	ctx := context.Background()
	r := openTestRepository(t)
	group, err := r.CreateGroup(ctx, domain.Group{ID: "g", Name: "Group"})
	if err != nil {
		t.Fatal(err)
	}
	if group.Revision != 1 {
		t.Fatalf("group revision = %d", group.Revision)
	}
	source, err := r.CreateSource(ctx, domain.Source{
		ID: "s", GroupID: "g", Name: "Source", Endpoint: "opc.tcp://127.0.0.1:4840",
		SecurityPolicy: "None", SecurityMode: "None", Enabled: true,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if !source.HasPassword {
		t.Fatal("password presence was not recorded")
	}
	username, password, err := r.SourceCredential(ctx, "s")
	if err != nil || username != "" || password != "secret" {
		t.Fatalf("credential = %q/%q, %v", username, password, err)
	}
	source.Name = "Updated"
	updated, err := r.UpdateSource(ctx, source, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 || updated.Name != "Updated" {
		t.Fatalf("updated = %#v", updated)
	}
	_, err = r.UpdateSource(ctx, source, nil, 1)
	if !errors.Is(err, domain.ErrRevisionConflict) {
		t.Fatalf("error = %v, want revision conflict", err)
	}
}

func TestRepositoryConfiguresEverySQLiteConnection(t *testing.T) {
	ctx := context.Background()
	r, err := Open(ctx, filepath.Join(t.TempDir(), "manager.db"), PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for range 4 {
		connection, err := r.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		var foreignKeys int
		var journalMode string
		if err := connection.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
			t.Fatal(err)
		}
		if err := connection.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
			t.Fatal(err)
		}
		if foreignKeys != 1 || journalMode != "wal" {
			t.Fatalf("foreign_keys=%d journal_mode=%q", foreignKeys, journalMode)
		}
	}
}

func TestCreateSourceRejectsMissingGroupAsInvalid(t *testing.T) {
	r := openTestRepository(t)
	_, err := r.CreateSource(context.Background(), domain.Source{ID: "s", GroupID: "missing", Name: "Source", Endpoint: "opc.tcp://x"}, "")
	if !errors.Is(err, domain.ErrInvalid) || errors.Is(err, domain.ErrAlreadyExists) {
		t.Fatalf("error = %v, want invalid missing group", err)
	}
}

func TestRepositoryCatalogAndAuditRoundTrip(t *testing.T) {
	ctx := context.Background()
	r := openTestRepository(t)
	_, _ = r.CreateGroup(ctx, domain.Group{ID: "g", Name: "Group"})
	_, _ = r.CreateSource(ctx, domain.Source{ID: "s", GroupID: "g", Name: "Source", Endpoint: "opc.tcp://x", Enabled: true}, "")
	discovered := time.Now().UTC().Truncate(time.Microsecond)
	catalog := domain.SourceCatalog{SourceID: "s", GroupID: "g", State: domain.CatalogReady, DiscoveredAt: discovered,
		Nodes: []domain.CatalogNode{{Key: domain.NodeKey{NamespaceURI: "urn:SerialServer", Identifier: "KKS"}, BrowseName: "KKS", Class: domain.NodeClassVariable, DataType: domain.DataTypeUInt32, ValueRank: -1}}}
	if err := r.ReplaceSourceCatalog(ctx, catalog); err != nil {
		t.Fatal(err)
	}
	loaded, err := r.LoadSourceCatalog(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Nodes) != 1 || loaded.Nodes[0].Key.Identifier != "KKS" || loaded.State != domain.CatalogReady {
		t.Fatalf("loaded catalog = %#v", loaded)
	}
	if err := r.UpdateSourceCatalogState(ctx, "s", domain.CatalogCached); err != nil {
		t.Fatalf("UpdateSourceCatalogState() error = %v", err)
	}
	reloaded, err := r.LoadSourceCatalog(ctx, "s")
	if err != nil || reloaded.State != domain.CatalogCached || len(reloaded.Nodes) != 1 {
		t.Fatalf("reloaded after state update = %#v err=%v", reloaded, err)
	}
	if err := r.UpdateSourceCatalogState(ctx, "s", domain.CatalogReady); err != nil {
		t.Fatalf("restore CatalogReady error = %v", err)
	}

	command := domain.PendingCommand{ID: "c", SessionID: "session", GroupID: "g", SourceID: "s", Port: "COM1", Kind: "write", State: domain.CommandWaiting, StartedAt: discovered}
	if err := r.SaveCommand(ctx, command); err != nil {
		t.Fatal(err)
	}
	command.State = domain.CommandReceived
	command.FinishedAt = discovered.Add(time.Second)
	if err := r.SaveCommand(ctx, command); err != nil {
		t.Fatal(err)
	}
	commands, total, err := r.ListCommands(ctx, 10, 0)
	if err != nil || total != 1 || commands[0].State != domain.CommandReceived {
		t.Fatalf("commands = %#v total=%d err=%v", commands, total, err)
	}
	commands, total, err = r.ListCommandsFiltered(ctx, CommandFilter{GroupID: "other", Limit: 10})
	if err != nil || total != 0 || len(commands) != 0 {
		t.Fatalf("filtered commands = %#v total=%d err=%v", commands, total, err)
	}
	records, total, err := r.ListCatalogRecordsFiltered(ctx, CatalogFilter{GroupID: "g", SourceID: "s", Query: "KK", Limit: 10})
	if err != nil || total != 1 || len(records) != 1 {
		t.Fatalf("filtered catalog = %#v total=%d err=%v", records, total, err)
	}
}

func TestPendingCommandSurvivesReopenAndRestoresGroupLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "manager.db")
	r, err := Open(ctx, path, PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	group, err := r.CreateGroup(ctx, domain.Group{ID: "g", Name: "Group", DefaultSourceID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := r.CreateSource(ctx, domain.Source{
			ID: id, GroupID: "g", Name: id, Endpoint: "opc.tcp://" + id,
			Enabled: true, CatalogState: domain.CatalogReady,
		}, ""); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now().UTC().Add(-time.Second)
	waiting := domain.PendingCommand{
		ID: "persisted", SessionID: "old-session", GroupID: "g", SourceID: "a", Port: "COM1",
		Kind: "Write", State: domain.CommandWaiting, StatusCode: domain.StatusBadWaitingForResponse, StartedAt: started,
	}
	if err := r.SaveCommand(ctx, waiting); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	r, err = Open(ctx, path, PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	sources, err := r.ListSources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pending, total, err := r.ListCommandsFiltered(ctx, CommandFilter{Status: string(domain.CommandWaiting), Limit: 100})
	if err != nil || total != 1 || len(pending) != 1 {
		t.Fatalf("pending=%#v total=%d err=%v", pending, total, err)
	}
	routes, err := domain.NewRouteTable([]domain.Group{group}, sources)
	if err != nil {
		t.Fatal(err)
	}
	if err := routes.RestorePending(pending[0]); err != nil {
		t.Fatal(err)
	}
	session, _ := routes.OpenSession("new-session")
	if _, err := routes.Select("new-session", "g", "b", session.Routes["g"].Revision); !errors.Is(err, domain.ErrGroupPending) {
		t.Fatalf("selection error = %v, want restored pending lock", err)
	}
}

func TestReplaceCatalogRollsBackOnInvalidReplacement(t *testing.T) {
	ctx := context.Background()
	r := openTestRepository(t)
	_, _ = r.CreateGroup(ctx, domain.Group{ID: "g", Name: "Group"})
	_, _ = r.CreateSource(ctx, domain.Source{ID: "s", GroupID: "g", Name: "Source", Endpoint: "opc.tcp://s", Enabled: true}, "")
	oldNode := domain.CatalogNode{Key: domain.NodeKey{NamespaceURI: "urn:SerialServer", Identifier: "OLD"}, BrowseName: "OLD", Class: domain.NodeClassVariable, DataType: domain.DataTypeUInt32, ValueRank: -1}
	if err := r.ReplaceSourceCatalog(ctx, domain.SourceCatalog{SourceID: "s", GroupID: "g", State: domain.CatalogReady, Nodes: []domain.CatalogNode{oldNode}}); err != nil {
		t.Fatal(err)
	}
	duplicate := domain.CatalogNode{Key: domain.NodeKey{NamespaceURI: "urn:SerialServer", Identifier: "DUP"}, BrowseName: "DUP", Class: domain.NodeClassVariable, DataType: domain.DataTypeUInt32, ValueRank: -1}
	err := r.ReplaceSourceCatalog(ctx, domain.SourceCatalog{SourceID: "s", GroupID: "g", State: domain.CatalogConflict, Nodes: []domain.CatalogNode{duplicate, duplicate}})
	if err == nil {
		t.Fatal("invalid replacement unexpectedly succeeded")
	}
	loaded, err := r.LoadSourceCatalog(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.State != domain.CatalogReady || len(loaded.Nodes) != 1 || loaded.Nodes[0].Key.Identifier != "OLD" {
		t.Fatalf("catalog was not rolled back: %#v", loaded)
	}
}

func TestUpdateSourceAndResetCatalogIsAtomic(t *testing.T) {
	ctx := context.Background()
	r := openTestRepository(t)
	_, _ = r.CreateGroup(ctx, domain.Group{ID: "g", Name: "Group"})
	source, _ := r.CreateSource(ctx, domain.Source{ID: "s", GroupID: "g", Name: "Source", Endpoint: "opc.tcp://old", Enabled: true}, "secret")
	node := domain.CatalogNode{Key: domain.NodeKey{NamespaceURI: "urn:SerialServer", Identifier: "KKS"}, BrowseName: "KKS", Class: domain.NodeClassVariable, DataType: domain.DataTypeUInt32, ValueRank: -1}
	if err := r.ReplaceSourceCatalog(ctx, domain.SourceCatalog{SourceID: "s", GroupID: "g", State: domain.CatalogReady, Nodes: []domain.CatalogNode{node}}); err != nil {
		t.Fatal(err)
	}
	source.Endpoint = "opc.tcp://new"
	if _, err := r.UpdateSourceAndResetCatalog(ctx, source, nil, 99); !errors.Is(err, domain.ErrRevisionConflict) {
		t.Fatalf("stale reset error = %v, want revision conflict", err)
	}
	unchanged, err := r.LoadSourceCatalog(ctx, "s")
	if err != nil || len(unchanged.Nodes) != 1 || unchanged.Nodes[0].Key.Identifier != "KKS" {
		t.Fatalf("stale reset changed catalog: %#v err=%v", unchanged, err)
	}
	updated, err := r.UpdateSourceAndResetCatalog(ctx, source, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 || updated.CatalogState != domain.CatalogDiscovering || updated.Endpoint != "opc.tcp://new" {
		t.Fatalf("updated source = %#v", updated)
	}
	catalog, err := r.LoadSourceCatalog(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Nodes) != 0 || catalog.State != domain.CatalogDiscovering {
		t.Fatalf("catalog was not reset: %#v", catalog)
	}
	_, password, err := r.SourceCredential(ctx, "s")
	if err != nil || password != "secret" {
		t.Fatalf("preserved password = %q, err = %v", password, err)
	}
}

func TestOperationalHistoryAlarmLifecycleAndRevision(t *testing.T) {
	ctx := context.Background()
	r := openTestRepository(t)
	now := time.Date(2026, 8, 25, 6, 0, 0, 0, time.UTC)
	r.clock = func() time.Time { return now }

	event, err := r.AppendSourceEvent(ctx, domain.SourceEvent{SourceID: "source-a", Kind: "connection", Previous: "Connected", Current: "Disconnected", Message: "connection lost"})
	if err != nil || event.ID == 0 || !event.OccurredAt.Equal(now) {
		t.Fatalf("event=%#v err=%v", event, err)
	}
	events, total, err := r.ListSourceEvents(ctx, SourceEventFilter{SourceID: "source-a", Query: "lost", Limit: 10})
	if err != nil || total != 1 || len(events) != 1 || events[0].Current != "Disconnected" {
		t.Fatalf("events=%#v total=%d err=%v", events, total, err)
	}

	alarm, changed, err := r.ReconcileAlarm(ctx, "source-a", "source.connection", domain.AlarmSeverityCritical, "connection lost", true)
	if err != nil || !changed || alarm.ID == 0 || alarm.State != domain.AlarmOpen || alarm.Occurrences != 1 || alarm.Revision != 1 {
		t.Fatalf("opened alarm=%#v changed=%v err=%v", alarm, changed, err)
	}
	now = now.Add(time.Minute)
	updated, changed, err := r.ReconcileAlarm(ctx, "source-a", "source.connection", domain.AlarmSeverityCritical, "retry failed", true)
	if err != nil || !changed || updated.ID != alarm.ID || updated.Occurrences != 2 || updated.Revision != 2 || updated.Message != "retry failed" {
		t.Fatalf("updated alarm=%#v changed=%v err=%v", updated, changed, err)
	}

	acknowledged, err := r.AcknowledgeAlarm(ctx, alarm.ID, updated.Revision, "operator-a")
	if err != nil || acknowledged.AcknowledgedBy != "operator-a" || acknowledged.Revision != 3 {
		t.Fatalf("acknowledged=%#v err=%v", acknowledged, err)
	}
	if _, err := r.AcknowledgeAlarm(ctx, alarm.ID, updated.Revision, "stale"); !errors.Is(err, domain.ErrRevisionConflict) {
		t.Fatalf("stale acknowledgement error=%v", err)
	}

	silenced, err := r.SilenceAlarm(ctx, alarm.ID, acknowledged.Revision, now.Add(time.Hour))
	if err != nil || silenced.Revision != 4 || silenced.SilencedUntil.IsZero() {
		t.Fatalf("silenced=%#v err=%v", silenced, err)
	}
	open, unacknowledged, err := r.AlarmCounts(ctx)
	if err != nil || open != 0 || unacknowledged != 0 {
		t.Fatalf("silenced counts open=%d unacknowledged=%d err=%v", open, unacknowledged, err)
	}

	resolved, changed, err := r.ReconcileAlarm(ctx, "source-a", "source.connection", domain.AlarmSeverityCritical, "", false)
	if err != nil || !changed || resolved.State != domain.AlarmResolved || resolved.Revision != 5 || resolved.ResolvedAt.IsZero() {
		t.Fatalf("resolved=%#v changed=%v err=%v", resolved, changed, err)
	}
	reopened, changed, err := r.ReconcileAlarm(ctx, "source-a", "source.connection", domain.AlarmSeverityCritical, "lost again", true)
	if err != nil || !changed || reopened.ID == alarm.ID || reopened.State != domain.AlarmOpen {
		t.Fatalf("reopened=%#v changed=%v err=%v", reopened, changed, err)
	}
	alarms, total, err := r.ListAlarms(ctx, AlarmFilter{SourceID: "source-a", Limit: 10})
	if err != nil || total != 2 || len(alarms) != 2 || alarms[0].ID != reopened.ID {
		t.Fatalf("alarms=%#v total=%d err=%v", alarms, total, err)
	}
}

func TestPruneOperationalHistoryRetainsOpenAndWaitingRecords(t *testing.T) {
	ctx := context.Background()
	r := openTestRepository(t)
	now := time.Date(2026, 8, 25, 8, 0, 0, 0, time.UTC)
	r.clock = func() time.Time { return now }
	old := now.Add(-100 * 24 * time.Hour)
	current := now

	_, _ = r.AppendSourceEvent(ctx, domain.SourceEvent{SourceID: "source-a", Kind: "connection", Current: "Disconnected", OccurredAt: old})
	_, _ = r.AppendAudit(ctx, domain.AuditEntry{Kind: "source.update", Actor: "test", Target: "source-a", Revision: 1, OccurredAt: old})
	if err := r.SaveCommand(ctx, domain.PendingCommand{ID: "waiting", SourceID: "source-a", GroupID: "g", Port: "COM1", Kind: "Write", State: domain.CommandWaiting, StartedAt: old}); err != nil {
		t.Fatal(err)
	}
	now = old
	resolved, _, err := r.ReconcileAlarm(ctx, "source-a", "source.connection", domain.AlarmSeverityCritical, "lost", true)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if _, _, err := r.ReconcileAlarm(ctx, "source-a", "source.connection", domain.AlarmSeverityCritical, "", false); err != nil {
		t.Fatal(err)
	}
	if resolved.ID == 0 {
		t.Fatal("alarm was not created")
	}

	now = current
	if err := r.PruneOperationalHistory(ctx, now.Add(-90*24*time.Hour), 1000); err != nil {
		t.Fatal(err)
	}
	events, total, _ := r.ListSourceEvents(ctx, SourceEventFilter{Limit: 10})
	if total != 0 || len(events) != 0 {
		t.Fatalf("old source events retained: %#v", events)
	}
	audits, total, _ := r.ListAudit(ctx, 10, 0)
	if total != 0 || len(audits) != 0 {
		t.Fatalf("old audits retained: %#v", audits)
	}
	waiting, total, _ := r.ListCommandsFiltered(ctx, CommandFilter{Status: string(domain.CommandWaiting), Limit: 10})
	if total != 1 || len(waiting) != 1 {
		t.Fatalf("waiting commands were pruned: %#v", waiting)
	}
	alarms, total, _ := r.ListAlarms(ctx, AlarmFilter{Limit: 10})
	if total != 0 || len(alarms) != 0 {
		t.Fatalf("old resolved alarms retained: %#v", alarms)
	}
}

func TestPruneOperationalHistoryCapsResolvedAlarmsWhileKeepingAllOpenAlarms(t *testing.T) {
	ctx := context.Background()
	r := openTestRepository(t)
	base := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	now := base
	r.clock = func() time.Time { return now }

	// Create 3 Open alarms (including one older than cutoff) — ALL must survive pruning.
	now = base.Add(-120 * 24 * time.Hour)
	if _, _, err := r.ReconcileAlarm(ctx, "open-old", "source.connection", domain.AlarmSeverityCritical, "old open", true); err != nil {
		t.Fatal(err)
	}
	now = base
	if _, _, err := r.ReconcileAlarm(ctx, "open-1", "source.connection", domain.AlarmSeverityCritical, "open 1", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.ReconcileAlarm(ctx, "open-2", "source.catalog", domain.AlarmSeverityCritical, "open 2", true); err != nil {
		t.Fatal(err)
	}

	// Create 5 recent Resolved alarms within retention window.
	resolvedIDs := make([]int64, 0, 5)
	for i := range 5 {
		now = base.Add(time.Duration(i*2+1) * time.Minute)
		opened, _, err := r.ReconcileAlarm(ctx, "flapping", "source.connection", domain.AlarmSeverityCritical, fmt.Sprintf("flap-%d", i), true)
		if err != nil {
			t.Fatal(err)
		}
		now = base.Add(time.Duration(i*2+2) * time.Minute)
		if _, _, err := r.ReconcileAlarm(ctx, "flapping", "source.connection", domain.AlarmSeverityCritical, "", false); err != nil {
			t.Fatal(err)
		}
		resolvedIDs = append(resolvedIDs, opened.ID)
	}

	if err := r.PruneOperationalHistory(ctx, base.Add(-90*24*time.Hour), 2); err != nil {
		t.Fatalf("PruneOperationalHistory() error = %v", err)
	}

	openAlarms, openTotal, err := r.ListAlarms(ctx, AlarmFilter{State: string(domain.AlarmOpen), Limit: 20})
	if err != nil || openTotal != 3 || len(openAlarms) != 3 {
		t.Fatalf("open alarms after prune = %#v total=%d err=%v, want 3", openAlarms, openTotal, err)
	}
	resolvedAlarms, resolvedTotal, err := r.ListAlarms(ctx, AlarmFilter{State: string(domain.AlarmResolved), Limit: 20})
	if err != nil || resolvedTotal != 2 || len(resolvedAlarms) != 2 {
		t.Fatalf("resolved alarms after prune = %#v total=%d err=%v, want 2", resolvedAlarms, resolvedTotal, err)
	}
	// The 2 most recently resolved alarms must be retained (resolvedIDs[4], resolvedIDs[3]).
	if resolvedAlarms[0].ID != resolvedIDs[4] || resolvedAlarms[1].ID != resolvedIDs[3] {
		t.Fatalf("retained resolved alarm IDs = [%d, %d], want [%d, %d]", resolvedAlarms[0].ID, resolvedAlarms[1].ID, resolvedIDs[4], resolvedIDs[3])
	}
}

func TestFixedWidthTimestampsOrderSubSecondEventsAndBoundariesAccurately(t *testing.T) {
	ctx := context.Background()
	r := openTestRepository(t)
	base := time.Date(2026, 8, 25, 10, 0, 0, 0, time.UTC)
	times := []time.Time{
		base,
		base.Add(5 * time.Nanosecond),
		base.Add(100 * time.Millisecond),
		base.Add(500 * time.Millisecond),
	}
	encoded := make([]string, len(times))
	for i, ts := range times {
		encoded[i] = encodeTime(ts)
		if len(encoded[i]) != len(storedTimeLayout) {
			t.Fatalf("encodeTime(%v) = %q, want fixed length %d", ts, encoded[i], len(storedTimeLayout))
		}
		if i > 0 && !(encoded[i-1] < encoded[i]) {
			t.Fatalf("non-monotonic lexicographical timestamps: %q vs %q", encoded[i-1], encoded[i])
		}
		if _, err := r.AppendSourceEvent(ctx, domain.SourceEvent{
			SourceID: "source-a", Kind: "connection", Current: fmt.Sprintf("step-%d", i), OccurredAt: ts,
		}); err != nil {
			t.Fatal(err)
		}
	}

	events, total, err := r.ListSourceEvents(ctx, SourceEventFilter{SourceID: "source-a", Limit: 10})
	if err != nil || total != 4 || len(events) != 4 {
		t.Fatalf("events=%#v total=%d err=%v", events, total, err)
	}
	for i, wantIdx := range []int{3, 2, 1, 0} {
		if !events[i].OccurredAt.Equal(times[wantIdx]) {
			t.Fatalf("events[%d].OccurredAt = %v, want %v", i, events[i].OccurredAt, times[wantIdx])
		}
	}

	// Verify sub-second silence boundary: silenced_until at base+100ms is NOT expired at base.
	r.clock = func() time.Time { return base }
	alarm, _, err := r.ReconcileAlarm(ctx, "source-a", "source.connection", domain.AlarmSeverityCritical, "lost", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.SilenceAlarm(ctx, alarm.ID, alarm.Revision, base.Add(100*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	open, _, err := r.AlarmCounts(ctx)
	if err != nil || open != 0 {
		t.Fatalf("silenced alarm counted as open at exact second: open=%d err=%v", open, err)
	}
	r.clock = func() time.Time { return base.Add(100 * time.Millisecond) }
	open, _, err = r.AlarmCounts(ctx)
	if err != nil || open != 1 {
		t.Fatalf("expired silence not counted as open: open=%d err=%v", open, err)
	}
}

func TestConcurrentWALReadModifyWriteTransactionsHonorImmediateLock(t *testing.T) {
	ctx := context.Background()
	r, err := Open(ctx, filepath.Join(t.TempDir(), "wal-concurrent.db"), PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	const workers = 6
	const iterations = 15
	errs := make(chan error, workers*iterations)
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			sourceID := fmt.Sprintf("source-%d", id)
			for iter := range iterations {
				active := iter%2 == 0
				err := r.ReconcileAlarms(ctx, []AlarmCondition{
					{SourceID: sourceID, Kind: "source.connection", Severity: domain.AlarmSeverityCritical, Message: "flapping", Active: active},
					{SourceID: sourceID, Kind: "source.catalog", Severity: domain.AlarmSeverityCritical, Message: "conflict", Active: active},
				})
				if err != nil {
					errs <- err
					return
				}
			}
		}(worker)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent WAL ReconcileAlarms failed: %v", err)
	}
}

func TestCommandAuditSchemaMigrationFromLegacyV3DatabaseAndSearch(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy-v3.db")

	// Simulate an existing production manager.db at user_version = 3 before
	// payload_preview / response / client_name / remote_address columns existed.
	rawDB, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	for i, script := range migrations {
		if _, err := rawDB.ExecContext(ctx, script); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply legacy migration %d: %v", i+1, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations))); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	legacyTime := encodeTime(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO command_audit
		(id, session_id, group_id, source_id, port, kind, state, status_code, error, started_at, finished_at)
		VALUES ('legacy-cmd', 'sess-legacy', 'line-legacy', 'rcd-legacy-01', 'COM1', 'Write', 'Received', 0, '', ?, ?)`,
		legacyTime, legacyTime); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Opening with store.Open must migrate idempotently without losing legacy rows.
	repo, err := Open(ctx, path, PassthroughProtector{})
	if err != nil {
		t.Fatalf("first Open on legacy db failed: %v", err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo, err = Open(ctx, path, PassthroughProtector{})
	if err != nil {
		t.Fatalf("second idempotent Open failed: %v", err)
	}
	defer repo.Close()

	// Save an enriched command, then update it on finish (empty metadata must not clobber).
	started := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cmd := domain.PendingCommand{
		ID:             "cmd-enriched-1",
		SessionID:      "sess-scada",
		GroupID:        "fire-panel-a",
		SourceID:       "rcd-a-02",
		Port:           "COM2",
		Kind:           "Call",
		State:          domain.CommandWaiting,
		StatusCode:     domain.StatusBadWaitingForResponse,
		PayloadPreview: "010300000002C40B",
		ClientName:     "SCADA-HMI-Main",
		RemoteAddress:  "10.10.2.88",
		StartedAt:      started,
	}
	if err := repo.SaveCommand(ctx, cmd); err != nil {
		t.Fatalf("SaveCommand initial: %v", err)
	}
	cmdFinished := domain.PendingCommand{
		ID:         cmd.ID,
		SessionID:  cmd.SessionID,
		GroupID:    cmd.GroupID,
		SourceID:   cmd.SourceID,
		Port:       cmd.Port,
		Kind:       cmd.Kind,
		State:      domain.CommandReceived,
		StatusCode: domain.StatusGood,
		Response:   "ACK:010304AABB",
		StartedAt:  started,
		FinishedAt: started.Add(250 * time.Millisecond),
	}
	if err := repo.SaveCommand(ctx, cmdFinished); err != nil {
		t.Fatalf("SaveCommand finish: %v", err)
	}

	// Verify legacy row + enriched row both read cleanly.
	all, total, err := repo.ListCommands(ctx, 10, 0)
	if err != nil || total != 2 || len(all) != 2 {
		t.Fatalf("all commands = %#v total=%d err=%v", all, total, err)
	}
	if all[0].ID != "cmd-enriched-1" ||
		all[0].PayloadPreview != "010300000002C40B" ||
		all[0].Response != "ACK:010304AABB" ||
		all[0].ClientName != "SCADA-HMI-Main" ||
		all[0].RemoteAddress != "10.10.2.88" {
		t.Fatalf("enriched command fields not preserved: %#v", all[0])
	}
	if all[1].ID != "legacy-cmd" || all[1].PayloadPreview != "" || all[1].Response != "" {
		t.Fatalf("legacy command = %#v", all[1])
	}

	// Verify ListCommandsFiltered matches source_id, group_id, client_name, remote_address, payload_preview, response.
	queries := map[string]string{
		"rcd-a-02":         "cmd-enriched-1",
		"rcd-legacy-01":    "legacy-cmd",
		"fire-panel-a":     "cmd-enriched-1",
		"SCADA-HMI-Main":   "cmd-enriched-1",
		"10.10.2.88":       "cmd-enriched-1",
		"010300000002C40B": "cmd-enriched-1",
		"ACK:010304AABB":   "cmd-enriched-1",
	}
	for query, wantID := range queries {
		items, count, err := repo.ListCommandsFiltered(ctx, CommandFilter{Query: query, Limit: 10})
		if err != nil || count != 1 || len(items) != 1 || items[0].ID != wantID {
			t.Fatalf("query %q -> items=%#v count=%d err=%v, want %q", query, items, count, err, wantID)
		}
	}
}

func TestAcknowledgeAllOpenAlarms(t *testing.T) {
	ctx := context.Background()
	r := openTestRepository(t)
	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	r.clock = func() time.Time { return now }

	a1, _, err := r.ReconcileAlarm(ctx, "s1", "source.connection", domain.AlarmSeverityCritical, "lost 1", true)
	if err != nil {
		t.Fatal(err)
	}
	a2, _, err := r.ReconcileAlarm(ctx, "s2", "source.point_quality", domain.AlarmSeverityWarning, "bad points", true)
	if err != nil {
		t.Fatal(err)
	}
	a3, _, err := r.ReconcileAlarm(ctx, "s3", "source.data_stale", domain.AlarmSeverityWarning, "stale", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.AcknowledgeAlarm(ctx, a3.ID, a3.Revision, "earlier-op"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.ReconcileAlarm(ctx, "s4", "source.connection", domain.AlarmSeverityCritical, "brief", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.ReconcileAlarm(ctx, "s4", "source.connection", domain.AlarmSeverityCritical, "", false); err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Minute)
	count, err := r.AcknowledgeAllOpenAlarms(ctx, "shift-lead@10.0.0.5")
	if err != nil || count != 2 {
		t.Fatalf("AcknowledgeAllOpenAlarms count=%d err=%v, want 2", count, err)
	}
	openCount, unackCount, err := r.AlarmCounts(ctx)
	if err != nil || openCount != 3 || unackCount != 0 {
		t.Fatalf("AlarmCounts open=%d unack=%d err=%v", openCount, unackCount, err)
	}
	items, _, err := r.ListAlarms(ctx, AlarmFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[int64]domain.Alarm, len(items))
	for _, item := range items {
		byID[item.ID] = item
	}
	if byID[a1.ID].AcknowledgedBy != "shift-lead@10.0.0.5" || !byID[a1.ID].AcknowledgedAt.Equal(now) || byID[a1.ID].Revision != a1.Revision+1 {
		t.Fatalf("a1 not acknowledged or revision unchanged: %#v (initial rev=%d)", byID[a1.ID], a1.Revision)
	}
	if byID[a2.ID].AcknowledgedBy != "shift-lead@10.0.0.5" || !byID[a2.ID].AcknowledgedAt.Equal(now) || byID[a2.ID].Revision != a2.Revision+1 {
		t.Fatalf("a2 not acknowledged or revision unchanged: %#v (initial rev=%d)", byID[a2.ID], a2.Revision)
	}
	if byID[a3.ID].AcknowledgedBy != "earlier-op" || byID[a3.ID].Revision != a3.Revision+1 {
		t.Fatalf("already-acknowledged a3 was overwritten: %#v (initial rev=%d)", byID[a3.ID], a3.Revision)
	}
	// Second run is a clean 0-row no-op.
	count2, err := r.AcknowledgeAllOpenAlarms(ctx, "shift-lead@10.0.0.5")
	if err != nil || count2 != 0 {
		t.Fatalf("second AcknowledgeAllOpenAlarms count=%d err=%v, want 0", count2, err)
	}
}
