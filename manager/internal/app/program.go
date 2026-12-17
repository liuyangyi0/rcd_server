package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"rcd_manager/internal/api"
	"rcd_manager/internal/buildinfo"
	"rcd_manager/internal/config"
	"rcd_manager/internal/domain"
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

// RunProgramWithReady starts the gateway and invokes onReady (when non-nil)
// only after PKI, SQLite, catalog reconciliation, runtime workers, and both the
// HTTP and OPC TCP listeners have been successfully initialized and bound.
func RunProgramWithReady(ctx context.Context, cfg config.Config, onReady func()) error {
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
	repository, err := store.Open(ctx, cfg.DatabasePath, secrets.NewMachineProtector())
	if err != nil {
		return err
	}
	defer repository.Close()

	endpoint, err := advertisedEndpoint(cfg.OPCListen, cfg.OPCAdvertiseHost)
	if err != nil {
		return err
	}
	build := buildinfo.Current()
	runtime, err := NewRuntime(ctx, repository, RuntimeOptions{
		OPCEndpoint: endpoint, OPCListen: cfg.OPCListen, HTTPListen: cfg.HTTPListen,
		HTTPAllowedHosts: append([]string(nil), cfg.HTTPAllowedHosts...), Development: cfg.Development,
		DataDir: cfg.DataDir, DatabasePath: cfg.DatabasePath, LogDir: cfg.LogDir,
		CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath,
		Version: build.Version, GitSHA: build.Commit, MaxSources: cfg.MaxSources, MaxSessions: cfg.MaxUpstreamSessions,
		CommandTimeout: cfg.CommandTimeout, CommandPendingTTL: cfg.CommandPendingTTL,
		DataStaleThreshold: cfg.DataStaleThreshold, DataStaleThresholdSet: true,
		AuditRetention: cfg.AuditRetention, MaxAuditRows: cfg.MaxAuditRows,
	})
	if err != nil {
		return err
	}
	backend := OPCBackend{Runtime: runtime}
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
	runtime.SetRefreshHandler(func(sessionID, groupID string) {
		refreshed := upstream.ForceSessionRefresh(sessionID, groupID)
		if refreshed == 0 {
			slog.Warn("session route refresh matched no monitored items", "session_id", sessionID, "group_id", groupID)
			return
		}
		slog.Info("session route refresh queued", "session_id", sessionID, "group_id", groupID, "monitored_items", refreshed)
	})
	runtime.SetSubscriptionCountHandler(upstream.SubscriptionCount)
	runtime.SetCatalogIncompatibleInspector(upstream.IncompatibleCatalogNodes)
	if err := runtime.SetCatalogHandlers(upstream.ValidateCatalog, upstream.ReconcileCatalog); err != nil {
		_ = upstream.Close()
		return fmt.Errorf("reconcile initial upstream catalog: %w", err)
	}
	runtime.SetSessionViewHandler(func() map[string]api.SessionView {
		views := make(map[string]api.SessionView)
		for _, info := range upstream.SessionInfos() {
			id := fmt.Sprint(info.Snapshot.SessionID)
			views[id] = api.SessionView{
				Session:              domain.Session{LastSeenAt: info.Snapshot.LastAccess},
				ClientName:           info.Snapshot.SessionName,
				ClientApplicationURI: info.Snapshot.ClientApplicationURI,
				RemoteAddress:        info.Snapshot.RemoteAddress,
				Attached:             info.Attached,
				SecurityPolicy:       info.SecurityPolicy,
				SecurityMode:         info.SecurityMode,
				AuthMechanism:        info.AuthMechanism,
				UserID:               info.UserID,
				SubscriptionCount:    info.SubscriptionCount,
				MonitoredItemCount:   info.MonitoredItemCount,
				TimeoutMs:            info.TimeoutMs,
			}
		}
		return views
	})
	runtime.SetSessionClientInfoHandler(upstream.SessionClientInfo)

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

	apiHandler := api.New(runtime, api.Options{Logger: logger})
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

	// Stage 1: mark closing, close SSE broker, and cancel shutdownContext
	// immediately so /api/v1/events streams and ProbeSource requests drop
	// instead of blocking HTTP shutdown.
	runtime.BeginShutdown()

	shutdownDeadline := time.Now().Add(cfg.ShutdownTimeout)
	shutdownContext, shutdownCancel := context.WithDeadline(context.Background(), shutdownDeadline)
	defer shutdownCancel()

	// Stage 2: drain HTTP and upstream OPC servers in parallel with half of
	// the shutdown budget so Stage 3 always retains sufficient time to stop
	// lower supervisors and flush durable SQLite state before defer
	// repository.Close() and defer logCloser.Close().
	stage2Budget := cfg.ShutdownTimeout / 2
	if stage2Budget <= 0 {
		stage2Budget = cfg.ShutdownTimeout
	}
	stage2Context, stage2Cancel := context.WithTimeout(shutdownContext, stage2Budget)
	defer stage2Cancel()

	type shutdownResult struct {
		name string
		err  error
	}
	serverShutdowns := make(chan shutdownResult, 2)
	go func() { serverShutdowns <- shutdownResult{name: "http", err: httpServer.Shutdown(stage2Context)} }()
	go func() { serverShutdowns <- shutdownResult{name: "opc", err: upstream.Close()} }()
	for completed := 0; completed < 2; completed++ {
		select {
		case result := <-serverShutdowns:
			if result.err != nil && runErr == nil {
				runErr = fmt.Errorf("%s shutdown: %w", result.name, result.err)
			}
		case <-stage2Context.Done():
			_ = httpServer.Close()
			if runErr == nil {
				runErr = fmt.Errorf("server shutdown exceeded %s: %w", stage2Budget, stage2Context.Err())
			}
			completed = 2
		}
	}

	// Stage 3: stop lower supervisors, wait for in-flight commands and probes,
	// and flush dirty durable state before defer repository.Close() and logCloser.Close().
	cancel()
	if err := runtime.CloseContext(shutdownContext); err != nil && runErr == nil {
		runErr = fmt.Errorf("runtime shutdown: %w", err)
	}
	logger.Info("RCD Manager stopped")
	return runErr
}

// withAllowedHosts enforces an optional Host allowlist. When allowedHosts is
// empty (the default), all intranet IPs and hostnames are allowed without
// restriction.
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

func advertisedEndpoint(listen, advertisedHost string) (string, error) {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	host := net.JoinHostPort(advertisedHost, port)
	return (&url.URL{Scheme: "opc.tcp", Host: host}).String(), nil
}
