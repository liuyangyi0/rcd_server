package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"rcd_manager/internal/api"
	"rcd_manager/internal/buildinfo"
	"rcd_manager/internal/config"
	"rcd_manager/internal/domain"
	"rcd_manager/internal/localnet"
	"rcd_manager/internal/logging"
	"rcd_manager/internal/opc"
	"rcd_manager/internal/platform/pki"
	"rcd_manager/internal/platform/secrets"
	"rcd_manager/internal/store"
	webassets "rcd_manager/web"
)

// RunProgram starts the lower clients, upper OPC UA server and embedded web
// console, and keeps them alive until ctx is cancelled or a listener fails.
func RunProgram(ctx context.Context, cfg config.Config) error {
	return RunProgramWithReady(ctx, cfg, nil)
}
func RunProgramWithReady(ctx context.Context, cfg config.Config, onReady func()) error {
	localBindings, err := localnet.LoadBindings(cfg.LocalBindingsFile)
	if err != nil {
		return fmt.Errorf("load local endpoint identities: %w", err)
	}
	if err := cfg.EnsureDirectories(); err != nil {
		return err
	}
	logger, logCloser, err := logging.Setup(cfg.LogDir, cfg.Development)
	if err != nil {
		return err
	}
	defer logCloser.Close()
	slog.SetDefault(logger)

	pair, err := pki.Ensure(cfg.PKIDir, cfg.OPCAdvertiseHost)
	if err != nil {
		return err
	}
	repository, err := store.Open(ctx, cfg.DatabasePath, secrets.NewMachineProtector(cfg.DataDir))
	if err != nil {
		return err
	}
	defer repository.Close()
	webAuth, err := api.NewWebAuth(ctx, repository, cfg.DataDir, os.Getenv("RCD_WEB_USERNAME"), os.Getenv("RCD_WEB_PASSWORD"))
	if err != nil {
		return fmt.Errorf("initialize web authentication: %w", err)
	}
	defer webAuth.Close()

	endpoint, err := advertisedEndpoint(cfg.OPCListen, cfg.OPCAdvertiseHost)
	if err != nil {
		return err
	}
	build := buildinfo.Current()
	runtime, err := NewRuntime(ctx, repository, RuntimeOptions{
		LocalBindings:   localBindings,
		LocalHostIP:     cfg.LocalHostIP,
		FleetConfigFile: cfg.FleetConfigFile,
		OPCEndpoint:     endpoint, HTTPListen: cfg.HTTPListen, DataDir: cfg.DataDir, DatabasePath: cfg.DatabasePath, LogDir: cfg.LogDir,
		CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath,
		Version: build.Version, GitSHA: build.Commit, MaxSources: cfg.MaxSources, MaxSessions: cfg.MaxUpstreamSessions,
		CommandTimeout: cfg.CommandTimeout, CommandPendingTTL: cfg.CommandPendingTTL,
		PublishingInterval: cfg.LowerPublishingInterval, SamplingInterval: cfg.LowerSamplingInterval,
		AuditRetention: cfg.AuditRetention, MaxAuditRows: cfg.MaxAuditRows,
	})
	if err != nil {
		return err
	}
	backend := OPCBackend{Runtime: runtime}
	closeReleaseControl, err := runtime.startReleaseControl()
	if err != nil {
		return fmt.Errorf("manager local release control: %w", err)
	}
	defer closeReleaseControl()
	upstream, err := opc.NewUpstreamServer(opc.UpstreamConfig{
		EndpointURL: endpoint, ListenAddress: cfg.OPCListen,
		CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath,
		Username: cfg.OPCUsername, Password: cfg.OPCPassword, CommandTimeout: cfg.CommandTimeout,
		MaxSessions: uint32(cfg.MaxUpstreamSessions), MaxSubscriptions: uint32(cfg.MaxUpstreamSessions * 8),
		MaxWorkerThreads: 32, InsecureSkipVerify: true,
	}, backend)
	if err != nil {
		return fmt.Errorf("create upstream OPC server: %w", err)
	}
	runtime.SetCommandResultHandler(upstream.NotifyCommandResult)
	runtime.SetRefreshHandler(func(sessionID, groupID string) {
		refreshed := upstream.ForceSessionRefresh(sessionID, groupID)
		if refreshed == 0 {
			slog.Debug("session route refresh matched no monitored items", "session_id", sessionID, "group_id", groupID)
			return
		}
		slog.Info("session route refresh queued", "session_id", sessionID, "group_id", groupID, "monitored_items", refreshed)
	})
	runtime.SetCalculationRefreshHandler(func(identifiers []string) {
		refreshed := upstream.ForceCalculationRefresh(identifiers)
		if refreshed > 0 {
			slog.Debug("calculation refresh queued", "changed_nodes", len(identifiers), "monitored_items", refreshed)
		}
	})
	runtime.SetSubscriptionCountHandler(upstream.SubscriptionCount)
	if err := runtime.SetCatalogHandlers(upstream.ValidateCatalog, upstream.ReconcileCatalog); err != nil {
		_ = upstream.Close()
		return fmt.Errorf("reconcile initial upstream catalog: %w", err)
	}
	runtime.SetSessionClientInfoHandler(upstream.SessionClientInfo)
	runtime.SetSessionViewHandler(func() map[string]api.SessionView {
		views := make(map[string]api.SessionView)
		for _, session := range upstream.Sessions() {
			id := fmt.Sprint(session.SessionID)
			views[id] = api.SessionView{Session: domain.Session{LastSeenAt: session.LastAccess}, ClientName: session.SessionName,
				ClientApplicationURI: session.ClientApplicationURI, RemoteAddress: session.RemoteAddress, Attached: session.SecureChannelID != 0}
		}
		for _, sub := range upstream.SubscriptionDiagnostics() {
			id := fmt.Sprint(sub.SessionID)
			view, exists := views[id]
			if !exists {
				continue
			}
			if view.Notifications == nil {
				view.Notifications = make(map[string]uint32)
			}
			view.Subscriptions++
			view.MonitoredItems += sub.MonitoredItemCount
			view.Notifications[fmt.Sprint(sub.SubscriptionID)] = sub.DataChangeNotificationsCount
			views[id] = view
		}
		return views
	})

	httpListener, err := net.Listen("tcp", cfg.HTTPListen)
	if err != nil {
		_ = upstream.Close()
		return fmt.Errorf("listen HTTP %s: %w", cfg.HTTPListen, err)
	}
	opcListener, err := upstream.Listen()
	if err != nil {
		_ = httpListener.Close()
		_ = upstream.Close()
		return err
	}

	runContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := runtime.Start(runContext); err != nil {
		_ = opcListener.Close()
		_ = httpListener.Close()
		_ = upstream.Close()
		return err
	}

	var logKeys *api.LogIngestKeys
	if keyFile, configured := os.LookupEnv("RCD_LOG_INGEST_KEYS_FILE"); configured {
		logKeys, err = api.LoadLogIngestKeys(keyFile)
		if err != nil {
			logger.Error("Log ingestion blocked, check RCD_LOG_INGEST_KEYS_FILE", "error", err)
		}
	} else {
		logger.Warn("Lower log sender authentication is disabled. Restrict access to trusted senders.")
	}
	apiHandler := api.New(runtime, api.Options{Logger: logger, Auth: webAuth, LogKeys: logKeys})
	mux := http.NewServeMux()
	mux.Handle("/api/", apiHandler)
	mux.Handle("/healthz", apiHandler)
	mux.Handle("/readyz", apiHandler)
	mux.Handle("/metrics", apiHandler)
	mux.Handle("/", webassets.Handler())
	httpServer := &http.Server{
		Addr: cfg.HTTPListen, Handler: withAllowedHosts(cfg.HTTPAllowedHosts, withSecurityHeaders(mux)), ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20,
	}

	type serverResult struct {
		name string
		err  error
	}
	results := make(chan serverResult, 2)
	go func() { results <- serverResult{name: "http", err: httpServer.Serve(httpListener)} }()
	go func() { results <- serverResult{name: "opc", err: upstream.Serve(runContext, opcListener)} }()
	if onReady != nil {
		onReady()
	}
	logger.Info("RCD Manager started", "opc_endpoint", endpoint, "opc_listen", opcListener.Addr().String(),
		"http_listen", httpListener.Addr().String(), "version", build.Version, "commit", build.Commit)

	var runErr error
	select {
	case <-ctx.Done():
	case result := <-results:
		if result.err != nil && !errors.Is(result.err, http.ErrServerClosed) {
			runErr = fmt.Errorf("%s server stopped: %w", result.name, result.err)
		}
	}
	cancel()
	webAuth.Close()
	shutdownContext, shutdownCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer shutdownCancel()
	type shutdownResult struct {
		name string
		err  error
	}
	shutdowns := make(chan shutdownResult, 3)
	go func() { shutdowns <- shutdownResult{name: "http", err: httpServer.Shutdown(shutdownContext)} }()
	go func() { shutdowns <- shutdownResult{name: "opc", err: upstream.Close()} }()
	go func() { shutdowns <- shutdownResult{name: "runtime", err: runtime.CloseContext(shutdownContext)} }()
	for completed := 0; completed < 3; completed++ {
		select {
		case result := <-shutdowns:
			if result.err != nil && runErr == nil {
				runErr = fmt.Errorf("%s shutdown: %w", result.name, result.err)
			}
		case <-shutdownContext.Done():
			if runErr == nil {
				runErr = fmt.Errorf("shutdown exceeded %s: %w", cfg.ShutdownTimeout, shutdownContext.Err())
			}
			completed = 3
		}
	}
	// Closing SSE clients needs broker.Close, so the listeners and runtime
	// must shut down concurrently. A last HTTP handler may have enqueued an
	// audit failure after Runtime finished draining its own workers.
	if shutdownContext.Err() == nil {
		runtime.finishListenerAudits(shutdownContext)
	}
	if err := shutdownContext.Err(); err != nil && runErr == nil {
		runErr = fmt.Errorf("shutdown exceeded %s: %w", cfg.ShutdownTimeout, err)
	}
	logger.Info("RCD Manager stopped")
	return runErr
}

func (r *Runtime) finishListenerAudits(ctx context.Context) {
	if r.managementAudit.status().pending == 0 {
		return
	}
	r.managementAudit.drain(ctx, r.repo.AppendAudit)
	if pending := r.managementAudit.status().pending; pending > 0 {
		slog.Warn("management audits still pending after listeners stopped", "pending_audits", pending)
	}
}

func advertisedEndpoint(listen, advertisedHost string) (string, error) {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	host := net.JoinHostPort(advertisedHost, port)
	return (&url.URL{Scheme: "opc.tcp", Host: host}).String(), nil
}

func withAllowedHosts(allowedHosts []string, next http.Handler) http.Handler {
	if len(allowedHosts) == 0 {
		return next
	}
	allowedHostOnly := make(map[string]struct{}, len(allowedHosts))
	allowedHostPort := make(map[string]struct{}, len(allowedHosts))
	for _, entry := range allowedHosts {
		normalized, hasPort := normalizeAllowedHost(entry)
		if normalized == "" {
			continue
		}
		if hasPort {
			allowedHostPort[normalized] = struct{}{}
		} else {
			allowedHostOnly[normalized] = struct{}{}
		}
	}
	if len(allowedHostOnly) == 0 && len(allowedHostPort) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqFull, hasPort := normalizeAllowedHost(r.Host)
		reqHost := reqFull
		if hasPort {
			if host, _, err := net.SplitHostPort(strings.TrimSpace(r.Host)); err == nil {
				reqHost = strings.ToLower(strings.Trim(host, "[]"))
			}
		}
		if _, ok := allowedHostOnly[reqHost]; ok {
			next.ServeHTTP(w, r)
			return
		}
		if hasPort {
			if _, ok := allowedHostPort[reqFull]; ok {
				next.ServeHTTP(w, r)
				return
			}
		}
		http.Error(w, "host not allowed", http.StatusForbidden)
	})
}

func normalizeAllowedHost(raw string) (normalized string, hasPort bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if host, port, err := net.SplitHostPort(trimmed); err == nil && port != "" {
		return strings.ToLower(strings.Trim(host, "[]")) + ":" + port, true
	}
	return strings.ToLower(strings.Trim(trimmed, "[]")), false
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := w.Header()
		headers.Set("X-Frame-Options", "DENY")
		headers.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}
