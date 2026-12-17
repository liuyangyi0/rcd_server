package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"rcd_manager/internal/domain"
)

func TestCommandAuditIndexesFollowOnlyMergedRevisions(t *testing.T) {
	s := newCommandAuditService(nil, "manager")
	detail := domain.CommandDetail{Command: domain.PendingCommand{ID: "a", SourceID: "one", State: domain.CommandQueued}}
	s.put(detail)
	if s.hasPending("one") || s.dirtyCount() != 1 || len(s.completed) != 0 {
		t.Fatal("queued command must not poll evidence or become eligible for eviction")
	}
	detail.Command.State = domain.CommandWaiting
	s.put(detail)
	if s.hasPending("one") {
		t.Fatal("legacy acceptance must not poll tracked evidence")
	}
	detail.Trace = &domain.CommandTrace{Protocol: "tracked", GatewayInstanceID: "gateway"}
	s.put(detail)
	s.put(detail)
	if !s.hasPending("one") || s.hasPending("two") || len(s.pending("one")) != 1 {
		t.Fatal("unexpected pending index after duplicate trace")
	}
	stale := s.entries["a"].revision
	s.failed("a", errors.New("disk busy"))
	s.mu.Lock()
	s.confirmRevisionLocked("a", stale)
	s.mu.Unlock()
	if s.health() == "" || s.dirtyCount() != 1 {
		t.Fatal("stale commit cleared pending error")
	}
	finished := detail
	finished.Command.State = domain.CommandReceived
	s.put(finished)
	s.put(detail)
	s.put(finished)
	if s.hasPending("one") || len(s.waiting) != 0 || len(s.completed) != 1 || s.dirtyCount() != 1 {
		t.Fatal("stale acceptance regressed terminal state or duplicated heap node")
	}
	s.mu.Lock()
	s.confirmRevisionLocked("a", s.entries["a"].revision)
	s.mu.Unlock()
	if s.dirtyCount() != 0 || s.health() != "" {
		t.Fatal("current revision did not clear persistence error")
	}
	s.markHistoryGap("one", "gateway")
	if s.dirtyCount() != 1 || !s.entries["a"].detail.Trace.HistoryGap || len(s.completed) != 1 {
		t.Fatal("source-wide warning was not marked for persistence")
	}
}

func TestCommandAuditBoundedEvictionUsesOriginalTimeAndPreservesWaiting(t *testing.T) {
	s := newCommandAuditService(nil, "manager")
	now := time.Now()
	put := func(id string, state domain.CommandState, at time.Time) {
		s.put(domain.CommandDetail{
			Command: domain.PendingCommand{ID: id, State: state, SourceID: "source", StartedAt: at},
			Trace:   &domain.CommandTrace{Protocol: "tracked"},
		})
	}
	put("active", domain.CommandWaiting, now.Add(-3*time.Hour))
	put("queued", domain.CommandQueued, now.Add(-2*time.Hour))
	for i := 0; i < commandAuditCapacity-3; i++ {
		put(fmt.Sprint(i), domain.CommandReceived, now.Add(time.Duration(i)*time.Second))
	}
	put("oldest", domain.CommandFailed, now.Add(-time.Hour))
	s.mu.Lock()
	s.confirmRevisionLocked("oldest", s.entries["oldest"].revision)
	s.mu.Unlock()
	put("new", domain.CommandQueued, now.Add(time.Hour))
	if _, ok := s.entries["oldest"]; ok || s.gap || len(s.entries) != commandAuditCapacity {
		t.Fatal("expected the oldest persisted terminal command to be dropped without a gap")
	}
	put("newer", domain.CommandWaiting, now.Add(2*time.Hour))
	if _, ok := s.entries["0"]; ok || !s.gap || s.lossGeneration != 1 || s.dirty["0"] {
		t.Fatal("dirty eviction must retain the warning and remove its index")
	}
	if len(s.pending("source")) != 2 || s.entries["queued"].detail.Command.ID == "" ||
		len(s.completed) != commandAuditCapacity-4 || s.dirtyCount() != commandAuditCapacity {
		t.Fatal("eviction damaged pending, queued or dirty entries")
	}
}

func TestCommandAuditFullQueueNeverEvictsUnfinished(t *testing.T) {
	s := newCommandAuditService(nil, "manager")
	for i := 0; i <= commandAuditCapacity; i++ {
		s.put(domain.CommandDetail{Command: domain.PendingCommand{ID: fmt.Sprint(i), State: domain.CommandQueued}})
	}
	if !s.gap || s.health() == "" || len(s.entries) != commandAuditCapacity || len(s.completed) != 0 {
		t.Fatal("full active queue did not surface evidence loss")
	}
	if _, ok := s.entries[fmt.Sprint(commandAuditCapacity)]; ok {
		t.Fatal("replaced an unfinished record")
	}
}

func TestCommandAuditColdPagePreservesDirtyEvidenceUnderPressure(t *testing.T) {
	r, lower, _ := repairFixture(t)
	s := r.tracking.audit
	ctx := context.Background()
	first := lower.events[len(lower.events)-1]
	first.Revision++
	second := first
	second.CommandID = "second-cold-command"
	second.Revision++
	detail, err := r.repo.CommandDetail(ctx, first.CommandID)
	if err != nil {
		t.Fatal(err)
	}
	detail.Command.ID = second.CommandID
	if err := r.repo.SaveCommand(ctx, detail.Command); err != nil {
		t.Fatal(err)
	}
	if err := r.repo.BeginCommandTrace(ctx, second.CommandID, *detail.Trace); err != nil {
		t.Fatal(err)
	}
	dropPersistedAuditFixture(t, s)

	// Both historical events are older than all the recent, durable entries.
	// They arrive in one page and are persisted together after evidence().
	now := detail.Command.StartedAt.Add(time.Hour)
	for i := 0; i < commandAuditCapacity; i++ {
		id := fmt.Sprint(i)
		s.put(domain.CommandDetail{Command: domain.PendingCommand{
			ID: id, State: domain.CommandReceived, StartedAt: now.Add(time.Duration(i) * time.Second),
		}})
		s.mu.Lock()
		s.confirmRevisionLocked(id, s.entries[id].revision)
		s.mu.Unlock()
	}
	page := []domain.TrackedCommand{first, second}
	for _, event := range page {
		if err := s.evidence(ctx, detail.Command.SourceID, event); err != nil {
			t.Fatal(err)
		}
	}
	if s.dirtyCount() != 2 || s.health() != "" || s.lossGeneration != 0 {
		t.Fatalf("cold page caused false loss: dirty=%d health=%q", s.dirtyCount(), s.health())
	}
	cursor := second.Revision
	if err := s.commitPage(ctx, detail.Command.SourceID, first.GatewayInstanceID, page, &cursor, false); err != nil {
		t.Fatal(err)
	}
	if s.dirtyCount() != 0 || s.completed[0].id != first.CommandID {
		t.Fatal("persisted cold records did not regain eviction priority")
	}

	// A previously persisted terminal entry becomes dirty again. An old
	// confirmation cannot restore its eviction priority or clear its evidence.
	stale := s.entries[first.CommandID].revision
	first.Revision += 2
	if err := s.evidence(ctx, detail.Command.SourceID, first); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.confirmRevisionLocked(first.CommandID, stale)
	s.mu.Unlock()
	s.put(domain.CommandDetail{Command: domain.PendingCommand{ID: "active", State: domain.CommandWaiting}})
	if _, ok := s.entries[second.CommandID]; ok || !s.dirty[first.CommandID] || s.health() != "" {
		t.Fatal("dirty terminal evicted ahead of a persisted cache entry")
	}
}

func TestCommandAuditSameSourceGapPageDoesNotEvictDirtyEvidence(t *testing.T) {
	r, lower, _ := repairFixture(t)
	s := r.tracking.audit
	ctx := context.Background()
	dropPersistedAuditFixture(t, s)
	event := lower.events[len(lower.events)-1]
	event.Revision++
	source, gateway := "old-source-id", event.GatewayInstanceID
	for i := 0; i < commandAuditCapacity; i++ {
		id := fmt.Sprint(i)
		s.put(domain.CommandDetail{
			Command: domain.PendingCommand{ID: id, SourceID: source, State: domain.CommandReceived},
			Trace:   &domain.CommandTrace{Protocol: "tracked", GatewayInstanceID: gateway},
		})
		s.mu.Lock()
		s.confirmRevisionLocked(id, s.entries[id].revision)
		s.mu.Unlock()
	}
	s.failed("0", errors.New("independent write failure"))
	s.markHistoryGap(source, gateway)
	if s.dirtyCount() != commandAuditCapacity {
		t.Fatal("uncommitted gap must remain pending")
	}
	wrong := event
	wrong.BootID = "different"
	if err := s.mergeEvidence(ctx, source, wrong, true); err == nil {
		t.Fatal("bypassed pinned identity on the cold path")
	}
	if err := s.mergeEvidence(ctx, source, event, true); err != nil {
		t.Fatal(err)
	}
	if s.gap || s.lossGeneration != 0 || s.entries["0"].persistenceError == "" {
		t.Fatal("cold page evicted live evidence")
	}
	cursor := event.Revision
	if err := s.commitPage(ctx, source, gateway, []domain.TrackedCommand{event, wrong}, &cursor, true); err == nil {
		t.Fatal("invalid page did not roll back")
	}
	if c, err := r.repo.CommandTraceCursor(ctx, source, gateway); err != nil || c != 0 {
		t.Fatal("failed page advanced cursor", c, err)
	}
	before, err := s.detail(ctx, event.CommandID)
	if err != nil || !before.Trace.HistoryGap || before.Trace.Snapshot.Revision >= event.Revision ||
		s.dirtyCount() != commandAuditCapacity || !s.entries["1"].detail.Trace.HistoryGap {
		t.Fatal("failed page lost pending gap or leaked uncommitted evidence", err)
	}

	// A fresh write between notification and commit must survive the bulk
	// flag update just like an earlier failed save.
	s.put(s.entries["1"].detail)
	if err := s.commitPage(ctx, source, gateway, []domain.TrackedCommand{event}, &cursor, true); err != nil {
		t.Fatal(err)
	}
	after, err := s.detail(ctx, event.CommandID)
	if err != nil || !after.Trace.HistoryGap || after.Trace.Snapshot.Revision != event.Revision {
		t.Fatal("cold evidence was not committed with its warning", err)
	}
	if c, err := r.repo.CommandTraceCursor(ctx, source, gateway); err != nil || c != cursor {
		t.Fatal("page cursor was not committed", c, err)
	}
	if s.gap || s.lossGeneration != 0 || s.dirtyCount() != 2 || !s.dirty["0"] || !s.dirty["1"] || s.completed[0].dirty {
		t.Fatal("page did not acknowledge exactly the source-wide flags")
	}
}
