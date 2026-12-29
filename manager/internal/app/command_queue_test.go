package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"rcd_manager/internal/domain"
	"rcd_manager/internal/opc"
	"rcd_manager/internal/store"
)

func awaitQueueCondition(t *testing.T, condition func() bool) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(until) {
			t.Fatal("queue condition timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestQueuedReconnectDuringLegacyBaselinePreservesNewHead(t *testing.T) {
	for _, sweep := range []bool{false, true} {
		t.Run(fmt.Sprint("sweep=", sweep), func(t *testing.T) {
			r := seededRuntime(t)
			if err := r.openSession("s"); err != nil {
				t.Fatal(err)
			}
			key := testKey("COM1_Send")
			client := &fakeLowerClient{writeStatus: domain.StatusGood}
			r.mu.Lock()
			installTestLower(r, "source-a", lowerHandle{client: client, generation: 1, cancel: func() {}})
			r.statuses["source-a"] = connectedStatus("source-a", 1)
			r.mu.Unlock()
			primeWriteAck(r, "source-a", "COM1", 1)
			client.legacyBaselineHook = func() {
				client.legacyBaselineHook = nil
				old, ok := r.routes.PendingCommand("source-a", "COM1")
				if !ok {
					t.Fatal("missing preflight command")
				}
				r.OnLowerStatus(connectedStatus("source-a", 2))
				primeWriteAck(r, "source-a", "COM1", 2)
				if status, err := r.WriteCommand(context.Background(), "s", key, "1109"); err != nil || !status.IsGood() {
					t.Fatal(status, err)
				}
				if sweep {
					r.sweepExpiredCommands(old.StartedAt.Add(r.options.CommandPendingTTL + time.Nanosecond))
				}
			}
			if _, err := r.WriteCommand(context.Background(), "s", key, "1108"); err == nil {
				t.Fatal("preflight write crossed a connection epoch")
			}
			awaitQueueCondition(t, func() bool {
				client.mu.Lock()
				defer client.mu.Unlock()
				return client.lastWrite == "1109"
			})
			r.OnSample("source-a", key, domain.Sample{Type: domain.DataTypeString, Value: "1", StatusCode: domain.StatusGood, Epoch: 2})
			r.wg.Wait()
			if r.routes.TotalPending() != 0 {
				t.Fatal("queue did not drain")
			}
		})
	}
}

func TestQueuedReconnectBetweenClaimAndDispatchPreservesNewHead(t *testing.T) {
	for _, claimed := range []bool{true, false} {
		r, clients := deviceRuntime(t)
		_ = r.openSession("s")
		first, err := r.routes.EnqueueWrite("s", "device-one", "ttya", "ttya_Send", "01 06 00 01")
		if err != nil {
			t.Fatal(err)
		}
		stale := queuedCommandDispatch{target: lowerCommandTarget{globalEpoch: 999}}
		r.commands.register(first.ID, pendingCommandMeta{queued: &stale, ready: claimed})
		if claimed {
			if _, _, ok := r.commands.claimQueued(first.SourceID, first.Port); !ok {
				t.Fatal("claim")
			}
		}
		if st, err := r.WriteCommand(context.Background(), "s", testKey("ttya_Send"), "01 06 00 02"); err != nil || !st.IsGood() {
			t.Fatal(st, err)
		}
		if claimed {
			if _, err := r.executeQueuedWrite(first, stale); err == nil {
				t.Fatal("stale dispatch accepted")
			}
		} else {
			r.cancelDisconnectedQueued()
		}
		awaitQueueCondition(t, func() bool {
			clients["a"].recordMu.Lock()
			defer clients["a"].recordMu.Unlock()
			return clients["a"].writes == 1 && clients["a"].payload == "01 06 00 02"
		})
	}
}

func TestDisconnectCleanupDoesNotCancelNewReservationOnSamePort(t *testing.T) {
	r, _ := deviceRuntime(t)
	_ = r.openSession("sender")
	enqueue := func() {
		if st, err := r.WriteCommand(context.Background(), "sender", testKey("ttya_Send"), "01 06 00 01"); err != nil || !st.IsGood() {
			t.Fatalf("enqueue %v %v", st, err)
		}
	}
	enqueue()
	enqueue()
	snapshot := r.routes.QueuedCommands()
	if len(snapshot) != 1 {
		t.Fatalf("queued: %d", len(snapshot))
	}
	old := snapshot[0].ID
	r.commands.mu.Lock()
	r.commands.meta[old].queued.target.globalEpoch++
	r.commands.mu.Unlock()
	enqueue()
	r.cancelDisconnectedSnapshot(snapshot)
	if left := r.routes.QueuedCommands(); len(left) != 1 || left[0].ID == old {
		t.Fatalf("wrong reservation cancelled: %+v", left)
	}
}

func TestQueuedWritesPreserveEveryPayloadUntilACK(t *testing.T) {
	r, clients := deviceRuntime(t)
	_ = r.openSession("sender")
	for i := 0; i < 8; i++ {
		status, err := r.WriteCommand(context.Background(), "sender", testKey("ttya_Send"), fmt.Sprintf("01 06 00 %02X", i))
		if err != nil || !status.IsGood() {
			t.Fatalf("%v %v", status, err)
		}
	}
	if r.routes.TotalPending() != 8 {
		t.Fatal("commands not reserved")
	}
	r.closeSession("sender")
	for i := 0; i < 8; i++ {
		want := i + 1
		awaitQueueCondition(t, func() bool {
			clients["a"].recordMu.Lock()
			defer clients["a"].recordMu.Unlock()
			return clients["a"].writes == want
		})
		clients["a"].recordMu.Lock()
		payload := clients["a"].payload
		clients["a"].recordMu.Unlock()
		if payload != fmt.Sprintf("01 06 00 %02X", i) {
			t.Fatalf("mixed/reordered payload=%s", payload)
		}
		// Complete this command only after its immutable payload was dispatched.
		r.OnSample("a", testKey("ttya_Send"), domain.Sample{Type: domain.DataTypeString, Value: "1", StatusCode: domain.StatusGood, Epoch: 1})
	}
	awaitQueueCondition(t, func() bool { return r.routes.TotalPending() == 0 })
	r.wg.Wait()
	commands, total, err := r.repo.ListCommands(context.Background(), 20, 0)
	if err != nil || total != 8 {
		t.Fatalf("audit %d %v", total, err)
	}
	for _, c := range commands {
		if c.State != domain.CommandReceived {
			t.Fatalf("%+v", c)
		}
	}
}

func TestQueuedWritesDisconnectCancelsWithoutReplay(t *testing.T) {
	r, clients := deviceRuntime(t)
	_ = r.openSession("s")
	for i := 0; i < 3; i++ {
		if status, err := r.WriteCommand(context.Background(), "s", testKey("ttya_Send"), "01 06 00 01"); err != nil || !status.IsGood() {
			t.Fatal(status, err)
		}
	}
	status := connectedStatus("a", 1)
	status.Connection = opc.ConnectionDisconnected
	r.OnLowerStatus(status)
	if len(r.routes.QueuedCommands()) != 0 {
		t.Fatal("offline queue retained")
	}
	r.OnLowerStatus(connectedStatus("a", 2))
	r.sweepExpiredCommands(time.Now().Add(time.Minute))
	clients["a"].recordMu.Lock()
	defer clients["a"].recordMu.Unlock()
	if clients["a"].writes != 1 {
		t.Fatal("replayed queued controls")
	}
}

func TestQueuedWritesUnconfirmedTimeoutCancelsTail(t *testing.T) {
	r, clients := deviceRuntime(t)
	_ = r.openSession("s")
	for i := 0; i < 3; i++ {
		_, _ = r.WriteCommand(context.Background(), "s", testKey("ttya_Send"), "01 06 00 01")
	}
	r.sweepExpiredCommands(time.Now().Add(time.Minute))
	if r.routes.TotalPending() != 0 {
		t.Fatal("timeout leaked queue")
	}
	clients["a"].recordMu.Lock()
	defer clients["a"].recordMu.Unlock()
	if clients["a"].writes != 1 {
		t.Fatal("unknown outcome dispatched tail")
	}
}

func TestQueuedCommandsAreRetiredAfterRestart(t *testing.T) {
	r := seededRuntime(t)
	ctx := context.Background()
	if err := r.repo.SaveCommand(ctx, domain.PendingCommand{ID: "not-sent", SourceID: "source-a", GroupID: "line", Port: "COM1", Kind: "Write", State: domain.CommandQueued, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	after, err := NewRuntime(ctx, r.repo, RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	items, total, err := r.repo.ListCommandsFiltered(ctx, store.CommandFilter{Status: "Queued", Limit: 10})
	if err != nil || total != 0 || len(items) != 0 || after.routes.TotalPending() != 0 {
		t.Fatalf("queued restored: %+v %v", items, err)
	}
	detail, err := r.repo.CommandDetail(ctx, "not-sent")
	if err != nil || detail.Command.State != domain.CommandFailed {
		t.Fatal(detail, err)
	}
}

func TestQueuedWritesUncertainAndSentFailuresStopTailWhilePreSendFailureContinues(t *testing.T) {
	cases := []struct {
		name      string
		evidence  domain.TrackedCommand
		allowNext bool
		wantState domain.CommandState
		wantCode  domain.StatusCode
	}{
		{
			name:      "failed_pre_send_continues",
			evidence:  domain.TrackedCommand{Phase: "Failed", Error: "port_closed", SentCount: 0},
			allowNext: true,
			wantState: domain.CommandFailed,
			wantCode:  domain.StatusBadUnexpectedError,
		},
		{
			name:      "failed_ack_timeout_stops_tail",
			evidence:  domain.TrackedCommand{Phase: "Failed", Error: "ack_timeout", SentCount: 1},
			allowNext: false,
			wantState: domain.CommandTimedOut,
			wantCode:  domain.StatusBadTimeout,
		},
		{
			name:      "failed_after_send_stops_tail",
			evidence:  domain.TrackedCommand{Phase: "Failed", Error: "ack_mismatch", SentCount: 1},
			allowNext: false,
			wantState: domain.CommandFailed,
			wantCode:  domain.StatusBadUnexpectedError,
		},
		{
			name:      "sent_unconfirmed_stops_tail",
			evidence:  domain.TrackedCommand{Phase: "SentUnconfirmed", Error: "", SentCount: 1},
			allowNext: false,
			wantState: domain.CommandTimedOut,
			wantCode:  domain.StatusBadTimeout,
		},
		{
			name:      "unknown_stops_tail",
			evidence:  domain.TrackedCommand{Phase: "Unknown", Error: "serial_io_lost"},
			allowNext: false,
			wantState: domain.CommandFailed,
			wantCode:  domain.StatusBadUnexpectedError,
		},
		{
			name:      "expired_without_presend_proof_stops_tail",
			evidence:  domain.TrackedCommand{Phase: "Expired", Error: "ack_timeout"},
			allowNext: false,
			wantState: domain.CommandTimedOut,
			wantCode:  domain.StatusBadTimeout,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, clients := deviceRuntime(t)
			_ = r.openSession("s")
			for i := 0; i < 2; i++ {
				_, _ = r.WriteCommand(context.Background(), "s", testKey("ttya_Send"), "01 06 00 01")
			}
			first, _ := r.routes.PendingCommand("a", "ttya")
			if !r.commands.markTracked(first.ID) {
				t.Fatal("missing active command")
			}
			ev := tc.evidence
			ev.CommandID = first.ID
			r.acceptCommandEvidence("a", ev)
			if !tc.allowNext {
				if r.routes.TotalPending() != 0 {
					t.Fatal("uncertain result left replayable queue")
				}
			} else {
				awaitQueueCondition(t, func() bool {
					clients["a"].recordMu.Lock()
					defer clients["a"].recordMu.Unlock()
					return clients["a"].writes == 2
				})
				r.OnSample("a", testKey("ttya_Send"), domain.Sample{Type: domain.DataTypeString, Value: "1", StatusCode: domain.StatusGood, Epoch: 1})
			}
			r.wg.Wait()
			detail, err := r.repo.CommandDetail(context.Background(), first.ID)
			if err != nil || detail.Command.State != tc.wantState || detail.Command.StatusCode != tc.wantCode {
				t.Fatalf("unexpected verdict: %+v err=%v want=%s/%#x", detail.Command, err, tc.wantState, tc.wantCode)
			}
			clients["a"].recordMu.Lock()
			defer clients["a"].recordMu.Unlock()
			wantWrites := 1
			if tc.allowNext {
				wantWrites = 2
			}
			if clients["a"].writes != wantWrites {
				t.Fatalf("writes=%d want=%d", clients["a"].writes, wantWrites)
			}
		})
	}
}

func TestQueuedWritesOnlyContinueWithConfirmedPreSendExpiration(t *testing.T) {
	for _, tc := range []struct {
		reason               string
		accepted, incomplete bool
		attempts             uint32
		allowNext            bool
	}{
		{"deadline_expired_before_admission", false, false, 0, true},
		{"deadline_expired_before_send", true, false, 0, true},
		{"deadline_expired_before_send", true, true, 0, false},
		{"deadline_expired_before_send", true, false, 1, false},
		{"deadline_expired_before_admission", true, false, 0, false},
		{"command deadline expired", true, false, 0, false},
		{"deadline_expired", true, false, 1, false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			r, clients := deviceRuntime(t)
			if err := r.openSession("s"); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= 2; i++ {
				status, err := r.WriteCommand(context.Background(), "s", testKey("ttya_Send"), fmt.Sprintf("01 06 00 %02X", i))
				if err != nil || !status.IsGood() {
					t.Fatal(err, status)
				}
			}
			first, _ := r.routes.PendingCommand("a", "ttya")
			if !r.commands.markTracked(first.ID) {
				t.Fatal("missing active command")
			}
			r.acceptCommandEvidence("a", domain.TrackedCommand{
				CommandID: first.ID, Phase: "Expired", Error: tc.reason, Accepted: tc.accepted,
				AuditIncomplete: tc.incomplete, AttemptCount: tc.attempts,
			})
			r.wg.Wait()
			detail, err := r.repo.CommandDetail(context.Background(), first.ID)
			if err != nil || detail.Command.State != domain.CommandTimedOut || detail.Command.StatusCode != domain.StatusBadTimeout {
				t.Fatalf("lost original timeout: %+v, %v", detail, err)
			}
			if tc.allowNext {
				if clients["a"].writes != 2 || clients["a"].payload != "01 06 00 02" {
					t.Fatal("next command was not the original second payload")
				}
				r.OnSample("a", testKey("ttya_Send"), domain.Sample{Type: domain.DataTypeString, Value: "1", StatusCode: domain.StatusGood, Epoch: 1})
			} else if clients["a"].writes != 1 {
				t.Fatal("unsafe continuation")
			}
			if r.routes.TotalPending() != 0 {
				t.Fatal("leaked queued or active command")
			}
		})
	}
}

func TestQueuedWritesCapacityAndMaintenanceCounts(t *testing.T) {
	r, clients := deviceRuntime(t)
	_ = r.openSession("s")
	for i := 0; i < domain.CommandQueueCapacity; i++ {
		status, err := r.WriteCommand(context.Background(), "s", testKey("ttya_Send"), "01 06 00 01")
		if err != nil || !status.IsGood() {
			t.Fatal(status, err)
		}
	}
	status, _ := r.WriteCommand(context.Background(), "s", testKey("ttya_Send"), "01 06 00 02")
	if status != domain.StatusBadWaitingForResponse {
		t.Fatal("overflow accepted")
	}
	if snapshot := r.releaseSnapshot(); snapshot.PendingCommands != 64 || snapshot.Drained {
		t.Fatalf("%+v", snapshot)
	}
	clients["a"].recordMu.Lock()
	if clients["a"].writes != 1 {
		t.Fatal("parallel same-port writes")
	}
	clients["a"].recordMu.Unlock()
	r.sweepExpiredCommands(time.Now().Add(time.Minute))
	if r.routes.TotalPending() != 0 {
		t.Fatal("capacity leaked after expiration")
	}
}

func TestQueuedWriterCannotDispatchAnotherWritersHead(t *testing.T) {
	r, _ := deviceRuntime(t)
	_ = r.openSession("s")
	first, err := r.routes.EnqueueWrite("s", "device-one", "ttya", "ttya_Send", "01 06 00 01")
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.routes.EnqueueWrite("s", "device-one", "ttya", "ttya_Send", "01 06 00 02")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []domain.PendingCommand{first, second} {
		r.commands.register(c.ID, pendingCommandMeta{queued: &queuedCommandDispatch{}, ready: true})
	}
	if _, _, ok := r.commands.claimQueued(first.SourceID, first.Port, second.ID); ok {
		t.Fatal("second writer stole first command and would receive its result")
	}
	active, _, ok := r.commands.claimQueued(first.SourceID, first.Port, first.ID)
	if !ok || active.ID != first.ID {
		t.Fatal("first writer lost its queue position")
	}
	r.sweepExpiredCommands(time.Now().Add(time.Minute))
}
