package api

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"rcd_manager/internal/domain"
)

func TestCanceledHTTPServiceCallDoesNotEmitFalseErrorLog(t *testing.T) {
	var logs strings.Builder
	handler := &Handler{logger: slog.New(slog.NewJSONHandler(&logs, nil))}

	handler.respond(httptest.NewRecorder(), nil,
		fmt.Errorf("read latest lower log receive time: %w", context.Canceled), http.StatusOK)
	if strings.Contains(logs.String(), "HTTP service error") {
		t.Fatalf("client cancellation was logged as a service error: %s", logs.String())
	}

	handler.respond(httptest.NewRecorder(), nil, fmt.Errorf("database failed"), http.StatusOK)
	if !strings.Contains(logs.String(), "HTTP service error") {
		t.Fatalf("real internal failure was not logged: %s", logs.String())
	}
}

type fakeService struct {
	groups          []GroupView
	points          []PointView
	commands        []domain.PendingCommand
	selection       domain.GroupRoute
	selectionErr    error
	selectionCalled bool
	selectionArgs   struct {
		session, group, source string
		revision               uint64
	}
	pageRequest        PageRequest
	pointsErr          error
	commandsErr        error
	requestInfo        RequestInfo
	broker             *Broker
	lastLowerDataAt    time.Time
	probeDraftReq      SourceProbeDraftRequest
	probeDraftRes      SourceProbeResult
	probeDraftErr      error
	switchGroupID      string
	switchRevision     uint64
	switchReq          GroupSwitchRequest
	switchRes          GroupSwitchResult
	switchErr          error
	acknowledgeAllRes  AcknowledgeAllAlarmsResult
	acknowledgeAllErr  error
	acknowledgeAllCall bool
}

func (f *fakeService) Overview(context.Context) (Overview, error) {
	return Overview{ManagerState: "Running"}, nil
}
func (f *fakeService) LastLowerDataAt() time.Time                      { return f.lastLowerDataAt }
func (f *fakeService) ListGroups(context.Context) ([]GroupView, error) { return f.groups, nil }
func (f *fakeService) GetGroup(_ context.Context, id string) (GroupView, error) {
	for _, group := range f.groups {
		if group.ID == id {
			return group, nil
		}
	}
	return GroupView{}, domain.ErrNotFound
}
func (f *fakeService) CreateGroup(ctx context.Context, mutation GroupMutation) (GroupView, error) {
	f.requestInfo = RequestInfoFromContext(ctx)
	return GroupView{Group: domain.Group{ID: mutation.ID, Name: mutation.Name, Revision: 1}}, nil
}
func (f *fakeService) UpdateGroup(_ context.Context, id string, revision uint64, mutation GroupMutation) (GroupView, error) {
	return GroupView{Group: domain.Group{ID: id, Name: mutation.Name, Revision: revision + 1}}, nil
}
func (f *fakeService) DeleteGroup(context.Context, string, uint64) error { return nil }
func (f *fakeService) SetDefaultSource(_ context.Context, id, source string, revision uint64) (GroupView, error) {
	return GroupView{Group: domain.Group{ID: id, DefaultSourceID: source, Revision: revision + 1}}, nil
}
func (f *fakeService) SwitchGroup(_ context.Context, id string, revision uint64, req GroupSwitchRequest) (GroupSwitchResult, error) {
	f.switchGroupID, f.switchRevision, f.switchReq = id, revision, req
	if f.switchErr != nil {
		return GroupSwitchResult{}, f.switchErr
	}
	if f.switchRes.Group.ID == "" {
		f.switchRes = GroupSwitchResult{
			Group:            GroupView{Group: domain.Group{ID: id, DefaultSourceID: req.SourceID, Revision: revision + 1}},
			UpdatedDefault:   req.UpdateDefault,
			SwitchedSessions: len(req.SessionIDs),
			SessionIDs:       req.SessionIDs,
		}
	}
	return f.switchRes, nil
}
func (f *fakeService) ListSources(context.Context) ([]SourceView, error) { return nil, nil }
func (f *fakeService) GetSource(context.Context, string) (SourceView, error) {
	return SourceView{}, domain.ErrNotFound
}
func (f *fakeService) CreateSource(context.Context, SourceMutation) (SourceView, error) {
	return SourceView{}, nil
}
func (f *fakeService) UpdateSource(context.Context, string, uint64, SourceMutation) (SourceView, error) {
	return SourceView{}, nil
}
func (f *fakeService) DeleteSource(context.Context, string, uint64) error { return nil }
func (f *fakeService) ProbeSource(context.Context, string) (SourceProbeResult, error) {
	return SourceProbeResult{OK: true}, nil
}
func (f *fakeService) ProbeSourceDraft(_ context.Context, req SourceProbeDraftRequest) (SourceProbeResult, error) {
	f.probeDraftReq = req
	if f.probeDraftErr != nil {
		return SourceProbeResult{}, f.probeDraftErr
	}
	if f.probeDraftRes.Endpoint == "" {
		return SourceProbeResult{SourceID: req.SourceID, Endpoint: req.Endpoint, OK: true}, nil
	}
	return f.probeDraftRes, nil
}
func (f *fakeService) RestartSource(context.Context, string, uint64, bool) (SourceView, error) {
	return SourceView{}, nil
}
func (f *fakeService) ListSessions(context.Context) ([]SessionView, error) { return nil, nil }
func (f *fakeService) SetSessionSelection(_ context.Context, session, group, source string, revision uint64) (domain.GroupRoute, error) {
	f.selectionCalled = true
	f.selectionArgs.session, f.selectionArgs.group, f.selectionArgs.source, f.selectionArgs.revision = session, group, source, revision
	if f.selectionErr != nil {
		return domain.GroupRoute{}, f.selectionErr
	}
	if f.selection.Revision == 0 {
		f.selection = domain.GroupRoute{GroupID: group, SourceID: source, Revision: revision + 1}
	}
	return f.selection, nil
}
func (f *fakeService) ListPoints(_ context.Context, request PageRequest) (PointPage, error) {
	f.pageRequest = request
	if f.pointsErr != nil {
		return PointPage{}, f.pointsErr
	}
	items := f.points
	if items == nil {
		items = []PointView{}
	}
	return PointPage{Items: items, Total: len(items), Limit: request.Limit, Offset: request.Offset}, nil
}
func (f *fakeService) ListCommands(_ context.Context, request PageRequest) (CommandPage, error) {
	f.pageRequest = request
	if f.commandsErr != nil {
		return CommandPage{}, f.commandsErr
	}
	items := f.commands
	if items == nil {
		items = []domain.PendingCommand{}
	}
	return CommandPage{Items: items, Total: len(items), Limit: request.Limit, Offset: request.Offset}, nil
}
func (f *fakeService) ListAlarms(_ context.Context, request PageRequest) (AlarmPage, error) {
	f.pageRequest = request
	return AlarmPage{Limit: request.Limit, Offset: request.Offset}, nil
}
func (f *fakeService) AcknowledgeAlarm(context.Context, int64, uint64) (domain.Alarm, error) {
	return domain.Alarm{}, nil
}
func (f *fakeService) AcknowledgeAllAlarms(context.Context) (AcknowledgeAllAlarmsResult, error) {
	f.acknowledgeAllCall = true
	if f.acknowledgeAllErr != nil {
		return AcknowledgeAllAlarmsResult{}, f.acknowledgeAllErr
	}
	return f.acknowledgeAllRes, nil
}
func (f *fakeService) SilenceAlarm(context.Context, int64, uint64, time.Time) (domain.Alarm, error) {
	return domain.Alarm{}, nil
}
func (f *fakeService) ListSourceEvents(_ context.Context, request PageRequest) (SourceEventPage, error) {
	f.pageRequest = request
	return SourceEventPage{Limit: request.Limit, Offset: request.Offset}, nil
}
func (f *fakeService) ListManagementAudit(_ context.Context, request PageRequest) (AuditPage, error) {
	f.pageRequest = request
	return AuditPage{Limit: request.Limit, Offset: request.Offset}, nil
}
func (f *fakeService) SystemInfo(context.Context) (SystemInfo, error) { return SystemInfo{}, nil }
func (f *fakeService) ExportConfiguration(context.Context) (ConfigurationDocument, error) {
	return ConfigurationDocument{SchemaVersion: 1}, nil
}
func (f *fakeService) ImportConfiguration(context.Context, ConfigurationImportRequest) (ConfigurationImportResult, error) {
	return ConfigurationImportResult{}, nil
}
func (f *fakeService) DiagnosticBundle(context.Context) ([]byte, error)  { return []byte("zip"), nil }
func (f *fakeService) PrometheusMetrics(context.Context) (string, error) { return "metric 1\n", nil }
func (f *fakeService) Subscribe(ctx context.Context) (Subscription, error) {
	if f.broker == nil {
		f.broker = NewBroker()
	}
	return f.broker.Subscribe(ctx)
}
func (f *fakeService) Health(context.Context) HealthStatus {
	return HealthStatus{OK: true, Status: "ok"}
}
func (f *fakeService) Ready(context.Context) HealthStatus {
	return HealthStatus{OK: true, Status: "ready"}
}

func TestSessionSelectionUsesIfMatchAndPath(t *testing.T) {
	service := &fakeService{}
	handler := New(service, Options{})

	withoutRevision := httptest.NewRequest(http.MethodPut, "/api/v1/sessions/client/groups/g/selection", strings.NewReader(`{"source_id":"b"}`))
	withoutRevision.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, withoutRevision)
	if response.Code != http.StatusPreconditionRequired {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}

	request := httptest.NewRequest(http.MethodPut, "/api/v1/sessions/client/groups/g/selection", strings.NewReader(`{"source_id":"b"}`))
	request.Host = "manager.local:8080"
	request.Header.Set("Origin", "http://manager.local:8080")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("If-Match", `"7"`)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if !service.selectionCalled || service.selectionArgs.session != "client" || service.selectionArgs.group != "g" || service.selectionArgs.source != "b" || service.selectionArgs.revision != 7 {
		t.Fatalf("selection args = %#v", service.selectionArgs)
	}
	if got := response.Header().Get("ETag"); got != `"8"` {
		t.Fatalf("ETag = %q", got)
	}
}

func TestCrossOriginWriteIsRejectedBeforeService(t *testing.T) {
	service := &fakeService{}
	handler := New(service, Options{})
	request := httptest.NewRequest(http.MethodPut, "/api/v1/sessions/client/groups/g/selection", strings.NewReader(`{"source_id":"b"}`))
	request.Host = "manager.local:8080"
	request.Header.Set("Origin", "http://attacker.invalid")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("If-Match", `"1"`)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || service.selectionCalled {
		t.Fatalf("status=%d called=%v body=%s", response.Code, service.selectionCalled, response.Body.String())
	}
}

func TestOperatorAndRequestOriginAreAvailableToManagementAudit(t *testing.T) {
	service := &fakeService{}
	handler := New(service, Options{})
	request := httptest.NewRequest(http.MethodPost, "/api/v1/groups", strings.NewReader(`{"id":"line","name":"Line"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-RCD-Operator", "Alice")
	request.Header.Set("User-Agent", "RCD-Test/1.0")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if service.requestInfo.Actor != "Alice@192.0.2.1" || service.requestInfo.RemoteAddress != "192.0.2.1" || service.requestInfo.UserAgent != "RCD-Test/1.0" {
		t.Fatalf("request info=%#v", service.requestInfo)
	}
}

func TestSameSiteButCrossOriginBrowserWriteIsRejected(t *testing.T) {
	service := &fakeService{}
	handler := New(service, Options{})
	request := httptest.NewRequest(http.MethodPut, "/api/v1/sessions/client/groups/g/selection", strings.NewReader(`{"source_id":"b"}`))
	request.Header.Set("Sec-Fetch-Site", "same-site")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("If-Match", `"1"`)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || service.selectionCalled {
		t.Fatalf("status=%d called=%v body=%s", response.Code, service.selectionCalled, response.Body.String())
	}
}

func TestRevisionConflictReturnsCurrentRevision(t *testing.T) {
	service := &fakeService{selectionErr: &domain.RevisionConflictError{Expected: 2, Actual: 5}}
	handler := New(service, Options{})
	request := httptest.NewRequest(http.MethodPut, "/api/v1/sessions/s/groups/g/selection", strings.NewReader(`{"source_id":"b"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("If-Match", `"2"`)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		Error struct {
			Code    string            `json:"code"`
			Details map[string]uint64 `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "revision_conflict" || body.Error.Details["actual"] != 5 {
		t.Fatalf("body = %#v", body)
	}
}

func TestListPointsParsesAllFilters(t *testing.T) {
	service := &fakeService{}
	handler := New(service, Options{})
	request := httptest.NewRequest(http.MethodGet, "/api/v1/points?group_id=g&source_id=s&route_source_id=route&session_id=session&status=Bad&kind=connection&q=KKS&limit=25&offset=50", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	want := PageRequest{GroupID: "g", SourceID: "s", RouteSourceID: "route", SessionID: "session", Status: "Bad", Kind: "connection", Query: "KKS", Limit: 25, Offset: 50}
	if service.pageRequest != want {
		t.Fatalf("request=%#v want=%#v", service.pageRequest, want)
	}
}

func TestOperationalDownloadAndMetricsRoutes(t *testing.T) {
	service := &fakeService{}
	handler := New(service, Options{})
	tests := []struct {
		path        string
		contentType string
		disposition string
		body        string
	}{
		{path: "/metrics", contentType: "text/plain", body: "metric 1"},
		{path: "/api/v1/diagnostics", contentType: "application/zip", disposition: "rcd-manager-diagnostics.zip", body: "zip"},
		{path: "/api/v1/configuration", contentType: "application/json", disposition: "rcd-manager-configuration.json", body: `"schema_version":1`},
		{path: "/api/v1/points/export?group_id=g&route_source_id=s", contentType: "text/csv", disposition: "rcd-manager-points.csv", body: "NodeId"},
		{path: "/api/v1/commands/export?status=Waiting", contentType: "text/csv", disposition: "rcd-manager-commands.csv", body: "StartedAt"},
	}
	for _, test := range tests {
		t.Run(test.path, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), test.contentType) {
				t.Fatalf("status=%d content-type=%q body=%s", response.Code, response.Header().Get("Content-Type"), response.Body.String())
			}
			if test.disposition != "" && !strings.Contains(response.Header().Get("Content-Disposition"), test.disposition) {
				t.Fatalf("content-disposition=%q", response.Header().Get("Content-Disposition"))
			}
			if !strings.Contains(response.Body.String(), test.body) {
				t.Fatalf("body=%q does not contain %q", response.Body.String(), test.body)
			}
		})
	}
}

func TestBrokerClosesSubscriptionAndRejectsAfterClose(t *testing.T) {
	broker := NewBroker()
	ctx, cancel := context.WithCancel(context.Background())
	subscription, err := broker.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	broker.Publish(Event{Type: "groups.changed", Time: time.Unix(1, 0)})
	select {
	case event := <-subscription.Events:
		if event.Type != "groups.changed" {
			t.Fatalf("event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("event was not delivered")
	}
	cancel()
	select {
	case _, open := <-subscription.Events:
		if open {
			t.Fatal("subscription remained open")
		}
	case <-time.After(time.Second):
		t.Fatal("subscription was not closed")
	}
	broker.Close()
	if _, err := broker.Subscribe(context.Background()); err == nil {
		t.Fatal("subscribe after close unexpectedly succeeded")
	}
}

func TestEventsStreamsNamedSSEEvent(t *testing.T) {
	service := &fakeService{broker: NewBroker()}
	server := httptest.NewServer(New(service, Options{}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d content-type=%q", response.StatusCode, response.Header.Get("Content-Type"))
	}
	service.broker.Publish(Event{Type: "selection.changed", SessionID: "client", GroupID: "g", Revision: 4})
	scanner := bufio.NewScanner(response.Body)
	var eventLine, dataLine string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event:") {
			eventLine = line
		}
		if strings.HasPrefix(line, "data:") {
			dataLine = line
			break
		}
	}
	if eventLine != "event: selection.changed" || !strings.Contains(dataLine, `"session_id":"client"`) || !strings.Contains(dataLine, `"revision":4`) {
		t.Fatalf("event=%q data=%q scanErr=%v", eventLine, dataLine, scanner.Err())
	}
}

func TestEventsSendsRetryDirectiveAndEnforcesSubscriberLimit(t *testing.T) {
	broker := NewBroker()
	broker.maxSubscribers = 1
	service := &fakeService{broker: broker}
	server := httptest.NewServer(New(service, Options{}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp1, err := server.Client().Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	defer resp1.Body.Close()

	scanner := bufio.NewScanner(resp1.Body)
	if !scanner.Scan() || scanner.Text() != "retry: 3000" {
		t.Fatalf("first SSE line = %q, err = %v, want retry: 3000", scanner.Text(), scanner.Err())
	}

	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp2, err := server.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("second SSE status = %d, want 503", resp2.StatusCode)
	}
}

func TestBrokerConcurrentOverflowAlwaysDeliversResync(t *testing.T) {
	broker := NewBroker()
	defer broker.Close()
	sub, err := broker.Subscribe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				broker.Publish(Event{Type: "source.sample", SourceID: "s", Revision: uint64(id*100 + i)})
			}
		}(worker)
	}
	wg.Wait()

	sawResync := false
	for {
		select {
		case event := <-sub.Events:
			if event.Type == "resync" {
				sawResync = true
			}
		default:
			goto done
		}
	}
done:
	if !sawResync {
		t.Fatal("concurrent overflow dropped resync event")
	}
	_, dropped := broker.Stats()
	if dropped == 0 {
		t.Fatal("expected dropped overflow count > 0")
	}
}

func TestOperatorSanitizationAndCrossOriginHardening(t *testing.T) {
	service := &fakeService{}
	handler := New(service, Options{})

	longCJK := strings.Repeat("张", 70)
	encoded := url.PathEscape("  " + longCJK + "@spoof\r\n\x00\x7f  ")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/groups", strings.NewReader(`{"id":"g1","name":"G1"}`))
	req.Header.Set("Content-Type", "Application/JSON; charset=utf-8")
	req.Header.Set("X-RCD-Operator", encoded)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	actorName := strings.TrimSuffix(service.requestInfo.Actor, "@192.0.2.1")
	if !utf8.ValidString(actorName) || len([]rune(actorName)) != 64 || strings.ContainsAny(actorName, "@\r\n\x00\x7f") {
		t.Fatalf("sanitized operator = %q (runes=%d)", actorName, len([]rune(actorName)))
	}

	// Cross-origin Referer without Origin must be rejected.
	crossRef := httptest.NewRequest(http.MethodPost, "/api/v1/groups", strings.NewReader(`{"id":"g2","name":"G2"}`))
	crossRef.Host = "manager.local:8080"
	crossRef.Header.Set("Referer", "http://attacker.invalid/pwn")
	crossRef.Header.Set("Content-Type", "application/json")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, crossRef)
	if resp.Code != http.StatusForbidden {
		t.Fatalf("cross-origin referer status=%d body=%s", resp.Code, resp.Body.String())
	}

	// Same-origin Referer without Origin must succeed.
	sameRef := httptest.NewRequest(http.MethodPost, "/api/v1/groups", strings.NewReader(`{"id":"g2","name":"G2"}`))
	sameRef.Host = "manager.local:8080"
	sameRef.Header.Set("Referer", "http://manager.local:8080/#/groups")
	sameRef.Header.Set("Content-Type", "application/json")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, sameRef)
	if resp.Code != http.StatusCreated {
		t.Fatalf("same-origin referer status=%d body=%s", resp.Code, resp.Body.String())
	}

	// Browser simple form content types without X-RCD-Request must be rejected.
	for _, ct := range []string{"application/x-www-form-urlencoded", "multipart/form-data; boundary=abc", "text/plain"} {
		formReq := httptest.NewRequest(http.MethodPost, "/api/v1/sources/s1/probe", strings.NewReader("a=1"))
		formReq.Header.Set("Content-Type", ct)
		resp = httptest.NewRecorder()
		handler.ServeHTTP(resp, formReq)
		if resp.Code != http.StatusForbidden {
			t.Fatalf("simple content-type %q status=%d body=%s", ct, resp.Code, resp.Body.String())
		}
	}
}

func TestExportCSVReturnsJSONErrorWhenFirstPageFails(t *testing.T) {
	service := &fakeService{pointsErr: domain.ErrSessionClosed, commandsErr: errors.New("db unavailable")}
	handler := New(service, Options{})

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/points/export?session_id=missing", nil))
	if resp.Code != http.StatusNotFound || !strings.HasPrefix(resp.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("points export error status=%d ct=%q body=%q", resp.Code, resp.Header().Get("Content-Type"), resp.Body.String())
	}

	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/commands/export", nil))
	if resp.Code != http.StatusInternalServerError || !strings.HasPrefix(resp.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("commands export error status=%d ct=%q body=%q", resp.Code, resp.Header().Get("Content-Type"), resp.Body.String())
	}
}

func TestExportCSVOmitsMethodSampleAndZeroTimestampAndSanitizesFormulas(t *testing.T) {
	validTime := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	service := &fakeService{
		points: []PointView{
			{
				GroupID:          "line",
				SelectedSourceID: "source-a",
				Node: domain.CatalogNode{
					Key:        domain.NodeKey{Identifier: "COM1_SendCommand"},
					BrowseName: "COM1_SendCommand",
					Class:      domain.NodeClassMethod,
				},
				Sample: &domain.Sample{
					Value:           "should-not-appear",
					StatusCode:      domain.StatusBadWaitingInitialData,
					SourceTimestamp: validTime,
				},
			},
			{
				GroupID:          "line",
				SelectedSourceID: "source-a",
				Node: domain.CatalogNode{
					Key:        domain.NodeKey{Identifier: "KKS_STR"},
					BrowseName: "  =HYPERLINK(\"http://evil\")",
					Class:      domain.NodeClassVariable,
					DataType:   domain.DataTypeString,
				},
				Sample: &domain.Sample{
					Value:      "=CMD|' /C calc'!A0",
					StatusCode: domain.StatusGood,
					// Zero SourceTimestamp must export blank, not 0001-01-01T00:00:00Z.
				},
			},
			{
				GroupID:          "line",
				SelectedSourceID: "source-a",
				Node: domain.CatalogNode{
					Key:        domain.NodeKey{Identifier: "KKS_NUM"},
					BrowseName: "NegativeTemp",
					Class:      domain.NodeClassVariable,
					DataType:   domain.DataTypeDouble,
				},
				Sample: &domain.Sample{
					Value:           -12.5,
					StatusCode:      domain.StatusGood,
					SourceTimestamp: validTime,
				},
			},
		},
		commands: []domain.PendingCommand{
			{
				ID:         "cmd-1",
				StartedAt:  validTime,
				Kind:       "Write",
				State:      domain.CommandFailed,
				GroupID:    "line",
				SourceID:   "source-a",
				Port:       "COM1",
				SessionID:  "+SESSION",
				StatusCode: domain.StatusBadUnexpectedError,
				Error:      "@SUM(1,2)",
			},
		},
	}
	handler := New(service, Options{})

	pointsResp := httptest.NewRecorder()
	handler.ServeHTTP(pointsResp, httptest.NewRequest(http.MethodGet, "/api/v1/points/export", nil))
	if pointsResp.Code != http.StatusOK {
		t.Fatalf("points export status=%d body=%q", pointsResp.Code, pointsResp.Body.String())
	}
	pointsBody := strings.TrimPrefix(pointsResp.Body.String(), "\uFEFF")
	pointRows, err := csv.NewReader(strings.NewReader(pointsBody)).ReadAll()
	if err != nil {
		t.Fatalf("parse points CSV: %v", err)
	}
	if len(pointRows) != 4 {
		t.Fatalf("points CSV rows = %d, want 4: %#v", len(pointRows), pointRows)
	}
	// Row 1: Method row must have blank Value, StatusCode, SourceTimestamp.
	if pointRows[1][6] != "" || pointRows[1][7] != "" || pointRows[1][8] != "" {
		t.Fatalf("method CSV row had sample fields: %#v", pointRows[1])
	}
	// Row 2: Formula-prefixed BrowseName and string Value must be neutralized; zero timestamp must be blank.
	if !strings.HasPrefix(pointRows[2][1], "'") {
		t.Fatalf("formula BrowseName not neutralized: %q", pointRows[2][1])
	}
	if pointRows[2][6] != "'=CMD|' /C calc'!A0" {
		t.Fatalf("formula string Value = %q", pointRows[2][6])
	}
	if pointRows[2][8] != "" {
		t.Fatalf("zero SourceTimestamp = %q, want blank", pointRows[2][8])
	}
	// Row 3: Negative numeric value must NOT be prefixed with apostrophe.
	if pointRows[3][6] != "-12.5" || pointRows[3][8] != validTime.Format(time.RFC3339Nano) {
		t.Fatalf("numeric CSV row = %#v", pointRows[3])
	}

	cmdResp := httptest.NewRecorder()
	handler.ServeHTTP(cmdResp, httptest.NewRequest(http.MethodGet, "/api/v1/commands/export", nil))
	if cmdResp.Code != http.StatusOK {
		t.Fatalf("commands export status=%d body=%q", cmdResp.Code, cmdResp.Body.String())
	}
	cmdBody := strings.TrimPrefix(cmdResp.Body.String(), "\uFEFF")
	cmdRows, err := csv.NewReader(strings.NewReader(cmdBody)).ReadAll()
	if err != nil {
		t.Fatalf("parse commands CSV: %v", err)
	}
	if len(cmdRows) != 2 {
		t.Fatalf("commands CSV rows = %d, want 2", len(cmdRows))
	}
	if cmdRows[1][8] != "'+SESSION" || cmdRows[1][10] != "'@SUM(1,2)" {
		t.Fatalf("command CSV formula cells not neutralized: session=%q error=%q", cmdRows[1][8], cmdRows[1][10])
	}
}

func TestSanitizeOperatorStripsC1ControlAndBiDiFormatChars(t *testing.T) {
	// Include C1 control U+0085 (NEL), U+009B (CSI), and BiDi RLO U+202E + LRI U+2066.
	raw := "Alice\u0085\u009b\u202e\u2066Admin\u200b"
	got := sanitizeOperator(raw)
	if got != "AliceAdmin" {
		t.Fatalf("sanitizeOperator(%q) = %q, want %q", raw, got, "AliceAdmin")
	}
}

func TestPointsJSONAndCSVHandleNonFiniteFloatsAndNewlineCSVInjection(t *testing.T) {
	service := &fakeService{
		points: []PointView{
			{
				GroupID: "line", SelectedSourceID: "source-a",
				Node:   domain.CatalogNode{Key: domain.NodeKey{Identifier: "P_NAN"}, BrowseName: "NaN64", Class: domain.NodeClassVariable, DataType: domain.DataTypeDouble},
				Sample: &domain.Sample{Type: domain.DataTypeDouble, Value: math.NaN(), StatusCode: domain.StatusGood, Epoch: 1},
			},
			{
				GroupID: "line", SelectedSourceID: "source-a",
				Node:   domain.CatalogNode{Key: domain.NodeKey{Identifier: "P_POSINF"}, BrowseName: "PosInf64", Class: domain.NodeClassVariable, DataType: domain.DataTypeDouble},
				Sample: &domain.Sample{Type: domain.DataTypeDouble, Value: math.Inf(1), StatusCode: domain.StatusGood, Epoch: 1},
			},
			{
				GroupID: "line", SelectedSourceID: "source-a",
				Node:   domain.CatalogNode{Key: domain.NodeKey{Identifier: "P_NEGINF"}, BrowseName: "NegInf32", Class: domain.NodeClassVariable, DataType: domain.DataTypeFloat},
				Sample: &domain.Sample{Type: domain.DataTypeFloat, Value: float32(math.Inf(-1)), StatusCode: domain.StatusGood, Epoch: 1},
			},
			{
				GroupID: "line", SelectedSourceID: "source-a",
				Node:   domain.CatalogNode{Key: domain.NodeKey{Identifier: "P_SLICE"}, BrowseName: "FloatSlice", Class: domain.NodeClassVariable, DataType: domain.DataTypeDouble, ValueRank: 1},
				Sample: &domain.Sample{Type: domain.DataTypeDouble, Value: []float64{1.5, math.NaN(), math.Inf(1), math.Inf(-1)}, StatusCode: domain.StatusGood, Epoch: 1},
			},
			{
				GroupID: "line", SelectedSourceID: "source-a",
				Node:   domain.CatalogNode{Key: domain.NodeKey{Identifier: "P_F32SLICE"}, BrowseName: "Float32Slice", Class: domain.NodeClassVariable, DataType: domain.DataTypeFloat, ValueRank: 1},
				Sample: &domain.Sample{Type: domain.DataTypeFloat, Value: []float32{2.5, float32(math.NaN())}, StatusCode: domain.StatusGood, Epoch: 1},
			},
			{
				GroupID: "line", SelectedSourceID: "source-a",
				Node:   domain.CatalogNode{Key: domain.NodeKey{Identifier: "P_ANYSLICE"}, BrowseName: "\u00A0=CMD('calc')", Class: domain.NodeClassVariable, DataType: domain.DataTypeDouble, ValueRank: 1},
				Sample: &domain.Sample{Type: domain.DataTypeDouble, Value: []any{float64(3.25), math.Inf(1)}, StatusCode: domain.StatusGood, Epoch: 1},
			},
			{
				GroupID: "line", SelectedSourceID: "source-a",
				Node:   domain.CatalogNode{Key: domain.NodeKey{Identifier: "P_NL"}, BrowseName: "NewlineFormula", Class: domain.NodeClassVariable, DataType: domain.DataTypeString},
				Sample: &domain.Sample{Type: domain.DataTypeString, Value: "\n=1+1", StatusCode: domain.StatusGood, Epoch: 1},
			},
		},
	}
	handler := New(service, Options{})

	// 1. GET /api/v1/points must succeed with valid JSON and sanitized non-finite tokens.
	jsonResp := httptest.NewRecorder()
	handler.ServeHTTP(jsonResp, httptest.NewRequest(http.MethodGet, "/api/v1/points", nil))
	if jsonResp.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/points status=%d body=%s", jsonResp.Code, jsonResp.Body.String())
	}
	var decoded struct {
		Items []struct {
			Node   struct{ Key struct{ Identifier string } } `json:"node"`
			Sample struct {
				Value any `json:"value"`
			} `json:"sample"`
		} `json:"items"`
	}
	if err := json.Unmarshal(jsonResp.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("GET /api/v1/points produced invalid JSON: %v\nbody=%s", err, jsonResp.Body.String())
	}
	if len(decoded.Items) != 7 {
		t.Fatalf("decoded items = %d, want 7", len(decoded.Items))
	}
	if decoded.Items[0].Sample.Value != "NaN" {
		t.Fatalf("P_NAN JSON value = %#v, want \"NaN\"", decoded.Items[0].Sample.Value)
	}
	if decoded.Items[1].Sample.Value != "Infinity" {
		t.Fatalf("P_POSINF JSON value = %#v, want \"Infinity\"", decoded.Items[1].Sample.Value)
	}
	if decoded.Items[2].Sample.Value != "-Infinity" {
		t.Fatalf("P_NEGINF JSON value = %#v, want \"-Infinity\"", decoded.Items[2].Sample.Value)
	}
	sliceVal, ok := decoded.Items[3].Sample.Value.([]any)
	if !ok || len(sliceVal) != 4 || sliceVal[0] != 1.5 || sliceVal[1] != "NaN" || sliceVal[2] != "Infinity" || sliceVal[3] != "-Infinity" {
		t.Fatalf("P_SLICE JSON value = %#v", decoded.Items[3].Sample.Value)
	}
	f32SliceVal, ok := decoded.Items[4].Sample.Value.([]any)
	if !ok || len(f32SliceVal) != 2 || f32SliceVal[0] != 2.5 || f32SliceVal[1] != "NaN" {
		t.Fatalf("P_F32SLICE JSON value = %#v", decoded.Items[4].Sample.Value)
	}
	anySliceVal, ok := decoded.Items[5].Sample.Value.([]any)
	if !ok || len(anySliceVal) != 2 || anySliceVal[0] != 3.25 || anySliceVal[1] != "Infinity" {
		t.Fatalf("P_ANYSLICE JSON value = %#v", decoded.Items[5].Sample.Value)
	}

	// 2. GET /api/v1/points/export CSV must format NaN/±Inf cleanly and neutralize "\n=1+1" & "\u00A0=CMD(...)".
	csvResp := httptest.NewRecorder()
	handler.ServeHTTP(csvResp, httptest.NewRequest(http.MethodGet, "/api/v1/points/export", nil))
	if csvResp.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/points/export status=%d body=%s", csvResp.Code, csvResp.Body.String())
	}
	csvBody := strings.TrimPrefix(csvResp.Body.String(), "\uFEFF")
	rows, err := csv.NewReader(strings.NewReader(csvBody)).ReadAll()
	if err != nil {
		t.Fatalf("parse exported CSV: %v", err)
	}
	if len(rows) != 8 {
		t.Fatalf("CSV rows = %d, want 8", len(rows))
	}
	if rows[1][6] != "NaN" {
		t.Fatalf("CSV P_NAN = %q, want \"NaN\"", rows[1][6])
	}
	if rows[2][6] != "+Inf" {
		t.Fatalf("CSV P_POSINF = %q, want \"+Inf\"", rows[2][6])
	}
	if rows[3][6] != "-Inf" {
		t.Fatalf("CSV P_NEGINF = %q, want \"-Inf\"", rows[3][6])
	}
	if rows[4][6] != `[1.5,"NaN","Infinity","-Infinity"]` {
		t.Fatalf("CSV P_SLICE = %q", rows[4][6])
	}
	if rows[5][6] != `[2.5,"NaN"]` {
		t.Fatalf("CSV P_F32SLICE = %q", rows[5][6])
	}
	if rows[6][1] != "'\u00A0=CMD('calc')" {
		t.Fatalf("CSV unicode-space formula BrowseName = %q", rows[6][1])
	}
	if rows[7][6] != "'\n=1+1" {
		t.Fatalf("CSV newline formula Value = %q, want \"'\\n=1+1\"", rows[7][6])
	}
}

func TestWriteJSONReturns500ErrorOnMarshalFailureInsteadOfTruncated200(t *testing.T) {
	resp := httptest.NewRecorder()
	resp.Header().Set("ETag", `"9"`)
	resp.Header().Set("Content-Disposition", `attachment; filename="cfg.json"`)
	writeJSON(resp, http.StatusOK, map[string]any{"bad": math.NaN()})
	if resp.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", resp.Code, resp.Body.String())
	}
	if resp.Header().Get("ETag") != "" || resp.Header().Get("Content-Disposition") != "" {
		t.Fatalf("stale headers retained on 500: etag=%q disposition=%q", resp.Header().Get("ETag"), resp.Header().Get("Content-Disposition"))
	}
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("500 response is not valid JSON: %v; body=%s", err, resp.Body.String())
	}
	if payload.Error.Code != "internal_error" {
		t.Fatalf("error code = %q, want internal_error", payload.Error.Code)
	}
}

func TestExportPointsCSVUsesEffectiveTimestampFallbackAndCommandCSVEnrichment(t *testing.T) {
	serverTime := time.Date(2026, 12, 16, 11, 22, 33, 0, time.UTC)
	receivedTime := time.Date(2026, 12, 16, 11, 22, 44, 0, time.UTC)
	service := &fakeService{
		points: []PointView{
			{
				GroupID: "line", SelectedSourceID: "rcd-01",
				Node: domain.CatalogNode{Key: domain.NodeKey{Identifier: "P_SERVER_TS"}, BrowseName: "P_SERVER_TS", Class: domain.NodeClassVariable, DataType: domain.DataTypeDouble},
				Sample: &domain.Sample{
					Value:           42.0,
					StatusCode:      domain.StatusGood,
					ServerTimestamp: serverTime,
					ReceivedAt:      receivedTime,
				},
			},
			{
				GroupID: "line", SelectedSourceID: "rcd-01",
				Node: domain.CatalogNode{Key: domain.NodeKey{Identifier: "P_RECV_TS"}, BrowseName: "P_RECV_TS", Class: domain.NodeClassVariable, DataType: domain.DataTypeDouble},
				Sample: &domain.Sample{
					Value:      7.0,
					StatusCode: domain.StatusGood,
					ReceivedAt: receivedTime,
				},
			},
		},
		commands: []domain.PendingCommand{
			{
				ID:             "cmd-9",
				StartedAt:      serverTime,
				Kind:           "Call",
				State:          domain.CommandReceived,
				GroupID:        "line",
				SourceID:       "rcd-01",
				Port:           "COM1",
				SessionID:      "sess-1",
				StatusCode:     domain.StatusGood,
				ClientName:     "=HMI-A",
				PayloadPreview: "+0103AABB",
				Response:       "-ERR_CODE",
			},
		},
	}
	handler := New(service, Options{})

	pointsResp := httptest.NewRecorder()
	handler.ServeHTTP(pointsResp, httptest.NewRequest(http.MethodGet, "/api/v1/points/export", nil))
	if pointsResp.Code != http.StatusOK {
		t.Fatalf("points export status=%d body=%s", pointsResp.Code, pointsResp.Body.String())
	}
	pointRows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(pointsResp.Body.String(), "\uFEFF"))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(pointRows) != 3 {
		t.Fatalf("pointRows = %#v", pointRows)
	}
	if pointRows[1][8] != serverTime.Format(time.RFC3339Nano) {
		t.Fatalf("server timestamp fallback = %q, want %q", pointRows[1][8], serverTime.Format(time.RFC3339Nano))
	}
	if pointRows[2][8] != receivedTime.Format(time.RFC3339Nano) {
		t.Fatalf("received_at fallback = %q, want %q", pointRows[2][8], receivedTime.Format(time.RFC3339Nano))
	}

	cmdResp := httptest.NewRecorder()
	handler.ServeHTTP(cmdResp, httptest.NewRequest(http.MethodGet, "/api/v1/commands/export", nil))
	if cmdResp.Code != http.StatusOK {
		t.Fatalf("commands export status=%d body=%s", cmdResp.Code, cmdResp.Body.String())
	}
	cmdRows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(cmdResp.Body.String(), "\uFEFF"))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(cmdRows) != 2 || len(cmdRows[0]) != 14 {
		t.Fatalf("cmdRows = %#v", cmdRows)
	}
	if cmdRows[0][11] != "ClientName" || cmdRows[0][12] != "PayloadPreview" || cmdRows[0][13] != "Response" {
		t.Fatalf("command CSV header = %#v", cmdRows[0])
	}
	if cmdRows[1][11] != "'=HMI-A" || cmdRows[1][12] != "'+0103AABB" || cmdRows[1][13] != "'-ERR_CODE" {
		t.Fatalf("sanitized enriched command CSV cells = %#v", cmdRows[1][11:14])
	}
}

func TestEventsStreamsNamedHeartbeatEvent(t *testing.T) {
	fixedNow := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	lastData := time.Date(2026, 12, 16, 14, 59, 55, 0, time.UTC)
	service := &fakeService{broker: NewBroker(), lastLowerDataAt: lastData}
	server := httptest.NewServer(New(service, Options{
		Now:               func() time.Time { return fixedNow },
		HeartbeatInterval: 20 * time.Millisecond,
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	scanner := bufio.NewScanner(response.Body)
	var eventLine, dataLine string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event:") {
			eventLine = line
		}
		if strings.HasPrefix(line, "data:") {
			dataLine = line
			break
		}
	}
	if eventLine != "event: heartbeat" {
		t.Fatalf("event line = %q, want %q", eventLine, "event: heartbeat")
	}
	var payload struct {
		ServerTime      string `json:"server_time"`
		LastLowerDataAt string `json:"last_lower_data_at"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(dataLine, "data:"))), &payload); err != nil {
		t.Fatalf("parse heartbeat data %q: %v", dataLine, err)
	}
	if payload.ServerTime != fixedNow.Format(time.RFC3339) || payload.LastLowerDataAt != lastData.Format(time.RFC3339) {
		t.Fatalf("heartbeat payload = %#v", payload)
	}
}

func TestNewWorkflowRoutesValidateAndEnforceCSRF(t *testing.T) {
	service := &fakeService{acknowledgeAllRes: AcknowledgeAllAlarmsResult{AcknowledgedCount: 3}}
	handler := New(service, Options{})

	// 1. PUT /api/v1/groups/{id}/switch with no targets -> 400 invalid_request.
	noTarget := httptest.NewRequest(http.MethodPut, "/api/v1/groups/line/switch", strings.NewReader(`{"source_id":"s2","update_default":false,"apply_all_sessions":false,"session_ids":[]}`))
	noTarget.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, noTarget)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), `"invalid_request"`) {
		t.Fatalf("no-target switch status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 2. PUT /api/v1/groups/{id}/switch works with optional If-Match and sets ETag.
	validSwitch := httptest.NewRequest(http.MethodPut, "/api/v1/groups/line/switch", strings.NewReader(`{"source_id":"s2","update_default":true,"apply_all_sessions":true}`))
	validSwitch.Header.Set("Content-Type", "application/json")
	validSwitch.Header.Set("If-Match", `"4"`)
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, validSwitch)
	if resp.Code != http.StatusOK || service.switchGroupID != "line" || service.switchRevision != 4 || resp.Header().Get("ETag") != `"5"` {
		t.Fatalf("valid switch status=%d etag=%q group=%q rev=%d body=%s", resp.Code, resp.Header().Get("ETag"), service.switchGroupID, service.switchRevision, resp.Body.String())
	}

	// 3. POST /api/v1/sources/probe routes cleanly and rejects cross-origin writes.
	crossOrigin := httptest.NewRequest(http.MethodPost, "/api/v1/sources/probe", strings.NewReader(`{"endpoint":"opc.tcp://10.0.0.1:4840"}`))
	crossOrigin.Host = "manager.local:8080"
	crossOrigin.Header.Set("Origin", "http://evil.invalid")
	crossOrigin.Header.Set("Content-Type", "application/json")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, crossOrigin)
	if resp.Code != http.StatusForbidden {
		t.Fatalf("cross-origin draft probe status=%d, want 403", resp.Code)
	}

	probeReq := httptest.NewRequest(http.MethodPost, "/api/v1/sources/probe", strings.NewReader(`{"endpoint":"opc.tcp://10.0.0.1:4840","security_policy":"None","security_mode":"None"}`))
	probeReq.Header.Set("Content-Type", "application/json")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, probeReq)
	if resp.Code != http.StatusOK || service.probeDraftReq.Endpoint != "opc.tcp://10.0.0.1:4840" {
		t.Fatalf("draft probe status=%d req=%#v body=%s", resp.Code, service.probeDraftReq, resp.Body.String())
	}

	// 4. POST /api/v1/alarms/acknowledge-all succeeds without requiring a body.
	ackAllReq := httptest.NewRequest(http.MethodPost, "/api/v1/alarms/acknowledge-all", nil)
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, ackAllReq)
	if resp.Code != http.StatusOK || !service.acknowledgeAllCall || !strings.Contains(resp.Body.String(), `"acknowledged_count":3`) {
		t.Fatalf("acknowledge-all status=%d called=%v body=%s", resp.Code, service.acknowledgeAllCall, resp.Body.String())
	}

	// 5. PUT /api/v1/groups/{id}/switch enforces If-Match when update_default=true.
	missingIfMatch := httptest.NewRequest(http.MethodPut, "/api/v1/groups/line/switch", strings.NewReader(`{"source_id":"s2","update_default":true,"apply_all_sessions":false}`))
	missingIfMatch.Header.Set("Content-Type", "application/json")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, missingIfMatch)
	if resp.Code != http.StatusPreconditionRequired || !strings.Contains(resp.Body.String(), `"revision_required"`) {
		t.Fatalf("switch update_default without If-Match status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 6. PUT /api/v1/groups/{id}/switch returns 400 on invalid If-Match.
	for _, badRev := range []string{`"abc"`, `"0"`} {
		badIfMatch := httptest.NewRequest(http.MethodPut, "/api/v1/groups/line/switch", strings.NewReader(`{"source_id":"s2","update_default":true,"apply_all_sessions":true}`))
		badIfMatch.Header.Set("Content-Type", "application/json")
		badIfMatch.Header.Set("If-Match", badRev)
		resp = httptest.NewRecorder()
		handler.ServeHTTP(resp, badIfMatch)
		if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), `"invalid_revision"`) {
			t.Fatalf("switch with invalid If-Match=%s status=%d body=%s", badRev, resp.Code, resp.Body.String())
		}
	}

	// 7. PUT /api/v1/groups/{id}/switch allows update_default=false without If-Match.
	service.switchRevision = 99
	sessionsOnly := httptest.NewRequest(http.MethodPut, "/api/v1/groups/line/switch", strings.NewReader(`{"source_id":"s2","update_default":false,"apply_all_sessions":true}`))
	sessionsOnly.Header.Set("Content-Type", "application/json")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, sessionsOnly)
	if resp.Code != http.StatusOK || service.switchRevision != 0 {
		t.Fatalf("sessions-only switch without If-Match status=%d rev=%d body=%s", resp.Code, service.switchRevision, resp.Body.String())
	}

	// 8. POST /api/v1/alarms/acknowledge-all rejects cross-origin writes (CSRF).
	service.acknowledgeAllCall = false
	csrfAck := httptest.NewRequest(http.MethodPost, "/api/v1/alarms/acknowledge-all", nil)
	csrfAck.Host = "manager.local:8080"
	csrfAck.Header.Set("Origin", "http://evil.invalid")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, csrfAck)
	if resp.Code != http.StatusForbidden || service.acknowledgeAllCall {
		t.Fatalf("cross-origin acknowledge-all status=%d called=%v body=%s", resp.Code, service.acknowledgeAllCall, resp.Body.String())
	}
	secFetchAck := httptest.NewRequest(http.MethodPost, "/api/v1/alarms/acknowledge-all", nil)
	secFetchAck.Header.Set("Sec-Fetch-Site", "cross-site")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, secFetchAck)
	if resp.Code != http.StatusForbidden || service.acknowledgeAllCall {
		t.Fatalf("cross-site acknowledge-all status=%d called=%v body=%s", resp.Code, service.acknowledgeAllCall, resp.Body.String())
	}

	// 9. domain.ErrTooManyRequests maps to 429 too_many_requests.
	service.probeDraftErr = domain.ErrTooManyRequests
	rateLimited := httptest.NewRequest(http.MethodPost, "/api/v1/sources/probe", strings.NewReader(`{"endpoint":"opc.tcp://10.0.0.1:4840"}`))
	rateLimited.Header.Set("Content-Type", "application/json")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, rateLimited)
	if resp.Code != http.StatusTooManyRequests || !strings.Contains(resp.Body.String(), `"too_many_requests"`) {
		t.Fatalf("rate-limited probe status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestRequireRevisionAcceptsWeakETagsAndDecodeJSONReturns413OnMaxBytes(t *testing.T) {
	service := &fakeService{}
	handler := New(service, Options{})

	// Weak ETags (e.g. from reverse proxies or legacy scripts) remain accepted.
	weakReq := httptest.NewRequest(http.MethodPut, "/api/v1/sessions/client/groups/g/selection", strings.NewReader(`{"source_id":"b"}`))
	weakReq.Header.Set("Content-Type", "application/json")
	weakReq.Header.Set("If-Match", `W/"5"`)
	weakResp := httptest.NewRecorder()
	handler.ServeHTTP(weakResp, weakReq)
	if weakResp.Code != http.StatusOK || !service.selectionCalled || service.selectionArgs.revision != 5 {
		t.Fatalf("If-Match=W/\"5\" status=%d called=%v rev=%d body=%s, want 200 rev=5", weakResp.Code, service.selectionCalled, service.selectionArgs.revision, weakResp.Body.String())
	}
	service.selectionCalled = false

	for _, badIfMatch := range []string{`""5""`, `"05"`, `W/"05"`, `W/"0"`, `"1","2"`, `*`, `"0"`, `"+5"`} {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/sessions/client/groups/g/selection", strings.NewReader(`{"source_id":"b"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", badIfMatch)
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != http.StatusBadRequest || service.selectionCalled {
			t.Fatalf("If-Match=%s status=%d called=%v body=%s, want 400", badIfMatch, resp.Code, service.selectionCalled, resp.Body.String())
		}
	}

	oversized := `{"id":"g1","name":"` + strings.Repeat("a", (1<<20)+128) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/groups", strings.NewReader(oversized))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusRequestEntityTooLarge || !strings.Contains(resp.Body.String(), `"too_large"`) {
		t.Fatalf("oversized JSON status=%d body=%s, want 413 too_large", resp.Code, resp.Body.String())
	}
}
