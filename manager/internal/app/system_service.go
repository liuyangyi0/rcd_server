package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"time"

	"rcd_manager/internal/api"
	"rcd_manager/internal/domain"
	"rcd_manager/internal/opc"
	platformstorage "rcd_manager/internal/platform/storage"
)

func (r *Runtime) SystemInfo(ctx context.Context) (api.SystemInfo, error) {
	certificate, err := readCertificateInfo(r.options.CertificateFile, time.Now().UTC())
	if err != nil {
		// Keep diagnostics available when the certificate itself is the fault.
		// The read-only certificate panel reports the error without preventing
		// operators from downloading a diagnostic bundle.
		certificate = api.CertificateInfo{Error: err.Error()}
	}
	var memory goruntime.MemStats
	goruntime.ReadMemStats(&memory)
	subscribers, dropped := r.broker.Stats()
	r.commandMu.Lock()
	dirtyCommands := len(r.dirtyCommands)
	r.commandMu.Unlock()
	r.statusPersistMu.Lock()
	dirtyStatusEvents, dirtyStatusAlarms := len(r.dirtySourceEvents), len(r.dirtyAlarmGen)
	r.statusPersistMu.Unlock()
	r.refreshMu.Lock()
	refreshQueueDepth := len(r.pendingRefreshes)
	r.refreshMu.Unlock()
	r.mu.RLock()
	metrics := api.RuntimeMetrics{Goroutines: goruntime.NumGoroutine(), AllocatedBytes: memory.Alloc, HeapObjects: memory.HeapObjects,
		RefreshQueueDepth: refreshQueueDepth, DirtyCatalogs: len(r.dirtyCatalogs), DirtyCommands: dirtyCommands,
		DirtyAudits: len(r.dirtyAudits), DirtyStatusEvents: dirtyStatusEvents, DirtyStatusAlarms: dirtyStatusAlarms,
		EventSubscribers: subscribers, DroppedEventNotifications: dropped}
	r.mu.RUnlock()
	dataBytes, _ := directorySize(r.options.DataDir)
	logBytes, _ := directorySize(r.options.LogDir)
	databaseBytes := fileSize(r.options.DatabasePath) + fileSize(r.options.DatabasePath+"-wal") + fileSize(r.options.DatabasePath+"-shm")
	diskPath := r.options.DataDir
	if strings.TrimSpace(diskPath) == "" {
		diskPath = "."
	}
	diskFree, diskErr := platformstorage.DiskFree(diskPath)
	if diskErr != nil {
		diskFree = -1
	}
	return api.SystemInfo{
		OPCEndpoint: r.options.OPCEndpoint, OPCListen: r.options.OPCListen, HTTPListen: r.options.HTTPListen,
		HTTPAllowedHosts: append([]string(nil), r.options.HTTPAllowedHosts...), Development: r.options.Development,
		StartedAt: r.startedAt, DataDirectory: r.options.DataDir,
		DatabasePath: r.options.DatabasePath, LogDirectory: r.options.LogDir,
		CommandTimeoutMS: r.options.CommandTimeout.Milliseconds(), PendingTimeoutMS: r.options.CommandPendingTTL.Milliseconds(),
		SamplingIntervalMS: r.options.SamplingInterval.Milliseconds(), PublishingIntervalMS: r.options.PublishingInterval.Milliseconds(),
		MaxSources: r.options.MaxSources, MaxSessions: r.options.MaxSessions, Certificate: certificate,
		Storage: api.StorageInfo{DataDirectoryBytes: dataBytes, DatabaseBytes: databaseBytes, LogBytes: logBytes,
			DiskFreeBytes: diskFree, AuditRetentionDays: int(r.options.AuditRetention / (24 * time.Hour)), MaxAuditRows: r.options.MaxAuditRows},
		Metrics: metrics,
	}, nil
}

func (r *Runtime) ExportConfiguration(_ context.Context) (api.ConfigurationDocument, error) {
	groups := r.routes.Groups()
	sources := r.routes.Sources()
	document := api.ConfigurationDocument{SchemaVersion: 1, ExportedAt: time.Now().UTC(),
		Groups: make([]api.GroupMutation, 0, len(groups)), Sources: make([]api.ExportSource, 0, len(sources))}
	for _, group := range groups {
		document.Groups = append(document.Groups, api.GroupMutation{ID: group.ID, Name: group.Name, DefaultSourceID: group.DefaultSourceID})
	}
	for _, source := range sources {
		document.Sources = append(document.Sources, api.ExportSource{ID: source.ID, GroupID: source.GroupID, Name: source.Name,
			Endpoint: source.Endpoint, SecurityPolicy: source.SecurityPolicy, SecurityMode: source.SecurityMode,
			Username: source.Username, Enabled: source.Enabled})
	}
	return document, nil
}

func (r *Runtime) ImportConfiguration(ctx context.Context, request api.ConfigurationImportRequest) (api.ConfigurationImportResult, error) {
	document := request.Document
	groups, sources, warnings, err := r.validateConfigurationDocument(document)
	if err != nil {
		return api.ConfigurationImportResult{}, err
	}
	existingGroups, existingSources := r.routes.Groups(), r.routes.Sources()
	result := api.ConfigurationImportResult{DryRun: request.DryRun, CreatedGroups: len(groups), CreatedSources: len(sources), Warnings: warnings}
	if len(existingGroups) > 0 || len(existingSources) > 0 {
		result.CreatedGroups, result.CreatedSources = 0, 0
		result.UpdatedGroups, result.UpdatedSources = len(groups), len(sources)
		result.Warnings = append(result.Warnings, "当前管理器已有配置：可进行预检，但为保护在线路由，导入只允许在空配置中执行")
		if request.DryRun {
			return result, nil
		}
		return api.ConfigurationImportResult{}, fmt.Errorf("configuration import requires an empty manager: %w", domain.ErrSourceInUse)
	}
	if request.DryRun {
		return result, nil
	}

	// Validate catalog, upstream address-space, and RouteTable shape BEFORE
	// writing SQLite, then commit atomically through CommitConfiguration so
	// database and in-memory state can never diverge on failure.
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.closing.Load() {
		return api.ConfigurationImportResult{}, domain.ErrShuttingDown
	}
	if len(r.routes.Groups()) > 0 || len(r.routes.Sources()) > 0 {
		return api.ConfigurationImportResult{}, fmt.Errorf("configuration changed during import: %w", domain.ErrSourceInUse)
	}
	catalogs := make(map[string]domain.SourceCatalog, len(sources))
	for _, source := range sources {
		catalogs[source.ID] = domain.SourceCatalog{SourceID: source.ID, GroupID: source.GroupID, State: domain.CatalogDiscovering}
	}
	index, states, conflicts, err := validateCatalogs(catalogs)
	if err != nil {
		return api.ConfigurationImportResult{}, err
	}
	for i := range sources {
		if state, ok := states[sources[i].ID]; ok {
			sources[i].CatalogState = state
			catalog := catalogs[sources[i].ID]
			catalog.State = state
			catalogs[sources[i].ID] = catalog
		}
	}
	if err := r.validateUpstream(index, groups, sources); err != nil {
		return api.ConfigurationImportResult{}, err
	}
	var persistedGroups []domain.Group
	var persistedSources []domain.Source
	routeChanges, err := r.routes.CommitConfiguration(groups, sources, func() error {
		var persistErr error
		persistedGroups, persistedSources, persistErr = r.repo.ImportEmptyConfiguration(ctx, groups, sources)
		if persistErr == nil {
			for _, group := range persistedGroups {
				replaceGroupInPlace(groups, group)
			}
			for _, source := range persistedSources {
				replaceSourceInPlace(sources, source)
			}
		}
		return persistErr
	})
	if err != nil {
		return api.ConfigurationImportResult{}, err
	}
	now := time.Now().UTC()
	r.mu.Lock()
	r.catalogs, r.index, r.conflictCount = catalogs, index, conflicts
	for _, source := range persistedSources {
		r.statuses[source.ID] = lowerDisconnectedStatus(source, now)
	}
	r.mu.Unlock()
	if r.running.Load() {
		for _, source := range persistedSources {
			if source.Enabled {
				if startErr := r.startLower(source); startErr != nil {
					r.recordLowerStartFailure(source, startErr)
				}
			}
		}
	}
	r.reconcileAfterConfiguration()
	r.emitSessionRouteChanges(routeChanges)
	r.audit(ctx, "configuration.import", "manager", 1, map[string]any{"groups": len(groups), "sources": len(sources)})
	r.broker.Publish(api.Event{Type: "configuration.changed", Data: result})
	return result, nil
}

func lowerDisconnectedStatus(source domain.Source, now time.Time) opc.LowerStatus {
	return opc.LowerStatus{SourceID: source.ID, Connection: opc.ConnectionDisconnected, Session: opc.SessionInactive,
		Subscription: opc.SubscriptionInactive, Catalog: source.CatalogState, UpdatedAt: now}
}

func (r *Runtime) validateConfigurationDocument(document api.ConfigurationDocument) ([]domain.Group, []domain.Source, []string, error) {
	if document.SchemaVersion != 1 {
		return nil, nil, nil, &domain.FieldError{Field: "schema_version", Message: "must be 1"}
	}
	if len(document.Groups) == 0 {
		return nil, nil, nil, &domain.FieldError{Field: "groups", Message: "must contain at least one group"}
	}
	if len(document.Sources) > r.options.MaxSources {
		return nil, nil, nil, &domain.FieldError{Field: "sources", Message: fmt.Sprintf("maximum %d sources", r.options.MaxSources)}
	}
	groups := make([]domain.Group, 0, len(document.Groups))
	groupIDs := make(map[string]struct{}, len(document.Groups))
	defaults := make(map[string]string, len(document.Groups))
	for _, mutation := range document.Groups {
		if err := validateStableID("groups.id", mutation.ID); err != nil {
			return nil, nil, nil, err
		}
		if strings.TrimSpace(mutation.Name) == "" {
			return nil, nil, nil, &domain.FieldError{Field: "groups.name", Message: "must not be empty"}
		}
		if _, duplicate := groupIDs[mutation.ID]; duplicate {
			return nil, nil, nil, &domain.FieldError{Field: "groups.id", Message: "duplicate " + mutation.ID}
		}
		groupIDs[mutation.ID] = struct{}{}
		defaults[mutation.ID] = strings.TrimSpace(mutation.DefaultSourceID)
		groups = append(groups, domain.Group{ID: mutation.ID, Name: strings.TrimSpace(mutation.Name), DefaultSourceID: strings.TrimSpace(mutation.DefaultSourceID), Revision: 1})
	}
	sources := make([]domain.Source, 0, len(document.Sources))
	sourceGroups := make(map[string]string, len(document.Sources))
	warnings := make([]string, 0)
	for _, exported := range document.Sources {
		mutation := api.SourceMutation{ID: exported.ID, GroupID: exported.GroupID, Name: exported.Name, Endpoint: exported.Endpoint,
			SecurityPolicy: exported.SecurityPolicy, SecurityMode: exported.SecurityMode, Username: exported.Username, Enabled: exported.Enabled}
		if err := validateSourceMutation(mutation); err != nil {
			return nil, nil, nil, err
		}
		source := sourceFromMutation(mutation)
		if _, duplicate := sourceGroups[source.ID]; duplicate {
			return nil, nil, nil, &domain.FieldError{Field: "sources.id", Message: "duplicate " + source.ID}
		}
		if _, exists := groupIDs[source.GroupID]; !exists {
			return nil, nil, nil, &domain.FieldError{Field: "sources.group_id", Message: source.GroupID + " does not exist"}
		}
		sourceGroups[source.ID] = source.GroupID
		source.CatalogState = domain.CatalogDiscovering
		source.Revision = 1
		sources = append(sources, source)
		if source.Username != "" {
			warnings = append(warnings, fmt.Sprintf("来源 %s 的密码不会包含在导出文件中，导入后需要重新填写", source.ID))
		}
	}
	for groupID, sourceID := range defaults {
		if sourceID == "" {
			continue
		}
		if sourceGroups[sourceID] != groupID {
			return nil, nil, nil, &domain.FieldError{Field: "groups.default_source_id", Message: sourceID + " is not a member of " + groupID}
		}
		// Imported sources have no cached catalog and are Discovering. Keeping
		// this default would make the group API claim a route that new Sessions
		// correctly reject as unselectable. Restore topology first; the operator
		// can set the default after the first successful discovery.
		for index := range groups {
			if groups[index].ID == groupID {
				groups[index].DefaultSourceID = ""
				break
			}
		}
		warnings = append(warnings, fmt.Sprintf("分组 %s 的默认来源 %s 已暂缓；首次目录发现 Ready 后请确认并设置默认来源", groupID, sourceID))
	}
	return groups, sources, warnings, nil
}

func (r *Runtime) DiagnosticBundle(ctx context.Context) ([]byte, error) {
	system, err := r.SystemInfo(ctx)
	if err != nil {
		return nil, err
	}
	overview, err := r.Overview(ctx)
	if err != nil {
		return nil, err
	}
	entryOrError := func(value any, subErr error) any {
		if subErr != nil {
			return map[string]string{"error": subErr.Error()}
		}
		return value
	}
	configuration, configErr := r.ExportConfiguration(ctx)
	alarms, alarmsErr := r.ListAlarms(ctx, api.PageRequest{Limit: 200})
	events, eventsErr := r.ListSourceEvents(ctx, api.PageRequest{Limit: 500})
	audit, auditErr := r.ListManagementAudit(ctx, api.PageRequest{Limit: 500})
	sources, sourcesErr := r.ListSources(ctx)
	groups, groupsErr := r.ListGroups(ctx)

	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	entries := map[string]any{
		"system.json":           system,
		"overview.json":         overview,
		"configuration.json":    entryOrError(configuration, configErr),
		"alarms.json":           entryOrError(alarms, alarmsErr),
		"source-events.json":    entryOrError(events, eventsErr),
		"management-audit.json": entryOrError(audit, auditErr),
		"sources.json":          entryOrError(sources, sourcesErr),
		"groups.json":           entryOrError(groups, groupsErr),
		"health.json":           r.Health(ctx),
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		writer, createErr := archive.Create(name)
		if createErr != nil {
			_ = archive.Close()
			return nil, createErr
		}
		encoded, marshalErr := json.MarshalIndent(entries[name], "", "  ")
		if marshalErr != nil {
			_ = archive.Close()
			return nil, marshalErr
		}
		if _, writeErr := writer.Write(encoded); writeErr != nil {
			_ = archive.Close()
			return nil, writeErr
		}
	}
	if tail, readErr := readTail(filepath.Join(r.options.LogDir, "rcd-manager.log"), 2<<20); readErr == nil && len(tail) > 0 {
		writer, createErr := archive.Create("rcd-manager.log.tail")
		if createErr != nil {
			_ = archive.Close()
			return nil, createErr
		}
		if _, writeErr := writer.Write(tail); writeErr != nil {
			_ = archive.Close()
			return nil, writeErr
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func (r *Runtime) PrometheusMetrics(ctx context.Context) (string, error) {
	overview, err := r.Overview(ctx)
	if err != nil {
		return "", err
	}
	system, err := r.SystemInfo(ctx)
	if err != nil {
		return "", err
	}
	sources, _ := r.ListSources(ctx)
	var output strings.Builder
	writeMetric := func(name, metricType, help string, value any) {
		fmt.Fprintf(&output, "# HELP %s %s\n# TYPE %s %s\n%s %v\n", name, help, name, metricType, name, value)
	}
	writeMetric("rcd_manager_sources_connected", "gauge", "Connected downstream OPC sources.", overview.ConnectedSources)
	writeMetric("rcd_manager_alarms_open", "gauge", "Open unsilenced operational alarms.", overview.OpenAlarms)
	writeMetric("rcd_manager_points_bad", "gauge", "Bad-quality points on default routes.", overview.BadPoints)
	writeMetric("rcd_manager_sessions", "gauge", "Active upstream OPC sessions.", overview.SessionCount)
	writeMetric("rcd_manager_event_notifications_dropped_total", "counter", "Coalesced SSE invalidations due to a full subscriber queue.", system.Metrics.DroppedEventNotifications)
	writeMetric("rcd_manager_durable_writes_pending", "gauge", "Operational records waiting for durable persistence.", system.Metrics.DirtyCatalogs+system.Metrics.DirtyCommands+system.Metrics.DirtyAudits+system.Metrics.DirtyStatusEvents+system.Metrics.DirtyStatusAlarms)
	writeMetric("rcd_manager_go_goroutines", "gauge", "Current Go goroutine count.", system.Metrics.Goroutines)
	writeMetric("rcd_manager_go_alloc_bytes", "gauge", "Current Go allocated heap bytes.", system.Metrics.AllocatedBytes)

	fmt.Fprintf(&output, "# HELP rcd_manager_source_connected Whether the downstream OPC source is connected (1) or not (0).\n# TYPE rcd_manager_source_connected gauge\n")
	for _, source := range sources {
		connected := 0
		if strings.EqualFold(source.ConnectionState, "Connected") {
			connected = 1
		}
		fmt.Fprintf(&output, "rcd_manager_source_connected{source_id=\"%s\"} %d\n", prometheusLabel(source.ID), connected)
	}
	fmt.Fprintf(&output, "# HELP rcd_manager_source_bad_points Number of bad-quality points on the downstream OPC source.\n# TYPE rcd_manager_source_bad_points gauge\n")
	for _, source := range sources {
		fmt.Fprintf(&output, "rcd_manager_source_bad_points{source_id=\"%s\"} %d\n", prometheusLabel(source.ID), source.BadPoints)
	}
	fmt.Fprintf(&output, "# HELP rcd_manager_source_reconnects_total Total reconnect attempts for the downstream OPC source.\n# TYPE rcd_manager_source_reconnects_total counter\n")
	for _, source := range sources {
		fmt.Fprintf(&output, "rcd_manager_source_reconnects_total{source_id=\"%s\"} %d\n", prometheusLabel(source.ID), source.ReconnectCount)
	}
	return output.String(), nil
}

func readCertificateInfo(path string, now time.Time) (api.CertificateInfo, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return api.CertificateInfo{}, fmt.Errorf("read OPC certificate: %w", err)
	}
	block, _ := pem.Decode(content)
	if block == nil {
		return api.CertificateInfo{}, fmt.Errorf("decode OPC certificate PEM")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return api.CertificateInfo{}, err
	}
	fingerprint := sha256.Sum256(certificate.Raw)
	result := api.CertificateInfo{Subject: certificate.Subject.String(), SerialNumber: certificate.SerialNumber.String(),
		SHA256: strings.ToUpper(hex.EncodeToString(fingerprint[:])), NotBefore: certificate.NotBefore.UTC(), NotAfter: certificate.NotAfter.UTC(),
		DaysRemaining: int(certificate.NotAfter.Sub(now).Hours() / 24),
		ValidNow:      !now.Before(certificate.NotBefore) && now.Before(certificate.NotAfter)}
	result.ExpiryWarning = result.DaysRemaining <= 90
	for _, uri := range certificate.URIs {
		result.ApplicationURIs = append(result.ApplicationURIs, uri.String())
	}
	return result, nil
}

func directorySize(root string) (int64, error) {
	if strings.TrimSpace(root) == "" {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			if info, infoErr := entry.Info(); infoErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total, err
}

func fileSize(path string) int64 {
	if strings.TrimSpace(path) == "" {
		return 0
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func readTail(path string, limit int64) ([]byte, error) {
	if limit <= 0 {
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	start := info.Size() - limit
	if start < 0 {
		start = 0
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(file, limit))
}

func prometheusLabel(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return strings.ReplaceAll(value, "\n", `\n`)
}
