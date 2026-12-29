package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"rcd_manager/internal/domain"
	adapter "rcd_manager/internal/opc"
	"rcd_manager/internal/platform/pki"
	"rcd_manager/internal/store"
)

// Explicit software-only Rust fixture; no environment-supplied endpoint and
// no serial worker. Run on 46 with RCD_SYNC_FIXTURE pointing to unit_fixture.
func TestSynchronizationInputsThroughManagerToRust(t *testing.T) {
	fixture := os.Getenv("RCD_SYNC_FIXTURE")
	if fixture == "" {
		t.Skip("requires isolated Rust unit_fixture executable on 46")
	}
	address := func() string {
		l, e := net.Listen("tcp", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		a := l.Addr().String()
		_ = l.Close()
		return a
	}
	root := t.TempDir()
	lowerAddress := address()
	_, port, _ := net.SplitHostPort(lowerAddress)
	template, e := os.ReadFile("../../../communicate/examples/unit1-receiver.toml")
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(string(template), "bind_ip = \"127.0.0.1\"") || regexp.MustCompile(`(?m)^\s*(?:enabled|transmit_enabled)\s*=\s*true\b`).Match(template) {
		t.Fatal("unsafe fixture template")
	}
	csv, e := os.ReadFile("../../../communicate/examples/unit1-receiver.csv")
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(root, "config.toml"), []byte(strings.Replace(string(template), "port = 14842", "port = "+port, 1)), 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(root, "unit1-receiver.csv"), csv, 0600); e != nil {
		t.Fatal(e)
	}
	process := exec.Command(fixture, root)
	process.Env = append(os.Environ(), "RCD_SYNC_FIXTURE_LIFETIME_SECONDS=90")
	log, e := os.Create(filepath.Join(root, "rust.log"))
	if e != nil {
		t.Fatal(e)
	}
	process.Stdout = log
	process.Stderr = log
	if e = process.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() { _ = process.Process.Kill(); _ = process.Wait(); _ = log.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	for deadline := time.Now().Add(30 * time.Second); ; {
		conn, err := net.DialTimeout("tcp", lowerAddress, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			logs, _ := os.ReadFile(filepath.Join(root, "rust.log"))
			t.Fatalf("Rust fixture not listening: %v; log=%s", err, logs)
		}
		time.Sleep(50 * time.Millisecond)
	}
	repo, e := store.Open(ctx, ":memory:", store.PassthroughProtector{})
	if e != nil {
		t.Fatal(e)
	}
	defer repo.Close()
	group, e := repo.CreateGroup(ctx, domain.Group{ID: "sync", Name: "Sync"})
	if e != nil {
		t.Fatal(e)
	}
	_, e = repo.CreateSource(ctx, domain.Source{ID: "rust", GroupID: "sync", Name: "Isolated Rust", Endpoint: "opc.tcp://" + lowerAddress + "/", SecurityPolicy: "None", SecurityMode: "None", Enabled: true}, "")
	if e != nil {
		t.Fatal(e)
	}
	group.DefaultSourceID = "rust"
	_, e = repo.UpdateGroup(ctx, group, group.Revision)
	if e != nil {
		t.Fatal(e)
	}
	pair, e := pki.Ensure(t.TempDir(), "127.0.0.1")
	if e != nil {
		t.Fatal(e)
	}
	r, e := NewRuntime(ctx, repo, RuntimeOptions{CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath,
		PublishingInterval: 100 * time.Millisecond, SamplingInterval: 100 * time.Millisecond, CommandTimeout: time.Second})
	if e != nil {
		t.Fatal(e)
	}
	upperAddress := address()
	endpoint := "opc.tcp://" + upperAddress
	server, e := adapter.NewUpstreamServer(adapter.UpstreamConfig{EndpointURL: endpoint, ListenAddress: upperAddress, CertificateFile: pair.CertificatePath, PrivateKeyFile: pair.PrivateKeyPath}, OPCBackend{Runtime: r})
	if e != nil {
		t.Fatal(e)
	}
	if e = r.SetCatalogHandlers(server.ValidateCatalog, server.ReconcileCatalog); e != nil {
		t.Fatal(e)
	}
	if e = r.Start(ctx); e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	defer func() { _ = server.Close(); <-done }()
	wait := func(label string, check func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if check() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		state, _ := r.LowerStatus("rust")
		sample, _ := r.cache.Get("rust", domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: "DATA.Header.detectorTemp3"})
		logs, _ := os.ReadFile(filepath.Join(root, "rust.log"))
		t.Fatalf("timeout: %s; input=%+v; lower=%+v; catalog=%+v; rust=%s", label, sample, state, r.CatalogUnion().Conflicts, logs)
	}
	wait("lower discovery", func() bool { return len(r.CatalogUnion().Groups["sync"]) == 104 })
	wait("lower subscription ready", func() bool {
		s, ok := r.LowerStatus("rust")
		return ok && s.Connection == adapter.ConnectionConnected && s.Session == adapter.SessionActive && s.Subscription == adapter.SubscriptionActive
	})
	endpoints, e := opcua.GetEndpoints(ctx, endpoint)
	if e != nil {
		t.Fatal(e)
	}
	selected, e := opcua.SelectEndpoint(endpoints, ua.SecurityPolicyURINone, ua.MessageSecurityModeNone)
	if e != nil {
		t.Fatal(e)
	}
	client, e := opcua.NewClient(endpoint, opcua.SecurityFromEndpoint(selected, ua.UserTokenTypeAnonymous), opcua.AuthAnonymous(), opcua.AutoReconnect(false))
	if e != nil {
		t.Fatal(e)
	}
	if e = client.Connect(ctx); e != nil {
		t.Fatal(e)
	}
	defer client.Close(context.Background())
	read := func(name string) *ua.DataValue {
		t.Helper()
		out, e := client.Read(ctx, &ua.ReadRequest{TimestampsToReturn: ua.TimestampsToReturnBoth, NodesToRead: []*ua.ReadValueID{{NodeID: ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: name})), AttributeID: ua.AttributeIDValue}}})
		if e != nil || out == nil || len(out.Results) != 1 {
			t.Fatal(out, e)
		}
		return out.Results[0]
	}
	write := func(name string, value any) {
		t.Helper()
		out, e := client.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{NodeID: ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: name})), AttributeID: ua.AttributeIDValue, Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(value)}}}})
		if e != nil || out == nil || len(out.Results) != 1 || out.Results[0] != ua.StatusOK {
			s, _ := r.LowerStatus("rust")
			t.Fatalf("write %s: %v %v lower=%+v", name, out, e, s)
		}
	}
	state := func() map[string]any {
		t.Helper()
		v := read("TransmitStatus")
		result := map[string]any{}
		if uint32(v.Status)&0xC0000000 == 0 && v.Value != nil {
			_ = json.Unmarshal([]byte(fmt.Sprint(v.Value.Value())), &result)
		}
		return result
	}
	values := map[string]any{}
	var names []string
	for name, node := range r.CatalogUnion().Groups["sync"] {
		if !node.Writable || name == "TransmitSnapshot" {
			continue
		}
		names = append(names, name)
		if node.DataType == domain.DataTypeUInt32 {
			switch {
			case strings.HasSuffix(name, ".Fire_01"):
				values[name] = uint32(0x85000600)
			case strings.HasSuffix(name, ".Fire"):
				values[name] = uint32(10)
			default:
				values[name] = uint32(7)
			}
		} else {
			length := 8
			if strings.HasSuffix(name, ".HW") {
				length = 969
			}
			values[name] = strings.Repeat("00", length)
		}
	}
	sort.Strings(names)
	if len(names) != 74 {
		t.Fatalf("input count=%d", len(names))
	}
	for _, name := range names[:len(names)-1] {
		write(name, values[name])
	}
	wait("incomplete", func() bool { return state()["received_inputs"] == float64(73) })
	if state()["snapshot_fresh"] != false {
		t.Fatal("incomplete producer input was reported fresh")
	}
	if status := state(); status["send_ready"] != true || status["filled_inputs"] != float64(1) || status["missing_inputs"] != float64(1) {
		t.Fatalf("default fill policy was lost through the manager: %+v", status)
	}
	write(names[len(names)-1], values[names[len(names)-1]])
	wait("ready", func() bool { return state()["snapshot_fresh"] == true })
	if state()["input_refresh_interval_ms"] != float64(0) || state()["input_timeout_ms"] != float64(0) {
		t.Fatal("defaults")
	}
	if status := state(); status["missing_input_policy"] != "fill_normal" || status["input_expiry_enabled"] != false || status["send_on_change"] != false {
		t.Fatalf("transmit policy defaults not forwarded: %+v", status)
	}
	name := "DATA.Header.detectorTemp3"
	// A client supplies Fire byte 0 and Fire_01 big-endian bytes 1..5 separately.
	// Readback proves the selected lower accepted both typed UInt32 values through the manager.
	fireName := "DATA.Buildings.11UBE.Fire"
	fireExtraName := "DATA.Buildings.11UBE.Fire_01"
	write(fireName, uint32(1))
	wait("fire byte 0 forwarded", func() bool { v := read(fireName); return v.Value != nil && v.Value.Value() == uint32(1) })
	write(fireExtraName, uint32(0xC8000700))
	wait("fire_01 big-endian forwarded", func() bool {
		v := read(fireExtraName)
		return v.Value != nil && v.Value.Value() == uint32(0xC8000700)
	})
	notifications := make(chan *opcua.PublishNotificationData, 16)
	subscription, err := client.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 50 * time.Millisecond}, notifications)
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Cancel(context.Background())
	items := []*ua.MonitoredItemCreateRequest{
		opcua.NewMonitoredItemCreateRequestWithDefaults(ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: fireName})), ua.AttributeIDValue, 1),
		opcua.NewMonitoredItemCreateRequestWithDefaults(ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: fireExtraName})), ua.AttributeIDValue, 2),
	}
	monitored, err := subscription.Monitor(ctx, ua.TimestampsToReturnBoth, items...)
	if err != nil || len(monitored.Results) != 2 || monitored.Results[0].StatusCode != ua.StatusOK || monitored.Results[1].StatusCode != ua.StatusOK {
		t.Fatal("underscore subscription rejected", monitored, err)
	}
	seen := map[uint32]any{}
	subTimer := time.NewTimer(5 * time.Second)
	defer subTimer.Stop()
	for len(seen) < 2 {
		select {
		case notice := <-notifications:
			if notice.Error != nil {
				t.Fatal(notice.Error)
			}
			change, ok := notice.Value.(*ua.DataChangeNotification)
			if !ok {
				t.Fatalf("wrong underscore subscription sample: %+v", notice)
			}
			for _, item := range change.MonitoredItems {
				if item != nil && item.Value != nil && item.Value.Value != nil {
					seen[item.ClientHandle] = item.Value.Value.Value()
				}
			}
		case <-subTimer.C:
			t.Fatalf("underscore subscription timed out: seen=%+v", seen)
		}
	}
	if seen[1] != uint32(1) || seen[2] != uint32(0xC8000700) {
		t.Fatalf("wrong underscore subscription sample: %+v", seen)
	}
	for _, invalid := range []any{uint32(256), "10"} {
		out, err := client.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{NodeID: ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: fireName})), AttributeID: ua.AttributeIDValue, Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(invalid)}}}})
		if err != nil || out == nil || len(out.Results) != 1 || out.Results[0] == ua.StatusOK {
			t.Fatalf("invalid Fire accepted: %+v %v", out, err)
		}
	}
	out, err := client.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{NodeID: ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: fireExtraName})), AttributeID: ua.AttributeIDValue, Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant("85000600")}}}})
	if err != nil || out == nil || len(out.Results) != 1 || out.Results[0] == ua.StatusOK {
		t.Fatalf("invalid Fire_01 accepted: %+v %v", out, err)
	}
	description, err := client.Read(ctx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{
		{NodeID: ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: fireName})), AttributeID: ua.AttributeIDDescription},
		{NodeID: ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: fireExtraName})), AttributeID: ua.AttributeIDDescription},
	}})
	if err != nil || len(description.Results) != 2 || description.Results[0].Value == nil || !strings.Contains(fmt.Sprint(description.Results[0].Value.Value()), "10(0x0A)=正常") || description.Results[1].Value == nil || !strings.Contains(fmt.Sprint(description.Results[1].Value.Value()), "0x85000600") {
		t.Fatal("manager lost Fire/Fire_01 description", description, err)
	}
	write(name, uint32(42))
	wait("changed input", func() bool {
		v := read(name)
		// Good may carry the Overflow information bit when intermediate changes
		// coalesce. Preserve that bit; it does not make the newest value Bad.
		return uint32(v.Status)&0xC0000000 == 0 && v.Value != nil && v.Value.Value() == uint32(42)
	})
	wait("changed input accepted", func() bool { return state()["revision"] == float64(77) })
	time.Sleep(5 * time.Second)
	write(name, uint32(42))
	// Status/Value subscriptions need not notify timestamp-only changes. The lower's revision proves acceptance.
	wait("equal write refresh", func() bool { return state()["revision"] == float64(78) })
	// Let the previous 15-second deadline pass without updating the other fields.
	time.Sleep(11 * time.Second)
	if status := state(); status["revision"] != float64(78) || status["snapshot_fresh"] != true || status["stale_inputs"] != float64(0) || status["filled_inputs"] != float64(0) || status["send_ready"] != true {
		t.Fatalf("accepted fields must remain ready without recurring writes: %+v", status)
	}
	if v := read(fireName); uint32(v.Status)&0xC0000000 != 0 || v.Value == nil || v.Value.Value() != uint32(1) {
		t.Fatalf("retained Fire input changed without a write: %+v", v)
	}
	if v := read(fireExtraName); uint32(v.Status)&0xC0000000 != 0 || v.Value == nil || v.Value.Value() != uint32(0xC8000700) {
		t.Fatalf("retained Fire_01 input changed without a write: %+v", v)
	}
	var batch []*ua.WriteValue
	for _, name := range names {
		batch = append(batch, &ua.WriteValue{NodeID: ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: name})), AttributeID: ua.AttributeIDValue, Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(values[name])}})
	}
	response, err := client.Write(ctx, &ua.WriteRequest{NodesToWrite: batch})
	if err != nil || response == nil || len(response.Results) != len(batch) {
		t.Fatal("batch", response, err)
	}
	for _, status := range response.Results {
		if status != ua.StatusOK {
			t.Fatalf("parallel batch rejected: %v", status)
		}
	}
	wait("fresh recovery", func() bool { return state()["snapshot_fresh"] == true && state()["revision"] == float64(152) })
	// One OPC Write commits every field atomically; invalid/conflicting retries
	// must preserve the accepted snapshot. This uses no serial worker.
	request, e := json.Marshal(map[string]any{"revision": state()["revision"], "fields": values})
	if e != nil {
		t.Fatal(e)
	}
	write("TransmitSnapshot", string(request))
	wait("atomic mode", func() bool { return state()["input_mode"] == "atomic" })
	revision := state()["revision"]
	reject := func(node string, value any) {
		t.Helper()
		out, err := client.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{NodeID: ua.NewStringNodeID(2, domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: adapter.BusinessNamespaceURI, Identifier: node})), AttributeID: ua.AttributeIDValue, Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(value)}}}})
		if err != nil || out == nil || len(out.Results) != 1 || out.Results[0] == ua.StatusOK {
			t.Fatalf("expected rejected write: %v %v", out, err)
		}
	}
	reject("TransmitSnapshot", string(request))
	reject(name, uint32(99))
	if state()["revision"] != revision {
		t.Fatal("rejected write mutated snapshot")
	}
	values[name] = uint32(55)
	request, _ = json.Marshal(map[string]any{"revision": revision, "fields": values})
	write("TransmitSnapshot", string(request))
	wait("atomic committed", func() bool { return read(name).Value.Value() == uint32(55) })
	if r.routes.TotalPending() != 0 {
		t.Fatal("data writes leaked command reservations")
	}
	t.Log("client -> manager -> Rust: 74 original-name inputs, Fire/Fire_01 5-byte split, input retention beyond the old deadline and default fill policy, equal-value refresh, atomic recovery; no serial worker or hardware")
}
