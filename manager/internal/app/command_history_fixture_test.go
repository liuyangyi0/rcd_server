package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"rcd_manager/internal/domain"
	"testing"
)

type capturedHistoryFixture struct {
	Manager string                  `json:"manager_instance_id"`
	Gateway string                  `json:"gateway"`
	Events  []domain.TrackedCommand `json:"events"`
	Cases   []struct {
		Command     domain.PendingCommand   `json:"command"`
		Trace       domain.CommandTrace     `json:"trace"`
		Events      []domain.TrackedCommand `json:"local_events"`
		Recoverable bool                    `json:"recoverable"`
	} `json:"cases"`
}
type capturedHistoryLower struct {
	trackingLower
	fixture capturedHistoryFixture
}

func (f *capturedHistoryLower) TrackedCommandEvents(_ context.Context, _ uint64, manager string, after uint64) (domain.CommandEventBatch, error) {
	if manager != f.fixture.Manager {
		return domain.CommandEventBatch{}, fmt.Errorf("capture manager mismatch")
	}
	b := domain.CommandEventBatch{NextCursor: fmt.Sprint(after), Health: domain.CommandTrackingHealth{GatewayInstanceID: f.fixture.Gateway}}
	for _, v := range f.fixture.Events {
		if v.Revision > after {
			b.Items = append(b.Items, v)
			b.NextCursor = fmt.Sprint(v.Revision)
			if len(b.Items) == 200 {
				break
			}
		}
	}
	return b, nil
}

// Optional private capture is exported read-only on 46. It contains command
// evidence, never configurations/passwords; no fixture is committed and this
// test has no network/serial path or runtime startup.
func TestCommandHistoryCapturedProductionEvidence(t *testing.T) {
	path := os.Getenv("RCD_COMMAND_HISTORY_FIXTURE")
	if path == "" {
		t.Skip("requires private read-only 46 capture")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f capturedHistoryFixture
	if err = json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) == 0 || len(f.Events) == 0 {
		t.Fatal("empty capture is not acceptance")
	}
	for _, removeEvent := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove_event_%v", removeEvent), func(t *testing.T) {
			r := seededRuntime(t)
			ctx := context.Background()
			r.tracking = newCommandTrackingService(r.repo, f.Manager)
			for i, c := range f.Cases {
				if err := r.repo.SaveCommand(ctx, c.Command); err != nil {
					t.Fatal(err)
				}
				if err := r.repo.BeginCommandTrace(ctx, c.Command.ID, c.Trace); err != nil {
					t.Fatal(err)
				}
				events := c.Events
				if removeEvent && i == 0 {
					events = events[len(events)-1:]
				}
				if err := r.repo.SaveCommandEvidence(ctx, c.Command.SourceID, c.Trace.GatewayInstanceID, f.Manager, events, nil, true); err != nil {
					t.Fatal(err)
				}
			}
			lower := &capturedHistoryLower{fixture: f}
			target := lowerCommandTarget{client: lower, globalEpoch: 1, localEpoch: 1}
			for i := 0; i < 128; i++ {
				if _, err := r.repairCommandHistoryPage(ctx, "rcd-46", target, f.Gateway); err != nil {
					t.Fatal(err)
				}
				if r.tracking.historyRepairs["rcd-46"] == nil {
					break
				}
			}
			cleared, retained := 0, 0
			for _, c := range f.Cases {
				d, err := r.repo.CommandDetail(ctx, c.Command.ID)
				if err != nil {
					t.Fatal(err)
				}
				if d.Trace.HistoryGap == c.Recoverable {
					t.Fatalf("incorrect warning for %s: recoverable=%v gap=%v", c.Command.ID, c.Recoverable, d.Trace.HistoryGap)
				}
				if d.Command.State != c.Command.State || d.Command.SourceID != c.Command.SourceID {
					t.Fatal("repair rewrote result/target")
				}
				if c.Recoverable {
					cleared++
				} else {
					retained++
				}
			}
			if cleared == 0 || retained == 0 || lower.submitted != 0 {
				t.Fatalf("missing positive/negative proof: cleared=%d retained=%d submits=%d", cleared, retained, lower.submitted)
			}
			t.Logf("captured commands: %d repaired, %d unverifiable warnings retained", cleared, retained)
		})
	}
}
