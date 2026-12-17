package domain

import (
	"errors"
	"testing"
	"time"
)

func testRouteTable(t *testing.T) *RouteTable {
	t.Helper()
	table, err := NewRouteTable(
		[]Group{{ID: "g", DefaultSourceID: "a", Revision: 2}},
		[]Source{
			{ID: "a", GroupID: "g", Enabled: true, CatalogState: CatalogReady},
			{ID: "b", GroupID: "g", Enabled: true, CatalogState: CatalogCached},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	return table
}

func TestRouteTableKeepsSelectionsPerSession(t *testing.T) {
	table := testRouteTable(t)
	left, _ := table.OpenSession("left")
	_, _ = table.OpenSession("right")

	selected, err := table.Select("left", "g", "b", left.Routes["g"].Revision)
	if err != nil {
		t.Fatal(err)
	}
	if selected.SourceID != "b" {
		t.Fatalf("selected = %q", selected.SourceID)
	}
	rightAfter, _ := table.Session("right")
	if rightAfter.Routes["g"].SourceID != "a" {
		t.Fatalf("other session changed: %#v", rightAfter.Routes["g"])
	}

	reattached, _ := table.OpenSession("left")
	if reattached.Routes["g"].SourceID != "b" {
		t.Fatalf("reattach lost selection: %#v", reattached.Routes["g"])
	}
	table.CloseSession("left")
	newSession, _ := table.OpenSession("left")
	if newSession.Routes["g"].SourceID != "a" {
		t.Fatalf("new session did not copy default: %#v", newSession.Routes["g"])
	}
}

func TestRouteReturnsOneSessionRoute(t *testing.T) {
	table, err := NewRouteTable([]Group{{ID: "g", DefaultSourceID: "a"}}, []Source{{ID: "a", GroupID: "g", Enabled: true, CatalogState: CatalogReady}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := table.OpenSession("s"); err != nil {
		t.Fatal(err)
	}
	route, err := table.Route("s", "g")
	if err != nil || route.SourceID != "a" || route.Revision != 1 {
		t.Fatalf("route=%#v err=%v", route, err)
	}
}

func TestPendingCommandLocksSelectionButPinsSource(t *testing.T) {
	table := testRouteTable(t)
	session, _ := table.OpenSession("s")
	command, err := table.BeginCommandWithDetails("s", "g", "COM1", "write", "COM1_Send", "440102")
	if err != nil {
		t.Fatal(err)
	}
	if command.SourceID != "a" || command.NodeID != "COM1_Send" || command.Request != "440102" {
		t.Fatalf("command source = %q", command.SourceID)
	}
	_, err = table.Select("s", "g", "b", session.Routes["g"].Revision)
	if !errors.Is(err, ErrGroupPending) {
		t.Fatalf("select error = %v, want pending", err)
	}
	_, err = table.SetDefault("g", "b", 2)
	if !errors.Is(err, ErrGroupPending) {
		t.Fatalf("default error = %v, want pending", err)
	}
	finished, err := table.FinishCommand(command.ID, CommandReceived, StatusGood, "")
	if err != nil {
		t.Fatal(err)
	}
	if finished.Response != "1" {
		t.Fatalf("command response = %q, want ACK 1", finished.Response)
	}
	if _, err := table.Select("s", "g", "b", session.Routes["g"].Revision); err != nil {
		t.Fatalf("select after finish: %v", err)
	}
}

func TestRouteTableChecksRevision(t *testing.T) {
	table := testRouteTable(t)
	table.OpenSession("s")
	_, err := table.Select("s", "g", "b", 99)
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("error = %v, want revision conflict", err)
	}
}

func TestDefaultChangeOnlyAffectsNewSessions(t *testing.T) {
	table := testRouteTable(t)
	existing, _ := table.OpenSession("existing")
	if _, err := table.SetDefault("g", "b", 2); err != nil {
		t.Fatal(err)
	}
	stillExisting, _ := table.Session("existing")
	if stillExisting.Routes["g"].SourceID != existing.Routes["g"].SourceID {
		t.Fatalf("existing route changed: before=%#v after=%#v", existing.Routes["g"], stillExisting.Routes["g"])
	}
	created, _ := table.OpenSession("new")
	if created.Routes["g"].SourceID != "b" {
		t.Fatalf("new session route = %#v", created.Routes["g"])
	}
}

func TestConfiguredUnselectableDefaultIsNotCopiedToSession(t *testing.T) {
	table, err := NewRouteTable(
		[]Group{{ID: "g", DefaultSourceID: "a", Revision: 1}},
		[]Source{{ID: "a", GroupID: "g", Enabled: true, CatalogState: CatalogConflict}, {ID: "b", GroupID: "g", Enabled: true, CatalogState: CatalogReady}},
	)
	if err != nil {
		t.Fatalf("construct with conflicted configured default: %v", err)
	}
	session, err := table.OpenSession("s")
	if err != nil || session.Routes["g"].SourceID != "" {
		t.Fatalf("session=%#v err=%v", session, err)
	}
	if _, err := table.Select("s", "g", "a", session.Routes["g"].Revision); !errors.Is(err, ErrSourceNotSelectable) {
		t.Fatalf("select conflicted source error = %v", err)
	}
	if _, err := table.SetDefault("g", "a", 1); !errors.Is(err, ErrSourceNotSelectable) {
		t.Fatalf("set conflicted default error = %v", err)
	}
}

func TestApplyConfigurationInvalidatesRouteThatBecomesUnselectable(t *testing.T) {
	table := testRouteTable(t)
	session, _ := table.OpenSession("s")
	before := session.Routes["g"]
	changes, err := table.ApplyConfiguration(
		[]Group{{ID: "g", DefaultSourceID: "a", Revision: 2}},
		[]Source{
			{ID: "a", GroupID: "g", Enabled: true, CatalogState: CatalogConflict},
			{ID: "b", GroupID: "g", Enabled: true, CatalogState: CatalogReady},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].SessionID != "s" || changes[0].Route.GroupID != "g" ||
		changes[0].Route.SourceID != "" || changes[0].Route.Revision != before.Revision+1 {
		t.Fatalf("route changes = %#v", changes)
	}
	after, _ := table.Session("s")
	if after.Routes["g"].SourceID != "" || after.Routes["g"].Revision != before.Revision+1 {
		t.Fatalf("route after source conflict = %#v", after.Routes["g"])
	}
}

func TestApplyConfigurationKeepsExistingRoutesAndAddsNewGroups(t *testing.T) {
	table := testRouteTable(t)
	session, _ := table.OpenSession("s")
	if _, err := table.Select("s", "g", "b", session.Routes["g"].Revision); err != nil {
		t.Fatal(err)
	}
	changes, err := table.ApplyConfiguration(
		[]Group{{ID: "g", DefaultSourceID: "a", Revision: 3}, {ID: "new", DefaultSourceID: "c", Revision: 1}},
		[]Source{
			{ID: "a", GroupID: "g", Enabled: true, CatalogState: CatalogReady},
			{ID: "b", GroupID: "g", Enabled: true, CatalogState: CatalogReady},
			{ID: "c", GroupID: "new", Enabled: true, CatalogState: CatalogReady},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].SessionID != "s" || changes[0].Route.GroupID != "new" || changes[0].Route.SourceID != "c" {
		t.Fatalf("route changes = %#v", changes)
	}
	updated, _ := table.Session("s")
	if updated.Routes["g"].SourceID != "b" || updated.Routes["new"].SourceID != "c" {
		t.Fatalf("routes = %#v", updated.Routes)
	}
}

func TestApplyConfigurationRejectsRemovingSelectedSource(t *testing.T) {
	table := testRouteTable(t)
	table.OpenSession("s")
	_, err := table.ApplyConfiguration(
		[]Group{{ID: "g", DefaultSourceID: "b", Revision: 3}},
		[]Source{{ID: "b", GroupID: "g", Enabled: true, CatalogState: CatalogReady}},
	)
	if !errors.Is(err, ErrSourceInUse) {
		t.Fatalf("error = %v, want source in use", err)
	}
}

func TestApplyConfigurationCannotBypassPendingDefaultLock(t *testing.T) {
	table := testRouteTable(t)
	table.OpenSession("s")
	if _, err := table.BeginCommand("s", "g", "COM1", "write"); err != nil {
		t.Fatal(err)
	}
	_, err := table.ApplyConfiguration(
		[]Group{{ID: "g", DefaultSourceID: "b", Revision: 3}},
		[]Source{
			{ID: "a", GroupID: "g", Enabled: true, CatalogState: CatalogReady},
			{ID: "b", GroupID: "g", Enabled: true, CatalogState: CatalogReady},
		},
	)
	if !errors.Is(err, ErrGroupPending) {
		t.Fatalf("error = %v, want pending lock", err)
	}
}

func TestApplyConfigurationDoesNotRewriteSelectionWhileCommandPending(t *testing.T) {
	table := testRouteTable(t)
	session, err := table.OpenSession("s")
	if err != nil {
		t.Fatal(err)
	}
	command, err := table.BeginCommand("s", "g", "COM1", "write")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := table.ApplyConfiguration(
		[]Group{{ID: "g", DefaultSourceID: "a", Revision: 2}},
		[]Source{
			{ID: "a", GroupID: "g", Enabled: true, CatalogState: CatalogConflict},
			{ID: "b", GroupID: "g", Enabled: true, CatalogState: CatalogReady},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("unexpected route changes while command pending: %#v", changes)
	}
	after, err := table.Session("s")
	if err != nil {
		t.Fatal(err)
	}
	if after.Routes["g"] != session.Routes["g"] {
		t.Fatalf("pending command changed route: before=%#v after=%#v", session.Routes["g"], after.Routes["g"])
	}
	if _, err := table.PrepareCommandFinish(command.ID, CommandFailed, StatusBadUnexpectedError, "catalog conflict", time.Now()); err != nil {
		t.Fatal(err)
	}
	changes, err = table.CommitCommandFinish(command.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].SessionID != "s" || changes[0].Route.SourceID != "" ||
		changes[0].Route.Revision != session.Routes["g"].Revision+1 {
		t.Fatalf("deferred route invalidation = %#v", changes)
	}
	final, err := table.Session("s")
	if err != nil || final.Routes["g"] != changes[0].Route {
		t.Fatalf("final session = %#v, err=%v", final, err)
	}
}

func TestCommitConfigurationPublishesOnlyAfterPersistence(t *testing.T) {
	table := testRouteTable(t)
	session, err := table.OpenSession("s")
	if err != nil {
		t.Fatal(err)
	}
	persistErr := errors.New("database unavailable")
	_, err = table.CommitConfiguration(
		[]Group{{ID: "g", DefaultSourceID: "a", Revision: 2}, {ID: "ghost", Revision: 1}},
		[]Source{
			{ID: "a", GroupID: "g", Enabled: true, CatalogState: CatalogReady},
			{ID: "b", GroupID: "g", Enabled: true, CatalogState: CatalogCached},
		},
		func() error { return persistErr },
	)
	if !errors.Is(err, persistErr) {
		t.Fatalf("commit error = %v", err)
	}
	if len(table.Groups()) != 1 {
		t.Fatalf("failed persistence changed groups: %#v", table.Groups())
	}
	after, err := table.Session("s")
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := after.Routes["ghost"]; exists || after.Routes["g"] != session.Routes["g"] {
		t.Fatalf("failed persistence changed session routes: %#v", after.Routes)
	}
}

func TestCommitConfigurationDoesNotBlockHotSessionReads(t *testing.T) {
	table := testRouteTable(t)
	if _, err := table.OpenSession("s"); err != nil {
		t.Fatal(err)
	}
	persisting := make(chan struct{})
	release := make(chan struct{})
	committed := make(chan error, 1)
	go func() {
		_, err := table.CommitConfiguration(
			[]Group{{ID: "g", DefaultSourceID: "a", Revision: 3}},
			[]Source{
				{ID: "a", GroupID: "g", Enabled: true, CatalogState: CatalogReady},
				{ID: "b", GroupID: "g", Enabled: true, CatalogState: CatalogCached},
			},
			func() error {
				close(persisting)
				<-release
				return nil
			},
		)
		committed <- err
	}()
	<-persisting
	readDone := make(chan error, 1)
	go func() {
		_, err := table.Session("s")
		readDone <- err
	}()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("hot Session read blocked behind persistence")
	}
	close(release)
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
}

func TestCommitConfigurationKeepsValidatedCatalogStateOverStalePersistence(t *testing.T) {
	table := testRouteTable(t)
	groups := table.Groups()
	sources := table.Sources()
	for index := range sources {
		if sources[index].ID == "a" {
			sources[index].CatalogState = CatalogReady
		}
	}
	if _, err := table.CommitConfiguration(groups, sources, func() error {
		// Simulate a metadata update read back while a prior dirty catalog write
		// has not yet updated SQLite's catalog_state column.
		for index := range sources {
			if sources[index].ID == "a" {
				sources[index].CatalogState = CatalogDiscovering
				sources[index].Revision++
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	updated, ok := sourceForTest(table.Sources(), "a")
	if !ok || updated.CatalogState != CatalogReady || updated.Revision != 1 {
		t.Fatalf("updated source = %#v, exists=%v", updated, ok)
	}
}

func sourceForTest(sources []Source, id string) (Source, bool) {
	for _, source := range sources {
		if source.ID == id {
			return source, true
		}
	}
	return Source{}, false
}

func TestFinishBySourcePortAndSweepTimeout(t *testing.T) {
	table := testRouteTable(t)
	table.OpenSession("s")
	first, _ := table.BeginCommand("s", "g", "COM1", "write")
	finished, err := table.FinishCommandBySourcePort(first.SourceID, first.Port, CommandReceived, StatusGood, "")
	if err != nil || finished.ID != first.ID {
		t.Fatalf("finished = %#v, err = %v", finished, err)
	}
	table.clock = func() time.Time { return time.Unix(100, 0) }
	_, _ = table.BeginCommand("s", "g", "COM2", "write")
	expired := table.SweepExpired(time.Unix(111, 0), 10*time.Second)
	if len(expired) != 1 || expired[0].State != CommandTimedOut || table.PendingCount("g") != 0 {
		t.Fatalf("expired = %#v pending=%d", expired, table.PendingCount("g"))
	}
}

func TestRestorePendingDoesNotRequireOriginalSession(t *testing.T) {
	table := testRouteTable(t)
	command := PendingCommand{
		ID: "persisted", SessionID: "closed", GroupID: "g", SourceID: "a", Port: "COM1",
		Kind: "write", State: CommandWaiting, StartedAt: time.Unix(10, 0),
	}
	if err := table.RestorePending(command); err != nil {
		t.Fatal(err)
	}
	if table.PendingCount("g") != 1 {
		t.Fatalf("pending = %d", table.PendingCount("g"))
	}
	finished, err := table.FinishCommandBySourcePort("a", "COM1", CommandReceived, StatusGood, "")
	if err != nil || finished.ID != "persisted" {
		t.Fatalf("finished=%#v err=%v", finished, err)
	}
}

func TestInvalidTerminalStateDoesNotReleasePendingLock(t *testing.T) {
	table := testRouteTable(t)
	table.OpenSession("s")
	command, err := table.BeginCommand("s", "g", "COM1", "Write")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := table.FinishCommand(command.ID, CommandWaiting, StatusBadWaitingForResponse, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("finish error = %v, want invalid", err)
	}
	if table.PendingCount("g") != 1 {
		t.Fatal("invalid finish released the group lock")
	}
}

func TestCommitConfigurationAndSelectSessionsBlocksConcurrentCloseSession(t *testing.T) {
	table := testRouteTable(t)
	if _, err := table.OpenSession("s1"); err != nil {
		t.Fatal(err)
	}
	groups := table.Groups()
	groups[0].DefaultSourceID = "b"
	sources := table.Sources()

	// Missing session rejects BEFORE calling persist.
	persistCalled := false
	_, _, err := table.CommitConfigurationAndSelectSessions(groups, sources, SessionSelection{
		GroupID: "g", SourceID: "b", SessionIDs: []string{"s1", "missing"},
	}, func() error {
		persistCalled = true
		return nil
	})
	if !errors.Is(err, ErrSessionClosed) || persistCalled {
		t.Fatalf("missing session: err=%v persistCalled=%v", err, persistCalled)
	}
	if table.Groups()[0].DefaultSourceID != "a" {
		t.Fatalf("default mutated on rejected switch: %#v", table.Groups())
	}
	if s1, _ := table.Session("s1"); s1.Routes["g"].SourceID != "a" {
		t.Fatalf("s1 mutated on rejected switch: %#v", s1)
	}

	// Concurrent CloseSession waits while persist holds configurationMu.Lock().
	enteredPersist := make(chan struct{})
	releasePersist := make(chan struct{})
	commitDone := make(chan struct {
		records []SessionSwitchRecord
		err     error
	}, 1)
	go func() {
		_, records, commitErr := table.CommitConfigurationAndSelectSessions(groups, sources, SessionSelection{
			GroupID: "g", SourceID: "b", SessionIDs: []string{"s1"},
		}, func() error {
			close(enteredPersist)
			<-releasePersist
			groups[0].Revision = 3
			return nil
		})
		commitDone <- struct {
			records []SessionSwitchRecord
			err     error
		}{records: records, err: commitErr}
	}()
	<-enteredPersist

	closeDone := make(chan struct{})
	go func() {
		table.CloseSession("s1")
		close(closeDone)
	}()

	// Hot Route reads still succeed while persist runs, while CloseSession remains blocked.
	if route, routeErr := table.Route("s1", "g"); routeErr != nil || route.SourceID != "a" {
		t.Fatalf("hot read during persist: route=%#v err=%v", route, routeErr)
	}
	select {
	case <-closeDone:
		t.Fatal("CloseSession completed while CommitConfigurationAndSelectSessions was persisting")
	case <-time.After(30 * time.Millisecond):
	}

	close(releasePersist)
	res := <-commitDone
	if res.err != nil || len(res.records) != 1 || res.records[0].SessionID != "s1" || res.records[0].Route.SourceID != "b" {
		t.Fatalf("commit result = %#v", res)
	}
	<-closeDone
	if table.Groups()[0].DefaultSourceID != "b" || table.Groups()[0].Revision != 3 {
		t.Fatalf("group after commit = %#v", table.Groups())
	}
}

func TestExplicitBatchSwitchAndQueuedClientIdentity(t *testing.T) {
	table := testRouteTable(t)
	session, err := table.OpenSession("s")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = table.SetAutomatic("s", "g", true, session.Routes["g"].Revision); err != nil {
		t.Fatal(err)
	}
	events, err := table.SelectSessions("g", "b", true, nil)
	if err != nil || len(events) != 1 || events[0].Route.Automatic || events[0].Route.SourceID != "b" {
		t.Fatalf("manual batch selection: %+v %v", events, err)
	}
	first, err := table.EnqueueWrite("s", "g", "COM1", "COM1_Send", "1108")
	if err != nil {
		t.Fatal(err)
	}
	table.SetPendingCommandMeta(first.ID, "1108", "client1", "addr1")
	if _, err = table.ActivateQueued(first.ID); err != nil {
		t.Fatal(err)
	}
	second, err := table.EnqueueWrite("s", "g", "COM1", "COM1_Send", "1109")
	if err != nil {
		t.Fatal(err)
	}
	table.SetPendingCommandMeta(second.ID, "1109", "client2", "addr2")
	if _, err = table.SelectSessions("g", "a", true, nil); !errors.Is(err, ErrGroupPending) {
		t.Fatalf("pending switch: %v", err)
	}
	for _, c := range []struct{ id, name, payload string }{{first.ID, "client1", "1108"}, {second.ID, "client2", "1109"}} {
		cmd, err := table.PrepareCommandFinish(c.id, CommandReceived, StatusGood, "", time.Now())
		if err != nil || cmd.ClientName != c.name || cmd.PayloadPreview != c.payload {
			t.Fatalf("wrong command audit: %+v %v", cmd, err)
		}
	}
}
