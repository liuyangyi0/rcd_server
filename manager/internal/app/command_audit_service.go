package app

import (
	"context"
	"fmt"
	"sync"
	"time"

	"rcd_manager/internal/domain"
	"rcd_manager/internal/store"
)

// Command evidence is not a dispatch queue. Disk failure must never retain a
// physical-port reservation or cause a command to be submitted a second time.
// This service owns bounded, immutable audit snapshots and their retry state.
type commandAuditService struct {
	repo               *store.Repository
	managerID          string
	mu                 sync.RWMutex
	entries            map[string]commandAuditEntry
	dirty              map[string]bool
	waiting            map[string]map[string]bool
	completed          completedAuditHeap
	io                 chan struct{}
	error              string
	gap                bool
	revision           uint64
	lossGeneration     uint64
	historyGenerations map[string]uint64
}
type commandAuditEntry struct {
	detail           domain.CommandDetail
	revision         uint64
	persistenceError string
	eviction         *completedAudit // mutable only under s.mu
	gapOnly          bool            // only outstanding mutation is the source-wide gap flag
}

func newCommandAuditService(repo *store.Repository, id string) *commandAuditService {
	return &commandAuditService{
		repo: repo, managerID: id, io: make(chan struct{}, 1),
		entries: make(map[string]commandAuditEntry),
		dirty:   make(map[string]bool),
		waiting: make(map[string]map[string]bool),
	}
}

func (s *commandAuditService) put(detail domain.CommandDetail) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(detail)
}
func (s *commandAuditService) putLocked(detail domain.CommandDetail) {
	old, exists := s.entries[detail.Command.ID]
	if !exists && len(s.entries) >= commandAuditCapacity && !s.evictOldestLocked() {
		s.gap = true
		s.lossGeneration++
		s.error = "command audit memory limit reached"
		return
	}
	// A delayed acceptance save must not undo a terminal outcome.
	if exists && auditTerminal(old.detail.Command.State) && !auditTerminal(detail.Command.State) {
		detail.Command = old.detail.Command
	}
	if old.detail.Command.State == domain.CommandWaiting && detail.Command.State == domain.CommandQueued {
		detail.Command = old.detail.Command
	}
	if detail.Trace == nil {
		detail.Trace = old.detail.Trace
	}
	if old.detail.Trace != nil && old.detail.Trace.Snapshot != nil && detail.Trace != nil && (detail.Trace.Snapshot == nil || old.detail.Trace.Snapshot.Revision > detail.Trace.Snapshot.Revision) {
		detail.Trace = old.detail.Trace
	}
	if old.detail.Trace != nil && detail.Trace != nil {
		// Historical completeness is coordinator state, independent of the
		// lower snapshot revision. A stale read must neither erase a newly
		// reported gap nor resurrect one already cleared by full verification.
		// Only markHistoryGap and restoreHistory may change an existing flag.
		copied := *detail.Trace
		copied.HistoryGap = old.detail.Trace.HistoryGap
		detail.Trace = &copied
	}
	s.indexWaitingLocked(old.detail, detail)
	old.detail = detail
	s.markDirtyLocked(detail.Command.ID, old)
}
func (s *commandAuditService) detail(ctx context.Context, id string) (domain.CommandDetail, error) {
	s.mu.RLock()
	v, ok := s.entries[id]
	s.mu.RUnlock()
	if ok {
		if v.detail.Trace != nil {
			copied := *v.detail.Trace
			copied.PersistencePending, copied.PersistenceError = v.persistenceError != "", v.persistenceError
			v.detail.Trace = &copied
		}
		return v.detail, nil
	}
	return s.repo.CommandDetail(ctx, id)
}
func (s *commandAuditService) record(command domain.PendingCommand) {
	s.put(domain.CommandDetail{Command: command})
	_ = s.persist(command.ID)
}
func (s *commandAuditService) trace(command domain.PendingCommand, trace domain.CommandTrace) {
	s.put(domain.CommandDetail{Command: command, Trace: &trace})
	_ = s.persist(command.ID)
}
func (s *commandAuditService) evidence(ctx context.Context, source string, v domain.TrackedCommand) error {
	return s.mergeEvidence(ctx, source, v, false)
}

// The history lane commits the validated page and cursor together. When all
// terminal cache entries are dirty, cold data can go straight to that
// transaction. Live evidence without an upcoming page must stay in memory.
func (s *commandAuditService) mergeEvidence(ctx context.Context, source string, v domain.TrackedCommand, committingPage bool) error {
	if err := v.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	if e, ok := s.entries[v.CommandID]; ok {
		err := s.evidenceLocked(source, e.detail, v)
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()
	// A cold lookup must not straddle a successful history restoration when
	// there is no cache entry carrying its current flag. Serialize that disk
	// read with restoration, without holding the memory lock across I/O.
	select {
	case s.io <- struct{}{}:
		defer func() { <-s.io }()
	case <-ctx.Done():
		return ctx.Err()
	}
	detail, err := s.repo.CommandDetail(ctx, v.CommandID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[v.CommandID]; ok {
		detail = e.detail
	} else if committingPage && auditTerminal(detail.Command.State) && len(s.entries) >= commandAuditCapacity &&
		(len(s.completed) == 0 || s.completed[0].dirty) {
		return s.validateEvidence(source, detail, v)
	}
	return s.evidenceLocked(source, detail, v)
}
func (s *commandAuditService) validateEvidence(source string, detail domain.CommandDetail, v domain.TrackedCommand) error {
	t := detail.Trace
	if t == nil || source != detail.Command.SourceID || v.ManagerInstanceID != s.managerID || v.GatewayInstanceID != t.GatewayInstanceID || v.BootID != t.BootID || v.PortID != t.PhysicalPort || v.RequestHash != t.RequestHash {
		return fmt.Errorf("command evidence pinned target mismatch")
	}
	return nil
}
func (s *commandAuditService) evidenceLocked(source string, detail domain.CommandDetail, v domain.TrackedCommand) error {
	if err := s.validateEvidence(source, detail, v); err != nil {
		return err
	}
	t := detail.Trace
	if t.Snapshot != nil && v.Revision <= t.Snapshot.Revision {
		return nil
	}
	copied := *t
	copied.Snapshot = &v
	detail.Trace = &copied
	s.putLocked(detail)
	// Evidence is already validated in memory; availability does not depend on
	// its successful persistence. Health and detail explicitly expose the gap.
	return nil
}
func (s *commandAuditService) persist(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	select {
	case s.io <- struct{}{}:
		defer func() { <-s.io }()
	case <-ctx.Done():
		s.failed(id, ctx.Err())
		return ctx.Err()
	}
	s.mu.RLock()
	e, dirty := s.entries[id], s.dirty[id]
	s.mu.RUnlock()
	if !dirty {
		return nil
	}
	err := s.repo.SaveCommand(ctx, e.detail.Command)
	if err == nil && e.detail.Trace != nil {
		err = s.repo.BeginCommandTrace(ctx, id, *e.detail.Trace)
		if err == nil && e.detail.Trace.Snapshot != nil {
			err = s.repo.SaveCommandEvidence(ctx, e.detail.Command.SourceID, e.detail.Trace.GatewayInstanceID, s.managerID, []domain.TrackedCommand{*e.detail.Trace.Snapshot}, nil, e.detail.Trace.HistoryGap)
		}
	}
	if err != nil {
		s.failed(id, err)
		return err
	}
	s.mu.Lock()
	s.confirmRevisionLocked(id, e.revision)
	s.mu.Unlock()
	return nil
}

// Commit a bounded event page without waiting for unrelated sources' dirty
// entries. Persist its command identities first, then evidence and cursor in
// one transaction. Concurrent newer state remains dirty for a later flush.
func (s *commandAuditService) commitPage(ctx context.Context, source, gateway string, values []domain.TrackedCommand, cursor *uint64, gap bool) error {
	select {
	case s.io <- struct{}{}:
		defer func() { <-s.io }()
	case <-ctx.Done():
		return ctx.Err()
	}
	entries := map[string]commandAuditEntry{}
	covered := make(map[string]uint64, len(values))
	s.mu.RLock()
	for _, v := range values {
		if e, ok := s.entries[v.CommandID]; ok && e.detail.Command.SourceID == source && s.dirty[v.CommandID] {
			entries[v.CommandID] = e
			covered[v.CommandID] = max(covered[v.CommandID], v.Revision)
		}
	}
	s.mu.RUnlock()
	for id, e := range entries {
		if err := s.repo.SaveCommand(ctx, e.detail.Command); err != nil {
			s.failed(id, err)
			return err
		}
		if e.detail.Trace != nil {
			if err := s.repo.BeginCommandTrace(ctx, id, *e.detail.Trace); err != nil {
				s.failed(id, err)
				return err
			}
		}
	}
	if err := s.repo.SaveCommandEvidence(ctx, source, gateway, s.managerID, values, cursor, gap); err != nil {
		for id := range entries {
			s.failed(id, err)
		}
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if gap && cursor != nil {
		// A page may have loaded formerly cold entries after markHistoryGap.
		// Mirror the source-wide durable flag before those cached snapshots can
		// be returned or persisted again. Cold reads serialize with this I/O lane.
		s.markCachedHistoryGapLocked(source, gateway, true)
	}
	for id, e := range entries {
		// The page can contain an older revision than the live cache. Never
		// acknowledge persistence of a newer snapshot merely by saving this page.
		if e.detail.Trace == nil || e.detail.Trace.Snapshot == nil || covered[id] >= e.detail.Trace.Snapshot.Revision {
			s.confirmRevisionLocked(id, e.revision)
		}
	}
	return nil
}
func (s *commandAuditService) failed(id string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.error = err.Error()
	if e, ok := s.entries[id]; ok {
		e.persistenceError = err.Error()
		s.markDirtyLocked(id, e)
	}
}
func (s *commandAuditService) flush() {
	deadline := time.Now().Add(50 * time.Millisecond)
	s.mu.RLock()
	ids := make([]string, 0, len(s.dirty))
	for id := range s.dirty {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	// Stop after the first storage error: a failed disk must not cost 100 ms for
	// each buffered record or prevent the worker from querying pending commands.
	for _, id := range ids {
		if time.Now().After(deadline) {
			return
		}
		if s.persist(id) != nil {
			return
		}
	}
}
func (s *commandAuditService) health() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.gap {
		return "audit records evicted; history incomplete; " + s.error
	}
	return s.error
}
func (s *commandAuditService) pending(source string) []domain.CommandDetail {
	s.mu.RLock()
	defer s.mu.RUnlock()
	values := make([]domain.CommandDetail, 0, len(s.waiting[source]))
	for id := range s.waiting[source] {
		values = append(values, s.entries[id].detail)
	}
	return values
}

func (s *commandAuditService) hasPending(source string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.waiting[source]) != 0
}

func (s *commandAuditService) dirtyCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.dirty)
}

func (s *commandAuditService) markHistoryGap(source, gateway string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.historyGenerations == nil {
		s.historyGenerations = map[string]uint64{}
	}
	s.historyGenerations[gateway]++
	s.markCachedHistoryGapLocked(source, gateway, false)
}

func (s *commandAuditService) markCachedHistoryGapLocked(source, gateway string, persisted bool) {
	for id, e := range s.entries {
		if e.detail.Command.SourceID != source || e.detail.Trace == nil || e.detail.Trace.GatewayInstanceID != gateway {
			continue
		}
		// A successful page already updated every durable trace for this
		// source. Do not acknowledge any independent mutation or failed save.
		if persisted && e.gapOnly {
			s.confirmRevisionLocked(id, e.revision)
			continue
		}
		if e.detail.Trace.HistoryGap {
			continue
		}
		t := *e.detail.Trace
		t.HistoryGap = true
		e.detail.Trace = &t
		if persisted {
			s.entries[id] = e
		} else {
			clean := !s.dirty[id]
			s.markDirtyLocked(id, e)
			if clean {
				e = s.entries[id]
				e.gapOnly = true
				s.entries[id] = e
			}
		}
	}
}

func (s *commandAuditService) attachPendingSummaries(commands []domain.PendingCommand) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range commands {
		if e, ok := s.entries[commands[i].ID]; ok && e.persistenceError != "" && commands[i].Tracking != nil {
			commands[i].Tracking.PersistencePending = true
		}
	}
}

// Only the background full-stream verifier may clear a historical warning.
// Serialize with persistence and new loss reports so old cached flags cannot
// resurrect a cleared warning and a newly observed real gap cannot be erased.
type commandHistoryGeneration struct {
	memory  uint64
	gateway uint64
}

func (s *commandAuditService) restoreHistory(ctx context.Context, source string, events []domain.TrackedCommand, generation commandHistoryGeneration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	select {
	case s.io <- struct{}{}:
		defer func() { <-s.io }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gap || len(events) == 0 {
		return false, nil
	}
	last := events[len(events)-1]
	if s.lossGeneration != generation.memory || s.historyGenerations[last.GatewayInstanceID] != generation.gateway {
		return false, nil
	}
	if e, ok := s.entries[last.CommandID]; ok && e.detail.Trace != nil && e.detail.Trace.Snapshot != nil && e.detail.Trace.Snapshot.Revision > last.Revision {
		return false, nil
	}
	changed, err := s.repo.RestoreCommandHistory(ctx, source, s.managerID, events)
	if err != nil || !changed {
		return changed, err
	}
	if e, ok := s.entries[last.CommandID]; ok && e.detail.Trace != nil {
		copied := *e.detail.Trace
		copied.HistoryGap, copied.PersistencePending, copied.PersistenceError = false, false, ""
		copied.Snapshot = &last
		e.detail.Trace = &copied
		s.markDirtyLocked(last.CommandID, e)
	}
	return true, nil
}
