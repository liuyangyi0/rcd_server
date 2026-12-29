package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadFlagsOverrideDefaults(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load([]string{
		"--data-dir", dir,
		"--opc-listen", "127.0.0.1:14840",
		"--opc-advertise-host", "manager.local",
		"--http-listen", "127.0.0.1:18080",
		"--lower-publishing-interval", "40ms",
		"--lower-sampling-interval", "30ms",
		"--audit-retention", "1080h",
		"--max-audit-rows", "25000",
	})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.DatabasePath != filepath.Join(dir, "manager.db") {
		t.Fatalf("DatabasePath = %q", cfg.DatabasePath)
	}
	if cfg.OPCAdvertiseHost != "manager.local" {
		t.Fatalf("OPCAdvertiseHost = %q", cfg.OPCAdvertiseHost)
	}
	if cfg.AuditRetention != 45*24*time.Hour || cfg.MaxAuditRows != 25000 {
		t.Fatalf("retention=%s max rows=%d", cfg.AuditRetention, cfg.MaxAuditRows)
	}
	if cfg.LowerPublishingInterval != 40*time.Millisecond || cfg.LowerSamplingInterval != 30*time.Millisecond {
		t.Fatalf("lower publishing=%s sampling=%s", cfg.LowerPublishingInterval, cfg.LowerSamplingInterval)
	}
}

func TestValidateRejectsUnboundedSmallAuditLimit(t *testing.T) {
	cfg := Defaults()
	cfg.MaxAuditRows = 999
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() unexpectedly accepted an audit row limit below 1000")
	}
}

func TestValidateRejectsInvalidAddress(t *testing.T) {
	cfg := Defaults()
	cfg.HTTPListen = "missing-port"
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() unexpectedly succeeded")
	}
}

func TestValidateRejectsPendingTimeoutShorterThanOperationTimeout(t *testing.T) {
	cfg := Defaults()
	cfg.CommandTimeout = 10 * time.Second
	cfg.CommandPendingTTL = 5 * time.Second
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() unexpectedly accepted a pending timeout shorter than the operation timeout")
	}
}

func TestServiceArgumentsUseAbsoluteDataDirectory(t *testing.T) {
	cfg := Defaults()
	cfg.DataDir = filepath.Join("relative", "manager-data")
	cfg.OPCPassword = "must-not-be-persisted"
	args, err := cfg.ServiceArguments()
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(args) < 2 || args[0] != "--data-dir" || args[1] != want || !filepath.IsAbs(args[1]) {
		t.Fatalf("service arguments = %#v", args)
	}
	for _, arg := range args {
		if arg == cfg.OPCPassword {
			t.Fatalf("service arguments contain OPC password")
		}
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--lower-publishing-interval 50ms") || !strings.Contains(joined, "--lower-sampling-interval 50ms") {
		t.Fatalf("service arguments omit lower OPC intervals: %s", joined)
	}
}

func TestServiceArgumentsProgrammaticConfigPreservesLocalAndFleetFields(t *testing.T) {
	dir := t.TempDir()
	bindingsPath := filepath.Join(dir, "local-bindings.json")
	fleetPath := filepath.Join(dir, "fleet-sync.json")
	cfg := Defaults()
	cfg.DataDir = dir
	cfg.LocalHostIP = "192.168.10.46"
	cfg.LocalBindingsFile = bindingsPath
	cfg.FleetConfigFile = fleetPath
	// ExplicitFlags is nil for programmatic / env-constructed Config structs.
	args, err := cfg.ServiceArguments()
	if err != nil {
		t.Fatalf("ServiceArguments() error = %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--local-host-ip 192.168.10.46",
		"--local-bindings " + bindingsPath,
		"--fleet-config " + fleetPath,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("programmatic ServiceArguments() = %q, missing %q", joined, want)
		}
	}
}

func TestServiceArgumentsOnlyPersistDataDirAndExplicitFlags(t *testing.T) {
	dir := t.TempDir()
	bindingsPath := filepath.Join(dir, "local-bindings.json")
	fleetPath := filepath.Join(dir, "fleet-sync.json")
	t.Setenv("RCD_MANAGER_OPC_ADVERTISE_HOST", "env-host.local")
	t.Setenv("RCD_MANAGER_HTTP_ALLOWED_HOSTS", "192.168.1.10,manager.local")
	t.Setenv("RCD_MANAGER_LOCAL_HOST_IP", "192.168.10.46")
	t.Setenv("RCD_MANAGER_LOCAL_BINDINGS", bindingsPath)
	t.Setenv("RCD_MANAGER_FLEET_CONFIG", fleetPath)

	// Without explicit flags, ServiceArguments only writes --data-dir so machine
	// env vars like RCD_MANAGER_OPC_ADVERTISE_HOST take effect at service runtime.
	cfg, err := Load([]string{"--data-dir", dir})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !reflect.DeepEqual(cfg.HTTPAllowedHosts, []string{"192.168.1.10", "manager.local"}) {
		t.Fatalf("HTTPAllowedHosts from env = %#v", cfg.HTTPAllowedHosts)
	}
	args, err := cfg.ServiceArguments()
	if err != nil {
		t.Fatalf("ServiceArguments() error = %v", err)
	}
	absDir, _ := filepath.Abs(dir)
	want := []string{"--data-dir", absDir}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("ServiceArguments() = %#v, want %#v", args, want)
	}

	// Explicitly passed flags ARE persisted into ServiceArguments.
	cfgExplicit, err := Load([]string{
		"--data-dir", dir,
		"--opc-advertise-host", "explicit.local",
		"--http-allowed-hosts", "10.0.0.5, app.local:8080",
		"--local-host-ip", "192.168.10.46",
		"--local-bindings", bindingsPath,
		"--fleet-config", fleetPath,
	})
	if err != nil {
		t.Fatalf("Load(explicit) error = %v", err)
	}
	argsExplicit, err := cfgExplicit.ServiceArguments()
	if err != nil {
		t.Fatalf("ServiceArguments(explicit) error = %v", err)
	}
	wantExplicit := []string{
		"--data-dir", absDir,
		"--opc-advertise-host", "explicit.local",
		"--http-allowed-hosts", "10.0.0.5,app.local:8080",
		"--local-host-ip", "192.168.10.46",
		"--local-bindings", bindingsPath,
		"--fleet-config", fleetPath,
	}
	if !reflect.DeepEqual(argsExplicit, wantExplicit) {
		t.Fatalf("ServiceArguments(explicit) = %#v, want %#v", argsExplicit, wantExplicit)
	}
}

func TestLoadReturnsErrorOnInvalidEnvVars(t *testing.T) {
	for _, tc := range []struct {
		key   string
		value string
	}{
		{key: "RCD_MANAGER_DEV", value: "not-a-bool"},
		{key: "RCD_MANAGER_DATA_STALE_THRESHOLD", value: "never"},
		{key: "RCD_MANAGER_AUDIT_RETENTION", value: "forever"},
		{key: "RCD_MANAGER_MAX_AUDIT_ROWS", value: "many"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if _, err := Load(nil); err == nil {
				t.Fatalf("Load() unexpectedly accepted %s=%q", tc.key, tc.value)
			}
		})
	}
}

func TestLoadRejectsUnexpectedPositionalArguments(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"extra"},
		{"--data-dir", dir, "unexpected"},
		{"--opc-listen", "127.0.0.1:14840", "pos1", "pos2"},
	} {
		if _, err := Load(args); err == nil {
			t.Fatalf("Load(%v) unexpectedly accepted positional arguments", args)
		}
	}
}

func TestDataStaleThresholdConfigAndValidation(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load([]string{"--data-dir", dir})
	if err != nil {
		t.Fatalf("Load default error = %v", err)
	}
	if cfg.DataStaleThreshold != 90*time.Second {
		t.Fatalf("default DataStaleThreshold = %s, want 90s", cfg.DataStaleThreshold)
	}

	t.Setenv("RCD_MANAGER_DATA_STALE_THRESHOLD", "45s")
	cfgEnv, err := Load([]string{"--data-dir", dir})
	if err != nil {
		t.Fatalf("Load env error = %v", err)
	}
	if cfgEnv.DataStaleThreshold != 45*time.Second {
		t.Fatalf("env DataStaleThreshold = %s, want 45s", cfgEnv.DataStaleThreshold)
	}

	// Explicit 0 disables stale alarm and overrides env; persisted in ServiceArguments.
	cfgZero, err := Load([]string{"--data-dir", dir, "--data-stale-threshold", "0s"})
	if err != nil {
		t.Fatalf("Load 0s error = %v", err)
	}
	if cfgZero.DataStaleThreshold != 0 {
		t.Fatalf("flag DataStaleThreshold = %s, want 0", cfgZero.DataStaleThreshold)
	}
	args, err := cfgZero.ServiceArguments()
	if err != nil {
		t.Fatal(err)
	}
	absDir, _ := filepath.Abs(dir)
	wantArgs := []string{"--data-dir", absDir, "--data-stale-threshold", "0s"}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("ServiceArguments = %#v, want %#v", args, wantArgs)
	}

	// Negative threshold is rejected.
	if _, err := Load([]string{"--data-dir", dir, "--data-stale-threshold", "-5s"}); err == nil {
		t.Fatal("Load accepted negative data-stale-threshold")
	}
	bad := Defaults()
	bad.DataStaleThreshold = -time.Second
	if err := bad.Validate(); err == nil {
		t.Fatal("Validate accepted negative DataStaleThreshold")
	}
}
