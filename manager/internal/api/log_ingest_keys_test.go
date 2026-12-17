package api

import (
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLowerLogEventAndExpandedBodyBounds(t *testing.T) {
	service := &lowerLogFakeService{fakeService: &fakeService{}}
	handler := New(service, Options{})
	batch := LowerLogBatch{SourceID: "a", BootID: "b", FirstSequence: 1}
	for i := 0; i <= maxLowerLogEvents; i++ {
		batch.Events = append(batch.Events, LowerLogEvent{SourceID: "a", BootID: "b", Sequence: uint64(i + 1), Level: "INFO", Timestamp: time.Now().UTC()})
	}
	for _, tc := range []struct{ count, padding, want int }{{500, 0, 200}, {501, 0, 422}, {1, maxLowerLogDecompressedBody, 413}} {
		part := batch
		part.Events = batch.Events[:tc.count]
		body, err := json.Marshal(part)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		g := gzip.NewWriter(&buf)
		if _, err := g.Write(append(body, bytes.Repeat([]byte(" "), tc.padding)...)); err != nil {
			t.Fatal(err)
		}
		if err := g.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/lower-ingest/logs", &buf)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want || len(service.batch.Events) != 500 {
			t.Fatalf("count=%d padding=%d result=%d %s", tc.count, tc.padding, rec.Code, rec.Body)
		}
	}
}

func TestLogSenderSharedVectorAndFailClosed(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys")
	const id = "test-source"
	line := id + "=" + strings.Repeat("ab", 32)
	h := http.Header{}
	h.Set("X-RCD-Log-Time", "1700000000")
	h.Set("X-RCD-Log-Signature", "d86df167879c3c035fa5c955e39bebb44eeb39a771b8461f3a6b744e541b59eb")
	digest := sha256.Sum256([]byte(`{"source_id":"test-source"}`))
	at := time.Unix(1700000000, 0)
	for _, data := range []string{"missing", "", "invalid", line + "\n" + line, line + "\nwrong=secret"} {
		if data != "missing" {
			if err := os.WriteFile(file, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		keys, err := LoadLogIngestKeys(file)
		if err == nil || strings.Contains(err.Error(), "secret") || keys == nil || keys.verify(h, id, digest[:], at) {
			t.Fatal("invalid file did not block all senders or leaked the input")
		}
	}
	if err := os.WriteFile(file, []byte("# fixture\n"+line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	keys, err := LoadLogIngestKeys(file)
	if err != nil || !keys.verify(h, id, digest[:], at) || keys.verify(h, "other", digest[:], at) ||
		keys.verify(h, id, digest[:], at.Add(301*time.Second)) || keys.verify(h, id, digest[:], at.Add(-301*time.Second)) {
		t.Fatal("unexpected signature or sender scope")
	}
	h.Add("X-RCD-Log-Time", "1700000000")
	if keys.verify(h, id, digest[:], at) {
		t.Fatal("duplicate header accepted")
	}
}

func TestLogIngestChecksExactJSONBeforePersistence(t *testing.T) {
	key := bytes.Repeat([]byte{0xab}, 32)
	keys := &LogIngestKeys{bySource: map[string][]byte{"a": key}}
	body := []byte(`{"source_id":"a","boot_id":"b","first_sequence":1,"events":[{"source_id":"a","boot_id":"b","sequence":1,"timestamp":"2026-12-12T01:00:00Z","level":"INFO","message":"ok"}]}`)
	digest := sha256.Sum256(body)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("rcd-log-v1\n1700000000\n"))
	mac.Write(digest[:])
	signature := hex.EncodeToString(mac.Sum(nil))
	for _, tc := range []struct {
		name                       string
		signed, modified, compress bool
		want                       int
	}{
		{"unsigned", false, false, false, 401},
		{"changed", true, true, false, 401},
		{"signed", true, false, false, 200},
		{"gzip", true, false, true, 200},
		{"gzip changed", true, true, true, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &lowerLogFakeService{fakeService: &fakeService{}}
			handler := New(service, Options{LogKeys: keys, Now: func() time.Time { return time.Unix(1700000000, 0) }})
			payload := body
			if tc.modified {
				payload = bytes.ReplaceAll(body, []byte("ok"), []byte("changed"))
			}
			if tc.compress {
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				if _, err := gz.Write(payload); err != nil {
					t.Fatal(err)
				}
				if err := gz.Close(); err != nil {
					t.Fatal(err)
				}
				payload = buf.Bytes()
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/lower-ingest/logs", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			if tc.compress {
				req.Header.Set("Content-Encoding", "gzip")
			}
			if tc.signed {
				req.Header.Set("X-RCD-Log-Time", "1700000000")
				req.Header.Set("X-RCD-Log-Signature", signature)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want || (service.batch.SourceID == "a") != (tc.want == 200) {
				t.Fatalf("status %d %s", rec.Code, rec.Body)
			}
		})
	}
}
