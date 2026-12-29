package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type lowerLogFakeService struct {
	*fakeService
	batch   LowerLogBatch
	calls   int
	err     error
	request LowerLogRequest
}

func (f *lowerLogFakeService) IngestLowerLogs(_ context.Context, batch LowerLogBatch) (LowerLogAck, error) {
	f.calls++
	f.batch = batch
	if f.err != nil {
		return LowerLogAck{}, f.err
	}
	return LowerLogAck{SourceID: batch.SourceID, BootID: batch.BootID, AcceptedThrough: batch.Events[len(batch.Events)-1].Sequence, ReceivedAt: time.Now().UTC()}, nil
}

func (f *lowerLogFakeService) ListLowerLogs(_ context.Context, request LowerLogRequest) (LowerLogPage, error) {
	f.request = request
	return LowerLogPage{Limit: request.Limit, Offset: request.Offset, PushState: "stored"}, nil
}

func TestLowerLogCommandAttemptFilters(t *testing.T) {
	service := &lowerLogFakeService{fakeService: &fakeService{}}
	handler := New(service, Options{})
	for _, value := range []string{"all", "retried", "three", "invalid"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/lower-logs?source_id=a&limit=25&offset=25&command_attempts="+value, nil))
		if value == "invalid" {
			if response.Code != http.StatusBadRequest {
				t.Fatal(response.Code)
			}
		} else if response.Code != http.StatusOK || service.request.CommandAttempts != value || service.request.Offset != 25 {
			t.Fatalf("status=%d request=%+v", response.Code, service.request)
		}
	}
}

func TestLowerLogIngestAcceptsGzipAndReturnsAck(t *testing.T) {
	service := &lowerLogFakeService{fakeService: &fakeService{}}
	handler := New(service, Options{})
	batch := LowerLogBatch{SourceID: "source-a", BootID: "boot", FirstSequence: 1, Events: []LowerLogEvent{{
		SourceID: "source-a", BootID: "boot", Sequence: 1, Timestamp: time.Now().UTC(), Level: "INFO", Component: "test", Message: "hello",
	}}}
	var body bytes.Buffer
	writer := gzip.NewWriter(&body)
	if err := json.NewEncoder(writer).Encode(batch); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/lower-ingest/logs", &body)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Content-Encoding", "gzip")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.batch.SourceID != "source-a" {
		t.Fatalf("status=%d body=%s batch=%#v", response.Code, response.Body.String(), service.batch)
	}
}

func TestLowerLogIngestMapsSequenceGapToConflict(t *testing.T) {
	service := &lowerLogFakeService{fakeService: &fakeService{}, err: &LowerLogSequenceError{Expected: 3, Actual: 4}}
	handler := New(service, Options{})
	batch := LowerLogBatch{SourceID: "source-a", BootID: "boot", FirstSequence: 4, Events: []LowerLogEvent{{
		SourceID: "source-a", BootID: "boot", Sequence: 4, Timestamp: time.Now().UTC(), Level: "WARN", Message: "gap",
	}}}
	body, _ := json.Marshal(batch)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/lower-ingest/logs", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusConflict || !bytes.Contains(response.Body.Bytes(), []byte("log_sequence_gap")) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestLowerLogIngestHardeningChecks(t *testing.T) {
	t.Run("case-insensitive Content-Type accepted", func(t *testing.T) {
		service := &lowerLogFakeService{fakeService: &fakeService{}}
		handler := New(service, Options{})
		batch := LowerLogBatch{SourceID: "source-a", BootID: "boot", FirstSequence: 1, Events: []LowerLogEvent{{
			SourceID: "source-a", BootID: "boot", Sequence: 1, Timestamp: time.Now().UTC(), Level: "INFO", Message: "ok",
		}}}
		body, _ := json.Marshal(batch)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/lower-ingest/logs", bytes.NewReader(body))
		req.Header.Set("Content-Type", "Application/JSON; charset=utf-8")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || service.calls != 1 {
			t.Fatalf("status=%d calls=%d body=%s", rec.Code, service.calls, rec.Body.String())
		}
	})

	t.Run("FirstSequence uint64 overflow rejected before service", func(t *testing.T) {
		service := &lowerLogFakeService{fakeService: &fakeService{}}
		handler := New(service, Options{})
		batch := LowerLogBatch{
			SourceID:      "source-a",
			BootID:        "boot",
			FirstSequence: math.MaxUint64,
			Events: []LowerLogEvent{
				{SourceID: "source-a", BootID: "boot", Sequence: math.MaxUint64, Timestamp: time.Now().UTC(), Level: "INFO", Message: "a"},
				{SourceID: "source-a", BootID: "boot", Sequence: 0, Timestamp: time.Now().UTC(), Level: "INFO", Message: "b"},
			},
		}
		body, _ := json.Marshal(batch)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/lower-ingest/logs", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnprocessableEntity || service.calls != 0 {
			t.Fatalf("overflow status=%d calls=%d body=%s", rec.Code, service.calls, rec.Body.String())
		}
	})

	t.Run("oversized event Fields rejected with 422 before store append", func(t *testing.T) {
		service := &lowerLogFakeService{fakeService: &fakeService{}}
		handler := New(service, Options{})
		batch := LowerLogBatch{
			SourceID:      "source-a",
			BootID:        "boot",
			FirstSequence: 1,
			Events: []LowerLogEvent{{
				SourceID:  "source-a",
				BootID:    "boot",
				Sequence:  1,
				Timestamp: time.Now().UTC(),
				Level:     "INFO",
				Message:   "ok",
				Fields:    map[string]any{"blob": strings.Repeat("x", maxLowerLogEventJSONBytes)},
			}},
		}
		body, _ := json.Marshal(batch)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/lower-ingest/logs", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnprocessableEntity || service.calls != 0 {
			t.Fatalf("oversized Fields status=%d calls=%d body=%s", rec.Code, service.calls, rec.Body.String())
		}
	})

	t.Run("compressed body exceeding 1 MiB returns 413", func(t *testing.T) {
		service := &lowerLogFakeService{fakeService: &fakeService{}}
		handler := New(service, Options{})
		oversized := bytes.Repeat([]byte(" "), maxLowerLogCompressedBody+16)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/lower-ingest/logs", bytes.NewReader(oversized))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge || service.calls != 0 {
			t.Fatalf("oversized compressed status=%d calls=%d body=%s", rec.Code, service.calls, rec.Body.String())
		}
	})

	t.Run("concurrency limiter accommodates MaxSources burst and returns 429 when full", func(t *testing.T) {
		if maxLowerLogConcurrentIngests < 20 {
			t.Fatalf("maxLowerLogConcurrentIngests = %d, want >= 20 (MaxSources)", maxLowerLogConcurrentIngests)
		}
		service := &lowerLogFakeService{fakeService: &fakeService{}}
		h := &Handler{service: service, now: time.Now, logIngestSlots: make(chan struct{}, 1)}
		h.logIngestSlots <- struct{}{}
		batch := LowerLogBatch{SourceID: "source-a", BootID: "boot", FirstSequence: 1, Events: []LowerLogEvent{{
			SourceID: "source-a", BootID: "boot", Sequence: 1, Timestamp: time.Now().UTC(), Level: "INFO", Message: "ok",
		}}}
		body, _ := json.Marshal(batch)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/lower-ingest/logs", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ingestLowerLogs(rec, req)
		if rec.Code != http.StatusTooManyRequests || service.calls != 0 {
			t.Fatalf("busy ingest status=%d calls=%d body=%s", rec.Code, service.calls, rec.Body.String())
		}
	})
}
