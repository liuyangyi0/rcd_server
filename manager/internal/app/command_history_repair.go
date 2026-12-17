package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"rcd_manager/internal/domain"
	"rcd_manager/internal/opc"
	"rcd_manager/internal/store"
	"reflect"
	"strconv"
	"time"
)

// Page through local candidates independently of the remote event cursor.
type historyPosition struct {
	gateway string
	before  domain.PendingCommand
}

type commandHistoryCandidate struct {
	detail domain.CommandDetail
	events []domain.TrackedCommand
	bytes  int
}
type commandHistoryRepair struct {
	next        historyPosition
	gateway     string
	epoch       uint64
	cursor      uint64
	maxRevision uint64
	generation  commandHistoryGeneration
	bytes       int
	restored    bool
	started     time.Time
	resumeAt    time.Time
	candidates  map[string]*commandHistoryCandidate
}

func (scan *commandHistoryRepair) discard(id string) {
	if candidate := scan.candidates[id]; candidate != nil {
		scan.bytes -= candidate.bytes
		delete(scan.candidates, id)
	}
}

// One bounded read-only page per history lane. New scans begin at zero,
// independently of the live cursor, and retain their progress across budget
// yields. A terminal snapshot alone cannot prove that intervening events have
// reached the manager. Never submits commands.
func (r *Runtime) repairCommandHistoryPage(ctx context.Context, source string, target lowerCommandTarget, gateway string) (bool, error) {
	s := r.tracking
	s.mu.Lock()
	if s.historyRepairs == nil {
		s.historyRepairs = map[string]*commandHistoryRepair{}
		s.nextHistoryRepair = map[string]time.Time{}
	}
	if s.historyBefore == nil {
		s.historyBefore = make(map[string]historyPosition)
	}
	position := s.historyBefore[source]
	if position.gateway != gateway {
		position = historyPosition{gateway: gateway}
		delete(s.nextHistoryRepair, source)
	}
	s.historyBefore[source] = position
	scan := s.historyRepairs[source]
	if scan != nil && (scan.gateway != gateway || scan.epoch != target.globalEpoch) {
		delete(s.historyRepairs, source)
		scan = nil
		delete(s.nextHistoryRepair, source)
	}
	if scan == nil && time.Now().Before(s.nextHistoryRepair[source]) {
		s.mu.Unlock()
		return false, nil
	}
	if scan != nil && !scan.resumeAt.IsZero() {
		if time.Now().Before(scan.resumeAt) {
			s.mu.Unlock()
			return false, nil
		}
		scan.started, scan.resumeAt = time.Now(), time.Time{}
	}
	s.mu.Unlock()
	finish := func(completed bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.historyRepairs, source)
		delay := 5 * time.Minute
		if completed {
			position = historyPosition{gateway: gateway}
			if scan != nil {
				position = scan.next
			}
			s.historyBefore[source] = position
		}
		if completed && (position.before.ID != "" || (scan != nil && scan.restored)) {
			delay = time.Second
			s.nextPoll[source] = time.Now().Add(delay)
		}
		s.nextHistoryRepair[source] = time.Now().Add(delay)
	}
	if scan == nil {
		candidates, err := r.repo.CommandHistoryRepairCandidates(ctx, gateway, position.before, 32)
		if err != nil {
			return false, err
		}
		if len(candidates) == 0 {
			finish(true)
			return false, nil
		}
		s.audit.mu.RLock()
		generation, lost := commandHistoryGeneration{s.audit.lossGeneration, s.audit.historyGenerations[gateway]}, s.audit.gap
		s.audit.mu.RUnlock()
		if lost {
			finish(false)
			return false, nil
		}
		scan = &commandHistoryRepair{gateway: gateway, epoch: target.globalEpoch, generation: generation, started: time.Now(), candidates: map[string]*commandHistoryCandidate{}}
		scan.next.gateway = gateway
		if len(candidates) == 32 {
			last := candidates[len(candidates)-1].Command
			scan.next.before = domain.PendingCommand{ID: last.ID, StartedAt: last.StartedAt}
		}
		for _, d := range candidates {
			if d.Trace == nil || d.Trace.Snapshot == nil || !d.Trace.HistoryGap {
				continue
			}
			scan.candidates[d.Command.ID] = &commandHistoryCandidate{detail: d}
			if d.Trace.Snapshot.Revision > scan.maxRevision {
				scan.maxRevision = d.Trace.Snapshot.Revision
			}
		}
		s.mu.Lock()
		s.historyRepairs[source] = scan
		s.mu.Unlock()
	}
	if len(scan.candidates) == 0 {
		finish(true)
		return false, nil
	}
	if time.Since(scan.started) > 2*time.Minute {
		// Yield the repair budget without losing verified progress. Retained
		// journals can need more pages than one time slice permits; restarting
		// at zero would prevent their newest commands from ever being repaired.
		// Live history polling continues independently during this cooldown.
		s.mu.Lock()
		scan.resumeAt = time.Now().Add(5 * time.Minute)
		s.mu.Unlock()
		return false, nil
	}
	batch, err := target.client.(opc.TrackedCommandClient).TrackedCommandEvents(ctx, target.localEpoch, s.managerID, scan.cursor)
	if err != nil {
		finish(false)
		return false, err
	}
	if batch.HistoryGap || batch.Health.HistoryGap || batch.Health.AuditDegraded {
		finish(false)
		return false, nil
	}
	if batch.Health.GatewayInstanceID != gateway {
		finish(false)
		return false, fmt.Errorf("history verification instance mismatch")
	}
	next, err := strconv.ParseUint(batch.NextCursor, 10, 64)
	if err != nil || next < scan.cursor {
		finish(false)
		return false, fmt.Errorf("invalid history verification cursor")
	}
	previous := scan.cursor
	for _, v := range batch.Items {
		if err := v.Validate(); err != nil {
			finish(false)
			return false, err
		}
		if v.ManagerInstanceID != s.managerID || v.GatewayInstanceID != gateway || v.Revision <= previous || v.Revision > next {
			finish(false)
			return false, fmt.Errorf("invalid history verification event identity/order")
		}
		previous = v.Revision
	}
	restored := false
	for _, v := range batch.Items {
		candidate := scan.candidates[v.CommandID]
		if candidate == nil {
			continue
		}
		t := candidate.detail.Trace
		if v.BootID != t.BootID || v.PortID != t.PhysicalPort || v.RequestHash != t.RequestHash || len(candidate.events) >= 256 {
			scan.discard(v.CommandID)
			continue
		}
		raw, _ := json.Marshal(v)
		if scan.bytes+len(raw) > 2<<20 {
			scan.discard(v.CommandID)
			continue
		}
		scan.bytes += len(raw)
		candidate.bytes += len(raw)
		candidate.events = append(candidate.events, v)
		// ACK arrival and the later transaction-close update may both be
		// terminal events. Prove the pinned latest revision, not the first ACK.
		if v.Revision < t.Snapshot.Revision {
			continue
		}
		if !v.AuditIncomplete && len(candidate.events) >= 2 && candidate.events[0].Phase == "Accepted" && reflect.DeepEqual(*t.Snapshot, v) {
			changed, err := s.audit.restoreHistory(ctx, candidate.detail.Command.SourceID, candidate.events, scan.generation)
			if errors.Is(err, store.ErrHistoryConflict) {
				scan.discard(v.CommandID)
				continue
			}
			if err != nil {
				finish(false)
				return restored, err
			}
			restored = restored || changed
			scan.restored = scan.restored || changed
		}
		scan.discard(v.CommandID)
	}
	if next == scan.cursor || next >= scan.maxRevision || len(scan.candidates) == 0 {
		finish(true)
	} else {
		scan.cursor = next
		s.mu.Lock()
		s.nextPoll[source] = time.Now().Add(250 * time.Millisecond)
		s.mu.Unlock()
	}
	return restored, nil
}
