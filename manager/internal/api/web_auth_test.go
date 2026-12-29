package api

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"rcd_manager/internal/store"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWebAuthLifecycle(t *testing.T) {
	dir := t.TempDir()
	repo, err := store.Open(context.Background(), filepath.Join(dir, "auth.db"), store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	auth, err := NewWebAuth(context.Background(), repo, dir, "admin", "initial-pass")
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(RequestInfoFromContext(r.Context()).Actor))
	})
	h := (&Handler{auth: auth}).middleware(next)
	call := func(method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-RCD-Operator", "forged")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{"/api/v1/overview", "/api/v1/events", "/api/v1/configuration", "/api/v1/points/export", "/metrics"} {
		if w := call("GET", path, "", nil); w.Code != 401 {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	if w := call("POST", "/api/v1/lower-ingest/logs", "{}", nil); w.Code != 200 {
		t.Fatalf("push blocked: %d", w.Code)
	}
	if w := call("GET", "/healthz", "", nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := call("POST", "/api/v1/auth/login", `{"username":"admin","password":"wrong"}`, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	login := func() *http.Cookie {
		w := call("POST", "/api/v1/auth/login", `{"username":"admin","password":"initial-pass"}`, nil)
		if w.Code != 200 {
			t.Fatalf("login: %d %s", w.Code, w.Body)
		}
		return w.Result().Cookies()[0]
	}
	first, second := login(), login()
	if !first.HttpOnly || first.SameSite != http.SameSiteStrictMode || first.MaxAge != 28800 {
		t.Fatal("invalid cookie flags")
	}
	if w := call("GET", "/api/v1/overview", "", first); w.Code != 200 || !strings.HasPrefix(w.Body.String(), "admin@") {
		t.Fatalf("actor: %d %s", w.Code, w.Body)
	}
	s, _ := auth.session(func() *http.Request { r := httptest.NewRequest("GET", "/", nil); r.AddCookie(first); return r }())
	if w := call("POST", "/api/v1/auth/logout", "", first); w.Code != 204 {
		t.Fatal(w.Code)
	}
	select {
	case <-s.context.Done():
	case <-time.After(time.Second):
		t.Fatal("logout did not cancel SSE context")
	}
	if w := call("GET", "/api/v1/overview", "", first); w.Code != 401 {
		t.Fatal("old token valid")
	}
	if w := call("POST", "/api/v1/auth/password", `{"current_password":"initial-pass","new_password":"updated-password"}`, second); w.Code != 200 {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
	if w := call("GET", "/api/v1/overview", "", second); w.Code != 401 {
		t.Fatal("password change did not revoke sessions")
	}
	restored, err := NewWebAuth(context.Background(), repo, dir, "overwrite", "initial-pass")
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if restored.user.Username != "admin" || !matchPassword(restored.user.PasswordHash, "updated-password") {
		t.Fatal("credentials overwritten by bootstrap environment")
	}
	if matchPassword(restored.user.PasswordHash, "initial-pass") {
		t.Fatal("old password accepted")
	}
}

func TestWebAuthBootstrapAndRateLimit(t *testing.T) {
	dir := t.TempDir()
	repo, err := store.Open(context.Background(), filepath.Join(dir, "auth.db"), store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	auth, err := NewWebAuth(context.Background(), repo, dir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	if !auth.user.MustChange || matchPassword(auth.user.PasswordHash, "admin") {
		t.Fatal("empty bootstrap did not generate secret")
	}
	r := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
	for n := 0; n < 10; n++ {
		if !auth.allowLogin(r) {
			t.Fatal("limited early")
		}
	}
	if auth.allowLogin(r) {
		t.Fatal("missing limit")
	}
	auth.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if !auth.allowLogin(r) {
		t.Fatal("rate limit did not expire")
	}
}

type blockingBodyReader struct {
	entered chan struct{}
	release chan struct{}
}

func (b *blockingBodyReader) Read(_ []byte) (int, error) {
	select {
	case <-b.entered:
	default:
		close(b.entered)
	}
	<-b.release
	return 0, io.EOF
}

func (b *blockingBodyReader) Close() error { return nil }

func TestWebAuthSlowBodyDoesNotStarvePBKDF2Slots(t *testing.T) {
	dir := t.TempDir()
	repo, err := store.Open(context.Background(), filepath.Join(dir, "auth.db"), store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	auth, err := NewWebAuth(context.Background(), repo, dir, "admin", "initial-pass")
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()

	h := (&Handler{auth: auth}).middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Park 2 slow login requests mid-body read; neither may hold a.slots.
	release := make(chan struct{})
	done := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		reader := &blockingBodyReader{entered: make(chan struct{}), release: release}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", reader)
		req.RemoteAddr = "10.0.0." + strconv.Itoa(i+1) + ":12345"
		req.Header.Set("Content-Type", "application/json")
		go func(r *http.Request) {
			defer func() { done <- struct{}{} }()
			h.ServeHTTP(httptest.NewRecorder(), r)
		}(req)
		<-reader.entered
	}

	// A legitimate login from another IP must succeed immediately (not 429 login_busy).
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"initial-pass"}`))
	req.RemoteAddr = "10.0.0.99:12345"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("legitimate login while 2 slow bodies pending = %d %s, want 200", rec.Code, rec.Body.String())
	}

	close(release)
	<-done
	<-done
}

func TestWebAuthReloginAtSessionCapAndBootstrapPasswordCompatibility(t *testing.T) {
	// Short bootstrap passwords (1..7 bytes) remain accepted for backwards-compatible
	// installs, and require an immediate password change on first login.
	shortDir := t.TempDir()
	shortRepo, err := store.Open(context.Background(), filepath.Join(shortDir, "short.db"), store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	defer shortRepo.Close()
	shortAuth, err := NewWebAuth(context.Background(), shortRepo, shortDir, "admin", "short")
	if err != nil {
		t.Fatalf("NewWebAuth rejected 1..7 byte bootstrap password: %v", err)
	}
	defer shortAuth.Close()
	if !shortAuth.user.MustChange || !matchPassword(shortAuth.user.PasswordHash, "short") {
		t.Fatalf("short bootstrap password did not set MustChange: %#v", shortAuth.user)
	}

	dir := t.TempDir()
	repo, err := store.Open(context.Background(), filepath.Join(dir, "auth.db"), store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	if _, err := NewWebAuth(context.Background(), repo, dir, "admin", strings.Repeat("a", 129)); err == nil {
		t.Fatal("NewWebAuth accepted bootstrap password longer than 128 bytes")
	}

	auth, err := NewWebAuth(context.Background(), repo, dir, "admin", "initial-pass")
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	if auth.user.MustChange {
		t.Fatal("8+ byte bootstrap password unexpectedly set MustChange")
	}
	h := (&Handler{auth: auth}).middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Log in once to obtain a valid session cookie.
	firstReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"initial-pass"}`))
	firstReq.RemoteAddr = "10.0.1.1:1000"
	firstReq.Header.Set("Content-Type", "application/json")
	firstRec := httptest.NewRecorder()
	h.ServeHTTP(firstRec, firstReq)
	if firstRec.Code != http.StatusOK {
		t.Fatalf("initial login = %d %s", firstRec.Code, firstRec.Body.String())
	}
	existingCookie := firstRec.Result().Cookies()[0]

	// Fill remaining session slots up to the 128 cap.
	auth.mu.Lock()
	deadline := auth.now().Add(webSessionTTL)
	for i := len(auth.sessions); i < 128; i++ {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		k := sha256.Sum256([]byte("filler-" + strconv.Itoa(i)))
		auth.sessions[k] = &webSession{username: "admin", deadline: deadline, context: ctx, cancel: cancel}
	}
	auth.mu.Unlock()

	// Unrelated caller without existing cookie must hit 429 session_limit.
	blockedReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"initial-pass"}`))
	blockedReq.RemoteAddr = "10.0.1.2:1000"
	blockedReq.Header.Set("Content-Type", "application/json")
	blockedRec := httptest.NewRecorder()
	h.ServeHTTP(blockedRec, blockedReq)
	if blockedRec.Code != http.StatusTooManyRequests || !strings.Contains(blockedRec.Body.String(), "session_limit") {
		t.Fatalf("new caller at cap = %d %s, want 429 session_limit", blockedRec.Code, blockedRec.Body.String())
	}

	// Existing logged-in caller must be allowed to re-login by revoking their old session first.
	reloginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"initial-pass"}`))
	reloginReq.RemoteAddr = "10.0.1.3:1000"
	reloginReq.Header.Set("Content-Type", "application/json")
	reloginReq.AddCookie(existingCookie)
	reloginRec := httptest.NewRecorder()
	h.ServeHTTP(reloginRec, reloginReq)
	if reloginRec.Code != http.StatusOK {
		t.Fatalf("existing user relogin at cap = %d %s, want 200", reloginRec.Code, reloginRec.Body.String())
	}
	oldCheck := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
	oldCheck.AddCookie(existingCookie)
	oldCheckRec := httptest.NewRecorder()
	h.ServeHTTP(oldCheckRec, oldCheck)
	if oldCheckRec.Code != http.StatusUnauthorized {
		t.Fatalf("replaced session cookie still accepted: %d", oldCheckRec.Code)
	}
}
