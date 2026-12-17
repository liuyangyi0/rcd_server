package app

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rcd_manager/internal/api"
	"rcd_manager/internal/domain"
	"rcd_manager/internal/opc"
	"rcd_manager/internal/store"
)

func TestSwitchGroupAtomicDefaultAndSessionsAndAudit(t *testing.T) {
	ctx := context.Background()
	runtime := seededRuntime(t)
	runtime.options.LowerFactory = func(_ opc.LowerConfig, _ opc.LowerSink) (opc.LowerClient, error) {
		return &contextLowerClient{}, nil
	}
	if err := runtime.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	if err := runtime.openSession("s1"); err != nil {
		t.Fatal(err)
	}
	if err := runtime.openSession("s2"); err != nil {
		t.Fatal(err)
	}
	var sessionViewCalls atomic.Int32
	runtime.SetSessionViewHandler(func() map[string]api.SessionView {
		sessionViewCalls.Add(1)
		return map[string]api.SessionView{
			"s1": {ClientName: "HMI-West"},
			"s2": {ClientName: "HMI-East"},
		}
	})
	refreshedCh := make(chan string, 16)
	runtime.SetRefreshHandler(func(sessionID, groupID string) {
		refreshedCh <- sessionID + "/" + groupID
	})
	sub, err := runtime.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	handler := api.New(runtime, api.Options{})
	doSwitch := func(ifMatch, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/groups/line/switch", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-RCD-Operator", "OperatorOne")
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp
	}

	// 1. Revision conflict check when If-Match is stale -> 409 revision_conflict.
	resp := doSwitch(`"999"`, `{"source_id":"source-b","update_default":true,"apply_all_sessions":true}`)
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), `"revision_conflict"`) {
		t.Fatalf("stale revision switch status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 2. Missing target session with update_default=true -> 404 without mutating default!
	resp = doSwitch(`"2"`, `{"source_id":"source-b","update_default":true,"apply_all_sessions":false,"session_ids":["nonexistent"]}`)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("missing session switch status=%d body=%s", resp.Code, resp.Body.String())
	}
	grpBefore, _ := runtime.GetGroup(ctx, "line")
	if grpBefore.DefaultSourceID != "source-a" {
		t.Fatalf("failed switch mutated group default: %#v", grpBefore)
	}

	// 3. Atomic switch of default + all active sessions with matching If-Match.
	resp = doSwitch(`"2"`, `{"source_id":"source-b","update_default":true,"apply_all_sessions":true,"session_ids":[]}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("atomic switch status=%d body=%s", resp.Code, resp.Body.String())
	}
	var switchRes api.GroupSwitchResult
	if err := json.Unmarshal(resp.Body.Bytes(), &switchRes); err != nil {
		t.Fatal(err)
	}
	if !switchRes.UpdatedDefault || switchRes.SwitchedSessions != 2 || len(switchRes.SessionIDs) != 2 || switchRes.Group.DefaultSourceID != "source-b" {
		t.Fatalf("switch result = %#v", switchRes)
	}
	for _, sid := range []string{"s1", "s2"} {
		sess, err := runtime.routes.Session(sid)
		if err != nil || sess.Routes["line"].SourceID != "source-b" {
			t.Fatalf("session %s route = %#v err=%v", sid, sess, err)
		}
	}
	// Assert sessionRefreshWorker actually dispatched refreshes for both s1 and s2.
	refreshed := make([]string, 0, 2)
	for range 2 {
		select {
		case item := <-refreshedCh:
			refreshed = append(refreshed, item)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for session refreshes; got %v", refreshed)
		}
	}
	sort.Strings(refreshed)
	if refreshed[0] != "s1/line" || refreshed[1] != "s2/line" {
		t.Fatalf("refreshed = %v, want [s1/line s2/line]", refreshed)
	}
	// Verify selectionCount incremented by 3 (1 default + 2 sessions), matching loadSelectionMetrics.
	if ov, err := runtime.Overview(ctx); err != nil || ov.RecentSelectionCount != 3 {
		t.Fatalf("RecentSelectionCount = %d err=%v, want 3", ov.RecentSelectionCount, err)
	}

	// Verify management audit records carry previous_source_id, session_client_name, and operator actor.
	auditPage, err := runtime.ListManagementAudit(ctx, api.PageRequest{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var sawDefaultAudit, sawS1Audit, sawS2Audit bool
	for _, entry := range auditPage.Items {
		switch {
		case entry.Kind == "group.default_source" && entry.Target == "line":
			sawDefaultAudit = entry.Details["previous_source_id"] == "source-a" && entry.Details["source_id"] == "source-b" && entry.Details["actor"] == "OperatorOne@192.0.2.1"
		case entry.Kind == "session.selection" && entry.Target == "s1/line":
			sawS1Audit = entry.Details["previous_source_id"] == "source-a" && entry.Details["source_id"] == "source-b" && entry.Details["session_client_name"] == "HMI-West"
		case entry.Kind == "session.selection" && entry.Target == "s2/line":
			sawS2Audit = entry.Details["previous_source_id"] == "source-a" && entry.Details["source_id"] == "source-b" && entry.Details["session_client_name"] == "HMI-East"
		}
	}
	if !sawDefaultAudit || !sawS1Audit || !sawS2Audit {
		t.Fatalf("audit entries missing previous_source_id/session_client_name/actor: default=%v s1=%v s2=%v items=%#v", sawDefaultAudit, sawS1Audit, sawS2Audit, auditPage.Items)
	}

	// Verify SSE events were published.
	seenEvents := map[string]bool{}
	for draining := true; draining; {
		select {
		case ev := <-sub.Events:
			seenEvents[ev.Type] = true
		default:
			draining = false
		}
	}
	if !seenEvents["group.changed"] || !seenEvents["selection.changed"] || !seenEvents["management.audit"] {
		t.Fatalf("missing SSE events: %#v", seenEvents)
	}

	// 4. Targeted subset switch (only s1 back to source-a, default unchanged) with duplicate/whitespace IDs.
	resp = doSwitch("", `{"source_id":"source-a","update_default":false,"apply_all_sessions":false,"session_ids":[" s1 ","s1","  "]}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("targeted switch status=%d body=%s", resp.Code, resp.Body.String())
	}
	var dupRes api.GroupSwitchResult
	if err := json.Unmarshal(resp.Body.Bytes(), &dupRes); err != nil {
		t.Fatal(err)
	}
	if dupRes.SwitchedSessions != 1 || len(dupRes.SessionIDs) != 1 || dupRes.SessionIDs[0] != "s1" {
		t.Fatalf("deduplicated switch result = %#v", dupRes)
	}
	if s1, _ := runtime.routes.Session("s1"); s1.Routes["line"].SourceID != "source-a" {
		t.Fatalf("s1 not switched back: %#v", s1)
	}
	if s2, _ := runtime.routes.Session("s2"); s2.Routes["line"].SourceID != "source-b" {
		t.Fatalf("s2 unexpectedly changed: %#v", s2)
	}
	if grp, _ := runtime.GetGroup(ctx, "line"); grp.DefaultSourceID != "source-b" {
		t.Fatalf("default unexpectedly changed: %#v", grp)
	}

	// 5. Default-only switch does NOT fetch sessionViews.
	callsBefore := sessionViewCalls.Load()
	resp = doSwitch(`"3"`, `{"source_id":"","update_default":true,"apply_all_sessions":false,"session_ids":[]}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("clear default switch status=%d body=%s", resp.Code, resp.Body.String())
	}
	if sessionViewCalls.Load() != callsBefore {
		t.Fatalf("default-only switch called sessionViews (%d -> %d)", callsBefore, sessionViewCalls.Load())
	}
	if grp, _ := runtime.GetGroup(ctx, "line"); grp.DefaultSourceID != "" {
		t.Fatalf("default was not cleared: %#v", grp)
	}

	// 6. source_id="" with apply_all_sessions=true -> 422.
	resp = doSwitch("", `{"source_id":"","update_default":false,"apply_all_sessions":true}`)
	if resp.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty source_id apply_all status=%d body=%s, want 422", resp.Code, resp.Body.String())
	}

	// 7. Mixed valid+invalid session_ids with update_default=true leaves SQLite, memory default, and valid session unchanged.
	resp = doSwitch(`"4"`, `{"source_id":"source-b","update_default":true,"apply_all_sessions":false,"session_ids":["s1","missing"]}`)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("mixed session_ids switch status=%d body=%s, want 404", resp.Code, resp.Body.String())
	}
	if grp, _ := runtime.GetGroup(ctx, "line"); grp.DefaultSourceID != "" || grp.Revision != 4 {
		t.Fatalf("memory group mutated on mixed session_ids failure: %#v", grp)
	}
	if dbGroups, err := runtime.repo.ListGroups(ctx); err != nil || dbGroups[0].DefaultSourceID != "" || dbGroups[0].Revision != 4 {
		t.Fatalf("sqlite group mutated on mixed session_ids failure: %#v err=%v", dbGroups, err)
	}
	if s1, _ := runtime.routes.Session("s1"); s1.Routes["line"].SourceID != "source-a" {
		t.Fatalf("valid session s1 mutated on mixed session_ids failure: %#v", s1)
	}

	// 8. Pending command rejects switch with 409 pending_command.
	if _, err := runtime.routes.BeginCommand("s1", "line", "COM1", "Write"); err != nil {
		t.Fatal(err)
	}
	resp = doSwitch(`"4"`, `{"source_id":"source-b","update_default":true,"apply_all_sessions":true}`)
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), `"pending_command"`) {
		t.Fatalf("pending command switch status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 9. Concurrent CloseSession vs SwitchGroup atomicity.
	t.Run("concurrent_close_session_atomicity", func(t *testing.T) {
		r2 := seededRuntime(t)
		rev := uint64(2)
		currentDefault := "source-a"
		for i := range 30 {
			sid := fmt.Sprintf("race-s-%d", i)
			if err := r2.openSession(sid); err != nil {
				t.Fatal(err)
			}
			nextDefault := "source-b"
			if currentDefault == "source-b" {
				nextDefault = "source-a"
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			var switchOut api.GroupSwitchResult
			var switchErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				switchOut, switchErr = r2.SwitchGroup(ctx, "line", rev, api.GroupSwitchRequest{
					SourceID: nextDefault, UpdateDefault: true, SessionIDs: []string{sid},
				})
			}()
			go func() {
				defer wg.Done()
				<-start
				r2.closeSession(sid)
			}()
			close(start)
			wg.Wait()

			memGrp, _ := r2.GetGroup(ctx, "line")
			dbGroups, err := r2.repo.ListGroups(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if switchErr != nil {
				if !errors.Is(switchErr, domain.ErrSessionClosed) {
					t.Fatalf("iter %d unexpected error: %v", i, switchErr)
				}
				if memGrp.DefaultSourceID != currentDefault || dbGroups[0].DefaultSourceID != currentDefault {
					t.Fatalf("iter %d failed switch mutated default: mem=%q db=%q want=%q", i, memGrp.DefaultSourceID, dbGroups[0].DefaultSourceID, currentDefault)
				}
			} else {
				if !switchOut.UpdatedDefault || switchOut.SwitchedSessions != 1 || memGrp.DefaultSourceID != nextDefault || dbGroups[0].DefaultSourceID != nextDefault {
					t.Fatalf("iter %d succeeded switch inconsistent: out=%#v mem=%q db=%q", i, switchOut, memGrp.DefaultSourceID, dbGroups[0].DefaultSourceID)
				}
				currentDefault = nextDefault
				rev = memGrp.Revision
			}
		}
	})
}

func TestAcknowledgeAllAlarmsEndpoint(t *testing.T) {
	ctx := context.Background()
	runtime := seededRuntime(t)

	// Open two alarms and resolve a third.
	if _, _, err := runtime.repo.ReconcileAlarm(ctx, "source-a", "source.connection", domain.AlarmSeverityCritical, "down", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runtime.repo.ReconcileAlarm(ctx, "source-b", "source.point_quality", domain.AlarmSeverityWarning, "bad points", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runtime.repo.ReconcileAlarm(ctx, "source-b", "source.data_stale", domain.AlarmSeverityWarning, "stale", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runtime.repo.ReconcileAlarm(ctx, "source-b", "source.data_stale", domain.AlarmSeverityWarning, "", false); err != nil {
		t.Fatal(err)
	}

	sub, err := runtime.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	handler := api.New(runtime, api.Options{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/alarms/acknowledge-all", nil)
	req.Header.Set("X-RCD-Operator", "ShiftLead")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("acknowledge-all status=%d body=%s", resp.Code, resp.Body.String())
	}
	var result api.AcknowledgeAllAlarmsResult
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.AcknowledgedCount != 2 {
		t.Fatalf("acknowledged_count = %d, want 2", result.AcknowledgedCount)
	}

	overview, err := runtime.Overview(ctx)
	if err != nil || overview.OpenAlarms != 2 || overview.UnacknowledgedAlarms != 0 {
		t.Fatalf("overview after acknowledge-all = %#v err=%v", overview, err)
	}

	seenEvents := map[string]bool{}
	for draining := true; draining; {
		select {
		case ev := <-sub.Events:
			seenEvents[ev.Type] = true
		default:
			draining = false
		}
	}
	if !seenEvents["alarm.changed"] || !seenEvents["management.audit"] {
		t.Fatalf("expected alarm.changed and management.audit SSE events, got %#v", seenEvents)
	}

	// Second call returns acknowledged_count: 0.
	resp2 := httptest.NewRecorder()
	handler.ServeHTTP(resp2, httptest.NewRequest(http.MethodPost, "/api/v1/alarms/acknowledge-all", nil))
	if resp2.Code != http.StatusOK || !strings.Contains(resp2.Body.String(), `"acknowledged_count":0`) {
		t.Fatalf("second acknowledge-all status=%d body=%s", resp2.Code, resp2.Body.String())
	}
}

func TestListPointsAndExportWritableFilterAcrossPages(t *testing.T) {
	ctx := context.Background()
	repo, err := store.Open(ctx, ":memory:", store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if _, err := repo.CreateGroup(ctx, domain.Group{ID: "line", Name: "Line"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateSource(ctx, domain.Source{
		ID: "source-a", GroupID: "line", Name: "A", Endpoint: "opc.tcp://127.0.0.1:4841",
		SecurityPolicy: "None", SecurityMode: "None", Enabled: true, CatalogState: domain.CatalogReady,
	}, ""); err != nil {
		t.Fatal(err)
	}
	nodes := make([]domain.CatalogNode, 0, 1120)
	for i := range 1100 {
		nodes = append(nodes, testNode(fmt.Sprintf("RO_%04d", i)))
	}
	for i := range 15 {
		nodes = append(nodes, testStringNode(fmt.Sprintf("WR_%02d_Send", i)))
	}
	for i := range 5 {
		nodes = append(nodes, testMethodNode(fmt.Sprintf("METH_%02d_SendCommand", i)))
	}
	if err := repo.ReplaceSourceCatalog(ctx, domain.SourceCatalog{
		SourceID: "source-a", GroupID: "line", State: domain.CatalogReady,
		DiscoveredAt: time.Now().UTC(), Nodes: nodes,
	}); err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(ctx, repo, RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	allPage, err := rt.ListPoints(ctx, api.PageRequest{Limit: 10, Offset: 0})
	if err != nil || allPage.Total != 1120 {
		t.Fatalf("all points total = %d err=%v, want 1120", allPage.Total, err)
	}

	// Verify pagination across kind=WRITABLE (15 writable vars + 5 methods = 20).
	seen := make([]string, 0, 20)
	for offset := 0; offset < 20; offset += 7 {
		page, err := rt.ListPoints(ctx, api.PageRequest{Kind: " WRITABLE ", Limit: 7, Offset: offset})
		if err != nil || page.Total != 20 {
			t.Fatalf("offset=%d total=%d err=%v, want 20", offset, page.Total, err)
		}
		for _, item := range page.Items {
			if !item.Node.Writable && item.Node.Class != domain.NodeClassMethod {
				t.Fatalf("readonly variable leaked into writable filter: %#v", item.Node)
			}
			seen = append(seen, item.Node.Key.Identifier)
		}
	}
	if len(seen) != 20 {
		t.Fatalf("paginated writable count = %d, want 20", len(seen))
	}

	// Verify GET /api/v1/points/export?kind=writable exports header + exact 20 rows.
	handler := api.New(rt, api.Options{})
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/points/export?kind=writable", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("export status=%d body=%s", resp.Code, resp.Body.String())
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(resp.Body.String(), "\uFEFF"))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 21 {
		t.Fatalf("exported CSV rows = %d, want 21 (header + 20 writable/method)", len(rows))
	}
}
