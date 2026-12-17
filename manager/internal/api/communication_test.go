package api

import (
	"net/http"
	"testing"
)

func TestCommunicationRoutesAreReadOnlyAndPinPhysicalSource(t *testing.T) {
	for _, endpoint := range []string{"status", "points", "frames"} {
		f := &operationServiceStub{}
		w := operationHTTP(t, f, http.MethodGet, "/api/v1/sources/physical-b/communication/"+endpoint+"?source_revision=7&port_id=sync&direction=rx&limit=25&offset=0", "", "")
		if w.Code != 200 || f.calls != 1 || f.source != "physical-b" || f.revision != 7 || f.request.Action != "communication_"+endpoint || f.request.Mutates() || f.request.Feature() != "communication_diagnostics" {
			t.Fatalf("%s status=%d body=%s req=%+v", endpoint, w.Code, w.Body.String(), f.request)
		}
		f = &operationServiceStub{}
		w = operationHTTP(t, f, http.MethodPost, "/api/v1/sources/physical-b/communication/"+endpoint, "{}", "")
		if w.Code != 405 || f.calls != 0 {
			t.Fatalf("write allowed: %d", w.Code)
		}
	}
}

func TestCommunicationFiltersRejectInvalidRequestsBeforeDispatch(t *testing.T) {
	for _, query := range []string{"", "?port_id=sync&direction=other", "?port_id=sync&limit=51", "?port_id=sync&limit=0", "?port_id=sync&offset=-1", "?port_id=sync&source_revision=0", "?port_id=sync&before_sequence=abc", "?port_id=sync&before_sequence=01"} {
		f := &operationServiceStub{}
		w := operationHTTP(t, f, http.MethodGet, "/api/v1/sources/s/communication/frames"+query, "", "")
		if w.Code < 400 || f.calls != 0 {
			t.Fatalf("accepted %q: %d req=%+v", query, w.Code, f.request)
		}
	}
	f := &operationServiceStub{}
	w := operationHTTP(t, f, http.MethodGet, "/api/v1/sources/s/communication/frames?port_id=sync&before_sequence=18446744073709551615&generation=boot-1", "", "")
	if w.Code != 200 || f.request.BeforeSequence != "18446744073709551615" || f.request.Generation != "boot-1" {
		t.Fatalf("lost UInt64 cursor: %d %+v", w.Code, f.request)
	}
}
