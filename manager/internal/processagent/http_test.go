//go:build linux

package processagent

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"rcd_manager/internal/domain"
)

func agentHTTP(t *testing.T, s *Supervisor, method, path, instance string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set(domain.ProcessInstanceHeader, instance)
	recorder := httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, req)
	return recorder
}

func TestAgentHTTPInstanceScopeAndResourceBoundary(t *testing.T) {
	s := newTestSupervisor(t, supervisorConfig(t, "graceful"))
	for _, id := range []string{"", "another-lower"} {
		if got := agentHTTP(t, s, "GET", "/api/v1/version", id, nil); got.Code != 404 {
			t.Fatal("version target validation bypassed")
		}
	}
	identity := agentHTTP(t, s, "GET", "/api/v1/version", s.cfg.InstanceID, nil)
	var info map[string]any
	if identity.Code != 200 || json.Unmarshal(identity.Body.Bytes(), &info) != nil || info["component"] != "agent" || info["release_id"] == nil {
		t.Fatal(identity.Body.String())
	}
	if got := agentHTTP(t, s, "GET", "/healthz", "", nil); got.Code != 200 {
		t.Fatal(got.Code, got.Body.String())
	}
	for _, id := range []string{"", "another-lower"} {
		if got := agentHTTP(t, s, "GET", "/api/v1/process", id, nil); got.Code != 404 {
			t.Fatalf("wrong target exposed: %d %s", got.Code, got.Body.String())
		}
	}
	response := agentHTTP(t, s, "GET", "/api/v1/process", s.cfg.InstanceID, nil)
	var snapshot domain.ProcessSnapshot
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &snapshot) != nil || snapshot.Validate(s.cfg.InstanceID) != nil {
		t.Fatalf("invalid status: %d %s", response.Code, response.Body.String())
	}
	if response.Header().Get("ETag") == "" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing revision/no-store")
	}
	for _, path := range []string{"/api/v1/process/log?name=/etc/passwd", "/api/v1/process/log?limit=65537", "/api/v1/process/log?limit=-1"} {
		if got := agentHTTP(t, s, "GET", path, s.cfg.InstanceID, nil); got.Code != http.StatusBadRequest {
			t.Fatalf("unbounded resource accepted: %s %d", path, got.Code)
		}
	}
	bad := map[string]any{"request_id": "bad-input", "instance_id": s.cfg.InstanceID, "action": "start", "expected_revision": snapshot.Revision, "executable": "/bin/anything"}
	if got := agentHTTP(t, s, "POST", "/api/v1/process/actions", s.cfg.InstanceID, bad); got.Code != 400 || s.Snapshot().PID != 0 {
		t.Fatal("arbitrary launch input accepted", got.Code)
	}
}

func TestAgentHTTPResolutionNeverDispatchesAction(t *testing.T) {
	s := newTestSupervisor(t, supervisorConfig(t, "graceful"))
	req := domain.ProcessActionRequest{RequestID: "lost-request", InstanceID: s.cfg.InstanceID, Action: "restart", ExpectedRevision: s.Snapshot().Revision}
	response := agentHTTP(t, s, "POST", "/api/v1/process/operations/lost-request/resolve", s.cfg.InstanceID, req)
	var op domain.ProcessOperation
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &op) != nil || op.State != "failed" {
		t.Fatal(response.Code, response.Body.String())
	}
	late := agentHTTP(t, s, "POST", "/api/v1/process/actions", s.cfg.InstanceID, req)
	if late.Code != 200 || s.Snapshot().PID != 0 {
		t.Fatal("late action dispatched after resolution", late.Code)
	}
	if got := agentHTTP(t, s, "GET", "/api/v1/process/operations/lost-request", s.cfg.InstanceID, nil); got.Code != 200 {
		t.Fatal(got.Code)
	}
	if got := agentHTTP(t, s, "GET", "/api/v1/process/operations/missing", s.cfg.InstanceID, nil); got.Code != 404 {
		t.Fatal(got.Code)
	}
}

func TestAgentHTTPAcceptedNotReportedAsCompletedAndOriginChecked(t *testing.T) {
	cfg := supervisorConfig(t, "graceful")
	s := newTestSupervisor(t, cfg)
	req := domain.ProcessActionRequest{RequestID: "start-http", InstanceID: cfg.InstanceID, Action: "start", ExpectedRevision: s.Snapshot().Revision}
	response := agentHTTP(t, s, "POST", "/api/v1/process/actions", cfg.InstanceID, req)
	var accepted domain.ProcessOperation
	if response.Code != 202 || json.Unmarshal(response.Body.Bytes(), &accepted) != nil || accepted.Terminal() {
		t.Fatalf("accepted disguised as success: %d %s", response.Code, response.Body.String())
	}
	awaitOperation(t, s, req)
	raw, _ := json.Marshal(req)
	request := httptest.NewRequest("POST", "/api/v1/process/actions", bytes.NewReader(raw))
	request.RemoteAddr = "127.0.0.1:12345"
	request.Header.Set(domain.ProcessInstanceHeader, cfg.InstanceID)
	request.Header.Set("Origin", "http://unrelated.invalid")
	out := httptest.NewRecorder()
	s.Handler().ServeHTTP(out, request)
	if out.Code != 403 {
		t.Fatal("cross-origin action accepted", out.Code)
	}
}

func TestAgentHTTPRemoteWriteRestrictionsAndForbiddenEnvelope(t *testing.T) {
	// Without RemoteManagers configured, remote writes remain backwards-compatible
	// for existing remote agent hosts that have not set RCD_AGENT_REMOTE_MANAGERS.
	s := newTestSupervisor(t, supervisorConfig(t, "graceful"))
	startReq := domain.ProcessActionRequest{RequestID: "remote-start-compat", InstanceID: s.cfg.InstanceID, Action: "start", ExpectedRevision: s.Snapshot().Revision}
	rawStart, err := json.Marshal(startReq)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/process/actions", bytes.NewReader(rawStart))
	req.RemoteAddr = "192.168.10.99:54321"
	req.Header.Set(domain.ProcessInstanceHeader, s.cfg.InstanceID)
	res := httptest.NewRecorder()
	s.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusAccepted {
		t.Fatalf("remote process action without RemoteManagers: code=%d body=%s", res.Code, res.Body.String())
	}
	awaitOperation(t, s, startReq)

	for _, path := range []string{"/api/v1/maintenance/actions", "/api/v1/lifecycle/actions"} {
		compatReq := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{}`)))
		compatReq.RemoteAddr = "192.168.10.99:54321"
		compatReq.Header.Set(domain.ProcessInstanceHeader, s.cfg.InstanceID)
		compatRes := httptest.NewRecorder()
		s.Handler().ServeHTTP(compatRes, compatReq)
		if compatRes.Code == http.StatusForbidden || compatRes.Code == http.StatusNotImplemented {
			t.Fatalf("remote write without RemoteManagers unexpectedly blocked: path=%s code=%d body=%s", path, compatRes.Code, compatRes.Body.String())
		}
	}

	// When RemoteManagers IS configured, enforce IP allowlist (403) and lifecycle-only remote writes (501).
	sAllowed, _ := lifecycleFixture(t, "graceful")
	for _, path := range []string{"/api/v1/lifecycle/actions", "/api/v1/process/actions"} {
		denied := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{}`)))
		denied.RemoteAddr = "192.168.10.99:54321"
		denied.Header.Set(domain.ProcessInstanceHeader, sAllowed.cfg.InstanceID)
		deniedRes := httptest.NewRecorder()
		sAllowed.Handler().ServeHTTP(deniedRes, denied)
		var deniedEnv struct {
			Error *domain.OperationError `json:"error"`
		}
		if deniedRes.Code != http.StatusForbidden || json.Unmarshal(deniedRes.Body.Bytes(), &deniedEnv) != nil || deniedEnv.Error == nil || deniedEnv.Error.Code != "forbidden" {
			t.Fatalf("disallowed remote manager envelope: path=%s code=%d body=%s", path, deniedRes.Code, deniedRes.Body.String())
		}
	}
	for _, path := range []string{"/api/v1/maintenance/actions", "/api/v1/process/actions", "/api/v1/process/operations/req-1/resolve"} {
		allowedRemote := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{}`)))
		allowedRemote.RemoteAddr = "192.168.10.30:54321"
		allowedRemote.Header.Set(domain.ProcessInstanceHeader, sAllowed.cfg.InstanceID)
		allowedRes := httptest.NewRecorder()
		sAllowed.Handler().ServeHTTP(allowedRes, allowedRemote)
		var env struct {
			Error *domain.OperationError `json:"error"`
		}
		if allowedRes.Code != http.StatusNotImplemented || json.Unmarshal(allowedRes.Body.Bytes(), &env) != nil || env.Error == nil || env.Error.Code != "unsupported" {
			t.Fatalf("allowed remote non-lifecycle write: path=%s code=%d body=%s", path, allowedRes.Code, allowedRes.Body.String())
		}
	}
}

func TestIsLoopbackAddress(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8090", "[::1]:8090", "localhost:8090"} {
		if !isLoopbackAddress(addr) {
			t.Fatalf("isLoopbackAddress(%q) = false, want true", addr)
		}
	}
	for _, addr := range []string{"0.0.0.0:8090", "[::]:8090", ":8090", "192.168.10.46:8090", "invalid"} {
		if isLoopbackAddress(addr) {
			t.Fatalf("isLoopbackAddress(%q) = true, want false", addr)
		}
	}
}
