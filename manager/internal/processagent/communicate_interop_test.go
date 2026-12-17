//go:build linux

package processagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"rcd_manager/internal/domain"
)

// Explicit test binary, temporary files and loopback ports only. No serial task
// is enabled. The installed communication service and its Agent are never used.
func TestCommunicationSafeRestartRealProcess(t *testing.T) {
	binary := os.Getenv("RCD_COMMUNICATE_BINARY")
	if binary == "" {
		t.Skip("requires isolated communication binary")
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".rcd-host-control"), 0o750); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "rcd_communicate")
	bytes, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, bytes, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	config, err := os.ReadFile("../../../communicate/examples/unit1-receiver.toml")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(config), "port = 14842", fmt.Sprintf("port = %d", port), 1)
	if regexp.MustCompile(`(?m)^\s*(?:enabled|transmit_enabled)\s*=\s*true\b`).MatchString(text) {
		t.Fatal("serial must remain disabled")
	}
	path := filepath.Join(root, "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	points, err := os.ReadFile("../../../communicate/examples/unit1-receiver.csv")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "unit1-receiver.csv"), points, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"state", "pki", "logs"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := Load([]string{"--instance-id", "communication-agent-test", "--executable", bin, "--work-dir", root, "--data-dir", filepath.Join(root, "agent"),
		"--http-listen", "127.0.0.1:0", "--communicate-config-file", path, "--lower-state-dir", filepath.Join(root, "state"), "--lower-pki-dir", filepath.Join(root, "pki"), "--lower-log-dir", filepath.Join(root, "logs"),
		"--host-release-dir", root, "--maintenance-endpoint", fmt.Sprintf("opc.tcp://127.0.0.1:%d", port), "--gateway-instance-id", "unit1-receiver", "--ready-address", fmt.Sprintf("127.0.0.1:%d", port)})
	if err != nil {
		t.Fatal(err)
	}
	cfg.StartGrace = 100 * time.Millisecond
	cfg.StartTimeout = 30 * time.Second
	s := newTestSupervisor(t, cfg)
	deadline := time.Now().Add(45 * time.Second)
	for s.Snapshot().State != "running" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if s.Snapshot().State != "running" {
		t.Fatalf("startup: %+v", s.Snapshot())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	before, err := s.maintenancePeer.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	oldPID := s.Snapshot().PID
	text += "\n# saved configuration for isolated restart test\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(text))
	expected := hex.EncodeToString(hash[:])
	raw, _ := json.Marshal(map[string]string{"config.toml": expected})
	req := safeRequest(s, "restart", "manager-test")
	req.ConfigurationGuard = string(raw)
	if _, err := s.SubmitLifecycle(req); err != nil {
		t.Fatal(err)
	}
	result := waitCommunicationOperation(t, s, req)
	if result.State != "succeeded" || s.Snapshot().PID == oldPID {
		t.Fatalf("restart failed: %+v", result)
	}
	after, err := s.maintenancePeer.Read(ctx)
	if err != nil || after.Active || before.BootID == after.BootID {
		t.Fatalf("fence not released/new boot: %+v %v", after, err)
	}
	newPID := s.Snapshot().PID
	if _, err := s.SubmitLifecycle(req); err != nil {
		t.Fatal(err)
	}
	if s.Snapshot().PID != newPID {
		t.Fatal("duplicate request restarted child")
	}
	if err := os.WriteFile(path, []byte(text+"\n# externally changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := safeRequest(s, "restart", "manager-test")
	stale.ConfigurationGuard = string(raw)
	if _, err := s.SubmitLifecycle(stale); err != nil {
		t.Fatal(err)
	}
	if result := waitCommunicationOperation(t, s, stale); result.State != "failed" || s.Snapshot().PID != newPID {
		t.Fatalf("stale config must fail before stop: %+v", result)
	}
	validText := text + "\n# externally changed\n"
	for _, scenario := range []string{"changed_opc_binding", "pending_configuration_intent"} {
		t.Run(scenario, func(t *testing.T) {
			candidate := validText
			if scenario == "changed_opc_binding" {
				candidate = strings.Replace(validText, "allow_anonymous_none = true", "allow_anonymous_none = false", 1)
				if err := os.WriteFile(path, []byte(candidate), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.WriteFile(path, []byte(validText), 0o600) })
			} else {
				before := map[string]string{"config_toml": candidate, "points_csv": string(points)}
				after := map[string]string{"config_toml": candidate + "\n# another accepted save not applied\n", "points_csv": string(points)}
				intent, _ := json.Marshal(map[string]any{"version": 1, "before": before, "after": after})
				pending := filepath.Join(root, ".rcd-config-set.pending.json")
				if err := os.WriteFile(pending, intent, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(pending) })
			}
			sum := sha256.Sum256([]byte(candidate))
			guard, _ := json.Marshal(map[string]string{"config.toml": hex.EncodeToString(sum[:])})
			rejected := safeRequest(s, "restart", "manager-test")
			rejected.ConfigurationGuard = string(guard)
			if _, err := s.SubmitLifecycle(rejected); err != nil {
				t.Fatal(err)
			}
			result := waitCommunicationOperation(t, s, rejected)
			if result.State != "failed" || s.Snapshot().PID != newPID {
				t.Fatalf("precondition must fail before stopping original process: %+v", result)
			}
			fence, err := s.maintenancePeer.Read(context.Background())
			if err != nil || fence.Active || fence.BootID != after.BootID {
				t.Fatalf("original boot must be running and released: %+v %v", fence, err)
			}
		})
	}
}
func waitCommunicationOperation(t *testing.T, s *Supervisor, req domain.ProcessActionRequest) domain.ProcessOperation {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if value, ok := s.Operation(req.RequestID); ok && (value.Terminal() || value.State == "unknown") {
			return value
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("communication lifecycle timed out: %+v", s.Snapshot())
	return domain.ProcessOperation{}
}
