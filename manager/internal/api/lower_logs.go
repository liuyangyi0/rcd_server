package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"rcd_manager/internal/domain"
)

const (
	maxLowerLogCompressedBody    = 1 << 20
	maxLowerLogDecompressedBody  = 10 << 20
	maxLowerLogEvents            = 500
	maxLowerLogMessageBytes      = 16 << 10
	maxLowerLogEventJSONBytes    = 64 << 10
	maxLowerLogConcurrentIngests = 24
	lowerLogReadTimeout          = 10 * time.Second
)

var lowerLogMaxTimestampSample = time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)

type LowerLogEvent = domain.LowerLogEvent
type LowerLogBatch = domain.LowerLogBatch
type LowerLogAck = domain.LowerLogAck
type LowerLogRequest = domain.LowerLogRequest
type LowerLogItem = domain.LowerLogItem
type LowerLogPage = domain.LowerLogPage
type LowerLogSequenceError = domain.LowerLogSequenceError

type LowerLogsService interface {
	IngestLowerLogs(context.Context, LowerLogBatch) (LowerLogAck, error)
	ListLowerLogs(context.Context, LowerLogRequest) (LowerLogPage, error)
}

func (h *Handler) lowerLogRoutes() {
	h.mux.HandleFunc("POST /api/v1/lower-ingest/logs", h.ingestLowerLogs)
	h.mux.HandleFunc("GET /api/v1/lower-logs", h.listLowerLogs)
}

func (h *Handler) ingestLowerLogs(w http.ResponseWriter, r *http.Request) {
	service, ok := h.service.(LowerLogsService)
	if !ok {
		writeError(w, http.StatusNotImplemented, "unsupported", "central lower log ingestion is unavailable", nil)
		return
	}
	if h.logKeys != nil && !h.logKeys.acceptsHeaders(r.Header, h.now()) {
		_ = rejectLogSender(w)
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json", nil)
		return
	}
	encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" && encoding != "gzip" {
		writeError(w, http.StatusUnsupportedMediaType, "encoding_unsupported", "Content-Encoding must be identity or gzip", nil)
		return
	}
	if h.logIngestSlots != nil {
		select {
		case h.logIngestSlots <- struct{}{}:
			defer func() { <-h.logIngestSlots }()
		default:
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "too_many_requests", "log ingestion is busy, retry later", nil)
			return
		}
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(lowerLogReadTimeout))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()

	var batch LowerLogBatch
	if err := h.decodeLowerLogBatch(w, r, encoding, &batch); err != nil {
		return
	}
	if err := validateLowerLogBatch(batch); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_log_batch", err.Error(), nil)
		return
	}
	value, err := service.IngestLowerLogs(r.Context(), batch)
	if err != nil {
		var sequence *LowerLogSequenceError
		if errors.As(err, &sequence) {
			writeError(w, http.StatusConflict, "log_sequence_gap", sequence.Error(), map[string]uint64{
				"expected_sequence": sequence.Expected, "actual_sequence": sequence.Actual,
			})
			return
		}
		h.respond(w, nil, err, http.StatusOK)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.respond(w, value, nil, http.StatusOK)
}

func (h *Handler) listLowerLogs(w http.ResponseWriter, r *http.Request) {
	service, ok := h.service.(LowerLogsService)
	if !ok {
		writeError(w, http.StatusNotImplemented, "unsupported", "central lower log storage is unavailable", nil)
		return
	}
	request := LowerLogRequest{
		CommandAttempts: r.URL.Query().Get("command_attempts"),
		SourceID:        strings.TrimSpace(r.URL.Query().Get("source_id")),
		Level:           strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("level"))),
		PortID:          r.URL.Query().Get("port_id"), DeviceID: r.URL.Query().Get("device_id"),
		Query: r.URL.Query().Get("q"), Limit: 100,
	}
	if request.SourceID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "source_id is required", nil)
		return
	}
	if request.CommandAttempts != "" && request.CommandAttempts != "all" && request.CommandAttempts != "retried" && request.CommandAttempts != "three" {
		writeError(w, http.StatusBadRequest, "invalid_request", "command_attempts must be all, retried or three", nil)
		return
	}
	if request.Level != "" && !validLowerLogLevel(request.Level) {
		writeError(w, http.StatusBadRequest, "invalid_request", "level must be TRACE, DEBUG, INFO, WARN or ERROR", nil)
		return
	}
	var err error
	if raw := r.URL.Query().Get("limit"); raw != "" {
		request.Limit, err = strconv.Atoi(raw)
		if err != nil || request.Limit < 1 || request.Limit > 1000 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be between 1 and 1000", nil)
			return
		}
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		request.Offset, err = strconv.Atoi(raw)
		if err != nil || request.Offset < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "offset must be non-negative", nil)
			return
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("from")); raw != "" {
		request.From, err = time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "from must be an RFC3339 timestamp", nil)
			return
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("to")); raw != "" {
		request.To, err = time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "to must be an RFC3339 timestamp", nil)
			return
		}
	}
	if !request.From.IsZero() && !request.To.IsZero() && request.From.After(request.To) {
		writeError(w, http.StatusBadRequest, "invalid_request", "from must not be after to", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	value, err := service.ListLowerLogs(r.Context(), request)
	h.respond(w, value, err, http.StatusOK)
}

func (h *Handler) decodeLowerLogBatch(w http.ResponseWriter, r *http.Request, encoding string, target *LowerLogBatch) error {
	compressed := http.MaxBytesReader(w, r.Body, maxLowerLogCompressedBody)
	var reader io.Reader = compressed
	if encoding == "gzip" {
		gzipReader, err := gzip.NewReader(compressed)
		if err != nil {
			writeLowerLogReadError(w, err, false, true)
			return err
		}
		defer gzipReader.Close()
		reader = gzipReader
	}
	limited := &io.LimitedReader{R: reader, N: maxLowerLogDecompressedBody + 1}
	payload, err := io.ReadAll(limited)
	if err != nil {
		writeLowerLogReadError(w, err, limited.N <= 0, encoding == "gzip")
		return err
	}
	if len(payload) > maxLowerLogDecompressedBody || limited.N <= 0 {
		err := errors.New("decompressed log batch too large")
		writeError(w, http.StatusRequestEntityTooLarge, "log_batch_too_large", err.Error(), nil)
		return err
	}

	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	// Read only the envelope until the signature is verified. A compressed
	// array of empty objects must not allocate millions of LowerLogEvents.
	var envelope struct {
		SourceID      string          `json:"source_id"`
		BootID        string          `json:"boot_id"`
		FirstSequence uint64          `json:"first_sequence"`
		Events        json.RawMessage `json:"events"`
	}
	if err := decoder.Decode(&envelope); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("request body must contain one JSON value")
		}
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
		return err
	}
	if h.logKeys != nil {
		digest := sha256.Sum256(payload)
		if !h.logKeys.verify(r.Header, envelope.SourceID, digest[:], h.now()) {
			return rejectLogSender(w)
		}
	}
	*target = LowerLogBatch{SourceID: envelope.SourceID, BootID: envelope.BootID, FirstSequence: envelope.FirstSequence}
	events := json.NewDecoder(bytes.NewReader(envelope.Events))
	events.DisallowUnknownFields()
	if start, err := events.Token(); err != nil || start != json.Delim('[') {
		err = errors.New("events must be an array")
		writeError(w, http.StatusUnprocessableEntity, "invalid_log_batch", err.Error(), nil)
		return err
	}
	for events.More() {
		if len(target.Events) == maxLowerLogEvents {
			err := errors.New("too many log events")
			writeError(w, http.StatusUnprocessableEntity, "invalid_log_batch", err.Error(), nil)
			return err
		}
		var event LowerLogEvent
		if err := events.Decode(&event); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
			return err
		}
		target.Events = append(target.Events, event)
	}
	return nil
}

func writeLowerLogReadError(w http.ResponseWriter, err error, decompressedTooLarge, isGzip bool) {
	if decompressedTooLarge {
		writeError(w, http.StatusRequestEntityTooLarge, "log_batch_too_large", "decompressed log batch too large", nil)
		return
	}
	var limitErr *http.MaxBytesError
	if errors.As(err, &limitErr) {
		writeError(w, http.StatusRequestEntityTooLarge, "log_batch_too_large", "compressed log batch too large", nil)
		return
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		writeError(w, http.StatusRequestTimeout, "request_timeout", "request body read timed out", nil)
		return
	}
	if isGzip {
		writeError(w, http.StatusBadRequest, "invalid_gzip", err.Error(), nil)
		return
	}
	writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
}

func rejectLogSender(w http.ResponseWriter) error {
	err := errors.New("log sender verification failed")
	writeError(w, http.StatusUnauthorized, "log_sender_unverified", err.Error(), nil)
	return err
}

func validateLowerLogBatch(batch LowerLogBatch) error {
	if batch.SourceID == "" || len(batch.SourceID) > 128 || strings.IndexFunc(batch.SourceID, func(r rune) bool { return r < 0x20 }) >= 0 {
		return errors.New("source_id must contain 1..128 printable characters")
	}
	if batch.BootID == "" || len(batch.BootID) > 128 || strings.IndexFunc(batch.BootID, func(r rune) bool { return r < 0x20 }) >= 0 {
		return errors.New("boot_id must contain 1..128 printable characters")
	}
	if batch.FirstSequence == 0 || len(batch.Events) == 0 || len(batch.Events) > maxLowerLogEvents {
		return errors.New("events must contain 1..500 records and first_sequence must be positive")
	}
	if uint64(len(batch.Events)-1) > math.MaxUint64-batch.FirstSequence {
		return errors.New("batch sequence range overflows uint64")
	}
	type persistedLowerLogEvent struct {
		SourceID   string         `json:"source_id"`
		BootID     string         `json:"boot_id"`
		Sequence   uint64         `json:"sequence"`
		Timestamp  time.Time      `json:"timestamp"`
		ReceivedAt time.Time      `json:"received_at"`
		Level      string         `json:"level"`
		Component  string         `json:"component"`
		PortID     string         `json:"port_id,omitempty"`
		DeviceID   string         `json:"device_id,omitempty"`
		Message    string         `json:"message"`
		Fields     map[string]any `json:"fields,omitempty"`
	}
	for index, event := range batch.Events {
		expected := batch.FirstSequence + uint64(index)
		if event.SourceID != batch.SourceID || event.BootID != batch.BootID || event.Sequence != expected {
			return fmt.Errorf("event %d identity or sequence does not match batch", index)
		}
		if event.Timestamp.IsZero() || !validLowerLogLevel(strings.ToUpper(event.Level)) {
			return fmt.Errorf("event %d has invalid timestamp or level", index)
		}
		if len(event.Component) > 256 || len(event.PortID) > 256 || len(event.DeviceID) > 128 || len(event.Message) > maxLowerLogMessageBytes {
			return fmt.Errorf("event %d exceeds field length limits", index)
		}
		if len(event.Fields) > 64 {
			return fmt.Errorf("event %d has too many structured fields", index)
		}
		encoded, err := json.Marshal(persistedLowerLogEvent{
			SourceID:   event.SourceID,
			BootID:     event.BootID,
			Sequence:   event.Sequence,
			Timestamp:  event.Timestamp.UTC(),
			ReceivedAt: lowerLogMaxTimestampSample,
			Level:      strings.ToUpper(event.Level),
			Component:  event.Component,
			PortID:     event.PortID,
			DeviceID:   event.DeviceID,
			Message:    event.Message,
			Fields:     event.Fields,
		})
		if err != nil || len(encoded) > maxLowerLogEventJSONBytes {
			return fmt.Errorf("event %d exceeds %d-byte encoded size limit", index, maxLowerLogEventJSONBytes)
		}
	}
	return nil
}

func validLowerLogLevel(value string) bool {
	switch strings.ToUpper(value) {
	case "TRACE", "DEBUG", "INFO", "WARN", "ERROR":
		return true
	default:
		return false
	}
}
