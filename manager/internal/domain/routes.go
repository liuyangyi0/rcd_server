package domain

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type RouteTable struct {
	configurationMu sync.RWMutex
	mu              sync.RWMutex
	groups          map[string]Group
	sources         map[string]Source
	sessions        map[string]*Session
	pendingByKey    map[string]PendingCommand
	pendingByID     map[string]string
	pendingByGroup  map[string]int
	queuedByID      map[string]PendingCommand
	queuedByPort    map[string][]string
	nextCommandID   atomic.Uint64
	clock           func() time.Time
}

func NewRouteTable(groups []Group, sources []Source) (*RouteTable, error) {
	t := &RouteTable{
		groups:         make(map[string]Group),
		sources:        make(map[string]Source),
		sessions:       make(map[string]*Session),
		pendingByKey:   make(map[string]PendingCommand),
		pendingByID:    make(map[string]string),
		pendingByGroup: make(map[string]int),
		queuedByID:     make(map[string]PendingCommand),
		queuedByPort:   make(map[string][]string),
		clock:          time.Now,
	}
	for _, group := range groups {
		if group.ID == "" {
			return nil, &FieldError{Field: "group.id", Message: "must not be empty"}
		}
		if _, ok := t.groups[group.ID]; ok {
			return nil, fmt.Errorf("group %q: %w", group.ID, ErrAlreadyExists)
		}
		if group.Revision == 0 {
			group.Revision = 1
		}
		t.groups[group.ID] = group
	}
	for _, source := range sources {
		if source.ID == "" {
			return nil, &FieldError{Field: "source.id", Message: "must not be empty"}
		}
		if _, ok := t.groups[source.GroupID]; !ok {
			return nil, fmt.Errorf("source %q group %q: %w", source.ID, source.GroupID, ErrNotFound)
		}
		if err := ValidateGroupBindings(source.GroupBindings); err != nil {
			return nil, err
		}
		for _, groupID := range source.GroupIDs() {
			if _, ok := t.groups[groupID]; !ok {
				return nil, fmt.Errorf("source %q group %q: %w", source.ID, groupID, ErrNotFound)
			}
		}
		if _, ok := t.sources[source.ID]; ok {
			return nil, fmt.Errorf("source %q: %w", source.ID, ErrAlreadyExists)
		}
		t.sources[source.ID] = source.Clone()
	}
	for _, group := range t.groups {
		if group.DefaultSourceID == "" {
			continue
		}
		if err := t.validateSourceMembershipLocked(group.ID, group.DefaultSourceID); err != nil {
			return nil, fmt.Errorf("default source for group %q: %w", group.ID, err)
		}
	}
	return t, nil
}

// OpenSession is idempotent. Re-attaching the same OPC UA Session keeps its
// routes, while a genuinely new Session copies current group defaults.
func (t *RouteTable) OpenSession(id string) (Session, error) {
	return t.OpenSessionWithAutomatic(id, nil)
}

func (t *RouteTable) OpenSessionWithAutomatic(id string, automatic map[string]bool) (Session, error) {
	if id == "" {
		return Session{}, &FieldError{Field: "session_id", Message: "must not be empty"}
	}
	t.configurationMu.RLock()
	defer t.configurationMu.RUnlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock().UTC()
	if existing := t.sessions[id]; existing != nil {
		existing.LastSeenAt = now
		return cloneSession(*existing), nil
	}
	s := &Session{ID: id, ActivatedAt: now, LastSeenAt: now, Routes: make(map[string]GroupRoute)}
	for groupID, group := range t.groups {
		sourceID := group.DefaultSourceID
		if sourceID != "" {
			if err := t.validateSourceLocked(groupID, sourceID); err != nil {
				sourceID = ""
			}
		}
		s.Routes[groupID] = GroupRoute{GroupID: groupID, SourceID: sourceID, Revision: 1, Automatic: automatic[groupID]}
	}
	t.sessions[id] = s
	return cloneSession(*s), nil
}

func (t *RouteTable) TouchSession(id string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.sessions[id]
	if s == nil {
		return ErrSessionClosed
	}
	s.LastSeenAt = t.clock().UTC()
	return nil
}

func (t *RouteTable) CloseSession(id string) {
	t.configurationMu.RLock()
	defer t.configurationMu.RUnlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.sessions, id)
}

func (t *RouteTable) Session(id string) (Session, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	s := t.sessions[id]
	if s == nil {
		return Session{}, ErrSessionClosed
	}
	return cloneSession(*s), nil
}

// Route returns one immutable route without allocating a full Session
// snapshot. OPC sampling calls this for every monitored node.
func (t *RouteTable) Route(sessionID, groupID string) (GroupRoute, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	session := t.sessions[sessionID]
	if session == nil {
		return GroupRoute{}, ErrSessionClosed
	}
	route, ok := session.Routes[groupID]
	if !ok {
		return GroupRoute{}, ErrNotFound
	}
	return route, nil
}

func (t *RouteTable) Sessions() []Session {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]Session, 0, len(t.sessions))
	for _, session := range t.sessions {
		out = append(out, cloneSession(*session))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (t *RouteTable) Groups() []Group {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]Group, 0, len(t.groups))
	for _, group := range t.groups {
		out = append(out, group)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// HasGroup and DefaultSource answer single-group questions without copying and
// sorting every group; per-sample and per-read paths use them.
func (t *RouteTable) HasGroup(id string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, exists := t.groups[id]
	return exists
}

func (t *RouteTable) DefaultSource(groupID string) (string, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	group, exists := t.groups[groupID]
	return group.DefaultSourceID, exists
}

func (t *RouteTable) Sources() []Source {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]Source, 0, len(t.sources))
	for _, source := range t.sources {
		out = append(out, source.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ApplyConfiguration atomically replaces group/source configuration without
// rebuilding the table or losing existing Session selections. Existing Session
// routes never follow a default-source change. Newly added groups are appended
// to every live Session using the new group's current default.
func (t *RouteTable) ApplyConfiguration(groups []Group, sources []Source) ([]SessionRouteChange, error) {
	candidate, err := NewRouteTable(groups, sources)
	if err != nil {
		return nil, err
	}
	t.configurationMu.Lock()
	defer t.configurationMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.validateConfigurationTransitionLocked(candidate); err != nil {
		return nil, err
	}
	return t.applyConfigurationLocked(candidate), nil
}

// CommitConfiguration validates and serializes route-changing operations while
// persist commits, but does not hold the hot route data lock during database or
// DPAPI work. Reads therefore continue against the old immutable configuration
// until a successful commit is published. A failed write cannot leak a partial
// group/source or invalidate a Session route. The caller may replace elements
// in the supplied slices with repository-returned metadata before persist
// returns; topology and catalog state always come from the validated candidate.
func (t *RouteTable) CommitConfiguration(groups []Group, sources []Source, persist func() error) ([]SessionRouteChange, error) {
	candidate, err := NewRouteTable(groups, sources)
	if err != nil {
		return nil, err
	}
	t.configurationMu.Lock()
	defer t.configurationMu.Unlock()
	t.mu.Lock()
	if err := t.validateConfigurationTransitionLocked(candidate); err != nil {
		t.mu.Unlock()
		return nil, err
	}
	t.mu.Unlock()
	if persist != nil {
		if err := persist(); err != nil {
			return nil, err
		}
		mergePersistedConfigurationMetadata(candidate, groups, sources)
	}
	t.mu.Lock()
	changes := t.applyConfigurationLocked(candidate)
	t.mu.Unlock()
	return changes, nil
}

// SessionSelection describes an atomic group route switch to apply to either
// all active sessions or an explicit list of session IDs.
type SessionSelection struct {
	GroupID    string
	SourceID   string
	ApplyAll   bool
	SessionIDs []string
}

// CommitConfigurationAndSelectSessions validates and commits a configuration
// change together with a session-route switch under a single configurationMu
// lock acquisition. Holding configurationMu across validation, persist, and
// publication blocks concurrent CloseSession and BeginCommand calls from
// interleaving between SQLite persistence and session updates while leaving
// hot Route reads unblocked during persist.
func (t *RouteTable) CommitConfigurationAndSelectSessions(
	groups []Group,
	sources []Source,
	selection SessionSelection,
	persist func() error,
) ([]SessionRouteChange, []SessionSwitchRecord, error) {
	candidate, err := NewRouteTable(groups, sources)
	if err != nil {
		return nil, nil, err
	}
	t.configurationMu.Lock()
	defer t.configurationMu.Unlock()
	t.mu.Lock()
	if err := t.validateConfigurationTransitionLocked(candidate); err != nil {
		t.mu.Unlock()
		return nil, nil, err
	}
	if _, err := t.resolveSelectionTargetsLocked(candidate, selection.GroupID, selection.SourceID, selection.ApplyAll, selection.SessionIDs); err != nil {
		t.mu.Unlock()
		return nil, nil, err
	}
	t.mu.Unlock()
	if persist != nil {
		if err := persist(); err != nil {
			return nil, nil, err
		}
		mergePersistedConfigurationMetadata(candidate, groups, sources)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	changes := t.applyConfigurationLocked(candidate)
	targets, err := t.resolveSelectionTargetsLocked(t, selection.GroupID, selection.SourceID, selection.ApplyAll, selection.SessionIDs)
	if err != nil {
		return nil, nil, err
	}
	records := t.applySessionSelectionLocked(targets, selection.GroupID, selection.SourceID)
	return changes, records, nil
}

func mergePersistedConfigurationMetadata(candidate *RouteTable, groups []Group, sources []Source) {
	for _, persisted := range groups {
		group, ok := candidate.groups[persisted.ID]
		if !ok {
			continue
		}
		group.Revision = persisted.Revision
		group.CreatedAt = persisted.CreatedAt
		group.UpdatedAt = persisted.UpdatedAt
		candidate.groups[persisted.ID] = group
	}
	for _, persisted := range sources {
		source, ok := candidate.sources[persisted.ID]
		if !ok {
			continue
		}
		source.Revision = persisted.Revision
		source.CreatedAt = persisted.CreatedAt
		source.UpdatedAt = persisted.UpdatedAt
		source.HasPassword = persisted.HasPassword
		candidate.sources[persisted.ID] = source
	}
}

func (t *RouteTable) validateConfigurationTransitionLocked(candidate *RouteTable) error {
	for groupID := range t.groups {
		candidateGroup, retained := candidate.groups[groupID]
		if retained {
			if t.pendingByGroup[groupID] > 0 && candidateGroup.DefaultSourceID != t.groups[groupID].DefaultSourceID {
				return ErrGroupPending
			}
			continue
		}
		if t.pendingByGroup[groupID] > 0 {
			return ErrGroupPending
		}
		if len(t.sessions) > 0 {
			return fmt.Errorf("group %q: %w", groupID, ErrGroupInUse)
		}
	}
	for sourceID, oldSource := range t.sources {
		newSource, retained := candidate.sources[sourceID]
		if retained && newSource.GroupID == oldSource.GroupID && SameGroupBindings(newSource.GroupBindings, oldSource.GroupBindings) {
			continue
		}
		if retained && !SameGroupBindings(newSource.GroupBindings, oldSource.GroupBindings) {
			if len(t.sessions) > 0 {
				return fmt.Errorf("source %q bindings: %w", sourceID, ErrGroupInUse)
			}
			for _, groupID := range append(oldSource.GroupIDs(), newSource.GroupIDs()...) {
				if t.pendingByGroup[groupID] > 0 {
					return ErrGroupPending
				}
			}
			if newSource.GroupID == oldSource.GroupID {
				continue
			}
		}
		if _, groupRemoved := candidate.groups[oldSource.GroupID]; !groupRemoved {
			// The source is removed as part of an already validated whole-group
			// removal, so its former default relationship is not independently in use.
			continue
		}
		if t.sourceInUseLocked(sourceID) {
			return fmt.Errorf("source %q: %w", sourceID, ErrSourceInUse)
		}
	}
	return nil
}

func (t *RouteTable) applyConfigurationLocked(candidate *RouteTable) []SessionRouteChange {
	t.groups = candidate.groups
	t.sources = candidate.sources
	var changes []SessionRouteChange
	for sessionID, session := range t.sessions {
		for groupID := range session.Routes {
			if _, exists := t.groups[groupID]; !exists {
				delete(session.Routes, groupID)
				changes = append(changes, SessionRouteChange{
					SessionID: sessionID,
					Route:     GroupRoute{GroupID: groupID},
				})
			}
		}
		for groupID, group := range t.groups {
			if _, exists := session.Routes[groupID]; !exists {
				sourceID := group.DefaultSourceID
				if sourceID != "" {
					if err := t.validateSourceLocked(groupID, sourceID); err != nil {
						sourceID = ""
					}
				}
				route := GroupRoute{GroupID: groupID, SourceID: sourceID, Revision: 1}
				session.Routes[groupID] = route
				changes = append(changes, SessionRouteChange{SessionID: sessionID, Route: route})
			}
		}
		for groupID, route := range session.Routes {
			if route.SourceID == "" {
				continue
			}
			if err := t.validateSourceLocked(groupID, route.SourceID); err != nil {
				// A command pins its originating route until its terminal ACK or
				// timeout. Catalog state may change concurrently, but must not
				// rewrite any Session selection while the group lock is active.
				// Automatic routes retain the failed source for timed failover;
				// reads still expose its bad quality and commands reject it.
				if t.pendingByGroup[groupID] > 0 || route.Automatic {
					continue
				}
				route.SourceID = ""
				route.Revision++
				session.Routes[groupID] = route
				changes = append(changes, SessionRouteChange{SessionID: sessionID, Route: route})
			}
		}
	}
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].SessionID != changes[j].SessionID {
			return changes[i].SessionID < changes[j].SessionID
		}
		return changes[i].Route.GroupID < changes[j].Route.GroupID
	})
	return changes
}

func (t *RouteTable) Select(sessionID, groupID, sourceID string, expectedRevision uint64) (GroupRoute, error) {
	return t.selectRoute(sessionID, groupID, sourceID, expectedRevision, false)
}

func (t *RouteTable) SelectAutomatic(sessionID, groupID, sourceID string, expectedRevision uint64) (GroupRoute, error) {
	return t.selectRoute(sessionID, groupID, sourceID, expectedRevision, true)
}

func (t *RouteTable) selectRoute(sessionID, groupID, sourceID string, expectedRevision uint64, automatic bool) (GroupRoute, error) {
	t.configurationMu.RLock()
	defer t.configurationMu.RUnlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pendingByGroup[groupID] > 0 {
		return GroupRoute{}, ErrGroupPending
	}
	s := t.sessions[sessionID]
	if s == nil {
		return GroupRoute{}, ErrSessionClosed
	}
	route, ok := s.Routes[groupID]
	if !ok {
		return GroupRoute{}, ErrNotFound
	}
	if route.Revision != expectedRevision {
		return GroupRoute{}, &RevisionConflictError{Expected: expectedRevision, Actual: route.Revision}
	}
	if err := t.validateSourceLocked(groupID, sourceID); err != nil {
		return GroupRoute{}, err
	}
	route.SourceID = sourceID
	if automatic && !route.Automatic {
		return GroupRoute{}, ErrRevisionConflict
	}
	route.Automatic = automatic
	route.Revision++
	s.Routes[groupID] = route
	s.LastSeenAt = t.clock().UTC()
	return route, nil
}

type SessionSwitchRecord struct {
	SessionID        string
	PreviousSourceID string
	Route            GroupRoute
}

// SelectSessions atomically updates groupID -> sourceID for all targeted
// sessions under a single lock acquisition. If applyAll is true, every
// currently active session is switched; otherwise every ID in sessionIDs must
// exist.
func (t *RouteTable) SelectSessions(groupID, sourceID string, applyAll bool, sessionIDs []string) ([]SessionSwitchRecord, error) {
	t.configurationMu.RLock()
	defer t.configurationMu.RUnlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	targets, err := t.resolveSelectionTargetsLocked(t, groupID, sourceID, applyAll, sessionIDs)
	if err != nil {
		return nil, err
	}
	return t.applySessionSelectionLocked(targets, groupID, sourceID), nil
}

func (t *RouteTable) resolveSelectionTargetsLocked(topology *RouteTable, groupID, sourceID string, applyAll bool, sessionIDs []string) ([]*Session, error) {
	if t.pendingByGroup[groupID] > 0 {
		return nil, ErrGroupPending
	}
	if _, exists := topology.groups[groupID]; !exists {
		return nil, ErrNotFound
	}
	if err := topology.validateSourceLocked(groupID, sourceID); err != nil {
		return nil, err
	}
	targets := make([]*Session, 0)
	if applyAll {
		ids := make([]string, 0, len(t.sessions))
		for id := range t.sessions {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			targets = append(targets, t.sessions[id])
		}
		return targets, nil
	}
	_, groupExisted := t.groups[groupID]
	seen := make(map[string]struct{}, len(sessionIDs))
	for _, id := range sessionIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		s := t.sessions[id]
		if s == nil {
			return nil, ErrSessionClosed
		}
		if groupExisted {
			if _, ok := s.Routes[groupID]; !ok {
				return nil, ErrNotFound
			}
		}
		targets = append(targets, s)
	}
	return targets, nil
}

func (t *RouteTable) applySessionSelectionLocked(targets []*Session, groupID, sourceID string) []SessionSwitchRecord {
	now := t.clock().UTC()
	records := make([]SessionSwitchRecord, 0, len(targets))
	for _, s := range targets {
		route, ok := s.Routes[groupID]
		if !ok {
			continue
		}
		previous := route.SourceID
		route.SourceID = sourceID
		// Explicit batch switches have the same manual semantics as Select.
		route.Automatic = false
		route.Revision++
		s.Routes[groupID] = route
		s.LastSeenAt = now
		records = append(records, SessionSwitchRecord{
			SessionID:        s.ID,
			PreviousSourceID: previous,
			Route:            route,
		})
	}
	return records
}

func (t *RouteTable) SetDefault(groupID, sourceID string, expectedRevision uint64) (Group, error) {
	t.configurationMu.RLock()
	defer t.configurationMu.RUnlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pendingByGroup[groupID] > 0 {
		return Group{}, ErrGroupPending
	}
	group, ok := t.groups[groupID]
	if !ok {
		return Group{}, ErrNotFound
	}
	if group.Revision != expectedRevision {
		return Group{}, &RevisionConflictError{Expected: expectedRevision, Actual: group.Revision}
	}
	if err := t.validateSourceLocked(groupID, sourceID); err != nil {
		return Group{}, err
	}
	group.DefaultSourceID = sourceID
	group.Revision++
	group.UpdatedAt = t.clock().UTC()
	t.groups[groupID] = group
	return group, nil
}

func (t *RouteTable) BeginCommand(sessionID, groupID, port, kind string) (PendingCommand, error) {
	return t.BeginCommandWithDetails(sessionID, groupID, port, kind, "", "")
}

// BeginCommandWithDetails captures the immutable public target and request at
// dispatch time. They are audit metadata only and never participate in routing.
func (t *RouteTable) BeginCommandWithDetails(sessionID, groupID, port, kind, nodeID, request string) (PendingCommand, error) {
	if port == "" {
		return PendingCommand{}, &FieldError{Field: "port", Message: "must not be empty"}
	}
	if kind == "" {
		return PendingCommand{}, &FieldError{Field: "kind", Message: "must not be empty"}
	}
	t.configurationMu.RLock()
	defer t.configurationMu.RUnlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.sessions[sessionID]
	if s == nil {
		return PendingCommand{}, ErrSessionClosed
	}
	route, ok := s.Routes[groupID]
	if !ok || route.SourceID == "" {
		return PendingCommand{}, ErrNotFound
	}
	if err := t.validateSourceLocked(groupID, route.SourceID); err != nil {
		return PendingCommand{}, err
	}
	key := route.SourceID + "\x00" + port
	if _, exists := t.pendingByKey[key]; exists {
		return PendingCommand{}, ErrCommandPending
	}
	if len(t.queuedByPort[key]) != 0 {
		return PendingCommand{}, ErrCommandPending
	}
	id := t.newCommandIDLocked()
	command := PendingCommand{
		ID: id, SessionID: sessionID, GroupID: groupID, SourceID: route.SourceID,
		Port: port, Kind: kind, NodeID: nodeID, Request: request, State: CommandWaiting,
		StatusCode: StatusBadWaitingForResponse, StartedAt: t.clock().UTC(),
	}
	t.pendingByKey[key] = command
	t.pendingByID[id] = key
	t.pendingByGroup[groupID]++
	return command, nil
}

// SetPendingCommandMeta attaches optional operator/payload diagnostic metadata
// to an active pending command so terminal audit snapshots retain it.
func (t *RouteTable) SetPendingCommandMeta(id, payloadPreview, clientName, remoteAddress string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key, ok := t.pendingByID[id]
	if !ok {
		return
	}
	if command, queued := t.queuedByID[id]; queued {
		// A queued request shares its port key with the executing command.
		// Never attach its client or payload to the active command.
		command.PayloadPreview = payloadPreview
		command.ClientName = clientName
		command.RemoteAddress = remoteAddress
		t.queuedByID[id] = command
		return
	}
	command, active := t.pendingByKey[key]
	if !active || command.ID != id {
		return
	}
	command.PayloadPreview = payloadPreview
	command.ClientName = clientName
	command.RemoteAddress = remoteAddress
	t.pendingByKey[key] = command
}

// RestorePending rehydrates a persisted in-flight command after a process
// restart. It intentionally does not require the originating Session to exist;
// the pinned source/port still has to reach ACK or timeout before selection is
// unlocked.
func (t *RouteTable) RestorePending(command PendingCommand) error {
	if command.ID == "" || command.Port == "" || command.GroupID == "" || command.SourceID == "" {
		return &FieldError{Field: "pending_command", Message: "id, group_id, source_id, and port are required"}
	}
	if command.State != CommandWaiting {
		return &FieldError{Field: "state", Message: "only Waiting commands can be restored"}
	}
	if !command.FinishedAt.IsZero() {
		return &FieldError{Field: "finished_at", Message: "a Waiting command cannot already be finished"}
	}
	t.configurationMu.RLock()
	defer t.configurationMu.RUnlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.validateSourceMembershipLocked(command.GroupID, command.SourceID); err != nil {
		return err
	}
	if _, exists := t.pendingByID[command.ID]; exists {
		return ErrAlreadyExists
	}
	key := command.SourceID + "\x00" + command.Port
	if _, exists := t.pendingByKey[key]; exists {
		return ErrCommandPending
	}
	if command.StartedAt.IsZero() {
		command.StartedAt = t.clock().UTC()
	}
	command.StatusCode = StatusBadWaitingForResponse
	t.pendingByKey[key] = command
	t.pendingByID[command.ID] = key
	t.pendingByGroup[command.GroupID]++
	return nil
}

func (t *RouteTable) FinishCommand(id string, state CommandState, status StatusCode, message string) (PendingCommand, error) {
	if !terminalCommandState(state) {
		return PendingCommand{}, &FieldError{Field: "state", Message: "must be Received, Failed, or TimedOut"}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	key, ok := t.pendingByID[id]
	if !ok {
		return PendingCommand{}, ErrNotFound
	}
	if _, queued := t.queuedByID[id]; queued {
		command := t.queuedByID[id]
		t.removeQueuedLocked(id)
		t.pendingByGroup[command.GroupID]--
		if t.pendingByGroup[command.GroupID] == 0 {
			delete(t.pendingByGroup, command.GroupID)
		}
		command.State, command.StatusCode, command.Error = state, status, message
		command.FinishedAt = t.clock().UTC()
		return command, nil
	}
	return t.finishCommandLocked(key, state, status, message, t.clock().UTC()), nil
}

// PrepareCommandFinish creates the terminal audit record without releasing the
// in-memory command lock. Runtime persists this record before CommitCommandFinish
// so a database error cannot resurrect a stale Waiting command after restart.
func (t *RouteTable) PrepareCommandFinish(id string, state CommandState, status StatusCode, message string, finishedAt time.Time) (PendingCommand, error) {
	return t.PrepareCommandFinishWithResponse(id, state, status, message, "", finishedAt)
}

// PrepareCommandFinishWithResponse creates the terminal audit record including
// a bounded response preview without releasing the in-memory command lock.
func (t *RouteTable) PrepareCommandFinishWithResponse(id string, state CommandState, status StatusCode, message, response string, finishedAt time.Time) (PendingCommand, error) {
	if !terminalCommandState(state) {
		return PendingCommand{}, &FieldError{Field: "state", Message: "must be Received, Failed, or TimedOut"}
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	key, ok := t.pendingByID[id]
	if !ok {
		return PendingCommand{}, ErrNotFound
	}
	command := t.pendingByKey[key]
	if queued, exists := t.queuedByID[id]; exists {
		command = queued
	}
	command.State = state
	command.StatusCode = status
	command.Error = message
	command.Response = commandResponse(state, message)
	if response != "" {
		command.Response = response
	}
	command.FinishedAt = finishedAt.UTC()
	return command, nil
}

// CommitCommandFinish releases a command only after its terminal audit row has
// been durably written.
func (t *RouteTable) CommitCommandFinish(id string) ([]SessionRouteChange, error) {
	changes, _, err := t.CommitCommandFinishWithQueue(id, false)
	return changes, err
}

// Cancel the waiting tail and release the active reservation under one lock.
// An ambiguous outcome must not allow a queued head to escape cancellation.
func (t *RouteTable) CommitCommandFinishWithQueue(id string, cancelTail bool) ([]SessionRouteChange, []PendingCommand, error) {
	t.configurationMu.RLock()
	defer t.configurationMu.RUnlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	key, ok := t.pendingByID[id]
	if !ok {
		return nil, nil, ErrNotFound
	}
	command := t.pendingByKey[key]
	var cancelled []PendingCommand
	var changes []SessionRouteChange
	if cancelTail {
		for _, queuedID := range append([]string(nil), t.queuedByPort[key]...) {
			if queuedID == id {
				continue
			}
			queued := t.queuedByID[queuedID]
			t.removeQueuedLocked(queuedID)
			t.pendingByGroup[queued.GroupID]--
			queued.State, queued.StatusCode = CommandFailed, StatusBadNoCommunication
			queued.Error = "preceding command outcome unconfirmed; queued command not sent"
			queued.FinishedAt = t.clock().UTC()
			cancelled = append(cancelled, queued)
			if t.pendingByGroup[queued.GroupID] == 0 {
				delete(t.pendingByGroup, queued.GroupID)
				changes = append(changes, t.invalidateUnselectableRoutesLocked(queued.GroupID)...)
			}
		}
	}
	if queued, exists := t.queuedByID[id]; exists {
		command = queued
		t.removeQueuedLocked(id)
	} else {
		delete(t.pendingByID, id)
		delete(t.pendingByKey, key)
	}
	t.pendingByGroup[command.GroupID]--
	if t.pendingByGroup[command.GroupID] == 0 {
		delete(t.pendingByGroup, command.GroupID)
		changes = append(changes, t.invalidateUnselectableRoutesLocked(command.GroupID)...)
	}
	return changes, cancelled, nil
}

func (t *RouteTable) invalidateUnselectableRoutesLocked(groupID string) []SessionRouteChange {
	changes := make([]SessionRouteChange, 0)
	for sessionID, session := range t.sessions {
		route, exists := session.Routes[groupID]
		if !exists || route.Automatic || route.SourceID == "" || t.validateSourceLocked(groupID, route.SourceID) == nil {
			continue
		}
		route.SourceID = ""
		route.Revision++
		session.Routes[groupID] = route
		changes = append(changes, SessionRouteChange{SessionID: sessionID, Route: route})
	}
	return changes
}

// ExpiredPending returns immutable candidates without releasing their locks.
func (t *RouteTable) ExpiredPending(now time.Time, maxAge time.Duration) []PendingCommand {
	if maxAge <= 0 {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	cutoff := now.Add(-maxAge)
	result := make([]PendingCommand, 0)
	for _, command := range t.pendingByKey {
		// Passive resets and synchronization inputs own short RPC reservations
		// until they return. Neither has a hardware ACK to time out or audit.
		if command.Kind == CommandKindPassiveReset || command.Kind == CommandKindSynchronizationInput {
			continue
		}
		if !command.StartedAt.After(cutoff) {
			result = append(result, command)
		}
	}
	for _, command := range t.queuedByID {
		if !command.StartedAt.After(cutoff) {
			result = append(result, command)
		}
	}
	return result
}

func (t *RouteTable) PendingCommand(sourceID, port string) (PendingCommand, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	command, ok := t.pendingByKey[sourceID+"\x00"+port]
	return command, ok
}

func (t *RouteTable) FinishCommandBySourcePort(sourceID, port string, state CommandState, status StatusCode, message string) (PendingCommand, error) {
	if !terminalCommandState(state) {
		return PendingCommand{}, &FieldError{Field: "state", Message: "must be Received, Failed, or TimedOut"}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	key := sourceID + "\x00" + port
	if _, ok := t.pendingByKey[key]; !ok {
		return PendingCommand{}, ErrNotFound
	}
	return t.finishCommandLocked(key, state, status, message, t.clock().UTC()), nil
}

// SweepExpired releases command locks whose deadlines are older than maxAge.
// The returned terminal commands can be persisted to the audit repository.
func (t *RouteTable) SweepExpired(now time.Time, maxAge time.Duration) []PendingCommand {
	if maxAge <= 0 {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	cutoff := now.Add(-maxAge)
	keys := make([]string, 0)
	for key, command := range t.pendingByKey {
		if command.Kind == CommandKindPassiveReset || command.Kind == CommandKindSynchronizationInput {
			continue
		}
		if !command.StartedAt.After(cutoff) {
			keys = append(keys, key)
		}
	}
	expired := make([]PendingCommand, 0, len(keys))
	for _, key := range keys {
		expired = append(expired, t.finishCommandLocked(key, CommandTimedOut, StatusBadTimeout, "command timed out", now.UTC()))
	}
	for id, command := range t.queuedByID {
		if command.StartedAt.After(cutoff) {
			continue
		}
		t.removeQueuedLocked(id)
		t.pendingByGroup[command.GroupID]--
		if t.pendingByGroup[command.GroupID] == 0 {
			delete(t.pendingByGroup, command.GroupID)
		}
		command.State, command.StatusCode = CommandTimedOut, StatusBadTimeout
		command.Error, command.FinishedAt = "queued command expired; not sent", now.UTC()
		expired = append(expired, command)
	}
	return expired
}

func (t *RouteTable) finishCommandLocked(key string, state CommandState, status StatusCode, message string, finishedAt time.Time) PendingCommand {
	command := t.pendingByKey[key]
	delete(t.pendingByID, command.ID)
	delete(t.pendingByKey, key)
	t.pendingByGroup[command.GroupID]--
	if t.pendingByGroup[command.GroupID] == 0 {
		delete(t.pendingByGroup, command.GroupID)
	}
	command.State = state
	command.StatusCode = status
	command.Error = message
	command.Response = commandResponse(state, message)
	command.FinishedAt = finishedAt
	return command
}

func commandResponse(state CommandState, message string) string {
	switch {
	case state == CommandReceived:
		return "1"
	case state == CommandFailed && strings.Contains(strings.ToLower(message), "rejected command"):
		return "3"
	default:
		return ""
	}
}

func (t *RouteTable) PendingCount(groupID string) int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.pendingByGroup[groupID]
}

// TotalPending counts accepted commands, including those waiting for a port.
func (t *RouteTable) TotalPending() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.pendingByID)
}

func (t *RouteTable) validateSourceLocked(groupID, sourceID string) error {
	if err := t.validateSourceMembershipLocked(groupID, sourceID); err != nil {
		return err
	}
	source := t.sources[sourceID]
	if !source.Enabled || !source.CatalogState.Selectable() || !source.GroupAvailable(groupID) {
		return ErrSourceNotSelectable
	}
	return nil
}

func (t *RouteTable) validateSourceMembershipLocked(groupID, sourceID string) error {
	source, ok := t.sources[sourceID]
	if !ok {
		return ErrNotFound
	}
	if !source.HasGroup(groupID) {
		return ErrSourceNotInGroup
	}
	return nil
}

func (t *RouteTable) sourceInUseLocked(sourceID string) bool {
	for _, command := range t.queuedByID {
		if command.SourceID == sourceID {
			return true
		}
	}
	for _, group := range t.groups {
		if group.DefaultSourceID == sourceID {
			return true
		}
	}
	for _, session := range t.sessions {
		for _, route := range session.Routes {
			if route.SourceID == sourceID {
				return true
			}
		}
	}
	for _, command := range t.pendingByKey {
		if command.SourceID == sourceID {
			return true
		}
	}
	return false
}

func (t *RouteTable) newCommandIDLocked() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err == nil {
		raw[6] = (raw[6] & 0x0f) | 0x40
		raw[8] = (raw[8] & 0x3f) | 0x80
		encoded := hex.EncodeToString(raw[:])
		return "cmd-" + encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:]
	}
	return fmt.Sprintf("cmd-%d-%d", t.clock().UTC().UnixNano(), t.nextCommandID.Add(1))
}

func terminalCommandState(state CommandState) bool {
	return state == CommandReceived || state == CommandFailed || state == CommandTimedOut
}

func cloneSession(session Session) Session {
	clone := session
	clone.Routes = make(map[string]GroupRoute, len(session.Routes))
	for groupID, route := range session.Routes {
		clone.Routes[groupID] = route
	}
	return clone
}
