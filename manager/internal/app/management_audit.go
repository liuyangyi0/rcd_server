package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"rcd_manager/internal/domain"
)

type managementAuditWriter func(context.Context, domain.AuditEntry) (domain.AuditEntry, error)

type managementAuditWork struct {
	entry   domain.AuditEntry // metadata only; Details lives in immutable JSON
	details []byte
	failure string
	done    chan struct{} // non-nil while precisely one attempt owns this record
}

func (w managementAuditWork) size() int {
	// Reserve space for a future error before the initial write starts.
	return len(w.entry.Kind) + len(w.entry.Actor) + len(w.entry.Target) + cap(w.details) + persistenceErrorBytes
}

// managementAudit owns immutable pending management records and their failures.
// These are audit saves, never operation/command retries. No I/O under mu.
// Existing SQLite deduplication/retention rules remain authoritative.
type managementAudit struct {
	mu        sync.Mutex
	sequence  uint64
	entries   map[uint64]managementAuditWork
	backlog   persistenceBacklog
	invalid   string
	retryDone chan struct{}
}

func (s *managementAudit) save(ctx context.Context, entry domain.AuditEntry, write managementAuditWriter) (domain.AuditEntry, error) {
	if entry.OccurredAt.IsZero() {
		entry.OccurredAt = time.Now().UTC()
	}
	details, err := json.Marshal(entry.Details)
	entry.Details = nil
	if err != nil {
		err = fmt.Errorf("encode audit details: %w", err)
		// Keep one bounded diagnostic. An invalid snapshot can never be retried
		// and must not permanently consume a slot needed by a valid operation.
		s.mu.Lock()
		s.invalid = persistenceFailure(err)
		s.backlog.dropped++
		s.mu.Unlock()
		return entry, err
	}
	work := managementAuditWork{entry: entry, details: details}
	s.mu.Lock()
	if !s.backlog.admit(len(s.entries), work.size()) {
		s.mu.Unlock()
		return entry, errors.New("management audit backlog limit exceeded; record dropped")
	}
	work.entry.Kind = strings.Clone(entry.Kind)
	work.entry.Actor = strings.Clone(entry.Actor)
	work.entry.Target = strings.Clone(entry.Target)
	work.done = make(chan struct{})
	if s.entries == nil {
		s.entries = make(map[uint64]managementAuditWork)
	}
	s.sequence++
	id := s.sequence
	s.entries[id] = work
	s.mu.Unlock()
	return s.persist(ctx, id, work, write)
}

func decodeManagementAudit(work managementAuditWork) (domain.AuditEntry, error) {
	entry := work.entry
	decoder := json.NewDecoder(bytes.NewReader(work.details))
	// JSON round trips must not round uint64 values above 2^53 through float64.
	decoder.UseNumber()
	if err := decoder.Decode(&entry.Details); err != nil {
		return entry, err
	}
	return entry, nil
}

func (s *managementAudit) persist(ctx context.Context, id uint64, work managementAuditWork, write managementAuditWriter) (domain.AuditEntry, error) {
	defer close(work.done)
	retrying := work.failure != ""
	entry, err := decodeManagementAudit(work)
	if err == nil {
		err = ctx.Err()
	}
	var saved domain.AuditEntry
	if err == nil {
		saved, err = write(ctx, entry)
	}
	if err != nil {
		work.failure, work.done = persistenceFailure(err), nil
	}
	s.mu.Lock()
	if err != nil {
		if retrying {
			// Move failed retries to the tail. Each pending record then gets
			// another turn even under continuous admission or partial failure.
			delete(s.entries, id)
			s.sequence++
			id = s.sequence
		}
		s.entries[id] = work
	} else {
		s.backlog.bytes -= work.size()
		delete(s.entries, id)
	}
	s.mu.Unlock()
	if retrying {
		return work.entry, err
	}
	// Return a separate decoded snapshot: a writer cannot mutate later retries
	// or the event sent to Web by changing the map it received.
	returnEntry, decodeErr := decodeManagementAudit(work)
	if err == nil {
		returnEntry.ID = saved.ID
		err = decodeErr
	}
	return returnEntry, err
}

type managementAuditStatus struct {
	persistenceBacklog
	pending int
	failure string
	invalid string
}

func (s *managementAudit) status() managementAuditStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := managementAuditStatus{persistenceBacklog: s.backlog, pending: len(s.entries), invalid: s.invalid}
	var first uint64
	for id, work := range s.entries {
		if work.failure == "" {
			continue
		}
		if first == 0 || id < first {
			first, result.failure = id, work.failure
		}
	}
	return result
}

// Include the permanent encoding diagnostic in the local failure summary.
// System metrics count only actual pending writes as retryable work.
func (s *managementAudit) state() (dirty int, health string) {
	status := s.status()
	if status.invalid != "" {
		return status.pending + 1, strings.TrimSpace(status.failure + " " + status.invalid)
	}
	return status.pending, status.failure
}

func (s *managementAudit) retry(ctx context.Context, write managementAuditWriter) bool {
	return s.retryBatch(ctx, write, persistenceBatchSize)
}

func (s *managementAudit) retryBatch(ctx context.Context, write managementAuditWriter, limit int) bool {
	s.mu.Lock()
	if s.retryDone != nil || len(s.entries) == 0 || ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	ids := make([]uint64, 0, len(s.entries))
	for id, work := range s.entries {
		if work.done == nil {
			ids = append(ids, id)
		}
	}
	s.retryDone = make(chan struct{})
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		close(s.retryDone)
		s.retryDone = nil
		s.mu.Unlock()
	}()

	// Do not consume new arrivals or a requeued failure in the same pass.
	slices.Sort(ids)
	persisted := false
	for _, id := range ids[:min(len(ids), limit)] {
		if ctx.Err() != nil {
			break
		}
		s.mu.Lock()
		work := s.entries[id]
		work.done = make(chan struct{})
		s.entries[id] = work
		s.mu.Unlock()
		if _, err := s.persist(ctx, id, work, write); err == nil {
			persisted = true
		}
	}
	return persisted
}

// drain waits for the attempts already admitted at the shutdown boundary, then
// retries failures within the caller's deadline. It does not seal admission;
// the application must quiesce producers before shutdown, as for other queues.
func (s *managementAudit) drain(ctx context.Context, write managementAuditWriter) bool {
	s.mu.Lock()
	waiting := make([]chan struct{}, 0, len(s.entries))
	if s.retryDone != nil {
		waiting = append(waiting, s.retryDone)
	}
	for _, work := range s.entries {
		if work.done != nil {
			waiting = append(waiting, work.done)
		}
	}
	s.mu.Unlock()
	for _, done := range waiting {
		select {
		case <-done:
		case <-ctx.Done():
			return false
		}
	}
	return s.retryBatch(ctx, write, persistenceMaxRecords)
}
