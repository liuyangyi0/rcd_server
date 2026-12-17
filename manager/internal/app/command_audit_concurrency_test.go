package app

import (
	"context"
	"errors"
	"rcd_manager/internal/domain"
	"testing"
)

func staleCommandEvidenceDetail(detail domain.CommandDetail) domain.CommandDetail {
	trace := *detail.Trace
	snapshot := *trace.Snapshot
	snapshot.Revision++
	// Lower audit loss and manager history verification are independent.
	snapshot.AuditIncomplete = true
	trace.Snapshot = &snapshot
	detail.Trace = &trace
	return detail
}

func assertCommandAuditCompleteness(t *testing.T, s *commandAuditService, id string, gap, pending bool) {
	t.Helper()
	detail, err := s.detail(context.Background(), id)
	if err != nil || detail.Trace == nil || detail.Trace.Snapshot == nil {
		t.Fatalf("missing command evidence: %+v %v", detail, err)
	}
	if detail.Trace.HistoryGap != gap || detail.Trace.PersistencePending != pending || !detail.Trace.Snapshot.AuditIncomplete {
		t.Fatalf("lost independent completeness state: %+v", detail.Trace)
	}
}

func TestCommandAuditNewHistoryGapSurvivesStaleEvidenceDetail(t *testing.T) {
	r, lower, _ := repairFixture(t)
	s := r.tracking.audit
	ctx := context.Background()
	if changed, err := s.restoreHistory(ctx, "old-source-id", lower.events, commandHistoryGeneration{}); err != nil || !changed {
		t.Fatalf("initial verification: %v %v", changed, err)
	}
	// Reproduce the old read/mark/write ordering deterministically: the
	// in-flight detail predates the history lane's newly observed real gap.
	stale, err := s.detail(ctx, "repair-command")
	if err != nil || stale.Trace.HistoryGap {
		t.Fatalf("initial complete history: %+v %v", stale, err)
	}
	s.failed(stale.Command.ID, errors.New("temporary persistence failure"))
	s.markHistoryGap(stale.Command.SourceID, stale.Trace.GatewayInstanceID)
	incoming := staleCommandEvidenceDetail(stale)
	s.put(incoming)
	assertCommandAuditCompleteness(t, s, stale.Command.ID, true, true)
	value := *incoming.Trace.Snapshot
	value.Revision++
	if err := s.evidence(ctx, stale.Command.SourceID, value); err != nil {
		t.Fatal(err)
	}
	assertCommandAuditCompleteness(t, s, stale.Command.ID, true, true)
	if err := s.persist(stale.Command.ID); err != nil {
		t.Fatal(err)
	}
	assertCommandAuditCompleteness(t, s, stale.Command.ID, true, false)
	persisted, err := r.repo.CommandDetail(ctx, stale.Command.ID)
	if err != nil || !persisted.Trace.HistoryGap || !persisted.Trace.Snapshot.AuditIncomplete {
		t.Fatalf("new gap was not durable: %+v %v", persisted, err)
	}
}

func TestCommandAuditVerifiedHistoryGapNotRevivedByStaleEvidenceDetail(t *testing.T) {
	r, lower, _ := repairFixture(t)
	s := r.tracking.audit
	ctx := context.Background()
	// This in-flight detail retains the warning which complete verification
	// clears before its newer lower snapshot is merged back into the cache.
	stale, err := s.detail(ctx, "repair-command")
	if err != nil || !stale.Trace.HistoryGap {
		t.Fatalf("initial incomplete history: %+v %v", stale, err)
	}
	if changed, err := s.restoreHistory(ctx, stale.Command.SourceID, lower.events, commandHistoryGeneration{}); err != nil || !changed {
		t.Fatalf("complete verification: %v %v", changed, err)
	}
	s.failed(stale.Command.ID, errors.New("temporary persistence failure"))
	incoming := staleCommandEvidenceDetail(stale)
	s.put(incoming)
	assertCommandAuditCompleteness(t, s, stale.Command.ID, false, true)
	value := *incoming.Trace.Snapshot
	value.Revision++
	if err := s.evidence(ctx, stale.Command.SourceID, value); err != nil {
		t.Fatal(err)
	}
	assertCommandAuditCompleteness(t, s, stale.Command.ID, false, true)
	if err := s.persist(stale.Command.ID); err != nil {
		t.Fatal(err)
	}
	assertCommandAuditCompleteness(t, s, stale.Command.ID, false, false)
	persisted, err := r.repo.CommandDetail(ctx, stale.Command.ID)
	if err != nil || persisted.Trace.HistoryGap || !persisted.Trace.Snapshot.AuditIncomplete {
		t.Fatalf("verified history warning revived on disk: %+v %v", persisted, err)
	}
}

func dropPersistedAuditFixture(t *testing.T, s *commandAuditService) {
	t.Helper()
	if err := s.persist("repair-command"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.evictOldestLocked() {
		t.Fatal("missing completed command")
	}
}

func TestCommandAuditGapPageMarksEvidenceLoadedAfterGapReport(t *testing.T) {
	r, lower, _ := repairFixture(t)
	s := r.tracking.audit
	ctx := context.Background()
	if changed, err := s.restoreHistory(ctx, "old-source-id", lower.events, commandHistoryGeneration{}); err != nil || !changed {
		t.Fatalf("initial verification: %v %v", changed, err)
	}
	// Reproduce a cold lookup between the initial loss report and the durable
	// page commit. The database still carries the formerly complete flag.
	dropPersistedAuditFixture(t, s)
	s.markHistoryGap("old-source-id", "gateway")
	value := lower.events[len(lower.events)-1]
	value.Revision++
	value.AuditIncomplete = true
	if err := s.evidence(ctx, "old-source-id", value); err != nil {
		t.Fatal(err)
	}
	assertCommandAuditCompleteness(t, s, value.CommandID, false, false)
	cursor := value.Revision
	if err := s.commitPage(ctx, "old-source-id", "gateway", []domain.TrackedCommand{value}, &cursor, true); err != nil {
		t.Fatal(err)
	}
	assertCommandAuditCompleteness(t, s, value.CommandID, true, false)
	// Subsequent evidence must not conceal the page's durable gap again.
	value.Revision++
	if err := s.evidence(ctx, "old-source-id", value); err != nil {
		t.Fatal(err)
	}
	if err := s.persist(value.CommandID); err != nil {
		t.Fatal(err)
	}
	assertCommandAuditCompleteness(t, s, value.CommandID, true, false)
	persisted, err := r.repo.CommandDetail(ctx, value.CommandID)
	if err != nil || persisted.Trace == nil || !persisted.Trace.HistoryGap {
		t.Fatalf("page gap missing from durable evidence: %+v %v", persisted, err)
	}
}

func TestCommandAuditEmptyGapPageMarksAllMatchingCachedCommands(t *testing.T) {
	r, lower, _ := repairFixture(t)
	s := r.tracking.audit
	ctx := context.Background()
	if changed, err := s.restoreHistory(ctx, "old-source-id", lower.events, commandHistoryGeneration{}); err != nil || !changed {
		t.Fatalf("initial verification: %v %v", changed, err)
	}
	detail, err := s.detail(ctx, "repair-command")
	if err != nil {
		t.Fatal(err)
	}
	// A shared gateway's other logical source must remain independent.
	other := detail
	other.Command.ID, other.Command.SourceID = "other-source-command", "other-source"
	s.put(other)
	cursor := uint64(100)
	if err := s.commitPage(ctx, "old-source-id", "gateway", nil, &cursor, true); err != nil {
		t.Fatal(err)
	}
	matching, _ := s.detail(ctx, detail.Command.ID)
	unrelated, _ := s.detail(ctx, other.Command.ID)
	if matching.Trace == nil || !matching.Trace.HistoryGap || unrelated.Trace == nil || unrelated.Trace.HistoryGap {
		t.Fatalf("source-wide gap flag scope mismatch: matching=%+v unrelated=%+v", matching.Trace, unrelated.Trace)
	}
}

func TestCommandHistoryHealthOnlyGapPersistsForColdCommand(t *testing.T) {
	r, lower, target := repairFixture(t)
	s := r.tracking.audit
	ctx := context.Background()
	if changed, err := s.restoreHistory(ctx, "old-source-id", lower.events, commandHistoryGeneration{}); err != nil || !changed {
		t.Fatalf("initial verification: %v %v", changed, err)
	}
	dropPersistedAuditFixture(t, s)
	value := lower.events[len(lower.events)-1]
	value.Revision++
	lower.events, lower.gap = []domain.TrackedCommand{value}, true
	// This fixture reports loss only in Health.HistoryGap, as may happen when
	// retained pages themselves are contiguous but earlier history was lost.
	if err := r.syncCommandHistory(ctx, "old-source-id", target, "gateway"); err == nil {
		t.Fatal("health-only loss did not warn")
	}
	cached, err := s.detail(ctx, value.CommandID)
	if err != nil || cached.Trace == nil || !cached.Trace.HistoryGap {
		t.Fatalf("health-only loss not visible: %+v %v", cached, err)
	}
	persisted, err := r.repo.CommandDetail(ctx, value.CommandID)
	if err != nil || persisted.Trace == nil || !persisted.Trace.HistoryGap {
		t.Fatalf("health-only loss not durable: %+v %v", persisted, err)
	}
	// A later ordinary snapshot cannot stand in for full-stream verification.
	value.Revision++
	if err := s.evidence(ctx, "old-source-id", value); err != nil {
		t.Fatal(err)
	}
	cached, _ = s.detail(ctx, value.CommandID)
	if !cached.Trace.HistoryGap {
		t.Fatal("ordinary snapshot cleared health-only history gap")
	}
}
