package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"rcd_manager/internal/api"
	"rcd_manager/internal/domain"
	"rcd_manager/internal/opc"
	"rcd_manager/internal/store"
)

type LowerFactory func(opc.LowerConfig, opc.LowerSink) (opc.LowerClient, error)
type CatalogPublisher func(domain.CatalogUnion, []domain.Group, []domain.Source) error
type CatalogIncompatibleInspector func(domain.CatalogUnion) map[string]string

const defaultPointQualityGrace = 10 * time.Second

type RuntimeOptions struct {
	OPCEndpoint           string
	OPCListen             string
	HTTPListen            string
	HTTPAllowedHosts      []string
	Development           bool
	DataDir               string
	DatabasePath          string
	LogDir                string
	CertificateFile       string
	PrivateKeyFile        string
	Version               string
	GitSHA                string
	MaxSources            int
	MaxSessions           int
	CommandTimeout        time.Duration
	CommandPendingTTL     time.Duration
	DataStaleThreshold    time.Duration
	DataStaleThresholdSet bool
	AuditRetention        time.Duration
	MaxAuditRows          int
	PublishingInterval    time.Duration
	SamplingInterval      time.Duration
	LowerFactory          LowerFactory
}

type lowerHandle struct {
	client     opc.LowerClient
	cancel     context.CancelFunc
	generation uint64
}

type pendingCommandMeta struct {
	generation       uint64
	epoch            uint64
	baselineSequence uint64
	armed            bool
	terminal         *pendingCommandTerminal
}

type pendingCommandTerminal struct {
	state    domain.CommandState
	status   domain.StatusCode
	message  string
	response string
}

type opAlarmState struct {
	pointQuality bool
	dataStale    bool
}

type sessionRefreshRequest struct {
	sessionID string
	groupID   string
}

type probeFlight struct {
	done   chan struct{}
	result api.SourceProbeResult
	err    error
}

type lowerStatusChange struct {
	previous opc.LowerStatus
	current  opc.LowerStatus
	existed  bool
}

// Runtime owns the mutable manager state. Configuration/catalog metadata is
// persisted, while samples remain exclusively in the sharded in-memory cache.
type Runtime struct {
	repo    *store.Repository
	routes  *domain.RouteTable
	broker  *api.Broker
	cache   *sampleCache
	options RuntimeOptions

	configMu               sync.RWMutex
	lifecycleMu            sync.Mutex
	flushMu                sync.Mutex
	commandMu              sync.Mutex
	statusPersistMu        sync.Mutex
	statusRetryMu          sync.Mutex
	probeMu                sync.Mutex
	refreshMu              sync.Mutex
	mu                     sync.RWMutex
	activeProbes           map[string]*probeFlight
	onProbeJoin            func()
	probeLower             func(context.Context, opc.LowerConfig) (opc.LowerProbeResult, error)
	catalogs               map[string]domain.SourceCatalog
	index                  *catalogIndex
	statuses               map[string]opc.LowerStatus
	lowers                 map[string]lowerHandle
	generations            map[string]uint64
	dirtyCatalogs          map[string]domain.SourceCatalog
	dirtyCommands          map[string]domain.PendingCommand
	dirtyAudits            map[string]domain.AuditEntry
	droppedAudits          uint64
	dirtySourceEvents      []domain.SourceEvent
	droppedSourceEvents    uint64
	dirtyAlarmGen          map[string]uint64
	alarmGenSeq            uint64
	reconciledOpAlarms     map[string]opAlarmState
	quarantinedSources     map[string]string
	sourceBadPoints        map[string]map[string]struct{}
	sourceBadSince         map[string]time.Time
	sourceBadEpoch         map[string]uint64
	pointQualityOpen       map[string]bool
	pointQualityGrace      time.Duration
	dataStaleOpen          map[string]bool
	clock                  func() time.Time
	pendingCommandMeta     map[string]pendingCommandMeta
	ackSequences           map[string]uint64
	ackEpochs              map[string]uint64
	catalogPersistError    string
	commandPersistError    string
	auditPersistError      string
	statusPersistError     string
	upstreamReconcileError string
	upstreamReconcileDirty bool
	conflictCount          int
	selectionCount         uint64
	lastSelectionAt        time.Time
	groupLastSelectedAt    map[string]time.Time
	lastLowerDataAt        time.Time
	lastSampleEventAt      time.Time
	sampleEventPending     bool
	startedAt              time.Time
	shutdownContext        context.Context
	shutdownCancel         context.CancelFunc
	runContext             context.Context
	runCancel              context.CancelFunc
	shutdownDone           chan struct{}
	refreshSession         func(sessionID, groupID string)
	pendingRefreshes       map[sessionRefreshRequest]struct{}
	refreshWake            chan struct{}
	statusPersistWake      chan struct{}
	catalogValidator       CatalogPublisher
	catalogReconciler      CatalogPublisher
	catalogInspector       CatalogIncompatibleInspector
	sessionViews           func() map[string]api.SessionView
	sessionClientInfoFn    func(sessionID string) (string, string, bool)
	subscriptionCount      func() int

	running          atomic.Bool
	ready            atomic.Bool
	closing          atomic.Bool
	started          bool
	wg               sync.WaitGroup
	inFlightCommands sync.WaitGroup
}

func NewRuntime(ctx context.Context, repo *store.Repository, options RuntimeOptions) (*Runtime, error) {
	if repo == nil {
		return nil, errors.New("repository is required")
	}
	if options.MaxSources <= 0 {
		options.MaxSources = 20
	}
	if options.MaxSessions <= 0 {
		options.MaxSessions = 10
	}
	if options.CommandTimeout <= 0 {
		options.CommandTimeout = 5 * time.Second
	}
	if options.CommandPendingTTL <= 0 {
		options.CommandPendingTTL = 30 * time.Second
	}
	if options.CommandPendingTTL < options.CommandTimeout {
		return nil, errors.New("command pending timeout must be greater than or equal to command timeout")
	}
	if options.DataStaleThreshold < 0 {
		return nil, errors.New("data stale threshold must be non-negative")
	}
	if !options.DataStaleThresholdSet && options.DataStaleThreshold == 0 {
		options.DataStaleThreshold = 90 * time.Second
	}
	options.DataStaleThresholdSet = true
	if options.AuditRetention <= 0 {
		options.AuditRetention = 90 * 24 * time.Hour
	}
	if options.MaxAuditRows <= 0 {
		options.MaxAuditRows = 100000
	}
	if options.PublishingInterval <= 0 {
		options.PublishingInterval = 250 * time.Millisecond
	}
	if options.SamplingInterval <= 0 {
		options.SamplingInterval = 250 * time.Millisecond
	}
	if options.LowerFactory == nil {
		options.LowerFactory = func(cfg opc.LowerConfig, sink opc.LowerSink) (opc.LowerClient, error) {
			return opc.NewLowerSupervisor(cfg, sink)
		}
	}

	groups, err := repo.ListGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("load groups: %w", err)
	}
	sources, err := repo.ListSources(ctx)
	if err != nil {
		return nil, fmt.Errorf("load sources: %w", err)
	}
	catalogs := make(map[string]domain.SourceCatalog, len(sources))
	for index := range sources {
		catalog, loadErr := repo.LoadSourceCatalog(ctx, sources[index].ID)
		if loadErr != nil {
			return nil, fmt.Errorf("load catalog for %s: %w", sources[index].ID, loadErr)
		}
		active := catalog.Nodes[:0]
		for _, node := range catalog.Nodes {
			// Retired nodes only survive the process in which they disappeared.
			if !node.Retired {
				active = append(active, node)
			}
		}
		catalog.Nodes = active
		if len(catalog.Nodes) == 0 {
			catalog.State = domain.CatalogDiscovering
		} else if catalog.State != domain.CatalogConflict {
			catalog.State = domain.CatalogCached
		}
		catalogs[catalog.SourceID] = catalog
		sources[index].CatalogState = catalog.State
	}
	index, states, conflicts, err := validateCatalogs(catalogs)
	if err != nil {
		return nil, err
	}
	for sourceIndex := range sources {
		if state, ok := states[sources[sourceIndex].ID]; ok {
			sources[sourceIndex].CatalogState = state
			catalog := catalogs[sources[sourceIndex].ID]
			catalog.State = state
			catalogs[sources[sourceIndex].ID] = catalog
		}
	}
	routes, err := domain.NewRouteTable(groups, sources)
	if err != nil {
		return nil, fmt.Errorf("build route table: %w", err)
	}
	selectionCount, lastSelectionAt, groupLastSelectedAt, err := loadSelectionMetrics(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("load selection metrics: %w", err)
	}
	now := time.Now().UTC()
	if err := repo.PruneOperationalHistory(ctx, now.Add(-options.AuditRetention), options.MaxAuditRows); err != nil {
		return nil, fmt.Errorf("prune operational history: %w", err)
	}
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	runtime := &Runtime{
		repo: repo, routes: routes, broker: api.NewBroker(), cache: newSampleCache(), options: options,
		catalogs: catalogs, index: index, statuses: make(map[string]opc.LowerStatus),
		lowers: make(map[string]lowerHandle), generations: make(map[string]uint64),
		dirtyCatalogs: make(map[string]domain.SourceCatalog),
		dirtyCommands: make(map[string]domain.PendingCommand), dirtyAudits: make(map[string]domain.AuditEntry),
		dirtyAlarmGen:      make(map[string]uint64),
		reconciledOpAlarms: make(map[string]opAlarmState),
		quarantinedSources: make(map[string]string),
		sourceBadPoints:    make(map[string]map[string]struct{}),
		sourceBadSince:     make(map[string]time.Time),
		sourceBadEpoch:     make(map[string]uint64),
		pointQualityOpen:   make(map[string]bool),
		pointQualityGrace:  defaultPointQualityGrace,
		dataStaleOpen:      make(map[string]bool),
		clock:              time.Now,
		pendingCommandMeta: make(map[string]pendingCommandMeta),
		ackSequences:       make(map[string]uint64),
		ackEpochs:          make(map[string]uint64),
		activeProbes:       make(map[string]*probeFlight),
		probeLower:         opc.ProbeLower,
		shutdownContext:    shutdownCtx,
		shutdownCancel:     shutdownCancel,
		pendingRefreshes:   make(map[sessionRefreshRequest]struct{}),
		refreshWake:        make(chan struct{}, 1),
		statusPersistWake:  make(chan struct{}, 1),
		conflictCount:      conflicts, selectionCount: selectionCount, lastSelectionAt: lastSelectionAt,
		groupLastSelectedAt: groupLastSelectedAt, startedAt: now,
	}
	// Rehydrate in-flight command locks before any OPC Session can be accepted.
	for offset := 0; ; offset += 1000 {
		pending, total, loadErr := repo.ListCommandsFiltered(ctx, store.CommandFilter{Status: string(domain.CommandWaiting), Limit: 1000, Offset: offset})
		if loadErr != nil {
			return nil, fmt.Errorf("load pending commands: %w", loadErr)
		}
		for _, command := range pending {
			if restoreErr := routes.RestorePending(command); restoreErr != nil {
				slog.Warn("ignore invalid persisted command", "command_id", command.ID, "error", restoreErr)
			}
		}
		if offset+len(pending) >= total || len(pending) == 0 {
			break
		}
	}
	for _, command := range routes.SweepExpired(now, options.CommandPendingTTL) {
		if saveErr := repo.SaveCommand(ctx, command); saveErr != nil {
			return nil, fmt.Errorf("persist expired restored command %s: %w", command.ID, saveErr)
		}
	}
	for _, source := range sources {
		lastError := ""
		if source.CatalogState == domain.CatalogConflict {
			lastError = catalogConflictSummary(conflictsForSource(index.union.Conflicts, source.ID))
		}
		runtime.statuses[source.ID] = opc.LowerStatus{
			SourceID: source.ID, Connection: opc.ConnectionDisconnected, Session: opc.SessionInactive,
			Subscription: opc.SubscriptionInactive, Catalog: source.CatalogState, LastError: lastError, UpdatedAt: now,
		}
	}
	return runtime, nil
}

func (r *Runtime) Start(ctx context.Context) error {
	r.configMu.Lock()
	defer r.configMu.Unlock()
	r.lifecycleMu.Lock()
	if r.started {
		r.lifecycleMu.Unlock()
		return errors.New("runtime cannot be restarted")
	}
	r.started = true
	r.closing.Store(false)
	r.running.Store(true)
	r.mu.Lock()
	r.runContext, r.runCancel = context.WithCancel(ctx)
	r.shutdownDone = nil
	r.mu.Unlock()
	r.lifecycleMu.Unlock()
	sources := r.routes.Sources()
	r.reconcileStartupOrphanAlarms(ctx, sources)
	for _, source := range sources {
		if source.Enabled {
			if err := r.startLower(source); err != nil {
				slog.Error("start lower OPC supervisor", "source_id", source.ID, "error", err)
				r.recordLowerStartFailure(source, err)
			}
		}
	}
	if !r.running.Load() || r.closing.Load() {
		return domain.ErrShuttingDown
	}
	r.ready.Store(true)
	r.wg.Add(1)
	go r.commandSweeper()
	r.wg.Add(1)
	go r.sessionRefreshWorker()
	r.wg.Add(1)
	go r.retentionSweeper()
	return nil
}

// BeginShutdown marks the runtime as closing, closes the SSE broker, and
// cancels the shutdown context immediately so active /api/v1/events streams
// and ProbeSource requests unblock before HTTP shutdown drains requests.
func (r *Runtime) BeginShutdown() {
	r.closing.Store(true)
	r.ready.Store(false)
	r.broker.Close()
	r.mu.RLock()
	cancel := r.shutdownCancel
	r.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

func (r *Runtime) Close() {
	_ = r.CloseContext(context.Background())
}

func (r *Runtime) flushDirtyState(ctx context.Context) {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	r.retryDirtyCommands(ctx)
	r.persistDirtyCatalogs(ctx)
	r.retryDirtyAudits(ctx)
	r.retryDirtyStatuses(ctx)
}

func (r *Runtime) CloseContext(ctx context.Context) error {
	r.BeginShutdown()
	r.lifecycleMu.Lock()
	r.mu.Lock()
	done := r.shutdownDone
	startWaiter := false
	if r.running.Load() {
		r.running.Store(false)
		if r.runCancel != nil {
			r.runCancel()
		}
		for sourceID, handle := range r.lowers {
			r.generations[sourceID]++
			handle.cancel()
			delete(r.lowers, sourceID)
		}
		done = make(chan struct{})
		r.shutdownDone = done
		startWaiter = true
	}
	r.mu.Unlock()
	r.lifecycleMu.Unlock()
	if startWaiter {
		go func() {
			// Every path that can add a worker or in-flight command is
			// serialized by configMu and rechecks running/closing before
			// WaitGroup.Add. Waiting for this short gate asynchronously makes
			// CloseContext honor its deadline even if a configuration/DPAPI/
			// factory operation is currently blocked.
			r.configMu.Lock()
			r.configMu.Unlock()
			r.inFlightCommands.Wait()
			r.wg.Wait()
			flushContext, flushCancel := context.WithTimeout(context.Background(), 2*time.Second)
			r.flushDirtyState(flushContext)
			flushCancel()
			close(done)
		}()
	}
	if done == nil {
		flushContext, flushCancel := context.WithTimeout(context.Background(), 2*time.Second)
		r.flushDirtyState(flushContext)
		flushCancel()
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		// Always flush pending durable state before returning so RunProgram's
		// defer repository.Close() cannot discard dirty records when workers
		// exceed the shutdown deadline.
		flushContext, flushCancel := context.WithTimeout(context.Background(), 2*time.Second)
		r.flushDirtyState(flushContext)
		flushCancel()
		return ctx.Err()
	}
}

func (r *Runtime) emitSessionRouteChanges(changes []domain.SessionRouteChange) {
	for _, change := range changes {
		r.queueSessionRefresh(change.SessionID, change.Route.GroupID)
		r.broker.Publish(api.Event{
			Type:      "selection.changed",
			SessionID: change.SessionID,
			GroupID:   change.Route.GroupID,
			Revision:  change.Route.Revision,
			Data:      change,
		})
	}
}

func (r *Runtime) syncCatalogStatusesLocked(states map[string]domain.CatalogState, index *catalogIndex, now time.Time) []lowerStatusChange {
	changes := make([]lowerStatusChange, 0, len(states))
	for id, state := range states {
		previousStatus, existed := r.statuses[id]
		status := previousStatus
		status.SourceID = id
		status.Catalog = state
		if state == domain.CatalogConflict {
			if status.LastError == "" || strings.HasPrefix(status.LastError, "catalog conflict:") || strings.HasPrefix(status.LastError, "catalog rejected:") {
				if reason := r.quarantinedSources[id]; reason != "" {
					status.LastError = "catalog rejected: " + reason
				} else if index != nil {
					status.LastError = catalogConflictSummary(conflictsForSource(index.union.Conflicts, id))
				}
			}
		} else if strings.HasPrefix(status.LastError, "catalog conflict:") || strings.HasPrefix(status.LastError, "catalog rejected:") {
			status.LastError = ""
		}
		status.UpdatedAt = now
		r.statuses[id] = status
		if !existed || lowerStatusControlChanged(previousStatus, status) {
			changes = append(changes, lowerStatusChange{previous: previousStatus, current: status, existed: existed})
		}
	}
	return changes
}

func (r *Runtime) SetRefreshHandler(handler func(sessionID, groupID string)) {
	r.mu.Lock()
	r.refreshSession = handler
	r.mu.Unlock()
}

func (r *Runtime) queueSessionRefresh(sessionID, groupID string) {
	r.mu.RLock()
	handler := r.refreshSession
	ctx := r.runContext
	r.mu.RUnlock()
	if handler == nil || ctx == nil || !r.running.Load() {
		return
	}
	r.refreshMu.Lock()
	if r.pendingRefreshes == nil {
		r.pendingRefreshes = make(map[sessionRefreshRequest]struct{})
	}
	r.pendingRefreshes[sessionRefreshRequest{sessionID: sessionID, groupID: groupID}] = struct{}{}
	r.refreshMu.Unlock()
	select {
	case r.refreshWake <- struct{}{}:
	default:
	}
}

func (r *Runtime) sessionRefreshWorker() {
	defer r.wg.Done()
	r.mu.RLock()
	ctx := r.runContext
	r.mu.RUnlock()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.refreshWake:
			for {
				if ctx.Err() != nil {
					return
				}
				r.refreshMu.Lock()
				if len(r.pendingRefreshes) == 0 {
					r.refreshMu.Unlock()
					break
				}
				batch := make([]sessionRefreshRequest, 0, len(r.pendingRefreshes))
				for req := range r.pendingRefreshes {
					batch = append(batch, req)
				}
				clear(r.pendingRefreshes)
				r.refreshMu.Unlock()
				r.mu.RLock()
				handler := r.refreshSession
				r.mu.RUnlock()
				if handler == nil {
					continue
				}
				for _, request := range batch {
					if ctx.Err() != nil {
						return
					}
					handler(request.sessionID, request.groupID)
				}
			}
		}
	}
}

func (r *Runtime) retentionSweeper() {
	defer r.wg.Done()
	r.mu.RLock()
	ctx := r.runContext
	r.mu.RUnlock()
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pruneCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := r.repo.PruneOperationalHistory(pruneCtx, time.Now().UTC().Add(-r.options.AuditRetention), r.options.MaxAuditRows)
			cancel()
			if err != nil {
				slog.Error("prune operational history", "error", err)
			}
		}
	}
}

func (r *Runtime) SetCatalogIncompatibleInspector(inspector CatalogIncompatibleInspector) {
	r.mu.Lock()
	r.catalogInspector = inspector
	r.mu.Unlock()
}

func (r *Runtime) SetCatalogHandlers(validator, reconciler CatalogPublisher) error {
	r.mu.Lock()
	r.catalogValidator = validator
	r.catalogReconciler = reconciler
	union := cloneCatalogUnion(r.index.union)
	r.mu.Unlock()
	groups, sources := r.routes.Groups(), r.routes.Sources()
	if validator != nil {
		if err := validator(union, groups, sources); err != nil {
			r.recordReconcileError(err)
			return err
		}
	}
	if reconciler != nil {
		if err := reconciler(union, groups, sources); err != nil {
			r.recordUpstreamReconcileResult(err)
			return err
		}
	}
	r.recordUpstreamReconcileResult(nil)
	return nil
}

func (r *Runtime) reconcileUpstream() error {
	r.mu.RLock()
	handler := r.catalogReconciler
	union := cloneCatalogUnion(r.index.union)
	r.mu.RUnlock()
	if handler == nil {
		return nil
	}
	err := handler(union, r.routes.Groups(), r.routes.Sources())
	r.recordUpstreamReconcileResult(err)
	return err
}

func (r *Runtime) validateUpstream(index *catalogIndex, groups []domain.Group, sources []domain.Source) error {
	r.mu.RLock()
	validator := r.catalogValidator
	r.mu.RUnlock()
	if validator == nil {
		return nil
	}
	union := domain.CatalogUnion{Groups: map[string]map[string]domain.CatalogNode{}, SourceStates: map[string]domain.CatalogState{}}
	if index != nil {
		union = cloneCatalogUnion(index.union)
	}
	return validator(union, groups, sources)
}

func (r *Runtime) recordReconcileError(err error) {
	r.mu.Lock()
	if err == nil {
		if len(r.quarantinedSources) == 0 {
			r.upstreamReconcileError = ""
		}
	} else {
		r.upstreamReconcileError = err.Error()
	}
	r.mu.Unlock()
}

func (r *Runtime) recordUpstreamReconcileResult(err error) {
	r.mu.Lock()
	r.upstreamReconcileDirty = err != nil
	if err == nil {
		if len(r.quarantinedSources) == 0 {
			r.upstreamReconcileError = ""
		}
	} else {
		r.upstreamReconcileError = err.Error()
	}
	r.mu.Unlock()
}

func (r *Runtime) SetSessionViewHandler(handler func() map[string]api.SessionView) {
	r.mu.Lock()
	r.sessionViews = handler
	r.mu.Unlock()
}

func (r *Runtime) SetSessionClientInfoHandler(handler func(sessionID string) (clientName, remoteAddress string, ok bool)) {
	r.mu.Lock()
	r.sessionClientInfoFn = handler
	r.mu.Unlock()
}

func (r *Runtime) SetSubscriptionCountHandler(handler func() int) {
	r.mu.Lock()
	r.subscriptionCount = handler
	r.mu.Unlock()
}

func loadSelectionMetrics(ctx context.Context, repo *store.Repository) (uint64, time.Time, map[string]time.Time, error) {
	groupTimes := make(map[string]time.Time)
	var count uint64
	var latest time.Time
	for offset := 0; ; offset += 1000 {
		entries, total, err := repo.ListAudit(ctx, 1000, offset)
		if err != nil {
			return 0, time.Time{}, nil, err
		}
		for _, entry := range entries {
			groupID := ""
			switch entry.Kind {
			case "group.default_source":
				groupID = entry.Target
			case "session.selection":
				if separator := strings.LastIndex(entry.Target, "/"); separator >= 0 {
					groupID = entry.Target[separator+1:]
				}
			default:
				continue
			}
			count++
			if entry.OccurredAt.After(latest) {
				latest = entry.OccurredAt
			}
			if groupID != "" && entry.OccurredAt.After(groupTimes[groupID]) {
				groupTimes[groupID] = entry.OccurredAt
			}
		}
		if offset+len(entries) >= total || len(entries) == 0 {
			break
		}
	}
	return count, latest, groupTimes, nil
}

func (r *Runtime) CatalogUnion() domain.CatalogUnion {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := domain.CatalogUnion{
		Groups:       make(map[string]map[string]domain.CatalogNode, len(r.index.union.Groups)),
		SourceStates: make(map[string]domain.CatalogState, len(r.index.union.SourceStates)),
		Conflicts:    append([]domain.CatalogConflictDetail(nil), r.index.union.Conflicts...),
	}
	for groupID, nodes := range r.index.union.Groups {
		copyNodes := make(map[string]domain.CatalogNode, len(nodes))
		for identifier, node := range nodes {
			copyNodes[identifier] = node
		}
		result.Groups[groupID] = copyNodes
	}
	for sourceID, state := range r.index.union.SourceStates {
		result.SourceStates[sourceID] = state
	}
	return result
}

func (r *Runtime) startLower(source domain.Source) error {
	r.mu.Lock()
	ctx := r.runContext
	if ctx == nil || !r.running.Load() || ctx.Err() != nil {
		r.mu.Unlock()
		return nil
	}
	if old, exists := r.lowers[source.ID]; exists {
		old.cancel()
		delete(r.lowers, source.ID)
	}
	r.generations[source.ID]++
	generation := r.generations[source.ID]
	previousStatus := r.statuses[source.ID]
	r.mu.Unlock()

	_, password, err := r.repo.SourceCredential(ctx, source.ID)
	if err != nil {
		return err
	}
	proxy := &lowerSinkProxy{runtime: r, sourceID: source.ID, generation: generation,
		reconnectBase: previousStatus.ReconnectCount, lastDataAt: previousStatus.LastDataAt, lastProbeAt: previousStatus.LastProbeAt}
	client, err := r.options.LowerFactory(opc.LowerConfig{
		Source: source, Password: password, CertificateFile: r.options.CertificateFile,
		PrivateKeyFile: r.options.PrivateKeyFile, PublishingInterval: r.options.PublishingInterval,
		SamplingInterval: r.options.SamplingInterval, MonitorBatchSize: opc.DefaultMonitorBatchSize,
		OperationTimeout: r.options.CommandTimeout, AckProbeTimeout: r.options.CommandPendingTTL,
	}, proxy)
	if err != nil {
		return err
	}
	lowerCtx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	if !r.running.Load() || ctx.Err() != nil || r.generations[source.ID] != generation {
		r.mu.Unlock()
		cancel()
		return nil
	}
	r.wg.Add(1)
	r.lowers[source.ID] = lowerHandle{client: client, cancel: cancel, generation: generation}
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		runErr := client.Run(lowerCtx)
		if lowerCtx.Err() == nil {
			if runErr == nil {
				runErr = errors.New("lower OPC supervisor stopped unexpectedly")
			}
			slog.Error("lower OPC supervisor stopped", "source_id", source.ID, "error", runErr)
			exitEpoch := proxy.maxLocalEpoch.Load()
			if exitEpoch == 0 {
				exitEpoch = 1
			}
			proxy.OnLowerStatus(opc.LowerStatus{SourceID: source.ID, Connection: opc.ConnectionDisconnected,
				Session: opc.SessionInactive, Subscription: opc.SubscriptionInactive,
				Catalog: source.CatalogState, Epoch: exitEpoch, LastError: runErr.Error(), UpdatedAt: time.Now().UTC()})
		}
		r.mu.Lock()
		if current, exists := r.lowers[source.ID]; exists && current.generation == generation {
			delete(r.lowers, source.ID)
		}
		r.mu.Unlock()
	}()
	return nil
}

func (r *Runtime) recordLowerStartFailure(source domain.Source, err error) {
	r.mu.RLock()
	current := r.statuses[source.ID]
	r.mu.RUnlock()
	r.OnLowerStatus(opc.LowerStatus{SourceID: source.ID, Connection: opc.ConnectionDisconnected,
		Session: opc.SessionInactive, Subscription: opc.SubscriptionInactive,
		Catalog: source.CatalogState, Epoch: current.Epoch, ReconnectCount: current.ReconnectCount,
		LastDataAt: current.LastDataAt, LastProbeAt: current.LastProbeAt,
		LastError: err.Error(), UpdatedAt: time.Now().UTC()})
}

func (r *Runtime) stopLower(sourceID string) {
	now := r.now()
	r.mu.Lock()
	r.generations[sourceID]++
	if handle, ok := r.lowers[sourceID]; ok {
		handle.cancel()
		delete(r.lowers, sourceID)
	}
	previous, existed := r.statuses[sourceID]
	status := previous
	status.SourceID = sourceID
	status.Connection = opc.ConnectionDisconnected
	status.Session = opc.SessionInactive
	status.Subscription = opc.SubscriptionInactive
	if previous.Connection != opc.ConnectionDisconnected {
		status.DisconnectedAt = now
	}
	status.ConnectedAt = time.Time{}
	status.UpdatedAt = now
	r.statuses[sourceID] = status
	delete(r.sourceBadPoints, sourceID)
	delete(r.sourceBadSince, sourceID)
	delete(r.sourceBadEpoch, sourceID)
	delete(r.pointQualityOpen, sourceID)
	delete(r.dataStaleOpen, sourceID)
	r.mu.Unlock()
	if existed && lowerStatusControlChanged(previous, status) {
		r.persistLowerStatusTransition(previous, status, true)
	}
}

func (r *Runtime) now() time.Time {
	if r.clock != nil {
		return r.clock().UTC()
	}
	return time.Now().UTC()
}

func (r *Runtime) dataStaleThreshold() time.Duration {
	if r.options.DataStaleThresholdSet || r.options.DataStaleThreshold > 0 {
		return r.options.DataStaleThreshold
	}
	return 90 * time.Second
}

type lowerSinkProxy struct {
	runtime       *Runtime
	sourceID      string
	generation    uint64
	reconnectBase uint64
	lastDataAt    time.Time
	lastProbeAt   time.Time
	maxLocalEpoch atomic.Uint64
}

func (p *lowerSinkProxy) recordLocalEpoch(local uint64) {
	local &= 0xffffffff
	if local == 0 {
		return
	}
	for {
		current := p.maxLocalEpoch.Load()
		if local <= current {
			return
		}
		if p.maxLocalEpoch.CompareAndSwap(current, local) {
			return
		}
	}
}

func (p *lowerSinkProxy) OnLowerStatus(status opc.LowerStatus) {
	localEpoch := status.Epoch & 0xffffffff
	p.recordLocalEpoch(localEpoch)
	status.SourceID = p.sourceID
	status.Epoch = p.generation<<32 | localEpoch
	status.ReconnectCount += p.reconnectBase
	if status.LastDataAt.IsZero() {
		status.LastDataAt = p.lastDataAt
	}
	if status.LastProbeAt.IsZero() {
		status.LastProbeAt = p.lastProbeAt
	}
	p.runtime.onLowerStatus(status, p.generation)
}

func (p *lowerSinkProxy) OnCatalog(catalog domain.SourceCatalog) {
	p.runtime.onCatalog(p.sourceID, p.generation, catalog)
}

func (p *lowerSinkProxy) OnSample(_ string, key domain.NodeKey, sample domain.Sample) {
	localEpoch := sample.Epoch & 0xffffffff
	p.recordLocalEpoch(localEpoch)
	sample.Epoch = p.generation<<32 | localEpoch
	p.runtime.onSample(p.sourceID, key, sample, p.generation)
}

func (r *Runtime) OnLowerStatus(status opc.LowerStatus) {
	r.onLowerStatus(status, 0)
}

func (r *Runtime) onLowerStatus(status opc.LowerStatus, generation uint64) {
	now := r.now()
	r.mu.Lock()
	if generation != 0 && (!r.running.Load() || r.generations[status.SourceID] != generation) {
		r.mu.Unlock()
		return
	}
	previous, existed := r.statuses[status.SourceID]
	if existed && previous.Epoch > status.Epoch && status.Epoch != 0 {
		r.mu.Unlock()
		return
	}
	switch status.Connection {
	case opc.ConnectionConnected:
		if status.ConnectedAt.IsZero() {
			if existed && previous.Connection == opc.ConnectionConnected && !previous.ConnectedAt.IsZero() {
				status.ConnectedAt = previous.ConnectedAt
			} else {
				status.ConnectedAt = now
			}
		}
		status.DisconnectedAt = time.Time{}
	case opc.ConnectionDisconnected:
		if status.DisconnectedAt.IsZero() {
			if existed && previous.Connection == opc.ConnectionDisconnected && !previous.DisconnectedAt.IsZero() {
				status.DisconnectedAt = previous.DisconnectedAt
			} else if existed && previous.Connection != opc.ConnectionDisconnected {
				status.DisconnectedAt = now
			}
		}
		status.ConnectedAt = time.Time{}
	case opc.ConnectionConnecting:
		if status.DisconnectedAt.IsZero() && existed {
			status.DisconnectedAt = previous.DisconnectedAt
		}
		status.ConnectedAt = time.Time{}
	}
	if status.LastProbeLatencyMs == 0 && existed && status.Connection == opc.ConnectionConnected &&
		previous.Connection == opc.ConnectionConnected && status.LastProbeAt.Equal(previous.LastProbeAt) {
		status.LastProbeLatencyMs = previous.LastProbeLatencyMs
	}
	if status.Connection != opc.ConnectionConnected || status.Epoch != r.sourceBadEpoch[status.SourceID] {
		delete(r.sourceBadPoints, status.SourceID)
		delete(r.sourceBadSince, status.SourceID)
		r.sourceBadEpoch[status.SourceID] = status.Epoch
		if status.Connection != opc.ConnectionConnected {
			delete(r.pointQualityOpen, status.SourceID)
			delete(r.dataStaleOpen, status.SourceID)
		}
	}
	var promotedCatalog *domain.SourceCatalog
	var oldCatalog domain.SourceCatalog
	if catalog, ok := r.catalogs[status.SourceID]; ok {
		if catalog.State == domain.CatalogCached && len(catalog.Nodes) > 0 &&
			status.Connection == opc.ConnectionConnected &&
			status.Session == opc.SessionActive &&
			status.Subscription == opc.SubscriptionActive &&
			status.Catalog == domain.CatalogReady {
			if _, quarantined := r.quarantinedSources[status.SourceID]; !quarantined {
				oldCatalog = catalog
				catalog.State = domain.CatalogReady
				r.catalogs[status.SourceID] = catalog
				if r.index != nil {
					nextIndex := *r.index
					nextStates := make(map[string]domain.CatalogState, len(r.index.union.SourceStates)+1)
					for id, state := range r.index.union.SourceStates {
						nextStates[id] = state
					}
					nextStates[status.SourceID] = domain.CatalogReady
					nextIndex.union.SourceStates = nextStates
					r.index = &nextIndex
				}
				promoted := catalog
				promotedCatalog = &promoted
			}
		}
		status.Catalog = catalog.State
		if catalog.State == domain.CatalogConflict && strings.TrimSpace(status.LastError) == "" {
			if reason := r.quarantinedSources[status.SourceID]; reason != "" {
				status.LastError = "catalog rejected: " + reason
			} else if r.index != nil {
				status.LastError = catalogConflictSummary(conflictsForSource(r.index.union.Conflicts, status.SourceID))
			}
		}
	}
	r.statuses[status.SourceID] = status
	meaningfulChange := !existed || lowerStatusControlChanged(previous, status)
	publish := meaningfulChange || now.Sub(r.lastSampleEventAt) >= time.Second
	if publish {
		// LastDataAt-only status ticks and data-change invalidations share one
		// global budget. One query refresh observes every source's latest state.
		r.lastSampleEventAt = now
		r.sampleEventPending = false
	} else {
		r.sampleEventPending = true
	}
	r.mu.Unlock()
	if promotedCatalog != nil {
		r.syncPromotedCatalogReady(status.SourceID, oldCatalog, *promotedCatalog)
	}
	if meaningfulChange {
		r.persistLowerStatusTransition(previous, status, existed)
		r.broker.Publish(api.Event{Type: "source.status", SourceID: status.SourceID, Data: status})
	} else if publish {
		r.broker.Publish(api.Event{Type: "source.sample", SourceID: status.SourceID, Data: map[string]any{"source_id": status.SourceID}})
	}
}

func (r *Runtime) syncPromotedCatalogReady(sourceID string, oldCatalog, newCatalog domain.SourceCatalog) {
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.closing.Load() {
		return
	}
	r.mu.RLock()
	current, ok := r.catalogs[sourceID]
	r.mu.RUnlock()
	if !ok || current.State != domain.CatalogReady {
		return
	}
	groups := r.routes.Groups()
	sources := r.routes.Sources()
	changed := false
	for i := range sources {
		if sources[i].ID == sourceID && sources[i].CatalogState == domain.CatalogCached {
			sources[i].CatalogState = domain.CatalogReady
			changed = true
			break
		}
	}
	if changed {
		if routeChanges, err := r.routes.ApplyConfiguration(groups, sources); err != nil {
			slog.Error("sync promoted catalog state", "source_id", sourceID, "error", err)
		} else {
			r.emitSessionRouteChanges(routeChanges)
		}
	}
	r.persistSingleCatalog(oldCatalog, true, newCatalog)
}

func lowerStatusControlChanged(before, after opc.LowerStatus) bool {
	return before.SourceID != after.SourceID || before.Connection != after.Connection ||
		before.Session != after.Session || before.Subscription != after.Subscription ||
		before.Catalog != after.Catalog || before.Epoch != after.Epoch ||
		before.ReconnectCount != after.ReconnectCount || before.PointCount != after.PointCount ||
		before.SubscriptionCount != after.SubscriptionCount || before.LastError != after.LastError
}

func (r *Runtime) OnCatalog(catalog domain.SourceCatalog) {
	r.onCatalog(catalog.SourceID, 0, catalog)
}

func (r *Runtime) onCatalog(sourceID string, generation uint64, discovered domain.SourceCatalog) {
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.closing.Load() {
		return
	}
	if generation != 0 {
		r.mu.RLock()
		current := r.generations[sourceID]
		r.mu.RUnlock()
		if !r.running.Load() || current != generation {
			return
		}
	}
	source, err := r.source(sourceID)
	if err != nil {
		return
	}
	discovered.SourceID = sourceID
	discovered.GroupID = source.GroupID
	discovered.State = domain.CatalogReady
	if discovered.DiscoveredAt.IsZero() {
		discovered.DiscoveredAt = time.Now().UTC()
	}

	r.mu.RLock()
	previous := r.catalogs[sourceID]
	currentIndex := r.index
	before := cloneCatalogMap(r.catalogs)
	handler := r.catalogReconciler
	r.mu.RUnlock()
	merged := retainRemovedNodes(previous, discovered, currentIndex)
	candidate := cloneCatalogMap(before)
	candidate[sourceID] = merged
	index, states, _, validateErr := validateCatalogs(candidate)
	if validateErr != nil {
		slog.Error("reject discovered catalog", "source_id", sourceID, "error", validateErr)
		return
	}
	conflicts := r.enforceCatalogQuarantine(index, candidate, states, sourceID)
	recoveredLive := r.promoteRecoveredLiveCatalogStates(before, candidate, index, states, sourceID)
	for id, state := range states {
		catalog := candidate[id]
		catalog.State = state
		candidate[id] = catalog
	}
	groups := r.routes.Groups()
	sources := r.routes.Sources()
	for i := range sources {
		if state, ok := states[sources[i].ID]; ok {
			sources[i].CatalogState = state
		}
	}
	var newQuarantines map[string]string
	if err := r.validateUpstream(index, groups, sources); err != nil {
		index, states, conflicts, recoveredLive, newQuarantines, err = r.quarantineIncompatiblePeers(
			before, currentIndex, candidate, groups, sources,
			sourceID, sourceID, sourceID,
			index, states, conflicts, recoveredLive, err,
		)
		if err != nil {
			r.recordReconcileError(err)
			slog.Error("reject catalog before upstream publish", "source_id", sourceID, "error", err)
			r.isolateRejectedCatalog(sourceID, generation, discovered.DiscoveredAt, before, groups, sources, handler, err)
			return
		}
	}
	r.mu.Lock()
	if generation != 0 && (!r.running.Load() || r.generations[sourceID] != generation) {
		r.mu.Unlock()
		return
	}
	r.catalogs = candidate
	r.index = index
	r.conflictCount = conflicts
	delete(r.quarantinedSources, sourceID)
	for peerID, reason := range newQuarantines {
		r.quarantinedSources[peerID] = reason
	}
	if len(newQuarantines) > 0 {
		r.upstreamReconcileError = firstQuarantineReason(newQuarantines)
	}
	statusChanges := r.syncCatalogStatusesLocked(states, index, time.Now().UTC())
	reconcileQualitySources := r.pruneBadPointsLocked(index)
	r.mu.Unlock()
	for _, change := range statusChanges {
		r.persistLowerStatusTransition(change.previous, change.current, change.existed)
	}
	for _, id := range reconcileQualitySources {
		r.queueOperationalAlarmReconcile(id)
	}

	// Persist only catalogs whose nodes or state actually changed (skipping
	// expensive 5,900-row rewrites on identical reconnect discoveries). Retired
	// rows are harmless on disk and discarded by NewRuntime after restart.
	for id, catalog := range candidate {
		old, existed := before[id]
		_, peerQuarantined := newQuarantines[id]
		if id == sourceID || !existed || old.State != catalog.State || peerQuarantined {
			r.persistSingleCatalog(old, existed, catalog)
		}
	}
	routeChanges, err := r.routes.ApplyConfiguration(groups, sources)
	if err != nil {
		slog.Error("apply catalog selection state", "error", err)
	} else {
		r.emitSessionRouteChanges(routeChanges)
	}
	if handler != nil {
		if err := handler(cloneCatalogUnion(index.union), groups, sources); err != nil {
			slog.Error("reconcile upstream catalog", "error", err)
			r.recordUpstreamReconcileResult(err)
		} else {
			r.recordUpstreamReconcileResult(nil)
		}
	}
	r.backfillRecoveredSourcesLocked(recoveredLive)
	r.broker.Publish(api.Event{Type: "catalog.changed", Data: map[string]any{"source_id": sourceID}})
}

func (r *Runtime) OnSample(sourceID string, key domain.NodeKey, sample domain.Sample) {
	r.onSample(sourceID, key, sample, 0)
}

func (r *Runtime) onSample(sourceID string, key domain.NodeKey, sample domain.Sample, generation uint64) {
	now := r.now()
	ackPort := ""
	ackSequence := uint64(0)
	r.mu.Lock()
	if generation != 0 && (!r.running.Load() || r.generations[sourceID] != generation) {
		r.mu.Unlock()
		return
	}
	currentStatus := r.statuses[sourceID]
	if currentStatus.Epoch != 0 && sample.Epoch != currentStatus.Epoch {
		r.mu.Unlock()
		return
	}
	if strings.HasSuffix(key.Identifier, "_Send") && (sample.Type == "" || sample.Type == domain.DataTypeString) {
		// ACK handling is pinned by command/source/epoch and must survive a
		// concurrent catalog quarantine. Cache publication below still enforces
		// the current catalog shape, but a terminal ACK may complete the already
		// started command until its timeout.
		ackPort = strings.TrimSuffix(key.Identifier, "_Send")
		ackKey := sourceID + "\x00" + ackPort
		r.ackSequences[ackKey]++
		r.ackEpochs[ackKey] = sample.Epoch
		ackSequence = r.ackSequences[ackKey]
	}
	catalog := r.catalogs[sourceID]
	sourceNode, sourceNodeExists := r.index.sourceNode(sourceID, key.Identifier)
	if catalog.State == domain.CatalogConflict || !sourceNodeExists || sourceNode.Retired ||
		sourceNode.Class != domain.NodeClassVariable || !sampleMatchesCatalogNode(sample, sourceNode) {
		r.mu.Unlock()
		if ackPort != "" {
			r.completeWriteFromAck(sourceID, ackPort, sample, ackSequence)
		}
		return
	}
	if sample.Type == "" {
		sample.Type = sourceNode.DataType
	}
	if !r.cache.Put(sourceID, key, sample) {
		r.mu.Unlock()
		return
	}
	r.lastLowerDataAt = now
	status := currentStatus
	status.LastDataAt = now
	r.statuses[sourceID] = status
	badTransition := r.recordSampleQualityLocked(sourceID, key.Identifier, sample, now)
	needAlarmReconcile := badTransition || r.dataStaleOpen[sourceID]
	publishSampleEvent := now.Sub(r.lastSampleEventAt) >= time.Second
	if publishSampleEvent {
		r.lastSampleEventAt = now
		r.sampleEventPending = false
	} else {
		r.sampleEventPending = true
	}
	r.mu.Unlock()
	if needAlarmReconcile {
		r.queueOperationalAlarmReconcile(sourceID)
	}
	if ackPort != "" {
		r.completeWriteFromAck(sourceID, ackPort, sample, ackSequence)
	}
	if publishSampleEvent {
		r.broker.Publish(api.Event{Type: "source.sample", Data: map[string]any{"source_id": sourceID}})
	}
}

func (r *Runtime) flushPendingSampleEvent(now time.Time) {
	r.mu.Lock()
	if !r.sampleEventPending || now.Sub(r.lastSampleEventAt) < time.Second {
		r.mu.Unlock()
		return
	}
	r.sampleEventPending = false
	r.lastSampleEventAt = now
	r.mu.Unlock()
	// A generic sample event is sufficient: Web clients invalidate the active
	// overview/source/point queries and fetch the latest coalesced state.
	r.broker.Publish(api.Event{Type: "source.sample"})
}

func (r *Runtime) isolateRejectedCatalog(sourceID string, generation uint64, discoveredAt time.Time, before map[string]domain.SourceCatalog,
	groups []domain.Group, _ []domain.Source, handler CatalogPublisher, validationErr error,
) {
	r.mu.RLock()
	stale := generation != 0 && (!r.running.Load() || r.generations[sourceID] != generation)
	quarantinedSnapshot := make(map[string]string, len(r.quarantinedSources))
	for id, reason := range r.quarantinedSources {
		quarantinedSnapshot[id] = reason
	}
	beforeIndex := r.index
	var beforeConflicts []domain.CatalogConflictDetail
	if beforeIndex != nil {
		beforeConflicts = append([]domain.CatalogConflictDetail(nil), beforeIndex.union.Conflicts...)
	}
	r.mu.RUnlock()
	if stale {
		return
	}

	rejectedCatalogs := cloneCatalogMap(before)
	isolatedSources := r.routes.Sources()
	rejected := rejectedCatalogs[sourceID]
	rejected.SourceID = sourceID
	if source, ok := sourceByID(isolatedSources, sourceID); ok {
		rejected.GroupID = source.GroupID
	}
	rejected.State = domain.CatalogConflict
	rejected.DiscoveredAt = discoveredAt
	if before[sourceID].State == domain.CatalogConflict || beforeIndex == nil {
		rejected.Nodes = nil
	} else {
		retained := make([]domain.CatalogNode, 0, len(rejected.Nodes))
		for _, node := range rejected.Nodes {
			if !beforeIndex.sourceHasNode(sourceID, node.Key.Identifier) {
				continue
			}
			node.Retired = true
			retained = append(retained, node)
		}
		rejected.Nodes = retained
	}
	rejectedCatalogs[sourceID] = rejected
	for sourceIndex := range isolatedSources {
		id := isolatedSources[sourceIndex].ID
		if id == sourceID {
			isolatedSources[sourceIndex].CatalogState = domain.CatalogConflict
		} else if catalog, ok := rejectedCatalogs[id]; ok {
			isolatedSources[sourceIndex].CatalogState = catalog.State
		}
	}
	visible := make([]domain.SourceCatalog, 0, len(rejectedCatalogs))
	for id, catalog := range rejectedCatalogs {
		_, isQuarantined := quarantinedSnapshot[id]
		if id == sourceID || isQuarantined || catalog.State != domain.CatalogConflict {
			visible = append(visible, catalog)
		}
	}
	index, buildErr := buildCatalogIndex(visible)
	if buildErr != nil {
		slog.Error("build isolated catalog", "source_id", sourceID, "error", buildErr)
		return
	}
	for _, conflict := range beforeConflicts {
		// Replace any previous UpstreamRejected entry for sourceID with the
		// latest rejection detail below.
		if conflict.Kind == domain.ConflictUpstreamRejected && len(conflict.SourceIDs) == 1 && conflict.SourceIDs[0] == sourceID {
			continue
		}
		if !containsConflict(index.union.Conflicts, conflict) {
			index.union.Conflicts = append(index.union.Conflicts, conflict)
		}
	}
	for id, reason := range quarantinedSnapshot {
		if id == sourceID {
			continue
		}
		detail := domain.CatalogConflictDetail{
			Kind:      domain.ConflictUpstreamRejected,
			GroupID:   rejectedCatalogs[id].GroupID,
			SourceIDs: []string{id},
			Message:   reason,
		}
		if !containsConflict(index.union.Conflicts, detail) {
			index.union.Conflicts = append(index.union.Conflicts, detail)
		}
	}
	rejectedDetail := domain.CatalogConflictDetail{
		Kind:      domain.ConflictUpstreamRejected,
		GroupID:   rejected.GroupID,
		SourceIDs: []string{sourceID},
		Message:   validationErr.Error(),
	}
	if !containsConflict(index.union.Conflicts, rejectedDetail) {
		index.union.Conflicts = append(index.union.Conflicts, rejectedDetail)
	}
	sortCatalogConflicts(index.union.Conflicts)
	for _, source := range isolatedSources {
		index.union.SourceStates[source.ID] = source.CatalogState
	}

	r.mu.Lock()
	if generation != 0 && (!r.running.Load() || r.generations[sourceID] != generation) {
		r.mu.Unlock()
		return
	}
	r.catalogs = rejectedCatalogs
	r.index = index
	r.quarantinedSources[sourceID] = validationErr.Error()
	r.conflictCount = len(index.union.Conflicts)
	previousStatus, statusExisted := r.statuses[sourceID]
	status := previousStatus
	status.SourceID = sourceID
	status.Catalog = domain.CatalogConflict
	status.LastError = "catalog rejected: " + validationErr.Error()
	status.UpdatedAt = time.Now().UTC()
	r.statuses[sourceID] = status
	delete(r.sourceBadPoints, sourceID)
	delete(r.sourceBadSince, sourceID)
	delete(r.pointQualityOpen, sourceID)
	delete(r.dataStaleOpen, sourceID)
	r.mu.Unlock()

	routeChanges, err := r.routes.ApplyConfiguration(groups, isolatedSources)
	if err != nil {
		slog.Error("isolate rejected catalog route", "source_id", sourceID, "error", err)
	} else {
		r.emitSessionRouteChanges(routeChanges)
	}
	if !statusExisted || lowerStatusControlChanged(previousStatus, status) {
		r.persistLowerStatusTransition(previousStatus, status, statusExisted)
	}
	persistCtx, persistCancel := context.WithTimeout(context.Background(), 3*time.Second)
	replaceErr := r.repo.ReplaceSourceCatalog(persistCtx, rejected)
	persistCancel()
	if replaceErr != nil {
		r.mu.Lock()
		r.dirtyCatalogs[sourceID] = rejected
		r.catalogPersistError = replaceErr.Error()
		r.mu.Unlock()
	} else {
		r.mu.Lock()
		delete(r.dirtyCatalogs, sourceID)
		if len(r.dirtyCatalogs) == 0 {
			r.catalogPersistError = ""
		}
		r.mu.Unlock()
	}
	if handler != nil {
		if err := handler(cloneCatalogUnion(index.union), groups, isolatedSources); err != nil {
			slog.Error("reconcile isolated catalog", "source_id", sourceID, "error", err)
			r.recordUpstreamReconcileResult(err)
		} else {
			r.recordUpstreamReconcileResult(nil)
		}
	}
	r.broker.Publish(api.Event{Type: "catalog.changed", Data: map[string]any{"source_id": sourceID, "rejected": true}})
}

func sortCatalogConflicts(conflicts []domain.CatalogConflictDetail) {
	sort.SliceStable(conflicts, func(i, j int) bool {
		if conflicts[i].Identifier != conflicts[j].Identifier {
			return conflicts[i].Identifier < conflicts[j].Identifier
		}
		if conflicts[i].Kind != conflicts[j].Kind {
			return conflicts[i].Kind < conflicts[j].Kind
		}
		return conflicts[i].Message < conflicts[j].Message
	})
}

func containsConflict(conflicts []domain.CatalogConflictDetail, target domain.CatalogConflictDetail) bool {
	for _, existing := range conflicts {
		if existing.Kind == target.Kind && existing.GroupID == target.GroupID && existing.Identifier == target.Identifier &&
			existing.Message == target.Message && reflect.DeepEqual(existing.SourceIDs, target.SourceIDs) {
			return true
		}
	}
	return false
}

func (r *Runtime) enforceCatalogQuarantine(index *catalogIndex, catalogs map[string]domain.SourceCatalog, states map[string]domain.CatalogState, recoveringSourceID string) int {
	return r.enforceCatalogQuarantineWithExtra(index, catalogs, states, recoveringSourceID, nil)
}

func (r *Runtime) enforceCatalogQuarantineWithExtra(
	index *catalogIndex,
	catalogs map[string]domain.SourceCatalog,
	states map[string]domain.CatalogState,
	recoveringSourceID string,
	extra map[string]string,
) int {
	r.mu.RLock()
	combined := make(map[string]string, len(r.quarantinedSources)+len(extra))
	for sourceID, reason := range r.quarantinedSources {
		if sourceID == recoveringSourceID {
			continue
		}
		combined[sourceID] = reason
	}
	r.mu.RUnlock()
	for sourceID, reason := range extra {
		combined[sourceID] = reason
	}
	if index == nil {
		return 0
	}
	added := false
	for sourceID, reason := range combined {
		if _, exists := states[sourceID]; !exists {
			continue
		}
		states[sourceID] = domain.CatalogConflict
		index.union.SourceStates[sourceID] = domain.CatalogConflict
		detail := domain.CatalogConflictDetail{
			Kind:      domain.ConflictUpstreamRejected,
			GroupID:   catalogs[sourceID].GroupID,
			SourceIDs: []string{sourceID},
			Message:   reason,
		}
		if !containsConflict(index.union.Conflicts, detail) {
			index.union.Conflicts = append(index.union.Conflicts, detail)
			added = true
		}
	}
	if added {
		sortCatalogConflicts(index.union.Conflicts)
	}
	return len(index.union.Conflicts)
}

func (r *Runtime) promoteRecoveredLiveCatalogStates(
	before, candidate map[string]domain.SourceCatalog,
	index *catalogIndex,
	states map[string]domain.CatalogState,
	excludeSourceID string,
) []string {
	return r.promoteRecoveredLiveCatalogStatesWithExtra(before, candidate, index, states, excludeSourceID, nil)
}

func (r *Runtime) promoteRecoveredLiveCatalogStatesWithExtra(
	before, candidate map[string]domain.SourceCatalog,
	index *catalogIndex,
	states map[string]domain.CatalogState,
	excludeSourceID string,
	extraQuarantined map[string]string,
) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	recoveredLive := make([]string, 0)
	for id, state := range states {
		if id == excludeSourceID {
			continue
		}
		if before[id].State != domain.CatalogConflict || state != domain.CatalogCached {
			continue
		}
		if len(candidate[id].Nodes) == 0 {
			continue
		}
		if _, quarantined := r.quarantinedSources[id]; quarantined {
			continue
		}
		if _, quarantined := extraQuarantined[id]; quarantined {
			continue
		}
		st := r.statuses[id]
		if st.Connection == opc.ConnectionConnected && st.Session == opc.SessionActive && st.Subscription == opc.SubscriptionActive {
			states[id] = domain.CatalogReady
			if index != nil {
				index.union.SourceStates[id] = domain.CatalogReady
			}
			recoveredLive = append(recoveredLive, id)
		}
	}
	sort.Strings(recoveredLive)
	return recoveredLive
}

func (r *Runtime) findIncompatibleSources(
	index *catalogIndex,
	catalogs map[string]domain.SourceCatalog,
	groups []domain.Group,
	sources []domain.Source,
) map[string]string {
	if index == nil {
		return nil
	}
	r.mu.RLock()
	inspector := r.catalogInspector
	validator := r.catalogValidator
	r.mu.RUnlock()

	offending := make(map[string]string)
	if inspector != nil {
		badNodes := inspector(cloneCatalogUnion(index.union))
		if len(badNodes) > 0 {
			identifiers := make([]string, 0, len(badNodes))
			for identifier := range badNodes {
				identifiers = append(identifiers, identifier)
			}
			sort.Strings(identifiers)
			for _, identifier := range identifiers {
				reason := badNodes[identifier]
				point, ok := index.pointForNode(identifier)
				if !ok {
					continue
				}
				for _, sourceID := range point.SourceIDs {
					if _, exists := offending[sourceID]; !exists {
						offending[sourceID] = reason
					}
				}
			}
			return offending
		}
	}
	if validator == nil {
		return nil
	}
	// Fallback when only a custom validator callback was configured: ensure
	// management-level errors are not misattributed to sources by checking an
	// empty union first, then test each selectable source's catalog alone.
	emptyUnion := domain.CatalogUnion{
		Groups:       map[string]map[string]domain.CatalogNode{},
		SourceStates: map[string]domain.CatalogState{},
	}
	if validator(emptyUnion, groups, sources) != nil {
		return nil
	}
	sourceIDs := make([]string, 0, len(index.sourceNodes))
	for sourceID, nodes := range index.sourceNodes {
		if len(nodes) > 0 {
			sourceIDs = append(sourceIDs, sourceID)
		}
	}
	sort.Strings(sourceIDs)
	for _, sourceID := range sourceIDs {
		cat, ok := catalogs[sourceID]
		if !ok || len(cat.Nodes) == 0 {
			continue
		}
		singleIndex, err := buildCatalogIndex([]domain.SourceCatalog{cat})
		if err != nil {
			continue
		}
		if err := validator(cloneCatalogUnion(singleIndex.union), groups, sources); err != nil {
			offending[sourceID] = err.Error()
		}
	}
	return offending
}

func (r *Runtime) quarantineIncompatiblePeers(
	beforeCatalogs map[string]domain.SourceCatalog,
	beforeIndex *catalogIndex,
	candidateCatalogs map[string]domain.SourceCatalog,
	groups []domain.Group,
	candidateSources []domain.Source,
	protectedSourceID string,
	recoveringSourceID string,
	excludePromoteSourceID string,
	currentIndex *catalogIndex,
	currentStates map[string]domain.CatalogState,
	currentConflicts int,
	currentRecovered []string,
	validationErr error,
) (*catalogIndex, map[string]domain.CatalogState, int, []string, map[string]string, error) {
	if validationErr == nil {
		return currentIndex, currentStates, currentConflicts, currentRecovered, nil, nil
	}
	newQuarantines := make(map[string]string)
	index := currentIndex
	states := currentStates
	conflicts := currentConflicts
	recovered := currentRecovered
	err := validationErr

	for range len(candidateCatalogs) {
		offending := r.findIncompatibleSources(index, candidateCatalogs, groups, candidateSources)
		if len(offending) == 0 {
			return index, states, conflicts, recovered, nil, err
		}
		if protectedSourceID != "" {
			if _, protectedOffending := offending[protectedSourceID]; protectedOffending {
				return index, states, conflicts, recovered, nil, err
			}
		}
		added := 0
		for peerID, reason := range offending {
			if _, already := newQuarantines[peerID]; already {
				continue
			}
			peerCatalog, exists := candidateCatalogs[peerID]
			if !exists {
				continue
			}
			newQuarantines[peerID] = reason
			peerCatalog.State = domain.CatalogConflict
			if beforeCatalogs[peerID].State == domain.CatalogConflict || beforeIndex == nil {
				peerCatalog.Nodes = nil
			} else {
				retained := make([]domain.CatalogNode, 0, len(beforeCatalogs[peerID].Nodes))
				for _, node := range beforeCatalogs[peerID].Nodes {
					if !beforeIndex.sourceHasNode(peerID, node.Key.Identifier) {
						continue
					}
					node.Retired = true
					retained = append(retained, node)
				}
				peerCatalog.Nodes = retained
			}
			candidateCatalogs[peerID] = peerCatalog
			added++
		}
		if added == 0 {
			return index, states, conflicts, recovered, nil, err
		}
		var validateErr error
		index, states, _, validateErr = validateCatalogs(candidateCatalogs)
		if validateErr != nil {
			return index, states, conflicts, recovered, nil, err
		}
		conflicts = r.enforceCatalogQuarantineWithExtra(index, candidateCatalogs, states, recoveringSourceID, newQuarantines)
		recovered = r.promoteRecoveredLiveCatalogStatesWithExtra(beforeCatalogs, candidateCatalogs, index, states, excludePromoteSourceID, newQuarantines)
		for id, state := range states {
			catalog := candidateCatalogs[id]
			catalog.State = state
			candidateCatalogs[id] = catalog
		}
		for i := range candidateSources {
			if state, ok := states[candidateSources[i].ID]; ok {
				candidateSources[i].CatalogState = state
			}
		}
		err = r.validateUpstream(index, groups, candidateSources)
		if err == nil {
			return index, states, conflicts, recovered, newQuarantines, nil
		}
	}
	return index, states, conflicts, recovered, nil, err
}

func firstQuarantineReason(quarantined map[string]string) string {
	if len(quarantined) == 0 {
		return ""
	}
	ids := make([]string, 0, len(quarantined))
	for id := range quarantined {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return quarantined[ids[0]]
}

func (r *Runtime) persistSingleCatalog(old domain.SourceCatalog, existed bool, catalog domain.SourceCatalog) {
	r.mu.RLock()
	_, wasDirty := r.dirtyCatalogs[catalog.SourceID]
	r.mu.RUnlock()
	nodesSame := existed && catalogNodesEqual(old.Nodes, catalog.Nodes)
	if !wasDirty && nodesSame && old.State == catalog.State {
		return
	}
	persistCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var err error
	if !wasDirty && nodesSame {
		err = r.repo.UpdateSourceCatalogState(persistCtx, catalog.SourceID, catalog.State)
	} else {
		err = r.repo.ReplaceSourceCatalog(persistCtx, catalog)
	}
	if err != nil {
		slog.Error("persist catalog", "source_id", catalog.SourceID, "error", err)
		r.mu.Lock()
		r.dirtyCatalogs[catalog.SourceID] = catalog
		r.catalogPersistError = err.Error()
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	delete(r.dirtyCatalogs, catalog.SourceID)
	if len(r.dirtyCatalogs) == 0 {
		r.catalogPersistError = ""
	}
	r.mu.Unlock()
}

func (r *Runtime) persistPeerCatalogStateChanges(before, after map[string]domain.SourceCatalog, skipSourceID string, forceIDs map[string]string) {
	for id, catalog := range after {
		if id == skipSourceID {
			continue
		}
		old, existed := before[id]
		_, forced := forceIDs[id]
		if existed && old.State == catalog.State && !forced {
			continue
		}
		r.persistSingleCatalog(old, existed, catalog)
	}
}

func (r *Runtime) backfillRecoveredSourcesLocked(sourceIDs []string) {
	if len(sourceIDs) == 0 || r.closing.Load() || !r.running.Load() {
		return
	}
	for _, sourceID := range sourceIDs {
		r.mu.RLock()
		handle, hasLower := r.lowers[sourceID]
		status := r.statuses[sourceID]
		catalog := r.catalogs[sourceID]
		runCtx := r.runContext
		r.mu.RUnlock()
		if !hasLower || runCtx == nil || runCtx.Err() != nil {
			continue
		}
		nodes := append([]domain.CatalogNode(nil), catalog.Nodes...)
		r.wg.Add(1)
		go func(id string, h lowerHandle, expectedEpoch uint64, catalogNodes []domain.CatalogNode) {
			defer r.wg.Done()
			timeout := r.options.CommandTimeout * 4
			if timeout < 10*time.Second {
				timeout = 10 * time.Second
			}
			refreshCtx, cancel := context.WithTimeout(runCtx, timeout)
			defer cancel()
			if refresher, ok := h.client.(opc.SampleRefresher); ok {
				if err := refresher.RefreshSamples(refreshCtx, func(key domain.NodeKey, sample domain.Sample) {
					localEpoch := sample.Epoch & 0xffffffff
					sample.Epoch = h.generation<<32 | localEpoch
					r.onRefreshedSample(id, key, sample, h.generation)
				}); err != nil && refreshCtx.Err() == nil {
					slog.Warn("backfill samples after conflict recovery failed", "source_id", id, "error", err)
				}
				return
			}
			for _, node := range catalogNodes {
				if refreshCtx.Err() != nil {
					return
				}
				if node.Class != domain.NodeClassVariable || node.Retired {
					continue
				}
				readCtx, cancelRead := context.WithTimeout(refreshCtx, r.options.CommandTimeout)
				sample, err := h.client.Read(readCtx, node.Key)
				cancelRead()
				if err != nil {
					if refreshCtx.Err() != nil {
						return
					}
					continue
				}
				if sample.Epoch == 0 {
					sample.Epoch = expectedEpoch
				} else if sample.Epoch>>32 == 0 {
					sample.Epoch = h.generation<<32 | (sample.Epoch & 0xffffffff)
				}
				r.onRefreshedSample(id, node.Key, sample, h.generation)
			}
		}(sourceID, handle, status.Epoch, nodes)
	}
}

func (r *Runtime) onRefreshedSample(sourceID string, key domain.NodeKey, sample domain.Sample, generation uint64) {
	now := r.now()
	r.mu.Lock()
	if generation != 0 && (!r.running.Load() || r.generations[sourceID] != generation) {
		r.mu.Unlock()
		return
	}
	currentStatus := r.statuses[sourceID]
	if currentStatus.Epoch != 0 && sample.Epoch != currentStatus.Epoch {
		r.mu.Unlock()
		return
	}
	// Intentionally do not update r.ackEpochs or r.ackSequences here:
	// RefreshSamples uses an explicit OPC Read, not the monitored-item
	// subscription, so writing ackEpochs here would unlock WriteCommand before
	// the subscription's initial retained _Send notification passes through
	// onSample.
	catalog := r.catalogs[sourceID]
	sourceNode, sourceNodeExists := r.index.sourceNode(sourceID, key.Identifier)
	if catalog.State == domain.CatalogConflict || !sourceNodeExists || sourceNode.Retired ||
		sourceNode.Class != domain.NodeClassVariable || !sampleMatchesCatalogNode(sample, sourceNode) {
		r.mu.Unlock()
		return
	}
	if sample.Type == "" {
		sample.Type = sourceNode.DataType
	}
	if !r.cache.Put(sourceID, key, sample) {
		r.mu.Unlock()
		return
	}
	r.lastLowerDataAt = now
	status := currentStatus
	status.LastDataAt = now
	r.statuses[sourceID] = status
	badTransition := r.recordSampleQualityLocked(sourceID, key.Identifier, sample, now)
	needAlarmReconcile := badTransition || r.dataStaleOpen[sourceID]
	publishSampleEvent := now.Sub(r.lastSampleEventAt) >= time.Second
	if publishSampleEvent {
		r.lastSampleEventAt = now
		r.sampleEventPending = false
	} else {
		r.sampleEventPending = true
	}
	r.mu.Unlock()
	if needAlarmReconcile {
		r.queueOperationalAlarmReconcile(sourceID)
	}
	if publishSampleEvent {
		r.broker.Publish(api.Event{Type: "source.sample", Data: map[string]any{"source_id": sourceID}})
	}
}

func isQualityAlarmStatus(status domain.StatusCode) bool {
	return !statusIsGood(status) && status&0xFFFF0000 != domain.StatusBadWaitingInitialData
}

func (r *Runtime) recordSampleQualityLocked(sourceID, identifier string, sample domain.Sample, now time.Time) bool {
	if r.sourceBadPoints == nil {
		r.sourceBadPoints = make(map[string]map[string]struct{})
	}
	if r.sourceBadSince == nil {
		r.sourceBadSince = make(map[string]time.Time)
	}
	if r.sourceBadEpoch == nil {
		r.sourceBadEpoch = make(map[string]uint64)
	}
	if r.sourceBadEpoch[sourceID] != sample.Epoch {
		delete(r.sourceBadPoints, sourceID)
		delete(r.sourceBadSince, sourceID)
		r.sourceBadEpoch[sourceID] = sample.Epoch
	}
	badSet := r.sourceBadPoints[sourceID]
	wasBad := len(badSet) > 0
	prevSince := r.sourceBadSince[sourceID]
	if isQualityAlarmStatus(sample.StatusCode) {
		if badSet == nil {
			badSet = make(map[string]struct{})
			r.sourceBadPoints[sourceID] = badSet
		}
		badSet[identifier] = struct{}{}
		if !wasBad || r.sourceBadSince[sourceID].IsZero() {
			r.sourceBadSince[sourceID] = now
		}
	} else if badSet != nil {
		delete(badSet, identifier)
		if len(badSet) == 0 {
			delete(r.sourceBadPoints, sourceID)
			delete(r.sourceBadSince, sourceID)
		}
	}
	nowBad := len(r.sourceBadPoints[sourceID]) > 0
	if !wasBad && nowBad {
		return r.pointQualityGrace <= 0
	}
	if wasBad && !nowBad {
		return r.pointQualityGrace <= 0 || r.pointQualityOpen[sourceID] ||
			(!prevSince.IsZero() && !now.Before(prevSince.Add(r.pointQualityGrace)))
	}
	return false
}

func (r *Runtime) pruneBadPointsLocked(index *catalogIndex) []string {
	var transitioned []string
	for sourceID, badSet := range r.sourceBadPoints {
		if len(badSet) == 0 {
			continue
		}
		for identifier := range badSet {
			node, ok := index.sourceNode(sourceID, identifier)
			if !ok || node.Retired || node.Class != domain.NodeClassVariable {
				delete(badSet, identifier)
			}
		}
		if len(badSet) == 0 {
			delete(r.sourceBadPoints, sourceID)
			delete(r.sourceBadSince, sourceID)
			transitioned = append(transitioned, sourceID)
		}
	}
	return transitioned
}

func catalogNodesEqual(left, right []domain.CatalogNode) bool {
	if len(left) != len(right) {
		return false
	}
	if len(left) == 0 {
		return true
	}
	if catalogNodeSlicesEqualOrdered(left, right) {
		return true
	}
	a := append([]domain.CatalogNode(nil), left...)
	b := append([]domain.CatalogNode(nil), right...)
	sort.Slice(a, func(i, j int) bool { return compareCatalogNode(a[i], a[j]) < 0 })
	sort.Slice(b, func(i, j int) bool { return compareCatalogNode(b[i], b[j]) < 0 })
	return catalogNodeSlicesEqualOrdered(a, b)
}

func catalogNodeSlicesEqualOrdered(left, right []domain.CatalogNode) bool {
	for i := range left {
		if !catalogNodeEqual(left[i], right[i]) {
			return false
		}
	}
	return true
}

func catalogNodeEqual(a, b domain.CatalogNode) bool {
	if a.Key != b.Key || a.BrowseName != b.BrowseName || a.ParentPath != b.ParentPath ||
		a.Class != b.Class || a.DataType != b.DataType || a.ValueRank != b.ValueRank ||
		a.Writable != b.Writable || a.Retired != b.Retired {
		return false
	}
	if len(a.InputArguments) != len(b.InputArguments) || len(a.OutputArguments) != len(b.OutputArguments) {
		return false
	}
	for i := range a.InputArguments {
		if a.InputArguments[i] != b.InputArguments[i] {
			return false
		}
	}
	for i := range a.OutputArguments {
		if a.OutputArguments[i] != b.OutputArguments[i] {
			return false
		}
	}
	return true
}

func compareCatalogNode(a, b domain.CatalogNode) int {
	if a.Key.NamespaceURI != b.Key.NamespaceURI {
		return strings.Compare(a.Key.NamespaceURI, b.Key.NamespaceURI)
	}
	if a.Key.Identifier != b.Key.Identifier {
		return strings.Compare(a.Key.Identifier, b.Key.Identifier)
	}
	if a.Class != b.Class {
		return strings.Compare(string(a.Class), string(b.Class))
	}
	return strings.Compare(string(a.DataType), string(b.DataType))
}

func sampleMatchesCatalogNode(sample domain.Sample, node domain.CatalogNode) bool {
	if sample.Type != "" && sample.Type != node.DataType {
		return false
	}
	if sample.Value == nil {
		return true
	}
	valueType := reflect.TypeOf(sample.Value)
	isCollection := valueType.Kind() == reflect.Array || valueType.Kind() == reflect.Slice
	switch node.ValueRank {
	case -1: // scalar
		if isCollection {
			return false
		}
	case -2: // any rank
	case -3: // scalar or one dimension; nested collections are rejected below
	default: // one or more dimensions
		if !isCollection {
			return false
		}
	}
	for valueType.Kind() == reflect.Array || valueType.Kind() == reflect.Slice {
		valueType = valueType.Elem()
		if node.ValueRank == -3 && (valueType.Kind() == reflect.Array || valueType.Kind() == reflect.Slice) {
			return false
		}
	}
	switch node.DataType {
	case domain.DataTypeBoolean:
		return valueType.Kind() == reflect.Bool
	case domain.DataTypeUInt32:
		return valueType.Kind() == reflect.Uint32
	case domain.DataTypeFloat:
		return valueType.Kind() == reflect.Float32
	case domain.DataTypeDouble:
		return valueType.Kind() == reflect.Float64
	case domain.DataTypeString:
		return valueType.Kind() == reflect.String
	default:
		return false
	}
}

func retainRemovedNodes(previous, discovered domain.SourceCatalog, published *catalogIndex) domain.SourceCatalog {
	current := make(map[string]struct{}, len(discovered.Nodes))
	for index := range discovered.Nodes {
		discovered.Nodes[index].Retired = false
		current[discovered.Nodes[index].Key.Identifier] = struct{}{}
	}
	if previous.State == domain.CatalogConflict || published == nil {
		return discovered
	}
	for _, old := range previous.Nodes {
		if _, exists := current[old.Key.Identifier]; exists {
			continue
		}
		if !published.sourceHasNode(discovered.SourceID, old.Key.Identifier) {
			continue
		}
		old.Retired = true
		discovered.Nodes = append(discovered.Nodes, old)
	}
	return discovered
}

func validateCatalogs(catalogs map[string]domain.SourceCatalog) (*catalogIndex, map[string]domain.CatalogState, int, error) {
	working := cloneCatalogMap(catalogs)
	for id, catalog := range working {
		// Conflict is a derived state. Re-evaluate it on every discovery so a
		// corrected point table can recover without deleting the source.
		if catalog.State == domain.CatalogConflict {
			if len(catalog.Nodes) == 0 {
				catalog.State = domain.CatalogDiscovering
			} else {
				catalog.State = domain.CatalogCached
			}
			working[id] = catalog
		}
	}
	// BuildCatalogUnion deliberately returns on the first cross-group duplicate.
	// Scan all identifiers first so every implicated source is isolated in one
	// pass instead of leaving later conflicts hidden behind the first error.
	type groupSources map[string]map[string]struct{}
	owners := make(map[string]groupSources)
	for sourceID, catalog := range working {
		for _, node := range catalog.Nodes {
			identifier := node.Key.Identifier
			if strings.TrimSpace(identifier) == "" {
				continue
			}
			if owners[identifier] == nil {
				owners[identifier] = make(groupSources)
			}
			if owners[identifier][catalog.GroupID] == nil {
				owners[identifier][catalog.GroupID] = make(map[string]struct{})
			}
			owners[identifier][catalog.GroupID][sourceID] = struct{}{}
		}
	}
	crossConflictSources := make(map[string]struct{})
	crossDetails := make([]domain.CatalogConflictDetail, 0)
	for identifier, groups := range owners {
		if len(groups) < 2 {
			continue
		}
		groupIDs := make([]string, 0, len(groups))
		sourceIDs := make([]string, 0)
		for groupID, groupSources := range groups {
			groupIDs = append(groupIDs, groupID)
			for sourceID := range groupSources {
				crossConflictSources[sourceID] = struct{}{}
				sourceIDs = append(sourceIDs, sourceID)
			}
		}
		sort.Strings(groupIDs)
		sort.Strings(sourceIDs)
		crossDetails = append(crossDetails, domain.CatalogConflictDetail{
			Kind: domain.ConflictCrossGroup, GroupID: strings.Join(groupIDs, ","), Identifier: identifier,
			SourceIDs: sourceIDs, Message: "identifier appears in more than one group",
		})
	}
	withoutCrossConflicts := make([]domain.SourceCatalog, 0, len(working))
	for sourceID, catalog := range working {
		if _, conflict := crossConflictSources[sourceID]; conflict {
			catalog.State = domain.CatalogConflict
			working[sourceID] = catalog
			continue
		}
		withoutCrossConflicts = append(withoutCrossConflicts, catalog)
	}
	union, err := domain.BuildCatalogUnion(withoutCrossConflicts)
	if err != nil {
		return nil, nil, 0, err
	}
	details := append(crossDetails, union.Conflicts...)
	sort.SliceStable(details, func(i, j int) bool {
		if details[i].Identifier != details[j].Identifier {
			return details[i].Identifier < details[j].Identifier
		}
		return details[i].Kind < details[j].Kind
	})
	for id, state := range union.SourceStates {
		catalog := working[id]
		catalog.State = state
		working[id] = catalog
	}
	selectable := make([]domain.SourceCatalog, 0, len(working))
	states := make(map[string]domain.CatalogState, len(working))
	for id, catalog := range working {
		states[id] = catalog.State
		if catalog.State != domain.CatalogConflict {
			selectable = append(selectable, catalog)
		}
	}
	index, err := buildCatalogIndex(selectable)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("build catalog index: %w", err)
	}
	index.union.Conflicts = append([]domain.CatalogConflictDetail(nil), details...)
	for sourceID, state := range states {
		index.union.SourceStates[sourceID] = state
	}
	return index, states, len(details), nil
}

func cloneCatalogMap(input map[string]domain.SourceCatalog) map[string]domain.SourceCatalog {
	output := make(map[string]domain.SourceCatalog, len(input))
	for id, catalog := range input {
		clone := catalog
		clone.Nodes = append([]domain.CatalogNode(nil), catalog.Nodes...)
		output[id] = clone
	}
	return output
}

func cloneCatalogUnion(input domain.CatalogUnion) domain.CatalogUnion {
	output := domain.CatalogUnion{
		Groups:       make(map[string]map[string]domain.CatalogNode, len(input.Groups)),
		SourceStates: make(map[string]domain.CatalogState, len(input.SourceStates)),
		Conflicts:    append([]domain.CatalogConflictDetail(nil), input.Conflicts...),
	}
	for groupID, nodes := range input.Groups {
		copyNodes := make(map[string]domain.CatalogNode, len(nodes))
		for identifier, node := range nodes {
			copyNodes[identifier] = node
		}
		output.Groups[groupID] = copyNodes
	}
	for sourceID, state := range input.SourceStates {
		output.SourceStates[sourceID] = state
	}
	return output
}

func catalogSlice(catalogs map[string]domain.SourceCatalog) []domain.SourceCatalog {
	result := make([]domain.SourceCatalog, 0, len(catalogs))
	for _, catalog := range catalogs {
		result = append(result, catalog)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].SourceID < result[j].SourceID })
	return result
}
