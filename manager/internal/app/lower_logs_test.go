package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"rcd_manager/internal/api"
	"rcd_manager/internal/domain"
	"rcd_manager/internal/lowerlogs"
)

func TestLowerLogIngestIsIdempotentAndRejectsSequenceGaps(t *testing.T) {
	runtime := seededRuntime(t)
	logStore, err := lowerlogs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runtime.lowerLogs = lowerlogs.NewService(runtime.repo, logStore, nil)
	now := time.Now().UTC()
	batch := api.LowerLogBatch{SourceID: "source-a", BootID: "boot-a", FirstSequence: 1, Events: []api.LowerLogEvent{
		{SourceID: "source-a", BootID: "boot-a", Sequence: 1, Timestamp: now, Level: "INFO", Component: "serial", PortID: "/dev/ttyWCH0", DeviceID: "11", Message: "poll ok"},
		{SourceID: "source-a", BootID: "boot-a", Sequence: 2, Timestamp: now.Add(time.Millisecond), Level: "ERROR", Component: "serial", PortID: "/dev/ttyWCH0", DeviceID: "13", Message: "timeout"},
	}}
	ack, err := runtime.IngestLowerLogs(context.Background(), batch)
	if err != nil || ack.AcceptedThrough != 2 {
		t.Fatalf("first ack=%#v err=%v", ack, err)
	}
	ack, err = runtime.IngestLowerLogs(context.Background(), batch)
	if err != nil || ack.AcceptedThrough != 2 {
		t.Fatalf("retry ack=%#v err=%v", ack, err)
	}
	page, err := runtime.ListLowerLogs(context.Background(), api.LowerLogRequest{SourceID: "source-a", Level: "ERROR", Query: "TIME", Limit: 10})
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Sequence != 2 {
		t.Fatalf("page=%#v err=%v", page, err)
	}

	gap := api.LowerLogBatch{SourceID: "source-a", BootID: "boot-a", FirstSequence: 4, Events: []api.LowerLogEvent{
		{SourceID: "source-a", BootID: "boot-a", Sequence: 4, Timestamp: now, Level: "WARN", Component: "test", Message: "gap"},
	}}
	_, err = runtime.IngestLowerLogs(context.Background(), gap)
	var sequence *api.LowerLogSequenceError
	if !errors.As(err, &sequence) || sequence.Expected != 3 || sequence.Actual != 4 {
		t.Fatalf("gap error=%v", err)
	}
}

func TestLowerLogIngestRejectsUnknownSource(t *testing.T) {
	runtime := seededRuntime(t)
	logStore, err := lowerlogs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runtime.lowerLogs = lowerlogs.NewService(runtime.repo, logStore, nil)
	_, err = runtime.IngestLowerLogs(context.Background(), api.LowerLogBatch{SourceID: "missing", BootID: "boot", FirstSequence: 1,
		Events: []api.LowerLogEvent{{SourceID: "missing", BootID: "boot", Sequence: 1, Timestamp: time.Now().UTC(), Level: "INFO", Message: "x"}}})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("error=%v, want not found", err)
	}
}

func TestLowerLogIngestSmallerReplayDoesNotRewindCursor(t *testing.T) {
	runtime := seededRuntime(t)
	files, err := lowerlogs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var notified []uint64
	runtime.lowerLogs = lowerlogs.NewService(runtime.repo, files, func(_ string, n uint64) {
		notified = append(notified, n)
	})
	post := func(first, last uint64) api.LowerLogAck {
		t.Helper()
		batch := api.LowerLogBatch{SourceID: "source-a", BootID: "boot", FirstSequence: first}
		for seq := first; seq <= last; seq++ {
			batch.Events = append(batch.Events, api.LowerLogEvent{
				SourceID: batch.SourceID, BootID: batch.BootID, Sequence: seq,
				Timestamp: time.Now().UTC(), Level: "INFO", Message: "retry",
			})
		}
		ack, err := runtime.IngestLowerLogs(ctx, batch)
		if err != nil || ack.AcceptedThrough != last || ack.SourceID != batch.SourceID || ack.BootID != batch.BootID {
			t.Fatalf("post %d..%d ack=%#v err=%v", first, last, ack, err)
		}
		return ack
	}

	initial := post(1, 100)
	for seq := uint64(1); seq <= 80; seq += 20 {
		if ack := post(seq, seq+19); !ack.ReceivedAt.Equal(initial.ReceivedAt) {
			t.Fatalf("duplicate refreshed received time: %#v", ack)
		}
	}
	cursor, err := runtime.repo.GetLowerLogCursor(ctx, "source-a", "boot")
	if err != nil || cursor.AcceptedThrough != 100 || !cursor.UpdatedAt.Equal(initial.ReceivedAt) {
		t.Fatalf("cursor changed on replay: %#v err=%v", cursor, err)
	}
	post(81, 101)
	if len(notified) != 2 || notified[0] != 100 || notified[1] != 101 {
		t.Fatalf("unexpected notifications: %v", notified)
	}
	page, err := runtime.ListLowerLogs(ctx, api.LowerLogRequest{SourceID: "source-a", Limit: 101})
	if err != nil || page.Total != 101 {
		t.Fatalf("total=%d err=%v", page.Total, err)
	}
}

func TestLowerLogIngestValidatesEventIdentityAndContiguousSequence(t *testing.T) {
	runtime := seededRuntime(t)
	logStore, err := lowerlogs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runtime.lowerLogs = lowerlogs.NewService(runtime.repo, logStore, nil)
	now := time.Now().UTC()
	invalidBatches := []struct {
		name  string
		batch api.LowerLogBatch
	}{
		{
			name: "mismatched_source_id",
			batch: api.LowerLogBatch{SourceID: "source-a", BootID: "boot-a", FirstSequence: 1, Events: []api.LowerLogEvent{
				{SourceID: "source-b", BootID: "boot-a", Sequence: 1, Timestamp: now, Level: "INFO", Message: "bad source"},
			}},
		},
		{
			name: "mismatched_boot_id",
			batch: api.LowerLogBatch{SourceID: "source-a", BootID: "boot-a", FirstSequence: 1, Events: []api.LowerLogEvent{
				{SourceID: "source-a", BootID: "boot-b", Sequence: 1, Timestamp: now, Level: "INFO", Message: "bad boot"},
			}},
		},
		{
			name: "gap_within_batch",
			batch: api.LowerLogBatch{SourceID: "source-a", BootID: "boot-a", FirstSequence: 1, Events: []api.LowerLogEvent{
				{SourceID: "source-a", BootID: "boot-a", Sequence: 1, Timestamp: now, Level: "INFO", Message: "one"},
				{SourceID: "source-a", BootID: "boot-a", Sequence: 3, Timestamp: now, Level: "INFO", Message: "three"},
			}},
		},
		{
			name: "duplicate_sequence_in_batch",
			batch: api.LowerLogBatch{SourceID: "source-a", BootID: "boot-a", FirstSequence: 1, Events: []api.LowerLogEvent{
				{SourceID: "source-a", BootID: "boot-a", Sequence: 1, Timestamp: now, Level: "INFO", Message: "one"},
				{SourceID: "source-a", BootID: "boot-a", Sequence: 1, Timestamp: now, Level: "INFO", Message: "dup"},
			}},
		},
	}
	for _, tc := range invalidBatches {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := runtime.IngestLowerLogs(context.Background(), tc.batch); !errors.Is(err, domain.ErrInvalid) {
				t.Fatalf("got err=%v, want ErrInvalid", err)
			}
		})
	}
}
