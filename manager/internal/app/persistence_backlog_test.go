package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"rcd_manager/internal/domain"
	"rcd_manager/internal/opc"
)

func TestPersistenceBacklogCombinedBytesAndErrorLimit(t *testing.T) {
	var usage persistenceBacklog
	if !usage.admit(0, persistenceMaxBytes-1) || !usage.admit(1, 1) || usage.admit(2, 1) {
		t.Fatal("byte budget must admit exactly the limit and reject the next record")
	}
	if usage.bytes != persistenceMaxBytes || usage.dropped != 1 {
		t.Fatalf("overflow changed earlier reservations: %+v", usage)
	}
	if message := persistenceFailure(errors.New(strings.Repeat("故障", persistenceErrorBytes))); len(message) > persistenceErrorBytes {
		t.Fatal("retained error exceeded the per-record reservation")
	}
}

func TestManagementAuditLimitCountsInFlightAndDrainVisitsEveryFailure(t *testing.T) {
	ctx := context.Background()
	var audit managementAudit
	_, err := audit.save(ctx, domain.AuditEntry{ID: 1}, func(ctx context.Context, entry domain.AuditEntry) (domain.AuditEntry, error) {
		for id := 2; id <= persistenceMaxRecords; id++ {
			_, _ = audit.save(ctx, domain.AuditEntry{ID: int64(id)}, auditFailure)
		}
		_, err := audit.save(ctx, domain.AuditEntry{}, func(context.Context, domain.AuditEntry) (domain.AuditEntry, error) {
			t.Fatal("overflow bypassed the in-flight reservation")
			return domain.AuditEntry{}, nil
		})
		if err == nil {
			t.Fatal("overflow reported a durable save")
		}
		return entry, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := audit.save(ctx, domain.AuditEntry{}, auditSuccess); err != nil {
		t.Fatalf("successful in-flight write did not release its slot: %v", err)
	}
	next := int64(2)
	audit.drain(ctx, func(_ context.Context, entry domain.AuditEntry) (domain.AuditEntry, error) {
		if entry.ID != next {
			t.Fatalf("drain attempted %d, want %d", entry.ID, next)
		}
		next++
		return entry, nil
	})
	if got := audit.status(); got.pending != 0 || got.bytes != 0 || got.dropped != 1 || next != persistenceMaxRecords+1 {
		t.Fatalf("after drain: %+v, next=%d", got, next)
	}
}

func TestManagementAuditBoundedRetryRotatesPastFailedRecords(t *testing.T) {
	ctx := context.Background()
	var audit managementAudit
	for id := 1; id <= persistenceBatchSize+1; id++ {
		_, _ = audit.save(ctx, domain.AuditEntry{ID: int64(id)}, auditFailure)
	}
	attempts := 0
	writer := func(ctx context.Context, entry domain.AuditEntry) (domain.AuditEntry, error) {
		attempts++
		if entry.ID == persistenceBatchSize+1 {
			return entry, nil
		}
		return auditFailure(ctx, entry)
	}
	if audit.retry(ctx, writer) || attempts != persistenceBatchSize {
		t.Fatalf("first failed batch attempted %d records", attempts)
	}
	if !audit.retry(ctx, writer) || attempts > 2*persistenceBatchSize {
		t.Fatal("later write was starved or retry exceeded its budget")
	}
	if got := audit.status(); got.pending != persistenceBatchSize || got.failure != "disk unavailable" {
		t.Fatalf("partial recovery masked existing failures: %+v", got)
	}
}

func TestStatusHistoryOverflowProtectsHeadAndUpdatesAlarm(t *testing.T) {
	ctx := context.Background()
	var history statusHistory
	events := make([]domain.SourceEvent, persistenceMaxRecords)
	for i := range events {
		events[i] = domain.SourceEvent{ID: int64(i + 1), Message: "x"}
	}
	history.enqueue(events, opc.LowerStatus{SourceID: "a", Epoch: 1})
	_, alarms := history.flush(ctx, func(_ context.Context, event domain.SourceEvent) error {
		history.enqueue([]domain.SourceEvent{{ID: -1}}, opc.LowerStatus{SourceID: "a", Epoch: 2})
		return errors.New("offline")
	}, func(_ context.Context, alarm opc.LowerStatus) error {
		if alarm.Epoch != 2 {
			t.Fatal("overflow suppressed an updated alarm")
		}
		return nil
	})
	if n, a, usage := history.usage(); n != persistenceMaxRecords || a != 0 || !alarms || usage.dropped != 1 || usage.bytes != persistenceMaxRecords {
		t.Fatalf("history while full: %d/%d %+v", n, a, usage)
	}
	var written int64
	writer := func(_ context.Context, event domain.SourceEvent) error {
		written++
		if event.ID != written {
			t.Fatalf("FIFO changed: got %d, want %d", event.ID, written)
		}
		return nil
	}
	history.flush(ctx, writer, nil)
	if written != persistenceBatchSize {
		t.Fatalf("periodic flush wrote %d events", written)
	}
	history.drain(ctx, writer, nil)
	if n, _, usage := history.usage(); n != 0 || written != persistenceMaxRecords || usage.bytes != 0 || usage.dropped != 1 {
		t.Fatalf("history after drain: %d, wrote %d, %+v", n, written, usage)
	}
}

func TestRuntimeHistoryByteLimitsExposeLossAfterRecovery(t *testing.T) {
	ctx := context.Background()
	r := seededRuntime(t)
	oversized := strings.Repeat("x", persistenceMaxBytes)
	_, err := r.managementAudit.save(ctx, domain.AuditEntry{Actor: oversized}, auditSuccess)
	if err == nil {
		t.Fatal("oversized audit reported success")
	}
	_, _ = r.managementAudit.save(ctx, domain.AuditEntry{Details: map[string]any{"bad": func() {}}}, auditSuccess)
	_, _ = r.managementAudit.save(ctx, domain.AuditEntry{Kind: "test.recovery"}, auditFailure)
	r.statusHistory.enqueue([]domain.SourceEvent{
		{SourceID: "source-a", Kind: "too-large", Previous: oversized},
		{SourceID: "source-a", Kind: "connection", Current: "Connected"},
	}, connectedStatus("source-a", 1))
	if health := r.Health(ctx); health.OK || health.Checks["management_audit_persistence"] != "disk unavailable" {
		t.Fatalf("active failure hidden: %+v", health)
	}
	before, err := r.SystemInfo(ctx)
	if err != nil || before.Metrics.DirtyAudits != 1 || before.Metrics.DirtyStatusEvents != 1 ||
		before.Metrics.AuditBacklogBytes == 0 || before.Metrics.StatusEventBacklogBytes == 0 {
		t.Fatalf("pending metrics: %+v %v", before.Metrics, err)
	}
	r.retryDirtyAudits(ctx)
	r.retryDirtyStatuses(ctx)
	r.ready.Store(true)
	health := r.Ready(ctx)
	if !health.OK || !strings.Contains(health.Checks["management_audit_loss"], "2 management audit") ||
		!strings.Contains(health.Checks["status_history_loss"], "1 source event") {
		t.Fatalf("loss must remain visible without blocking readiness: %+v", health)
	}
	after, err := r.SystemInfo(ctx)
	if err != nil || after.Metrics.DirtyAudits != 0 || after.Metrics.DirtyStatusEvents != 0 ||
		after.Metrics.AuditBacklogBytes != 0 || after.Metrics.StatusEventBacklogBytes != 0 ||
		after.Metrics.DroppedAudits != 2 || after.Metrics.DroppedStatusEvents != 1 {
		t.Fatalf("recovered metrics: %+v %v", after.Metrics, err)
	}
	metrics, err := r.PrometheusMetrics(ctx)
	if err != nil || !strings.Contains(metrics, "rcd_manager_management_audits_dropped_total 2\n") ||
		!strings.Contains(metrics, "rcd_manager_source_events_dropped_total 1\n") {
		t.Fatalf("missing loss counters: %q %v", metrics, err)
	}
}
