package app

import (
	"context"
	"fmt"
	"rcd_manager/internal/domain"
	"testing"
	"time"
)

type pagedHistoryLower struct {
	trackingLower
	events   []domain.TrackedCommand
	requests []uint64
	gap      bool
}

func (f *pagedHistoryLower) TrackedCommandEvents(_ context.Context, _ uint64, _ string, after uint64) (domain.CommandEventBatch, error) {
	f.requests = append(f.requests, after)
	b := domain.CommandEventBatch{NextCursor: fmt.Sprint(after), Health: domain.CommandTrackingHealth{GatewayInstanceID: "gateway", HistoryGap: f.gap}}
	for _, v := range f.events {
		if v.Revision > after {
			b.Items = []domain.TrackedCommand{v}
			b.NextCursor = fmt.Sprint(v.Revision)
			break
		}
	}
	return b, nil
}
func repairFixture(t *testing.T) (*Runtime, *pagedHistoryLower, lowerCommandTarget) {
	t.Helper()
	r := seededRuntime(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	base := domain.TrackedCommand{SchemaVersion: 1, ManagerInstanceID: r.tracking.managerID, CommandID: "repair-command", GatewayInstanceID: "gateway", BootID: "boot", PortID: "COM1", RequestHash: domain.CommandRequestHash("COM1", "1108"), UpdatedAt: now, StartedAt: now, Phase: "Accepted", Revision: 10}
	executing := base
	executing.Phase = "Executing"
	executing.Revision = 12
	executing.Accepted = true
	final := executing
	final.Phase = "AckReceived"
	final.Revision = 14
	final.AttemptCount = 1
	final.SentCount = 1
	command := domain.PendingCommand{ID: base.CommandID, SourceID: "old-source-id", Port: "COM1", State: domain.CommandTimedOut, StartedAt: time.Now()}
	trace := domain.CommandTrace{Protocol: "tracked", GatewayInstanceID: "gateway", BootID: "boot", PhysicalPort: "COM1", RequestHash: base.RequestHash, HistoryGap: true, Snapshot: &final}
	r.tracking.audit.put(domain.CommandDetail{Command: command, Trace: &trace})
	if err := r.tracking.audit.persist(command.ID); err != nil {
		t.Fatal(err)
	}
	f := &pagedHistoryLower{events: []domain.TrackedCommand{base, executing, final}}
	return r, f, lowerCommandTarget{client: f, globalEpoch: 1, localEpoch: 1}
}

func TestCommandHistoryRepairReleasesCompletedOrRejectedEvidence(t *testing.T) {
	scan := commandHistoryRepair{bytes: 2 << 20, candidates: map[string]*commandHistoryCandidate{
		"large": {bytes: 2<<20 - 128}, "small": {bytes: 128},
	}}
	scan.discard("large")
	scan.discard("large")
	if scan.bytes != 128 || len(scan.candidates) != 1 || scan.candidates["small"] == nil {
		t.Fatal("stale evidence still consumes the page budget")
	}
}

func TestCommandHistoryRepairAdvancesPastConflictingEvidence(t *testing.T) {
	r, lower, target := repairFixture(t)
	ctx := context.Background()
	conflict := lower.events[0]
	conflict.Phase = "Executing"
	if err := r.repo.SaveCommandEvidence(ctx, "old-source-id", "gateway", conflict.ManagerInstanceID, []domain.TrackedCommand{conflict}, nil, false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if restored, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); restored || err != nil {
			t.Fatal(restored, err)
		}
	}
	after, err := r.repo.CommandDetail(ctx, "repair-command")
	if err != nil || !after.Trace.HistoryGap {
		t.Fatal("conflicting history was cleared")
	}
}

func TestCommandHistoryRepairMovesPastUnrecoverableNewestPage(t *testing.T) {
	r, lower, target := repairFixture(t)
	ctx := context.Background()
	base, err := r.repo.CommandDetail(ctx, "repair-command")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 32; i++ {
		d := base
		trace := *base.Trace
		snapshot := *trace.Snapshot
		snapshot.CommandID = fmt.Sprintf("other-%02d", i)
		trace.Snapshot = &snapshot
		d.Trace = &trace
		d.Command.ID = snapshot.CommandID
		d.Command.StartedAt = base.Command.StartedAt.Add(time.Second)
		r.tracking.audit.put(d)
		if err := r.tracking.audit.persist(d.Command.ID); err != nil {
			t.Fatal(err)
		}
	}
	for page := 0; page < 2; page++ {
		for i := 0; i < 3; i++ {
			if _, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil {
				t.Fatal(err)
			}
		}
		r.tracking.mu.Lock()
		delete(r.tracking.nextHistoryRepair, "source-a")
		r.tracking.mu.Unlock()
	}
	for id, wantGap := range map[string]bool{"other-00": true, "repair-command": false} {
		d, err := r.repo.CommandDetail(ctx, id)
		if err != nil || d.Trace.HistoryGap != wantGap {
			t.Fatalf("wrong history for %s: %+v %v", id, d, err)
		}
	}
	if lower.submitted != 0 {
		t.Fatal("repair must never resubmit")
	}
}

func TestCommandHistoryRepairRequiresFullStreamAndPreservesReturnedResult(t *testing.T) {
	r, lower, target := repairFixture(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway")
		if err != nil || changed {
			t.Fatalf("partial proof cleared: %v %v", changed, err)
		}
	}
	before, _ := r.CommandDetail(ctx, "repair-command")
	if !before.Trace.HistoryGap {
		t.Fatal("snapshot cleared gap before all pages")
	}
	changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway")
	if err != nil || !changed {
		t.Fatalf("complete proof: %v %v", changed, err)
	}
	r.tracking.audit.flush()
	detail, err := r.repo.CommandDetail(ctx, "repair-command")
	if err != nil || detail.Trace.HistoryGap || detail.Command.State != domain.CommandTimedOut || detail.Command.SourceID != "old-source-id" {
		t.Fatalf("repair changed result/identity: %+v %v", detail, err)
	}
	_, total, err := r.repo.CommandTraceEvents(ctx, "repair-command", 10, 0)
	if err != nil || total != 3 {
		t.Fatalf("events not restored: %d %v", total, err)
	}
	if lower.submitted != 0 || lower.requests[0] != 0 {
		t.Fatal("repair submitted or skipped the start of history")
	}
}

func TestCommandHistoryRepairKeepsActualMissingOrUntrustedHistory(t *testing.T) {
	for _, kind := range []string{"snapshot_only", "lower_gap", "audit_incomplete", "new_loss_during_scan", "wrong_identity", "restart_partial_scan"} {
		t.Run(kind, func(t *testing.T) {
			r, lower, target := repairFixture(t)
			ctx := context.Background()
			switch kind {
			case "snapshot_only":
				lower.events = lower.events[2:]
			case "lower_gap":
				lower.gap = true
			case "audit_incomplete":
				lower.events[2].AuditIncomplete = true
			case "wrong_identity":
				lower.events[1].BootID = "different-boot"
			}
			for i := 0; i < 3; i++ {
				if i == 1 && kind == "new_loss_during_scan" {
					r.tracking.audit.markHistoryGap("old-source-id", "gateway")
				}
				if i == 1 && kind == "restart_partial_scan" {
					r.tracking.mu.Lock()
					delete(r.tracking.historyRepairs, "source-a")
					r.tracking.mu.Unlock()
				}
				_, _ = r.repairCommandHistoryPage(ctx, "source-a", target, "gateway")
			}
			d, _ := r.repo.CommandDetail(ctx, "repair-command")
			if !d.Trace.HistoryGap {
				t.Fatal("unproven history cleared")
			}
			if lower.submitted != 0 {
				t.Fatal("repair sent hardware command")
			}
		})
	}
}

func TestCommandAuditTemporaryQueueTimeoutDoesNotInfectOtherCommands(t *testing.T) {
	r, _, _ := repairFixture(t)
	s := r.tracking.audit
	ctx := context.Background()
	s.io <- struct{}{}
	if err := s.persist("repair-command"); err == nil {
		t.Fatal("occupied audit lane did not time out")
	}
	<-s.io
	d, _ := s.detail(ctx, "repair-command")
	if !d.Trace.PersistencePending || !d.Trace.HistoryGap {
		t.Fatal("pending save or existing real gap hidden")
	}
	d.Command.ID = "unrelated-command"
	d.Trace = &domain.CommandTrace{Protocol: "tracked", GatewayInstanceID: "gateway", BootID: "boot", PhysicalPort: "COM1", RequestHash: domain.CommandRequestHash("COM1", "1108")}
	s.put(d)
	other, _ := s.detail(ctx, d.Command.ID)
	if other.Trace.HistoryGap || other.Trace.PersistencePending {
		t.Fatal("one command's transient fault infected another")
	}
	s.flush()
	s.flush()
	d, _ = s.detail(ctx, "repair-command")
	if d.Trace.PersistencePending || !d.Trace.HistoryGap {
		t.Fatal("recovery cleared real gap or retained temporary error")
	}
}

func TestCommandHistoryRepairDoesNotWaitForAnotherGatewayLoss(t *testing.T) {
	r, _, target := repairFixture(t)
	ctx := context.Background()
	_, _ = r.repairCommandHistoryPage(ctx, "source-a", target, "gateway")
	r.tracking.audit.markHistoryGap("other-source", "other-gateway")
	_, _ = r.repairCommandHistoryPage(ctx, "source-a", target, "gateway")
	changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway")
	if err != nil || !changed {
		t.Fatalf("unrelated source blocked verified recovery: %v %v", changed, err)
	}
}

func TestCommandHistoryRepairIncludesRepeatedTerminalUpdates(t *testing.T) {
	r, lower, target := repairFixture(t)
	ctx := context.Background()
	ack := lower.events[2]
	ack.Revision = 13
	lower.events = append(lower.events[:2], ack, lower.events[2])
	for i := 0; i < 3; i++ {
		changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway")
		if err != nil || changed {
			t.Fatalf("early terminal ended verification: %v %v", changed, err)
		}
	}
	changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway")
	if err != nil || !changed {
		t.Fatalf("final terminal not verified: %v %v", changed, err)
	}
}
