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

func TestOperationalAlarmPointQualityOpensAndAutoResolves(t *testing.T) {
	ctx := context.Background()
	runtime := seededRuntime(t)
	runtime.pointQualityGrace = 0

	// Connecting without samples yet must NOT false-alarm PointQualityDegraded.
	runtime.OnLowerStatus(connectedStatus("source-a", 1))
	runtime.retryDirtyStatuses(ctx)
	page, err := runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 0 {
		t.Fatalf("unexpected alarm right after connect: page=%#v err=%v", page, err)
	}

	// Bad sample on an online source must open source.point_quality (Warning).
	runtime.OnSample("source-a", testKey("KKS001"), domain.Sample{
		Type: domain.DataTypeDouble, Value: 0.0, StatusCode: domain.StatusBadNoCommunication, Epoch: 1,
	})
	runtime.retryDirtyStatuses(ctx)
	page, err = runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 1 || page.Items[0].Kind != "source.point_quality" || page.Items[0].Severity != domain.AlarmSeverityWarning {
		t.Fatalf("expected source.point_quality warning alarm, got %#v err=%v", page, err)
	}
	if page.Items[0].Message != "采集源存在非正常质量点位，请检查点位质量" {
		t.Fatalf("point_quality message = %q", page.Items[0].Message)
	}
	firstRevision := page.Items[0].Revision

	// Additional bad samples and maintenance ticks must NOT spam occurrences/revision.
	runtime.OnSample("source-a", testKey("COM1_Send"), domain.Sample{
		Type: domain.DataTypeString, Value: "0", StatusCode: domain.StatusBadNoCommunication, Epoch: 1,
	})
	runtime.checkOperationalAlarms(runtime.now())
	runtime.retryDirtyStatuses(ctx)
	page, err = runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 1 || page.Items[0].Revision != firstRevision {
		t.Fatalf("point_quality alarm spammed revision: got rev=%d want=%d page=%#v", page.Items[0].Revision, firstRevision, page)
	}

	// Recovering all bad points back to Good must auto-resolve source.point_quality.
	runtime.OnSample("source-a", testKey("KKS001"), domain.Sample{
		Type: domain.DataTypeDouble, Value: 12.5, StatusCode: domain.StatusGood, Epoch: 1,
	})
	runtime.OnSample("source-a", testKey("COM1_Send"), domain.Sample{
		Type: domain.DataTypeString, Value: "0", StatusCode: domain.StatusGood, Epoch: 1,
	})
	runtime.retryDirtyStatuses(ctx)
	page, err = runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 0 {
		t.Fatalf("point_quality did not auto-resolve on recovery: %#v err=%v", page, err)
	}

	// Re-open with a bad sample, then disconnect: point_quality must auto-resolve so
	// disconnecting doesn't double-alarm both disconnected AND bad points.
	runtime.OnSample("source-a", testKey("KKS001"), domain.Sample{
		Type: domain.DataTypeDouble, Value: 0.0, StatusCode: domain.StatusBadNoCommunication, Epoch: 1,
	})
	runtime.retryDirtyStatuses(ctx)
	runtime.OnLowerStatus(opc.LowerStatus{
		SourceID: "source-a", Connection: opc.ConnectionDisconnected, Session: opc.SessionInactive,
		Subscription: opc.SubscriptionInactive, Catalog: domain.CatalogReady, Epoch: 1,
		LastError: "tcp reset", UpdatedAt: runtime.now(),
	})
	runtime.retryDirtyStatuses(ctx)
	page, err = runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 1 || page.Items[0].Kind != "source.connection" {
		t.Fatalf("disconnect should leave only source.connection open, got %#v err=%v", page, err)
	}
}

func TestOperationalAlarmDataStaleOpensAndAutoResolves(t *testing.T) {
	ctx := context.Background()
	runtime := seededRuntime(t)
	runtime.options.DataStaleThreshold = 10 * time.Second
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	runtime.clock = func() time.Time { return now }

	// Connect at T0; check at T0+5s -> within threshold -> 0 alarms.
	runtime.OnLowerStatus(connectedStatus("source-a", 1))
	runtime.retryDirtyStatuses(ctx)
	now = now.Add(5 * time.Second)
	runtime.checkOperationalAlarms(now)
	runtime.retryDirtyStatuses(ctx)
	page, err := runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 0 {
		t.Fatalf("unexpected stale alarm before threshold: %#v err=%v", page, err)
	}

	// Advance to T0+11s -> exceeds 10s threshold -> source.data_stale opens.
	now = now.Add(6 * time.Second)
	runtime.checkOperationalAlarms(now)
	runtime.retryDirtyStatuses(ctx)
	page, err = runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 1 || page.Items[0].Kind != "source.data_stale" || page.Items[0].Severity != domain.AlarmSeverityWarning {
		t.Fatalf("expected source.data_stale warning alarm, got %#v err=%v", page, err)
	}

	// Fresh sample arrives at T0+12s -> auto-resolves source.data_stale.
	now = now.Add(time.Second)
	runtime.OnSample("source-a", testKey("KKS001"), domain.Sample{
		Type: domain.DataTypeDouble, Value: 55.0, StatusCode: domain.StatusGood, Epoch: 1,
	})
	runtime.retryDirtyStatuses(ctx)
	page, err = runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 0 {
		t.Fatalf("data_stale did not auto-resolve on fresh sample: %#v err=%v", page, err)
	}

	// Advance past threshold again -> re-opens; disconnect -> auto-resolves.
	now = now.Add(11 * time.Second)
	runtime.checkOperationalAlarms(now)
	runtime.retryDirtyStatuses(ctx)
	page, err = runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 1 || page.Items[0].Kind != "source.data_stale" {
		t.Fatalf("data_stale did not reopen after second stall: %#v err=%v", page, err)
	}
	runtime.OnLowerStatus(opc.LowerStatus{
		SourceID: "source-a", Connection: opc.ConnectionDisconnected, Session: opc.SessionInactive,
		Subscription: opc.SubscriptionInactive, Catalog: domain.CatalogReady, Epoch: 1,
		UpdatedAt: now,
	})
	runtime.retryDirtyStatuses(ctx)
	page, err = runtime.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
	if err != nil || page.Total != 0 {
		t.Fatalf("data_stale did not resolve on disconnect: %#v err=%v", page, err)
	}
}

func TestCommandAuditEnrichmentForWriteAndCallAndSearch(t *testing.T) {
	ctx := context.Background()
	runtime := seededRuntime(t)
	if err := runtime.openSession("sess-hmi"); err != nil {
		t.Fatal(err)
	}
	runtime.SetSessionViewHandler(func() map[string]api.SessionView {
		return map[string]api.SessionView{
			"sess-hmi": {
				ClientName:    "SCADA-HMI-01",
				RemoteAddress: "10.10.1.50",
			},
		}
	})
	longReply := "RESP_" + strings.Repeat("Z", 150) + "\r\n\x00"
	client := &fakeLowerClient{writeStatus: domain.StatusGood, callResult: longReply, callStatus: domain.StatusGood}
	runtime.mu.Lock()
	runtime.lowers["source-a"] = lowerHandle{client: client, generation: 1, cancel: func() {}}
	runtime.statuses["source-a"] = connectedStatus("source-a", 1)
	runtime.mu.Unlock()
	primeWriteAck(runtime, "source-a", "COM1", 1)

	// 1. WriteCommand with control characters and >128 chars payload + ACK "1".
	rawPayload := "  CMD_\t\x00" + strings.Repeat("A", 140) + "\r\n"
	status, err := runtime.WriteCommand(ctx, "sess-hmi", testKey("COM1_Send"), rawPayload)
	if err != nil || status != domain.StatusGood {
		t.Fatalf("WriteCommand status=%#x err=%v", status, err)
	}
	runtime.OnSample("source-a", testKey("COM1_Send"), domain.Sample{
		Type: domain.DataTypeString, Value: "1", StatusCode: domain.StatusGood, Epoch: 1,
	})

	// 2. WriteCommand rejected with ACK "3".
	status, err = runtime.WriteCommand(ctx, "sess-hmi", testKey("COM1_Send"), "REJECT_ME")
	if err != nil || status != domain.StatusGood {
		t.Fatalf("WriteCommand #2 status=%#x err=%v", status, err)
	}
	runtime.OnSample("source-a", testKey("COM1_Send"), domain.Sample{
		Type: domain.DataTypeString, Value: "3", StatusCode: domain.StatusGood, Epoch: 1,
	})

	// 3. CallCommand with long return string.
	result, status, err := runtime.CallCommand(ctx, "sess-hmi", testKey("COM1_SendCommand"), "01020304")
	if err != nil || status != domain.StatusGood || result != longReply {
		t.Fatalf("CallCommand result=%q status=%#x err=%v", result, status, err)
	}

	// Verify search by source_id and client_name works!
	bySource, err := runtime.ListCommands(ctx, api.PageRequest{Query: "source-a", Limit: 10})
	if err != nil || bySource.Total != 3 {
		t.Fatalf("ListCommands(q=source-a) = %#v err=%v, want 3", bySource, err)
	}
	byClient, err := runtime.ListCommands(ctx, api.PageRequest{Query: "SCADA-HMI-01", Limit: 10})
	if err != nil || byClient.Total != 3 {
		t.Fatalf("ListCommands(q=SCADA-HMI-01) = %#v err=%v, want 3", byClient, err)
	}

	// Inspect all 3 commands (newest first: Call, Write-reject, Write-ok).
	var foundWriteOK, foundWriteReject, foundCall bool
	for _, cmd := range bySource.Items {
		if cmd.ClientName != "SCADA-HMI-01" || cmd.RemoteAddress != "10.10.1.50" {
			t.Fatalf("missing session metadata on command: %#v", cmd)
		}
		switch {
		case cmd.Kind == "Call":
			foundCall = true
			if cmd.PayloadPreview != "01020304" {
				t.Fatalf("call payload_preview = %q", cmd.PayloadPreview)
			}
			if len([]rune(cmd.Response)) != 128 || !strings.HasPrefix(cmd.Response, "RESP_") || strings.ContainsAny(cmd.Response, "\r\n\x00") {
				t.Fatalf("call response not bounded/sanitized: len=%d val=%q", len([]rune(cmd.Response)), cmd.Response)
			}
		case cmd.Kind == "Write" && cmd.State == domain.CommandReceived:
			foundWriteOK = true
			if len([]rune(cmd.PayloadPreview)) != 128 || strings.ContainsAny(cmd.PayloadPreview, "\t\r\n\x00") {
				t.Fatalf("write payload_preview not bounded/sanitized: len=%d val=%q", len([]rune(cmd.PayloadPreview)), cmd.PayloadPreview)
			}
			if cmd.Response != "1" {
				t.Fatalf("write ACK response = %q, want 1", cmd.Response)
			}
		case cmd.Kind == "Write" && cmd.State == domain.CommandFailed:
			foundWriteReject = true
			if cmd.PayloadPreview != "REJECT_ME" || cmd.Response != "3" {
				t.Fatalf("write reject preview/response = %q / %q", cmd.PayloadPreview, cmd.Response)
			}
		}
	}
	if !foundWriteOK || !foundWriteReject || !foundCall {
		t.Fatalf("missing expected commands: ok=%v reject=%v call=%v items=%#v", foundWriteOK, foundWriteReject, foundCall, bySource.Items)
	}
}

func TestProbeSourceDraftFreshAndEditCredentialReuse(t *testing.T) {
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
		ID:             "sec-src",
		GroupID:        "line",
		Name:           "Secure Source",
		Endpoint:       "opc.tcp://10.10.1.21:4840/",
		SecurityPolicy: "Basic256Sha256",
		SecurityMode:   "SignAndEncrypt",
		Username:       "opcuser",
		Enabled:        true,
	}, "stored-secret"); err != nil {
		t.Fatal(err)
	}
	runtime, err := NewRuntime(ctx, repo, RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var captured []opc.LowerConfig
	runtime.probeLower = func(_ context.Context, cfg opc.LowerConfig) (opc.LowerProbeResult, error) {
		mu.Lock()
		captured = append(captured, cfg)
		mu.Unlock()
		return opc.LowerProbeResult{
			EndpointCount:  2,
			NamespaceCount: 3,
			VariableCount:  100,
			MethodCount:    2,
			DurationMS:     18,
			TestedAt:       time.Now().UTC(),
			Stages:         []opc.LowerProbeStage{{Name: "DiscoverEndpoints", OK: true, DurationMS: 5}},
		}, nil
	}

	handler := api.New(runtime, api.Options{})

	postProbe := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sources/probe", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp
	}

	// 1. Fresh draft (no source_id) with explicit credentials.
	resp := postProbe(`{"source_id":"","endpoint":"opc.tcp://10.10.1.22:4840/","security_policy":"None","security_mode":"None","username":"","password":null}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("fresh draft probe status=%d body=%s", resp.Code, resp.Body.String())
	}
	var res api.SourceProbeResult
	if err := json.Unmarshal(resp.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.SourceID != "" || res.VariableCount != 100 {
		t.Fatalf("fresh draft result = %#v", res)
	}

	// 2. Edit existing encrypted source with password=null and unchanged target/username/security -> reuses stored secret!
	resp = postProbe(`{"source_id":"sec-src","endpoint":"opc.tcp://10.10.1.21:4840/","security_policy":"Basic256Sha256","security_mode":"SignAndEncrypt","username":"opcuser","password":null}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("edit reuse probe status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 3. Edit existing encrypted source with changed host -> must NOT leak stored secret!
	resp = postProbe(`{"source_id":"sec-src","endpoint":"opc.tcp://10.10.1.99:4840/","security_policy":"Basic256Sha256","security_mode":"SignAndEncrypt","username":"opcuser","password":null}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("edit changed-host probe status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 4. Edit existing encrypted source with downgraded security -> must NOT leak stored secret!
	resp = postProbe(`{"source_id":"sec-src","endpoint":"opc.tcp://10.10.1.21:4840/","security_policy":"None","security_mode":"None","username":"opcuser","password":null}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("edit downgraded-sec probe status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 5. Invalid endpoint or security combination -> 422 invalid_request.
	resp = postProbe(`{"endpoint":"http://10.10.1.21:4840/","security_policy":"None","security_mode":"None"}`)
	if resp.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid endpoint status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 6. Username change -> must NOT reuse stored secret.
	resp = postProbe(`{"source_id":"sec-src","endpoint":"opc.tcp://10.10.1.21:4840/","security_policy":"Basic256Sha256","security_mode":"SignAndEncrypt","username":"otheruser","password":null}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("username-change probe status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 7. Port change on same host -> must NOT reuse stored secret.
	resp = postProbe(`{"source_id":"sec-src","endpoint":"opc.tcp://10.10.1.21:4841/","security_policy":"Basic256Sha256","security_mode":"SignAndEncrypt","username":"opcuser","password":null}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("port-change probe status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 8. Explicit password: "" override -> must NOT reuse stored secret.
	resp = postProbe(`{"source_id":"sec-src","endpoint":"opc.tcp://10.10.1.21:4840/","security_policy":"Basic256Sha256","security_mode":"SignAndEncrypt","username":"opcuser","password":""}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("explicit empty password probe status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 9. Non-existent source_id -> 404.
	resp = postProbe(`{"source_id":"no-such-source","endpoint":"opc.tcp://10.10.1.21:4840/","security_policy":"None","security_mode":"None"}`)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("missing source_id probe status=%d body=%s", resp.Code, resp.Body.String())
	}

	// 10. Field length limits: endpoint > 512, username > 256, password > 1024 -> 422.
	longEndpoint := "opc.tcp://10.10.1.21:4840/" + strings.Repeat("a", 500)
	resp = postProbe(fmt.Sprintf(`{"endpoint":%q,"security_policy":"None","security_mode":"None"}`, longEndpoint))
	if resp.Code != http.StatusUnprocessableEntity {
		t.Fatalf("long endpoint probe status=%d body=%s", resp.Code, resp.Body.String())
	}
	longUser := strings.Repeat("u", 257)
	resp = postProbe(fmt.Sprintf(`{"endpoint":"opc.tcp://10.10.1.21:4840/","security_policy":"None","security_mode":"None","username":%q}`, longUser))
	if resp.Code != http.StatusUnprocessableEntity {
		t.Fatalf("long username probe status=%d body=%s", resp.Code, resp.Body.String())
	}
	longPass := strings.Repeat("p", 1025)
	resp = postProbe(fmt.Sprintf(`{"endpoint":"opc.tcp://10.10.1.21:4840/","security_policy":"None","security_mode":"None","password":%q}`, longPass))
	if resp.Code != http.StatusUnprocessableEntity {
		t.Fatalf("long password probe status=%d body=%s", resp.Code, resp.Body.String())
	}

	mu.Lock()
	if len(captured) != 7 {
		mu.Unlock()
		t.Fatalf("captured probes = %d, want 7", len(captured))
	}
	if captured[0].Password != "" || captured[0].Source.ID != "draft-probe" {
		t.Fatalf("probe 0 cfg = %#v", captured[0])
	}
	if captured[1].Password != "stored-secret" || captured[1].Source.ID != "sec-src" {
		t.Fatalf("probe 1 did not reuse stored secret: %#v", captured[1])
	}
	if captured[2].Password != "" {
		t.Fatalf("probe 2 leaked secret to changed host: %q", captured[2].Password)
	}
	if captured[3].Password != "" {
		t.Fatalf("probe 3 leaked secret over downgraded security: %q", captured[3].Password)
	}
	if captured[4].Password != "" {
		t.Fatalf("probe 4 leaked secret on username change: %q", captured[4].Password)
	}
	if captured[5].Password != "" {
		t.Fatalf("probe 5 leaked secret on port change: %q", captured[5].Password)
	}
	if captured[6].Password != "" {
		t.Fatalf("probe 6 leaked secret on explicit empty password: %q", captured[6].Password)
	}
	mu.Unlock()

	// 11. Draft concurrency cap (maxConcurrentDraftProbes = 8), coalescing, and draft: full-SHA256 key.
	t.Run("concurrency_cap_and_full_hash_key", func(t *testing.T) {
		started := make(chan struct{}, maxConcurrentDraftProbes+2)
		release := make(chan struct{})
		joined := make(chan struct{}, 1)
		runtime.probeMu.Lock()
		runtime.onProbeJoin = func() {
			select {
			case joined <- struct{}{}:
			default:
			}
		}
		runtime.probeMu.Unlock()
		defer func() {
			runtime.probeMu.Lock()
			runtime.onProbeJoin = nil
			runtime.probeMu.Unlock()
		}()
		runtime.mu.Lock()
		runtime.probeLower = func(_ context.Context, _ opc.LowerConfig) (opc.LowerProbeResult, error) {
			started <- struct{}{}
			<-release
			return opc.LowerProbeResult{TestedAt: time.Now().UTC()}, nil
		}
		runtime.mu.Unlock()

		var wg sync.WaitGroup
		codes := make([]int, maxConcurrentDraftProbes)
		for i := range maxConcurrentDraftProbes {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				body := fmt.Sprintf(`{"endpoint":"opc.tcp://10.10.2.%d:4840/","security_policy":"None","security_mode":"None","password":"pw-%d"}`, idx+1, idx)
				codes[idx] = postProbe(body).Code
			}(i)
		}
		for range maxConcurrentDraftProbes {
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for draft probes to start")
			}
		}

		// Verify activeProbes keys use "draft:" prefix and full 64-hex SHA-256 suffix.
		runtime.probeMu.Lock()
		for key := range runtime.activeProbes {
			if !strings.HasPrefix(key, "draft:") {
				runtime.probeMu.Unlock()
				t.Fatalf("unexpected draft probe key prefix: %q", key)
			}
			parts := strings.Split(key, "\x00")
			if len(parts) != 6 || len(parts[5]) != 64 {
				runtime.probeMu.Unlock()
				t.Fatalf("draft probe key does not contain full SHA-256 hex digest: %q", key)
			}
		}
		runtime.probeMu.Unlock()

		// 9th distinct draft probe must be rejected with 429 too_many_requests.
		overflow := postProbe(`{"endpoint":"opc.tcp://10.10.2.99:4840/","security_policy":"None","security_mode":"None"}`)
		if overflow.Code != http.StatusTooManyRequests || !strings.Contains(overflow.Body.String(), `"too_many_requests"`) {
			close(release)
			wg.Wait()
			t.Fatalf("9th distinct draft probe status=%d body=%s, want 429", overflow.Code, overflow.Body.String())
		}

		// Coalescing onto an already-running draft probe is still allowed when at cap.
		dupDone := make(chan int, 1)
		go func() {
			dupDone <- postProbe(`{"endpoint":"opc.tcp://10.10.2.1:4840/","security_policy":"None","security_mode":"None","password":"pw-0"}`).Code
		}()
		select {
		case <-joined:
		case <-time.After(3 * time.Second):
			close(release)
			wg.Wait()
			t.Fatal("duplicate draft probe did not coalesce onto active flight")
		}

		close(release)
		wg.Wait()
		for i, code := range codes {
			if code != http.StatusOK {
				t.Fatalf("probe %d status=%d, want 200", i, code)
			}
		}
		if dupCode := <-dupDone; dupCode != http.StatusOK {
			t.Fatalf("coalesced probe status=%d, want 200", dupCode)
		}
	})
}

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

func TestEnrichedSourceSessionAndSystemViews(t *testing.T) {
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
		ID: "source-a", GroupID: "line", Name: "Source A", Endpoint: "opc.tcp://10.10.1.21:4840",
		SecurityPolicy: "None", SecurityMode: "None", Enabled: true, CatalogState: domain.CatalogReady,
	}, ""); err != nil {
		t.Fatal(err)
	}
	discoveredAt := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	if err := repo.ReplaceSourceCatalog(ctx, domain.SourceCatalog{
		SourceID: "source-a", GroupID: "line", State: domain.CatalogReady, DiscoveredAt: discoveredAt,
		Nodes: []domain.CatalogNode{testNode("KKS001"), testStringNode("COM1_Send"), testMethodNode("COM1_SendCommand")},
	}); err != nil {
		t.Fatal(err)
	}
	runtime, err := NewRuntime(ctx, repo, RuntimeOptions{
		OPCEndpoint:      "opc.tcp://10.10.1.10:4840",
		OPCListen:        "0.0.0.0:4840",
		HTTPListen:       "0.0.0.0:8080",
		HTTPAllowedHosts: []string{"10.10.1.10", "rcd-mgr.local"},
		Development:      true,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	runtime.clock = func() time.Time { return now }

	// 1. SourceView enriched telemetry fields.
	st := connectedStatus("source-a", 1)
	st.LastProbeAt = now
	st.LastProbeLatencyMs = 14
	runtime.OnLowerStatus(st)
	runtime.OnSample("source-a", testKey("KKS001"), domain.Sample{
		Type: domain.DataTypeDouble, Value: 1.0, StatusCode: domain.StatusBadNoCommunication, Epoch: 1,
	})
	runtime.OnSample("source-a", testKey("COM1_Send"), domain.Sample{
		Type: domain.DataTypeString, Value: "0", StatusCode: domain.StatusGood, Epoch: 1,
	})
	srcView, err := runtime.GetSource(ctx, "source-a")
	if err != nil {
		t.Fatal(err)
	}
	if srcView.ConnectedAt == nil || !srcView.ConnectedAt.Equal(now) || srcView.DisconnectedAt != nil {
		t.Fatalf("connected/disconnected timestamps = %v / %v", srcView.ConnectedAt, srcView.DisconnectedAt)
	}
	if srcView.LastProbeLatencyMs != 14 {
		t.Fatalf("LastProbeLatencyMs = %d, want 14", srcView.LastProbeLatencyMs)
	}
	if srcView.CatalogDiscoveredAt == nil || !srcView.CatalogDiscoveredAt.Equal(discoveredAt) {
		t.Fatalf("CatalogDiscoveredAt = %v, want %v", srcView.CatalogDiscoveredAt, discoveredAt)
	}
	if srcView.VariableCount != 2 || srcView.MethodCount != 1 {
		t.Fatalf("VariableCount=%d MethodCount=%d, want 2/1", srcView.VariableCount, srcView.MethodCount)
	}
	if srcView.StatusCodeCounts["0x80310000"] != 1 || len(srcView.StatusCodeCounts) != 1 {
		t.Fatalf("StatusCodeCounts = %#v, want {0x80310000: 1}", srcView.StatusCodeCounts)
	}

	// Disconnect populates DisconnectedAt and clears ConnectedAt.
	now = now.Add(30 * time.Second)
	runtime.OnLowerStatus(opc.LowerStatus{
		SourceID: "source-a", Connection: opc.ConnectionDisconnected, Session: opc.SessionInactive,
		Subscription: opc.SubscriptionInactive, Catalog: domain.CatalogReady, Epoch: 1,
	})
	srcView, _ = runtime.GetSource(ctx, "source-a")
	if srcView.ConnectedAt != nil || srcView.DisconnectedAt == nil || !srcView.DisconnectedAt.Equal(now) {
		t.Fatalf("after disconnect: connected=%v disconnected=%v", srcView.ConnectedAt, srcView.DisconnectedAt)
	}

	// 2. SessionView enriched fields.
	if err := runtime.openSession("sess-1"); err != nil {
		t.Fatal(err)
	}
	runtime.SetSessionViewHandler(func() map[string]api.SessionView {
		return map[string]api.SessionView{
			"sess-1": {
				ClientName:           "WinCC-Client",
				ClientApplicationURI: "urn:wincc:client",
				RemoteAddress:        "10.10.1.77",
				Attached:             true,
				SecurityPolicy:       "Basic256Sha256",
				SecurityMode:         "SignAndEncrypt",
				AuthMechanism:        "UserName",
				UserID:               "user1",
				SubscriptionCount:    2,
				MonitoredItemCount:   128,
				TimeoutMs:            60000,
			},
		}
	})
	sessions, err := runtime.ListSessions(ctx)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions = %#v err=%v", sessions, err)
	}
	sv := sessions[0]
	if !sv.Attached || sv.SecurityPolicy != "Basic256Sha256" || sv.SecurityMode != "SignAndEncrypt" ||
		sv.AuthMechanism != "UserName" || sv.UserID != "user1" ||
		sv.SubscriptionCount != 2 || sv.MonitoredItemCount != 128 || sv.TimeoutMs != 60000 {
		t.Fatalf("enriched SessionView = %#v", sv)
	}

	// 3. SystemInfo enriched fields.
	sysInfo, err := runtime.SystemInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sysInfo.OPCListen != "0.0.0.0:4840" || !sysInfo.Development || sysInfo.StartedAt.IsZero() ||
		len(sysInfo.HTTPAllowedHosts) != 2 || sysInfo.HTTPAllowedHosts[0] != "10.10.1.10" {
		t.Fatalf("enriched SystemInfo = %#v", sysInfo)
	}

	// Verify direct OPC writes still work and audit previous_source_id on single switches too.
	if _, err := runtime.SetDefaultSource(ctx, "line", "source-a", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.SetSessionSelection(ctx, "sess-1", "line", "source-a", 1); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(func() error {
		_, err := runtime.SwitchGroup(ctx, "line", 0, api.GroupSwitchRequest{})
		return err
	}(), domain.ErrInvalid) {
		t.Fatal("SwitchGroup with empty targets should return ErrInvalid")
	}
}

func TestOperationalAlarmsAuditRemediation(t *testing.T) {
	ctx := context.Background()

	t.Run("exempts_BadWaitingInitialData", func(t *testing.T) {
		rt := seededRuntime(t)
		rt.pointQualityGrace = 0
		rt.OnLowerStatus(connectedStatus("source-a", 1))
		rt.retryDirtyStatuses(ctx)

		rt.OnSample("source-a", testKey("KKS001"), domain.Sample{
			Type: domain.DataTypeDouble, Value: 0.0, StatusCode: domain.StatusBadWaitingInitialData, Epoch: 1,
		})
		rt.retryDirtyStatuses(ctx)
		if page, err := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10}); err != nil || page.Total != 0 {
			t.Fatalf("BadWaitingInitialData falsely opened alarm: %#v err=%v", page, err)
		}

		// Transition to real bad -> opens; transition back to BadWaitingInitialData -> resolves.
		rt.OnSample("source-a", testKey("KKS001"), domain.Sample{
			Type: domain.DataTypeDouble, Value: 0.0, StatusCode: domain.StatusBadNoCommunication, Epoch: 1,
		})
		rt.retryDirtyStatuses(ctx)
		if page, err := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10}); err != nil || page.Total != 1 {
			t.Fatalf("expected point_quality alarm open, got %#v err=%v", page, err)
		}
		rt.OnSample("source-a", testKey("KKS001"), domain.Sample{
			Type: domain.DataTypeDouble, Value: 0.0, StatusCode: domain.StatusBadWaitingInitialData, Epoch: 1,
		})
		rt.retryDirtyStatuses(ctx)
		if page, err := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10}); err != nil || page.Total != 0 {
			t.Fatalf("BadWaitingInitialData did not clear bad point: %#v err=%v", page, err)
		}
	})

	t.Run("point_quality_grace_debounces_flaps", func(t *testing.T) {
		rt := seededRuntime(t)
		if rt.pointQualityGrace != 10*time.Second {
			t.Fatalf("default pointQualityGrace = %s, want 10s", rt.pointQualityGrace)
		}
		now := time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC)
		rt.clock = func() time.Time { return now }
		rt.OnLowerStatus(connectedStatus("source-a", 1))
		rt.retryDirtyStatuses(ctx)

		sub, err := rt.Subscribe(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()

		// Brief 250ms flap must neither open an alarm nor queue dirty alarm reconciliation.
		rt.OnSample("source-a", testKey("KKS001"), domain.Sample{
			Type: domain.DataTypeDouble, Value: 0.0, StatusCode: domain.StatusBadNoCommunication, Epoch: 1,
		})
		now = now.Add(250 * time.Millisecond)
		rt.OnSample("source-a", testKey("KKS001"), domain.Sample{
			Type: domain.DataTypeDouble, Value: 1.0, StatusCode: domain.StatusGood, Epoch: 1,
		})
		rt.checkOperationalAlarms(now)
		rt.statusPersistMu.Lock()
		dirty := len(rt.dirtyAlarmGen)
		rt.statusPersistMu.Unlock()
		if dirty != 0 {
			t.Fatalf("brief flap queued %d dirty alarm reconciliations, want 0", dirty)
		}

		// Sustained bad sample stays closed at +9s, opens at +10s, resolves on recovery.
		rt.OnSample("source-a", testKey("KKS001"), domain.Sample{
			Type: domain.DataTypeDouble, Value: 0.0, StatusCode: domain.StatusBadNoCommunication, Epoch: 1,
		})
		now = now.Add(9 * time.Second)
		rt.checkOperationalAlarms(now)
		rt.retryDirtyStatuses(ctx)
		if page, _ := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10}); page.Total != 0 {
			t.Fatalf("alarm opened before grace elapsed: %#v", page)
		}
		now = now.Add(time.Second)
		rt.checkOperationalAlarms(now)
		rt.retryDirtyStatuses(ctx)
		if page, _ := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10}); page.Total != 1 || page.Items[0].Kind != "source.point_quality" {
			t.Fatalf("alarm did not open after grace elapsed: %#v", page)
		}
		now = now.Add(time.Second)
		rt.OnSample("source-a", testKey("KKS001"), domain.Sample{
			Type: domain.DataTypeDouble, Value: 2.0, StatusCode: domain.StatusGood, Epoch: 1,
		})
		rt.retryDirtyStatuses(ctx)
		if page, _ := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10}); page.Total != 0 {
			t.Fatalf("alarm did not resolve after recovery: %#v", page)
		}
	})

	t.Run("isolate_rejected_catalog_clears_bad_state", func(t *testing.T) {
		rt := seededRuntime(t)
		rt.pointQualityGrace = 0
		rt.options.DataStaleThreshold = 5 * time.Second
		now := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
		rt.clock = func() time.Time { return now }
		rt.OnLowerStatus(connectedStatus("source-a", 1))
		rt.OnSample("source-a", testKey("KKS001"), domain.Sample{
			Type: domain.DataTypeDouble, Value: 0.0, StatusCode: domain.StatusBadNoCommunication, Epoch: 1,
		})
		now = now.Add(6 * time.Second)
		rt.checkOperationalAlarms(now)
		rt.retryDirtyStatuses(ctx)

		if err := rt.SetCatalogHandlers(func(union domain.CatalogUnion, _ []domain.Group, _ []domain.Source) error {
			if _, hasBad := union.Groups["line"]["BAD_NODE"]; hasBad {
				return errors.New("rejected node")
			}
			return nil
		}, nil); err != nil {
			t.Fatal(err)
		}
		rt.OnCatalog(domain.SourceCatalog{
			SourceID: "source-a", GroupID: "line", State: domain.CatalogReady, DiscoveredAt: now,
			Nodes: []domain.CatalogNode{testNode("BAD_NODE")},
		})
		rt.mu.RLock()
		hasBad := len(rt.sourceBadPoints["source-a"]) > 0
		hasSince := !rt.sourceBadSince["source-a"].IsZero()
		hasStale := rt.dataStaleOpen["source-a"]
		hasPQ := rt.pointQualityOpen["source-a"]
		rt.mu.RUnlock()
		if hasBad || hasSince || hasStale || hasPQ {
			t.Fatalf("isolateRejectedCatalog leaked state: bad=%v since=%v stale=%v pq=%v", hasBad, hasSince, hasStale, hasPQ)
		}
	})

	t.Run("disable_and_delete_resolve_operational_alarms", func(t *testing.T) {
		rt := seededRuntime(t)
		rt.pointQualityGrace = 0
		rt.options.DataStaleThreshold = 5 * time.Second
		now := time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)
		rt.clock = func() time.Time { return now }

		// Use source-b (non-default) so it can be disabled and deleted.
		rt.OnLowerStatus(connectedStatus("source-b", 1))
		rt.OnSample("source-b", testKey("KKS001"), domain.Sample{
			Type: domain.DataTypeDouble, Value: 0.0, StatusCode: domain.StatusBadNoCommunication, Epoch: 1,
		})
		now = now.Add(6 * time.Second)
		rt.checkOperationalAlarms(now)
		rt.retryDirtyStatuses(ctx)
		if page, _ := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-b", Status: string(domain.AlarmOpen), Limit: 10}); page.Total != 2 {
			t.Fatalf("expected 2 open alarms on source-b, got %#v", page)
		}
		srcB, _ := rt.GetSource(ctx, "source-b")
		if _, err := rt.UpdateSource(ctx, "source-b", srcB.Revision, api.SourceMutation{
			ID: "source-b", GroupID: "line", Name: srcB.Name, Endpoint: srcB.Endpoint,
			SecurityPolicy: srcB.SecurityPolicy, SecurityMode: srcB.SecurityMode, Enabled: false,
		}); err != nil {
			t.Fatal(err)
		}
		rt.retryDirtyStatuses(ctx)
		if page, _ := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-b", Status: string(domain.AlarmOpen), Limit: 10}); page.Total != 0 {
			t.Fatalf("disabling source-b left alarms open: %#v", page)
		}

		// Re-open alarms directly and delete source-b.
		if _, _, err := rt.repo.ReconcileAlarm(ctx, "source-b", "source.point_quality", domain.AlarmSeverityWarning, "bad", true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := rt.repo.ReconcileAlarm(ctx, "source-b", "source.data_stale", domain.AlarmSeverityWarning, "stale", true); err != nil {
			t.Fatal(err)
		}
		srcB, _ = rt.GetSource(ctx, "source-b")
		if err := rt.DeleteSource(ctx, "source-b", srcB.Revision); err != nil {
			t.Fatal(err)
		}
		rt.retryDirtyStatuses(ctx)
		if page, _ := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-b", Status: string(domain.AlarmOpen), Limit: 10}); page.Total != 0 {
			t.Fatalf("deleting source-b left alarms open: %#v", page)
		}
	})

	t.Run("startup_reconciles_orphan_open_alarms", func(t *testing.T) {
		repo, err := store.Open(ctx, ":memory:", store.PassthroughProtector{})
		if err != nil {
			t.Fatal(err)
		}
		defer repo.Close()
		if _, err := repo.CreateGroup(ctx, domain.Group{ID: "line", Name: "Line"}); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.CreateSource(ctx, domain.Source{
			ID: "disabled-src", GroupID: "line", Name: "Disabled", Endpoint: "opc.tcp://127.0.0.1:4841",
			SecurityPolicy: "None", SecurityMode: "None", Enabled: false, CatalogState: domain.CatalogDiscovering,
		}, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.CreateSource(ctx, domain.Source{
			ID: "enabled-src", GroupID: "line", Name: "Enabled", Endpoint: "opc.tcp://127.0.0.1:4842",
			SecurityPolicy: "None", SecurityMode: "None", Enabled: true, CatalogState: domain.CatalogDiscovering,
		}, ""); err != nil {
			t.Fatal(err)
		}
		for _, pair := range [][2]string{
			{"deleted-src", "source.connection"},
			{"deleted-src", "source.point_quality"},
			{"disabled-src", "source.data_stale"},
			{"enabled-src", "source.connection"},
		} {
			if _, _, err := repo.ReconcileAlarm(ctx, pair[0], pair[1], domain.AlarmSeverityWarning, "leftover", true); err != nil {
				t.Fatal(err)
			}
		}
		rt, err := NewRuntime(ctx, repo, RuntimeOptions{
			LowerFactory: func(_ opc.LowerConfig, _ opc.LowerSink) (opc.LowerClient, error) {
				return &contextLowerClient{}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		page, err := rt.ListAlarms(ctx, api.PageRequest{Status: string(domain.AlarmOpen), Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != 1 || page.Items[0].SourceID != "enabled-src" {
			t.Fatalf("expected only enabled-src alarm open after startup, got %#v", page)
		}
	})

	t.Run("data_stale_threshold_zero_disables_alarm", func(t *testing.T) {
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
		if err := repo.ReplaceSourceCatalog(ctx, domain.SourceCatalog{
			SourceID: "source-a", GroupID: "line", State: domain.CatalogReady,
			DiscoveredAt: time.Now().UTC(), Nodes: []domain.CatalogNode{testNode("KKS001")},
		}); err != nil {
			t.Fatal(err)
		}
		// Unset defaults to 90s.
		rtDefault, err := NewRuntime(ctx, repo, RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rtDefault.dataStaleThreshold() != 90*time.Second {
			t.Fatalf("unset threshold = %s, want 90s", rtDefault.dataStaleThreshold())
		}
		// Explicit 0 disables stale alarm.
		rtDisabled, err := NewRuntime(ctx, repo, RuntimeOptions{DataStaleThreshold: 0, DataStaleThresholdSet: true})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)
		rtDisabled.clock = func() time.Time { return now }
		rtDisabled.OnLowerStatus(connectedStatus("source-a", 1))
		rtDisabled.retryDirtyStatuses(ctx)
		now = now.Add(2 * time.Hour)
		rtDisabled.checkOperationalAlarms(now)
		rtDisabled.retryDirtyStatuses(ctx)
		if page, _ := rtDisabled.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10}); page.Total != 0 {
			t.Fatalf("data_stale opened when threshold=0: %#v", page)
		}
	})

	t.Run("stale_snapshot_cannot_overwrite_newer_disconnect", func(t *testing.T) {
		rt := seededRuntime(t)
		staleConnected := connectedStatus("source-a", 1)
		newerDisconnected := opc.LowerStatus{
			SourceID: "source-a", Connection: opc.ConnectionDisconnected, Session: opc.SessionInactive,
			Subscription: opc.SubscriptionInactive, Catalog: domain.CatalogReady, Epoch: 1,
			LastError: "peer closed", UpdatedAt: time.Now().UTC(),
		}
		rt.mu.Lock()
		rt.statuses["source-a"] = newerDisconnected
		rt.mu.Unlock()
		// Simulate an older goroutine invoking persistLowerStatusTransition with a stale Connected snapshot.
		rt.persistLowerStatusTransition(opc.LowerStatus{SourceID: "source-a"}, staleConnected, true)
		rt.retryDirtyStatuses(ctx)
		page, err := rt.ListAlarms(ctx, api.PageRequest{SourceID: "source-a", Status: string(domain.AlarmOpen), Limit: 10})
		if err != nil || page.Total != 1 || page.Items[0].Kind != "source.connection" {
			t.Fatalf("stale snapshot overwrote live disconnect status: %#v err=%v", page, err)
		}
	})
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

func TestSessionAttachDetachEventsAndFastClientInfoAndActor(t *testing.T) {
	ctx := context.Background()
	rt := seededRuntime(t)
	sub, err := rt.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	// Initial open, detach (TouchSession), re-attach (OpenSession) each publish session.changed.
	backend := OPCBackend{Runtime: rt}
	if err := backend.OpenSession("s1"); err != nil {
		t.Fatal(err)
	}
	if err := backend.TouchSession("s1"); err != nil {
		t.Fatal(err)
	}
	if err := backend.OpenSession("s1"); err != nil {
		t.Fatal(err)
	}
	sessionEvents := 0
	for draining := true; draining; {
		select {
		case ev := <-sub.Events:
			if ev.Type == "session.changed" {
				sessionEvents++
			}
		default:
			draining = false
		}
	}
	if sessionEvents != 3 {
		t.Fatalf("session.changed events = %d, want 3 (open, detach, re-attach)", sessionEvents)
	}

	// SetSessionClientInfoHandler bypasses expensive SetSessionViewHandler on SetSessionSelection.
	var viewCalls atomic.Int32
	rt.SetSessionViewHandler(func() map[string]api.SessionView {
		viewCalls.Add(1)
		return map[string]api.SessionView{}
	})
	rt.SetSessionClientInfoHandler(func(sessionID string) (string, string, bool) {
		if sessionID == "s1" {
			return "Fast-HMI", "10.0.0.9", true
		}
		return "", "", false
	})

	handler := api.New(rt, api.Options{})
	reqDef := httptest.NewRequest(http.MethodPut, "/api/v1/groups/line/default-source", strings.NewReader(`{"source_id":"source-b"}`))
	reqDef.Header.Set("Content-Type", "application/json")
	reqDef.Header.Set("If-Match", `"2"`)
	reqDef.Header.Set("X-RCD-Operator", "ChiefOp")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, reqDef)
	if resp.Code != http.StatusOK {
		t.Fatalf("setDefaultSource status=%d body=%s", resp.Code, resp.Body.String())
	}

	reqSel := httptest.NewRequest(http.MethodPut, "/api/v1/sessions/s1/groups/line/selection", strings.NewReader(`{"source_id":"source-b"}`))
	reqSel.Header.Set("Content-Type", "application/json")
	reqSel.Header.Set("If-Match", `"1"`)
	reqSel.Header.Set("X-RCD-Operator", "ChiefOp")
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, reqSel)
	if resp.Code != http.StatusOK {
		t.Fatalf("setSessionSelection status=%d body=%s", resp.Code, resp.Body.String())
	}
	if viewCalls.Load() != 0 {
		t.Fatalf("SetSessionSelection called expensive sessionViews %d times", viewCalls.Load())
	}

	audits, err := rt.ListManagementAudit(ctx, api.PageRequest{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var sawDef, sawSel bool
	for _, entry := range audits.Items {
		if entry.Kind == "group.default_source" && entry.Details["actor"] == "ChiefOp@192.0.2.1" {
			sawDef = true
		}
		if entry.Kind == "session.selection" && entry.Details["actor"] == "ChiefOp@192.0.2.1" && entry.Details["session_client_name"] == "Fast-HMI" {
			sawSel = true
		}
	}
	if !sawDef || !sawSel {
		t.Fatalf("expected actor=ChiefOp@192.0.2.1 in default and session selection audits: %#v", audits.Items)
	}
}
