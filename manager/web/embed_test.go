package webassets

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandlerRejectsNonGetAndHeadMethods(t *testing.T) {
	handler := Handler()

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		req := httptest.NewRequest(method, "/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s / status = %d, want %d", method, rec.Code, http.StatusMethodNotAllowed)
		}
		if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
			t.Fatalf("%s / Allow header = %q, want %q", method, allow, "GET, HEAD")
		}
	}

	_, indexErr := fs.Stat(FS(), "index.html")
	wantStatus := http.StatusNotFound
	if indexErr == nil {
		wantStatus = http.StatusOK
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s / status = %d, want %d", method, rec.Code, wantStatus)
		}
	}
}
