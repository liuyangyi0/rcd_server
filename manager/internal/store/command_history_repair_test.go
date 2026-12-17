package store

import (
	"context"
	"rcd_manager/internal/domain"
	"testing"
	"time"
)

func historyRepairRows(t *testing.T) (*Repository, []domain.TrackedCommand) {
	t.Helper()
	r := openTestRepository(t)
	ctx := context.Background()
	manager, _ := r.ManagerInstanceID(ctx)
	first := domain.TrackedCommand{SchemaVersion: 1, ManagerInstanceID: manager, CommandID: "history", GatewayInstanceID: "g", BootID: "b", PortID: "p", RequestHash: domain.CommandRequestHash("p", "1108"), Revision: 1, Phase: "Accepted", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	last := first
	last.Phase = "AckReceived"
	last.Revision = 3
	last.AttemptCount = 1
	last.SentCount = 1
	if err := r.SaveCommand(ctx, domain.PendingCommand{ID: "history", SourceID: "s", State: domain.CommandTimedOut, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := r.BeginCommandTrace(ctx, "history", domain.CommandTrace{Protocol: "tracked", GatewayInstanceID: "g", BootID: "b", PhysicalPort: "p", RequestHash: first.RequestHash, HistoryGap: true}); err != nil {
		t.Fatal(err)
	}
	cursor := uint64(300)
	if err := r.SaveCommandEvidence(ctx, "s", "g", manager, []domain.TrackedCommand{last}, &cursor, false); err != nil {
		t.Fatal(err)
	}
	return r, []domain.TrackedCommand{first, last}
}

func TestHistoryRepairRestoresEventsAtomicallyWithoutRewritingResultOrCursor(t *testing.T) {
	r, events := historyRepairRows(t)
	ctx := context.Background()
	changed, err := r.RestoreCommandHistory(ctx, "s", events[0].ManagerInstanceID, events)
	if err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	d, _ := r.CommandDetail(ctx, "history")
	if d.Trace.HistoryGap || d.Command.State != domain.CommandTimedOut {
		t.Fatal("result changed or gap not cleared")
	}
	_, count, _ := r.CommandTraceEvents(ctx, "history", 10, 0)
	if count != 2 {
		t.Fatalf("missing repaired event: %d", count)
	}
	cursor, _ := r.CommandTraceCursor(ctx, "s", "g")
	if cursor != 300 {
		t.Fatal("repair rewound live cursor")
	}
	changed, err = r.RestoreCommandHistory(ctx, "s", events[0].ManagerInstanceID, events)
	if err != nil || changed {
		t.Fatal("repeated proof changed history")
	}
}

func TestHistoryRepairRejectsInsufficientConflictingOrStaleProof(t *testing.T) {
	for _, kind := range []string{"snapshot_only", "wrong_source", "wrong_identity", "incomplete_lower", "event_conflict", "newer_snapshot"} {
		t.Run(kind, func(t *testing.T) {
			r, events := historyRepairRows(t)
			ctx := context.Background()
			owner := "s"
			switch kind {
			case "snapshot_only":
				events = events[1:]
			case "wrong_source":
				owner = "different-source"
			case "wrong_identity":
				events[0].BootID = "different-boot"
			case "incomplete_lower":
				events[1].AuditIncomplete = true
			case "event_conflict":
				conflict := events[0]
				conflict.Phase = "Executing"
				if err := r.SaveCommandEvidence(ctx, "s", "g", conflict.ManagerInstanceID, []domain.TrackedCommand{conflict}, nil, false); err != nil {
					t.Fatal(err)
				}
			case "newer_snapshot":
				newer := events[1]
				newer.Revision = 4
				if err := r.SaveCommandEvidence(ctx, "s", "g", newer.ManagerInstanceID, []domain.TrackedCommand{newer}, nil, false); err != nil {
					t.Fatal(err)
				}
			}
			changed, _ := r.RestoreCommandHistory(ctx, owner, events[0].ManagerInstanceID, events)
			d, _ := r.CommandDetail(ctx, "history")
			if changed || !d.Trace.HistoryGap {
				t.Fatal("unproven gap cleared")
			}
		})
	}
}
