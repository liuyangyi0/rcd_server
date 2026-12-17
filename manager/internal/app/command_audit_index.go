package app

import (
	"container/heap"
	"time"

	"rcd_manager/internal/domain"
)

const commandAuditCapacity = 10_000

// IDs and start times are immutable. Once terminal, a cached command never
// becomes active again, so each terminal ID needs exactly one heap node.
type completedAudit struct {
	id      string
	started time.Time
	index   int
	dirty   bool
}

type completedAuditHeap []*completedAudit

func (h completedAuditHeap) Len() int { return len(h) }
func (h completedAuditHeap) Less(i, j int) bool {
	// Never discard unsaved evidence while a persisted terminal record
	// can be evicted. A cold history page can be older than the whole cache.
	if h[i].dirty != h[j].dirty {
		return !h[i].dirty
	}
	if h[i].started.Equal(h[j].started) {
		return h[i].id < h[j].id
	}
	return h[i].started.Before(h[j].started)
}
func (h completedAuditHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *completedAuditHeap) Push(x any) {
	node := x.(*completedAudit)
	node.index = len(*h)
	*h = append(*h, node)
}
func (h *completedAuditHeap) Pop() any {
	last := len(*h) - 1
	value := (*h)[last]
	value.index = -1
	(*h)[last] = nil
	*h = (*h)[:last]
	return value
}

func (h *completedAuditHeap) setDirty(node *completedAudit, dirty bool) {
	if node != nil && node.dirty != dirty {
		node.dirty = dirty
		heap.Fix(h, node.index)
	}
}

func auditTerminal(state domain.CommandState) bool {
	return state != domain.CommandWaiting && state != domain.CommandQueued
}

func waitingForEvidence(d domain.CommandDetail) bool {
	return d.Command.State == domain.CommandWaiting && d.Trace != nil && d.Trace.Protocol == "tracked"
}

// These indexes are derived from the merged entry under s.mu. They never
// control serial dispatch, reservation ownership or the right to replay.
func (s *commandAuditService) indexWaitingLocked(old, current domain.CommandDetail) {
	id, source := current.Command.ID, current.Command.SourceID
	was, now := waitingForEvidence(old), waitingForEvidence(current)
	if was && (!now || old.Command.SourceID != source) {
		ids := s.waiting[old.Command.SourceID]
		delete(ids, id)
		if len(ids) == 0 {
			delete(s.waiting, old.Command.SourceID)
		}
	}
	if now && (!was || old.Command.SourceID != source) {
		if s.waiting[source] == nil {
			s.waiting[source] = make(map[string]bool)
		}
		s.waiting[source][id] = true
	}
}

func (s *commandAuditService) evictOldestLocked() bool {
	if len(s.completed) == 0 {
		return false
	}
	id := heap.Pop(&s.completed).(*completedAudit).id
	if s.dirty[id] {
		s.gap = true
		s.lossGeneration++
		delete(s.dirty, id)
	}
	delete(s.entries, id)
	return true
}

func (s *commandAuditService) markDirtyLocked(id string, entry commandAuditEntry) {
	entry.gapOnly = false
	if entry.eviction == nil && auditTerminal(entry.detail.Command.State) {
		entry.eviction = &completedAudit{id: id, started: entry.detail.Command.StartedAt, dirty: true}
		heap.Push(&s.completed, entry.eviction)
	} else {
		s.completed.setDirty(entry.eviction, true)
	}
	s.revision++
	entry.revision = s.revision
	s.entries[id] = entry
	s.dirty[id] = true
}

// A stale completion must not clear a newer mutation or acknowledge a
// different entry re-read from disk after eviction.
func (s *commandAuditService) confirmRevisionLocked(id string, revision uint64) {
	entry, ok := s.entries[id]
	if !ok || entry.revision != revision {
		return
	}
	delete(s.dirty, id)
	s.completed.setDirty(entry.eviction, false)
	entry.gapOnly = false
	entry.persistenceError = ""
	s.entries[id] = entry
	if len(s.dirty) == 0 {
		s.error = ""
	}
}
