package app

import (
	"context"
	"fmt"
	"rcd_manager/internal/domain"
	"testing"
	"time"
)

// Advance only the repair clock; these regressions must not sleep through the
// two-minute scan budget or its cooldown.
func pauseCommandHistoryRepair(t *testing.T, r *Runtime, target lowerCommandTarget) *commandHistoryRepair {
	t.Helper()
	s := r.tracking
	s.mu.Lock()
	scan := s.historyRepairs["source-a"]
	if scan == nil {
		s.mu.Unlock()
		t.Fatal("expected an active repair scan")
	}
	cursor, bytes, generation := scan.cursor, scan.bytes, scan.generation
	scan.started = time.Now().Add(-3 * time.Minute)
	s.mu.Unlock()
	changed, err := r.repairCommandHistoryPage(context.Background(), "source-a", target, "gateway")
	if err != nil || changed {
		t.Fatalf("exhausted budget changed history: %v %v", changed, err)
	}
	s.mu.Lock()
	retained := s.historyRepairs["source-a"] == scan && scan.cursor == cursor && scan.bytes == bytes &&
		scan.generation == generation && time.Now().Before(scan.resumeAt)
	s.mu.Unlock()
	if !retained {
		t.Fatal("exhausted budget discarded progress or did not pause")
	}
	return scan
}

func resumeCommandHistoryRepair(r *Runtime, scan *commandHistoryRepair) {
	r.tracking.mu.Lock()
	scan.resumeAt = time.Now().Add(-time.Second)
	r.tracking.mu.Unlock()
}

func TestCommandHistoryRepairResumesAfterBudgetWithoutLosingProof(t *testing.T) {
	r, lower, target := repairFixture(t)
	ctx := context.Background()
	if changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil || changed {
		t.Fatalf("first page: %v %v", changed, err)
	}
	scan := pauseCommandHistoryRepair(t, r, target)
	if len(lower.requests) != 1 || len(scan.candidates["repair-command"].events) != 1 {
		t.Fatal("yield read another page or lost the accepted event")
	}
	if changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil || changed || len(lower.requests) != 1 {
		t.Fatalf("paused repair performed I/O: %v %v", changed, err)
	}
	before, err := r.CommandDetail(ctx, "repair-command")
	if err != nil || !before.Trace.HistoryGap {
		t.Fatalf("pause cleared an unverified warning: %+v %v", before, err)
	}
	resumeCommandHistoryRepair(r, scan)
	resumedAt := time.Now()
	if changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil || changed {
		t.Fatalf("resumed partial page: %v %v", changed, err)
	}
	if lower.requests[1] != 10 || scan.started.Before(resumedAt) || !scan.resumeAt.IsZero() {
		t.Fatal("resumption restarted the stream or failed to renew the time slice")
	}
	if changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil || !changed {
		t.Fatalf("complete resumed proof: %v %v", changed, err)
	}
	detail, err := r.repo.CommandDetail(ctx, "repair-command")
	if err != nil || detail.Trace.HistoryGap || detail.Command.State != domain.CommandTimedOut {
		t.Fatalf("repair changed result or retained warning: %+v %v", detail, err)
	}
	_, total, err := r.repo.CommandTraceEvents(ctx, "repair-command", 10, 0)
	if err != nil || total != 3 || lower.submitted != 0 {
		t.Fatalf("resumed proof lost events or submitted a command: %d %v", total, err)
	}
}

type prefixedHistoryLower struct {
	pagedHistoryLower
	prefix uint64
}

func (f *prefixedHistoryLower) TrackedCommandEvents(_ context.Context, _ uint64, _ string, after uint64) (domain.CommandEventBatch, error) {
	f.requests = append(f.requests, after)
	b := domain.CommandEventBatch{NextCursor: fmt.Sprint(after), Health: domain.CommandTrackingHealth{GatewayInstanceID: "gateway"}}
	for revision := after + 1; revision <= f.prefix && len(b.Items) < 200; revision++ {
		v := f.events[0]
		v.CommandID = fmt.Sprintf("prefix-%d", (revision+1)/2)
		v.Revision = revision
		if revision%2 == 0 {
			v.Accepted, v.Phase = true, "AckReceived"
			v.AttemptCount, v.SentCount = 1, 1
		}
		b.Items = append(b.Items, v)
		b.NextCursor = fmt.Sprint(revision)
	}
	for _, v := range f.events {
		if len(b.Items) == 200 {
			break
		}
		if v.Revision > after {
			b.Items = append(b.Items, v)
			b.NextCursor = fmt.Sprint(v.Revision)
		}
	}
	return b, nil
}

func TestCommandHistoryRepairReachesTailBeyondOneBudget(t *testing.T) {
	r, lower, target := repairFixture(t)
	ctx := context.Background()
	// 50,100 completed commands, each with Accepted and terminal evidence, are
	// within the lower's 100,000-command retention but require over 500 pages.
	f := &prefixedHistoryLower{pagedHistoryLower: *lower, prefix: 100200}
	for i := range f.events {
		f.events[i].Revision += f.prefix
	}
	detail, err := r.CommandDetail(ctx, "repair-command")
	if err != nil {
		t.Fatal(err)
	}
	trace := *detail.Trace
	trace.Snapshot = &f.events[len(f.events)-1]
	detail.Trace = &trace
	r.tracking.audit.put(detail)
	if err := r.tracking.audit.persist(detail.Command.ID); err != nil {
		t.Fatal(err)
	}
	target.client = f
	for page := 0; page < 480; page++ {
		if changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil || changed {
			t.Fatalf("prefix page %d: %v %v", page, changed, err)
		}
	}
	scan := pauseCommandHistoryRepair(t, r, target)
	if scan.cursor != 96000 || len(f.requests) != 480 {
		t.Fatal("unexpected prefix progress at the time-slice boundary")
	}
	resumeCommandHistoryRepair(r, scan)
	restored := false
	for page := 0; page < 30; page++ {
		changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway")
		if err != nil {
			t.Fatal(err)
		}
		if changed {
			restored = true
			break
		}
	}
	if !restored || len(f.requests) <= 500 || f.requests[0] != 0 {
		t.Fatal("repair never reached the retained tail beyond the first budget")
	}
	for i := 1; i < len(f.requests); i++ {
		if f.requests[i] <= f.requests[i-1] {
			t.Fatalf("repair restarted or repeated a prefix: %v", f.requests[i-1:i+1])
		}
	}
	verified, err := r.repo.CommandDetail(ctx, "repair-command")
	if err != nil || verified.Trace.HistoryGap || verified.Trace.Snapshot.Revision != f.prefix+14 || f.submitted != 0 {
		t.Fatalf("retained tail was not verified safely: %+v %v", verified, err)
	}
}

func TestCommandHistoryRepairRetainsRealGapAcrossBudgetPause(t *testing.T) {
	for _, cause := range []string{"lower_gap", "new_gap", "memory_loss"} {
		t.Run(cause, func(t *testing.T) {
			r, lower, target := repairFixture(t)
			ctx := context.Background()
			if _, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil {
				t.Fatal(err)
			}
			scan := pauseCommandHistoryRepair(t, r, target)
			switch cause {
			case "lower_gap":
				lower.gap = true
			case "new_gap":
				r.tracking.audit.markHistoryGap("old-source-id", "gateway")
			case "memory_loss":
				r.tracking.audit.mu.Lock()
				r.tracking.audit.gap = true
				r.tracking.audit.lossGeneration++
				r.tracking.audit.mu.Unlock()
			}
			resumeCommandHistoryRepair(r, scan)
			for page := 0; page < 3; page++ {
				if changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil || changed {
					t.Fatalf("untrusted resumed proof changed history: %v %v", changed, err)
				}
			}
			detail, err := r.repo.CommandDetail(ctx, "repair-command")
			if err != nil || !detail.Trace.HistoryGap || lower.submitted != 0 {
				t.Fatalf("pause erased a real gap or submitted a command: %+v %v", detail, err)
			}
		})
	}
}

func TestCommandHistoryRepairDiscardsPausedProofAfterEpochChangeOrRestart(t *testing.T) {
	for _, cause := range []string{"epoch_change", "restart"} {
		t.Run(cause, func(t *testing.T) {
			r, lower, target := repairFixture(t)
			ctx := context.Background()
			if _, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil {
				t.Fatal(err)
			}
			scan := pauseCommandHistoryRepair(t, r, target)
			if cause == "epoch_change" {
				target.globalEpoch++
			} else {
				r.tracking.mu.Lock()
				delete(r.tracking.historyRepairs, "source-a")
				r.tracking.mu.Unlock()
			}
			if changed, err := r.repairCommandHistoryPage(ctx, "source-a", target, "gateway"); err != nil || changed {
				t.Fatalf("interrupted partial proof changed history: %v %v", changed, err)
			}
			if len(lower.requests) != 2 || lower.requests[1] != 0 || r.tracking.historyRepairs["source-a"] == scan {
				t.Fatal("interruption reused the old partial proof")
			}
			detail, err := r.repo.CommandDetail(ctx, "repair-command")
			if err != nil || !detail.Trace.HistoryGap || lower.submitted != 0 {
				t.Fatalf("interrupted repair cleared the warning: %+v %v", detail, err)
			}
		})
	}
}
