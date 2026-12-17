package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"rcd_manager/internal/api"
	"rcd_manager/internal/domain"
	"rcd_manager/internal/opc"
	"rcd_manager/internal/store"
)

const (
	maxDirtyQueueItems       = 2048
	maxOPCEndpointLength     = 512
	maxOPCUsernameLength     = 256
	maxOPCPasswordLength     = 1024
	maxConcurrentDraftProbes = 8
)

func (r *Runtime) markDirtyAlarmLocked(sourceID string) {
	if r.dirtyAlarmGen == nil {
		r.dirtyAlarmGen = make(map[string]uint64)
	}
	r.alarmGenSeq++
	r.dirtyAlarmGen[sourceID] = r.alarmGenSeq
}

func (r *Runtime) markDirtyAlarm(sourceID string) {
	r.statusPersistMu.Lock()
	r.markDirtyAlarmLocked(sourceID)
	r.statusPersistMu.Unlock()
	select {
	case r.statusPersistWake <- struct{}{}:
	default:
	}
}

func (r *Runtime) persistLowerStatusTransition(previous, current opc.LowerStatus, existed bool) {
	if !existed {
		previous = opc.LowerStatus{SourceID: current.SourceID}
	}
	type transition struct{ kind, before, after string }
	transitions := make([]transition, 0, 5)
	if previous.Connection != current.Connection {
		transitions = append(transitions, transition{"connection", string(previous.Connection), string(current.Connection)})
	}
	if previous.Session != current.Session {
		transitions = append(transitions, transition{"session", string(previous.Session), string(current.Session)})
	}
	if previous.Subscription != current.Subscription {
		transitions = append(transitions, transition{"subscription", string(previous.Subscription), string(current.Subscription)})
	}
	if previous.Catalog != current.Catalog {
		transitions = append(transitions, transition{"catalog", string(previous.Catalog), string(current.Catalog)})
	}
	if previous.LastError != current.LastError {
		transitions = append(transitions, transition{"error", previous.LastError, current.LastError})
	}

	occurredAt := time.Now().UTC()
	events := make([]domain.SourceEvent, 0, len(transitions))
	for _, change := range transitions {
		events = append(events, domain.SourceEvent{SourceID: current.SourceID, Kind: change.kind,
			Previous: change.before, Current: change.after, Message: current.LastError, OccurredAt: occurredAt})
	}
	r.statusPersistMu.Lock()
	r.dirtySourceEvents = append(r.dirtySourceEvents, events...)
	dropped := 0
	if overflow := len(r.dirtySourceEvents) - maxDirtyQueueItems; overflow > 0 {
		trimmed := make([]domain.SourceEvent, maxDirtyQueueItems)
		copy(trimmed, r.dirtySourceEvents[overflow:])
		r.dirtySourceEvents = trimmed
		r.droppedSourceEvents += uint64(overflow)
		dropped = overflow
	}
	// Alarm rows represent current conditions, so record a monotonic dirty
	// generation instead of a value snapshot; retryDirtyStatuses always reads
	// the authoritative live status and operational state to avoid out-of-order
	// stale overwrites. Event history remains ordered and bounded so a sustained
	// SQLite outage cannot cause unbounded memory growth.
	r.markDirtyAlarmLocked(current.SourceID)
	r.statusPersistMu.Unlock()
	if dropped > 0 {
		slog.Warn("evicted oldest dirty source events after queue cap", "dropped", dropped, "cap", maxDirtyQueueItems)
	}
	// Lower status callbacks are part of the OPC connection supervision path.
	// Never make them wait for SQLite; a single worker drains the durable queue.
	select {
	case r.statusPersistWake <- struct{}{}:
	default:
	}
}

func (r *Runtime) retryDirtyStatuses(ctx context.Context) {
	r.statusRetryMu.Lock()
	defer r.statusRetryMu.Unlock()
	var eventErr error
	var alarmErr error
	persistedEvents := false
	persistedAlarms := false
	for {
		r.statusPersistMu.Lock()
		if len(r.dirtySourceEvents) == 0 {
			r.dirtySourceEvents = nil
			r.statusPersistMu.Unlock()
			break
		}
		event := r.dirtySourceEvents[0]
		r.statusPersistMu.Unlock()
		if _, err := r.repo.AppendSourceEvent(ctx, event); err != nil {
			eventErr = err
			break
		}
		persistedEvents = true
		r.statusPersistMu.Lock()
		r.dirtySourceEvents[0] = domain.SourceEvent{}
		r.dirtySourceEvents = r.dirtySourceEvents[1:]
		if len(r.dirtySourceEvents) == 0 {
			r.dirtySourceEvents = nil
		} else if cap(r.dirtySourceEvents) > 64 && len(r.dirtySourceEvents) < cap(r.dirtySourceEvents)/2 {
			compacted := make([]domain.SourceEvent, len(r.dirtySourceEvents))
			copy(compacted, r.dirtySourceEvents)
			r.dirtySourceEvents = compacted
		}
		r.statusPersistMu.Unlock()
	}
	// Reconcile alarms independently of source-event history failures so a
	// transient source_events insert error cannot leave stale open alarms.
	r.statusPersistMu.Lock()
	sourceIDs := make([]string, 0, len(r.dirtyAlarmGen))
	for sourceID := range r.dirtyAlarmGen {
		sourceIDs = append(sourceIDs, sourceID)
	}
	r.statusPersistMu.Unlock()
	sort.Strings(sourceIDs)
	needRewake := false
	for _, sourceID := range sourceIDs {
		r.statusPersistMu.Lock()
		gen, exists := r.dirtyAlarmGen[sourceID]
		r.statusPersistMu.Unlock()
		if !exists {
			continue
		}
		status, ok := r.LowerStatus(sourceID)
		if !ok {
			status = opc.LowerStatus{SourceID: sourceID}
		}
		if err := r.reconcileStatusAlarms(ctx, status); err != nil {
			alarmErr = err
			break
		}
		persistedAlarms = true
		r.statusPersistMu.Lock()
		// A newer callback may have bumped this source's generation while
		// SQLite was busy. Clear only the generation just reconciled.
		if currentGen, stillExists := r.dirtyAlarmGen[sourceID]; stillExists {
			if currentGen == gen {
				delete(r.dirtyAlarmGen, sourceID)
			} else {
				needRewake = true
			}
		}
		r.statusPersistMu.Unlock()
	}
	persistErr := eventErr
	if persistErr == nil {
		persistErr = alarmErr
	}
	r.mu.Lock()
	if persistErr != nil {
		r.statusPersistError = persistErr.Error()
	} else {
		r.statusPersistError = ""
	}
	r.mu.Unlock()
	if persistedEvents {
		r.broker.Publish(api.Event{Type: "source.event"})
	}
	if persistedAlarms {
		r.broker.Publish(api.Event{Type: "alarm.changed"})
	}
	if needRewake {
		select {
		case r.statusPersistWake <- struct{}{}:
		default:
		}
	}
}

func (r *Runtime) queueOperationalAlarmReconcile(sourceID string) {
	r.markDirtyAlarm(sourceID)
}

func (r *Runtime) reconcileStartupOrphanAlarms(ctx context.Context, sources []domain.Source) {
	queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	openSourceIDs, err := r.repo.ListOpenAlarmSourceIDs(queryCtx)
	if err != nil {
		slog.Warn("list open alarm sources on startup", "error", err)
		return
	}
	enabledByID := make(map[string]bool, len(sources))
	for _, source := range sources {
		enabledByID[source.ID] = source.Enabled
	}
	queued := false
	for _, sourceID := range openSourceIDs {
		if enabled, exists := enabledByID[sourceID]; !exists || !enabled {
			r.markDirtyAlarm(sourceID)
			queued = true
		}
	}
	if queued {
		r.retryDirtyStatuses(queryCtx)
	}
}

func (r *Runtime) checkOperationalAlarms(now time.Time) {
	for _, source := range r.routes.Sources() {
		status, ok := r.LowerStatus(source.ID)
		if !ok {
			continue
		}
		pqActive, _, _, staleActive := r.evaluateOperationalAlarms(source.ID, status, now)
		r.statusPersistMu.Lock()
		prev := r.reconciledOpAlarms[source.ID]
		r.statusPersistMu.Unlock()
		if pqActive != prev.pointQuality || staleActive != prev.dataStale {
			r.queueOperationalAlarmReconcile(source.ID)
		}
	}
}

func (r *Runtime) evaluateOperationalAlarms(sourceID string, status opc.LowerStatus, now time.Time) (pointQualityActive bool, badPoints, totalPoints int, dataStaleActive bool) {
	source, err := r.source(sourceID)
	if err != nil || !source.Enabled {
		return false, 0, 0, false
	}
	if status.Connection != opc.ConnectionConnected ||
		status.Session != opc.SessionActive ||
		status.Subscription != opc.SubscriptionActive ||
		status.Catalog != domain.CatalogReady {
		return false, 0, 0, false
	}
	r.mu.RLock()
	liveStatus := r.statuses[sourceID]
	catalog := r.catalogs[sourceID]
	for _, node := range catalog.Nodes {
		if !node.Retired && node.Class == domain.NodeClassVariable {
			totalPoints++
		}
	}
	effectiveEpoch := status.Epoch
	if liveStatus.Epoch == status.Epoch {
		if liveStatus.LastDataAt.After(status.LastDataAt) {
			status.LastDataAt = liveStatus.LastDataAt
		}
		if !liveStatus.ConnectedAt.IsZero() && status.ConnectedAt.IsZero() {
			status.ConnectedAt = liveStatus.ConnectedAt
		}
	}
	var badSince time.Time
	if r.sourceBadEpoch[sourceID] == effectiveEpoch {
		badPoints = len(r.sourceBadPoints[sourceID])
		badSince = r.sourceBadSince[sourceID]
	}
	grace := r.pointQualityGrace
	r.mu.RUnlock()

	pointQualityActive = badPoints > 0 && (grace <= 0 || (!badSince.IsZero() && !now.Before(badSince.Add(grace))))
	referenceTime := status.LastDataAt
	if referenceTime.IsZero() || (!status.ConnectedAt.IsZero() && status.ConnectedAt.After(referenceTime)) {
		referenceTime = status.ConnectedAt
	}
	threshold := r.dataStaleThreshold()
	dataStaleActive = threshold > 0 && totalPoints > 0 && !referenceTime.IsZero() && now.Sub(referenceTime) > threshold
	return pointQualityActive, badPoints, totalPoints, dataStaleActive
}

func (r *Runtime) reconcileStatusAlarms(ctx context.Context, status opc.LowerStatus) error {
	operational := false
	if source, err := r.source(status.SourceID); err == nil {
		operational = source.Enabled
	}
	connectionActive := operational && status.Connection == opc.ConnectionDisconnected && strings.TrimSpace(status.LastError) != ""
	// Connecting is an intermediate retry state. Keep an existing connection
	// alarm open until a real Connected status arrives, rather than resolving
	// and reopening it on every backoff cycle.
	reconcileConnection := !operational || status.Connection != opc.ConnectionConnecting
	connectionMessage := status.LastError
	if connectionMessage == "" {
		connectionMessage = "下级 OPC 连接已断开"
	}
	catalogActive := operational && status.Catalog == domain.CatalogConflict
	catalogMessage := "下级目录与分组点表存在冲突"
	if catalogActive {
		r.mu.RLock()
		if reason := r.quarantinedSources[status.SourceID]; reason != "" {
			catalogMessage = "目录被隔离：" + reason
		} else if r.index != nil {
			if conflicts := conflictsForSource(r.index.union.Conflicts, status.SourceID); len(conflicts) > 0 {
				catalogMessage = catalogConflictSummary(conflicts)
			}
		}
		r.mu.RUnlock()
	}
	subscriptionActive := operational && status.Connection == opc.ConnectionConnected && status.Session == opc.SessionActive && status.Subscription == opc.SubscriptionInactive

	pqActive, _, _, staleActive := r.evaluateOperationalAlarms(status.SourceID, status, r.now())
	r.statusPersistMu.Lock()
	prevOp := r.reconciledOpAlarms[status.SourceID]
	r.statusPersistMu.Unlock()
	reconcilePQ := !pqActive || !prevOp.pointQuality
	reconcileStale := !staleActive || !prevOp.dataStale
	pqMessage := "采集源存在非正常质量点位，请检查点位质量"
	staleMessage := fmt.Sprintf("下级数据源超过 %s 未收到新数据", r.dataStaleThreshold().Round(time.Second))

	conditions := []struct {
		kind      string
		severity  domain.AlarmSeverity
		message   string
		active    bool
		reconcile bool
	}{
		{"source.connection", domain.AlarmSeverityCritical, connectionMessage, connectionActive, reconcileConnection},
		{"source.catalog", domain.AlarmSeverityCritical, catalogMessage, catalogActive, true},
		{"source.subscription", domain.AlarmSeverityWarning, "下级 OPC 已连接但订阅未激活", subscriptionActive, true},
		{"source.point_quality", domain.AlarmSeverityWarning, pqMessage, pqActive, reconcilePQ},
		{"source.data_stale", domain.AlarmSeverityWarning, staleMessage, staleActive, reconcileStale},
	}
	updates := make([]store.AlarmCondition, 0, len(conditions))
	for _, condition := range conditions {
		if !condition.reconcile {
			continue
		}
		updates = append(updates, store.AlarmCondition{SourceID: status.SourceID, Kind: condition.kind,
			Severity: condition.severity, Message: condition.message, Active: condition.active})
	}
	if err := r.repo.ReconcileAlarms(ctx, updates); err != nil {
		return err
	}
	r.statusPersistMu.Lock()
	if r.reconciledOpAlarms == nil {
		r.reconciledOpAlarms = make(map[string]opAlarmState)
	}
	if !operational {
		delete(r.reconciledOpAlarms, status.SourceID)
	} else {
		r.reconciledOpAlarms[status.SourceID] = opAlarmState{pointQuality: pqActive, dataStale: staleActive}
	}
	r.statusPersistMu.Unlock()
	r.mu.Lock()
	if r.pointQualityOpen == nil {
		r.pointQualityOpen = make(map[string]bool)
	}
	if pqActive {
		r.pointQualityOpen[status.SourceID] = true
	} else {
		delete(r.pointQualityOpen, status.SourceID)
	}
	if r.dataStaleOpen == nil {
		r.dataStaleOpen = make(map[string]bool)
	}
	if staleActive {
		r.dataStaleOpen[status.SourceID] = true
	} else {
		delete(r.dataStaleOpen, status.SourceID)
	}
	r.mu.Unlock()
	return nil
}

func (r *Runtime) ListAlarms(ctx context.Context, request api.PageRequest) (api.AlarmPage, error) {
	limit, offset := normalizePage(request.Limit, request.Offset)
	items, total, err := r.repo.ListAlarms(ctx, store.AlarmFilter{SourceID: request.SourceID, State: request.Status,
		Query: request.Query, Limit: limit, Offset: offset})
	return api.AlarmPage{Items: items, Total: total, Limit: limit, Offset: offset}, err
}

func (r *Runtime) AcknowledgeAlarm(ctx context.Context, id int64, revision uint64) (domain.Alarm, error) {
	actor := requestActor(ctx)
	alarm, err := r.repo.AcknowledgeAlarm(ctx, id, revision, actor)
	if err != nil {
		return domain.Alarm{}, err
	}
	r.audit(ctx, "alarm.acknowledge", fmt.Sprint(id), alarm.Revision, map[string]any{"source_id": alarm.SourceID})
	r.broker.Publish(api.Event{Type: "alarm.changed", SourceID: alarm.SourceID, Revision: alarm.Revision, Data: alarm})
	return alarm, nil
}

func (r *Runtime) AcknowledgeAllAlarms(ctx context.Context) (api.AcknowledgeAllAlarmsResult, error) {
	actor := requestActor(ctx)
	count, err := r.repo.AcknowledgeAllOpenAlarms(ctx, actor)
	if err != nil {
		return api.AcknowledgeAllAlarmsResult{}, err
	}
	if count > 0 {
		r.audit(ctx, "alarm.acknowledge_all", "alarms", uint64(count), map[string]any{"acknowledged_count": count})
		r.broker.Publish(api.Event{Type: "alarm.changed", Data: map[string]any{"acknowledged_count": count}})
	}
	return api.AcknowledgeAllAlarmsResult{AcknowledgedCount: int(count)}, nil
}

func (r *Runtime) SilenceAlarm(ctx context.Context, id int64, revision uint64, until time.Time) (domain.Alarm, error) {
	if !until.IsZero() && until.Before(time.Now().UTC()) {
		return domain.Alarm{}, &domain.FieldError{Field: "silenced_until", Message: "must be in the future or empty"}
	}
	alarm, err := r.repo.SilenceAlarm(ctx, id, revision, until.UTC())
	if err != nil {
		return domain.Alarm{}, err
	}
	r.audit(ctx, "alarm.silence", fmt.Sprint(id), alarm.Revision, map[string]any{"source_id": alarm.SourceID, "until": until})
	r.broker.Publish(api.Event{Type: "alarm.changed", SourceID: alarm.SourceID, Revision: alarm.Revision, Data: alarm})
	return alarm, nil
}

func (r *Runtime) ListSourceEvents(ctx context.Context, request api.PageRequest) (api.SourceEventPage, error) {
	limit, offset := normalizePage(request.Limit, request.Offset)
	items, total, err := r.repo.ListSourceEvents(ctx, store.SourceEventFilter{SourceID: request.SourceID, Kind: request.Kind,
		Query: request.Query, Limit: limit, Offset: offset})
	return api.SourceEventPage{Items: items, Total: total, Limit: limit, Offset: offset}, err
}

func (r *Runtime) ListManagementAudit(ctx context.Context, request api.PageRequest) (api.AuditPage, error) {
	limit, offset := normalizePage(request.Limit, request.Offset)
	items, total, err := r.repo.ListAuditFiltered(ctx, store.AuditFilter{Kind: request.Kind, Query: request.Query, Limit: limit, Offset: offset})
	return api.AuditPage{Items: items, Total: total, Limit: limit, Offset: offset}, err
}

func (r *Runtime) ProbeSource(ctx context.Context, id string) (api.SourceProbeResult, error) {
	source, err := r.source(id)
	if err != nil {
		return api.SourceProbeResult{}, err
	}
	if err := validateOPCEndpointURL(source.Endpoint); err != nil {
		return api.SourceProbeResult{}, err
	}
	r.configMu.RLock()
	if r.closing.Load() {
		r.configMu.RUnlock()
		return api.SourceProbeResult{}, domain.ErrShuttingDown
	}
	r.probeMu.Lock()
	if r.activeProbes == nil {
		r.activeProbes = make(map[string]*probeFlight)
	}
	flight, joined := r.activeProbes[id]
	if !joined {
		flight = &probeFlight{done: make(chan struct{})}
		r.activeProbes[id] = flight
		r.wg.Add(1)
	}
	joinHook := r.onProbeJoin
	r.probeMu.Unlock()
	r.configMu.RUnlock()

	if joined {
		if joinHook != nil {
			joinHook()
		}
	} else {
		// Detach audit metadata from caller cancellation so caller A
		// disconnecting never cancels a coalesced probe shared with caller B.
		auditCtx := context.WithoutCancel(ctx)
		go func() {
			defer r.wg.Done()
			defer func() {
				r.probeMu.Lock()
				delete(r.activeProbes, id)
				r.probeMu.Unlock()
				close(flight.done)
			}()
			flight.result, flight.err = r.executeProbeSource(auditCtx, source)
		}()
	}

	select {
	case <-flight.done:
		return flight.result, flight.err
	case <-ctx.Done():
		return api.SourceProbeResult{}, ctx.Err()
	}
}

func (r *Runtime) executeProbeSource(auditCtx context.Context, source domain.Source) (api.SourceProbeResult, error) {
	r.mu.RLock()
	probeParent := r.shutdownContext
	runCtx := r.runContext
	probeFn := r.probeLower
	r.mu.RUnlock()
	if probeParent == nil {
		probeParent = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(probeParent, 45*time.Second)
	if runCtx != nil {
		stop := context.AfterFunc(runCtx, cancel)
		defer stop()
	}
	defer cancel()

	_, password, err := r.repo.SourceCredential(probeCtx, source.ID)
	if err != nil {
		return api.SourceProbeResult{}, err
	}
	if probeFn == nil {
		probeFn = opc.ProbeLower
	}
	result, err := probeFn(probeCtx, opc.LowerConfig{Source: source, Password: password,
		CertificateFile: r.options.CertificateFile, PrivateKeyFile: r.options.PrivateKeyFile,
		OperationTimeout: r.options.CommandTimeout, ConnectTimeout: 10 * time.Second})
	if err != nil {
		return api.SourceProbeResult{}, err
	}
	view := api.SourceProbeResult{SourceID: source.ID, Endpoint: source.Endpoint, OK: result.Error == "", Error: result.Error,
		EndpointCount: result.EndpointCount, NamespaceCount: result.NamespaceCount, VariableCount: result.VariableCount,
		MethodCount: result.MethodCount, DurationMS: result.DurationMS, TestedAt: result.TestedAt,
		Stages: make([]api.SourceProbeStage, len(result.Stages))}
	for index, stage := range result.Stages {
		view.Stages[index] = api.SourceProbeStage{Name: stage.Name, OK: stage.OK, Message: stage.Message, DurationMS: stage.DurationMS}
	}
	r.audit(auditCtx, "source.probe", source.ID, source.Revision, map[string]any{"ok": view.OK, "error": view.Error})
	return view, nil
}

func (r *Runtime) ProbeSourceDraft(ctx context.Context, req api.SourceProbeDraftRequest) (api.SourceProbeResult, error) {
	if len(req.Endpoint) > maxOPCEndpointLength {
		return api.SourceProbeResult{}, &domain.FieldError{Field: "endpoint", Message: fmt.Sprintf("must not exceed %d bytes", maxOPCEndpointLength)}
	}
	if len(req.Username) > maxOPCUsernameLength {
		return api.SourceProbeResult{}, &domain.FieldError{Field: "username", Message: fmt.Sprintf("must not exceed %d bytes", maxOPCUsernameLength)}
	}
	if req.Password != nil && len(*req.Password) > maxOPCPasswordLength {
		return api.SourceProbeResult{}, &domain.FieldError{Field: "password", Message: fmt.Sprintf("must not exceed %d bytes", maxOPCPasswordLength)}
	}
	if err := validateOPCEndpointURL(req.Endpoint); err != nil {
		return api.SourceProbeResult{}, err
	}
	policy, mode := normalizedSecurity(req.SecurityPolicy, req.SecurityMode)
	if !((policy == "None" && mode == "None") || (policy == "Basic256Sha256" && mode == "SignAndEncrypt")) {
		return api.SourceProbeResult{}, &domain.FieldError{Field: "security", Message: "supported combinations are None/None and Basic256Sha256/SignAndEncrypt"}
	}
	sourceID := strings.TrimSpace(req.SourceID)
	endpoint := strings.TrimSpace(req.Endpoint)
	username := strings.TrimSpace(req.Username)

	password := ""
	probeSource := domain.Source{
		ID:             "draft-probe",
		GroupID:        "draft",
		Endpoint:       endpoint,
		SecurityPolicy: policy,
		SecurityMode:   mode,
		Username:       username,
	}
	var auditRevision uint64
	if req.Password != nil {
		password = *req.Password
	}

	r.configMu.RLock()
	if r.closing.Load() {
		r.configMu.RUnlock()
		return api.SourceProbeResult{}, domain.ErrShuttingDown
	}
	if sourceID != "" {
		current, err := r.source(sourceID)
		if err != nil {
			r.configMu.RUnlock()
			return api.SourceProbeResult{}, err
		}
		probeSource.ID = current.ID
		probeSource.GroupID = current.GroupID
		auditRevision = current.Revision
		if req.Password == nil && current.HasPassword &&
			current.Username == username &&
			!endpointTargetChanged(current.Endpoint, endpoint) &&
			!securityDowngraded(current.SecurityPolicy, current.SecurityMode, policy, mode) {
			storedUsername, storedPassword, credErr := r.repo.SourceCredential(ctx, sourceID)
			if credErr != nil {
				r.configMu.RUnlock()
				return api.SourceProbeResult{}, credErr
			}
			if storedUsername == username {
				password = storedPassword
			}
		}
	}

	passSum := sha256.Sum256([]byte(password))
	flightKey := fmt.Sprintf("draft:%s\x00%s\x00%s\x00%s\x00%s\x00%s",
		sourceID, endpoint, policy, mode, username, hex.EncodeToString(passSum[:]))

	r.probeMu.Lock()
	if r.activeProbes == nil {
		r.activeProbes = make(map[string]*probeFlight)
	}
	flight, joined := r.activeProbes[flightKey]
	if !joined {
		activeDrafts := 0
		for key := range r.activeProbes {
			if strings.HasPrefix(key, "draft:") {
				activeDrafts++
			}
		}
		if activeDrafts >= maxConcurrentDraftProbes {
			r.probeMu.Unlock()
			r.configMu.RUnlock()
			return api.SourceProbeResult{}, fmt.Errorf("maximum %d concurrent draft probes reached: %w", maxConcurrentDraftProbes, domain.ErrTooManyRequests)
		}
		flight = &probeFlight{done: make(chan struct{})}
		r.activeProbes[flightKey] = flight
		r.wg.Add(1)
	}
	joinHook := r.onProbeJoin
	r.probeMu.Unlock()
	r.configMu.RUnlock()

	if joined {
		if joinHook != nil {
			joinHook()
		}
	} else {
		auditCtx := context.WithoutCancel(ctx)
		go func() {
			defer r.wg.Done()
			defer func() {
				r.probeMu.Lock()
				delete(r.activeProbes, flightKey)
				r.probeMu.Unlock()
				close(flight.done)
			}()
			flight.result, flight.err = r.executeProbeDraft(auditCtx, probeSource, password, sourceID, auditRevision)
		}()
	}

	select {
	case <-flight.done:
		return flight.result, flight.err
	case <-ctx.Done():
		return api.SourceProbeResult{}, ctx.Err()
	}
}

func (r *Runtime) executeProbeDraft(auditCtx context.Context, probeSource domain.Source, password, reportedSourceID string, auditRevision uint64) (api.SourceProbeResult, error) {
	r.mu.RLock()
	probeParent := r.shutdownContext
	runCtx := r.runContext
	probeFn := r.probeLower
	r.mu.RUnlock()
	if probeParent == nil {
		probeParent = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(probeParent, 45*time.Second)
	if runCtx != nil {
		stop := context.AfterFunc(runCtx, cancel)
		defer stop()
	}
	defer cancel()

	if probeFn == nil {
		probeFn = opc.ProbeLower
	}
	result, err := probeFn(probeCtx, opc.LowerConfig{
		Source: probeSource, Password: password,
		CertificateFile: r.options.CertificateFile, PrivateKeyFile: r.options.PrivateKeyFile,
		OperationTimeout: r.options.CommandTimeout, ConnectTimeout: 10 * time.Second,
	})
	if err != nil {
		return api.SourceProbeResult{}, err
	}
	view := api.SourceProbeResult{
		SourceID: reportedSourceID, Endpoint: probeSource.Endpoint, OK: result.Error == "", Error: result.Error,
		EndpointCount: result.EndpointCount, NamespaceCount: result.NamespaceCount, VariableCount: result.VariableCount,
		MethodCount: result.MethodCount, DurationMS: result.DurationMS, TestedAt: result.TestedAt,
		Stages: make([]api.SourceProbeStage, len(result.Stages)),
	}
	for index, stage := range result.Stages {
		view.Stages[index] = api.SourceProbeStage{Name: stage.Name, OK: stage.OK, Message: stage.Message, DurationMS: stage.DurationMS}
	}
	auditTarget := reportedSourceID
	if auditTarget == "" {
		auditTarget = probeSource.Endpoint
	}
	r.audit(auditCtx, "source.probe_draft", auditTarget, auditRevision, map[string]any{
		"endpoint": probeSource.Endpoint, "ok": view.OK, "error": view.Error,
	})
	return view, nil
}

func (r *Runtime) RestartSource(ctx context.Context, id string, revision uint64, rediscover bool) (api.SourceView, error) {
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.closing.Load() {
		return api.SourceView{}, domain.ErrShuttingDown
	}
	source, err := r.source(id)
	if err != nil {
		return api.SourceView{}, err
	}
	if source.Revision != revision {
		return api.SourceView{}, &domain.RevisionConflictError{Expected: revision, Actual: source.Revision}
	}
	if !source.Enabled {
		return api.SourceView{}, &domain.FieldError{Field: "enabled", Message: "disabled source cannot be restarted"}
	}
	if r.routes.PendingCount(source.GroupID) > 0 {
		return api.SourceView{}, domain.ErrGroupPending
	}
	r.mu.Lock()
	status := r.statuses[id]
	status.SourceID = id
	status.ReconnectCount++
	status.UpdatedAt = time.Now().UTC()
	r.statuses[id] = status
	r.mu.Unlock()
	r.stopLower(id)
	if err := r.startLower(source); err != nil {
		r.recordLowerStartFailure(source, err)
		return api.SourceView{}, err
	}
	kind := "source.reconnect"
	if rediscover {
		kind = "source.rediscover"
	}
	r.audit(ctx, kind, id, source.Revision, nil)
	r.broker.Publish(api.Event{Type: "source.status", SourceID: id, Data: r.sourceView(source)})
	return r.sourceView(source), nil
}

func requestActor(ctx context.Context) string {
	info := api.RequestInfoFromContext(ctx)
	if strings.TrimSpace(info.Actor) != "" {
		return info.Actor
	}
	return "manager"
}
