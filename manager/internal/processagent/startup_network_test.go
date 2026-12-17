package processagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMaintenanceLocalAddressWaitsForExactAssignedIP(t *testing.T) {
	endpoint := "opc.tcp://198.18.0.46:4842"
	var assigned []net.Addr
	lookup := func() ([]net.Addr, error) { return assigned, nil }
	for _, cidr := range []string{"127.0.0.1/8", "198.18.0.58/24"} {
		ip, subnet, _ := net.ParseCIDR(cidr)
		subnet.IP = ip
		assigned = append(assigned, subnet)
	}
	var pending *maintenanceAddressUnavailable
	if err := localMaintenanceAddress(endpoint, lookup); !errors.As(err, &pending) {
		t.Fatalf("same subnet/loopback must not count as target assignment: %v", err)
	}
	ip, subnet, _ := net.ParseCIDR("198.18.0.46/24")
	subnet.IP = ip
	assigned = append(assigned, subnet)
	if err := localMaintenanceAddress(endpoint, lookup); err != nil {
		t.Fatalf("address appeared but startup is still blocked: %v", err)
	}
	for _, endpoint := range []string{"opc.tcp://127.0.0.1:4842", "opc.tcp://[::1]:4842"} {
		if err := localMaintenanceAddress(endpoint, func() ([]net.Addr, error) {
			t.Fatal("loopback must not depend on external interfaces")
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := localMaintenanceAddress(endpoint, func() ([]net.Addr, error) { return nil, errors.New("temporary enumeration failure") }); !errors.As(err, &pending) {
		t.Fatalf("interface enumeration failure should wait without dialing: %v", err)
	}
}

func TestStartupNetworkWaitRetriesOnlyAddressReadiness(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&output, nil))
	checks, launches := 0, 0
	err := waitForLocalMaintenance(context.Background(), func() error {
		checks++
		if checks <= 5 {
			return fmt.Errorf("startup: %w", &maintenanceAddressUnavailable{"opc.tcp://198.18.0.46:4842", errors.New("not assigned")})
		}
		launches++
		return nil
	}, time.Millisecond, logger)
	if err != nil || launches != 1 || checks != 6 {
		t.Fatalf("must launch once after readiness: checks=%d launches=%d err=%v", checks, launches, err)
	}
	if strings.Count(output.String(), "waiting for local maintenance address") != 1 {
		t.Fatalf("waiting must not flood logs: %s", output.String())
	}
	for _, permanent := range []error{errors.New("invalid config"), errors.New("state corrupt"), errors.New("lock busy"), errors.New("listener busy")} {
		checks = 0
		err = waitForLocalMaintenance(context.Background(), func() error { checks++; return permanent }, time.Hour, logger)
		if err != permanent || checks != 1 {
			t.Fatalf("permanent error retried: %v, checks=%d", err, checks)
		}
	}
}

func TestStartupNetworkWaitCancellationDoesNotLaunch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	checks := 0
	err := waitForLocalMaintenance(ctx, func() error {
		checks++
		cancel()
		return &maintenanceAddressUnavailable{"opc.tcp://198.18.0.46:4842", errors.New("absent")}
	}, time.Hour, slog.Default())
	if !errors.Is(err, context.Canceled) || checks != 1 {
		t.Fatalf("cancellation must interrupt the wait: checks=%d err=%v", checks, err)
	}
	err = waitForLocalMaintenance(ctx, func() error { t.Fatal("canceled startup executed"); return nil }, time.Millisecond, slog.Default())
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestMissingAddressDoesNotHidePermanentConfigurationErrors(t *testing.T) {
	fixture := configFixture(t)
	fixture.Communicate = true
	fixture.GatewayInstanceID = "communication-test"
	fixture.MaintenanceEndpoint = "opc.tcp://198.18.0.46:4842"
	for _, endpoint := range []string{"opc.tcp://0.0.0.0:4842", "opc.tcp://224.0.0.1:4842", "opc.tcp://255.255.255.255:4842", "opc.tcp://localhost:4842", "opc.tcp://198.18.0.46:0"} {
		cfg := fixture
		cfg.MaintenanceEndpoint = endpoint
		_, err := cfg.normalized()
		var pending *maintenanceAddressUnavailable
		if err == nil || errors.As(err, &pending) {
			t.Fatalf("malformed config must fail immediately: %s %v", endpoint, err)
		}
	}
	fixture.StartTimeout = -time.Second
	_, err := fixture.normalized()
	var pending *maintenanceAddressUnavailable
	if err == nil || errors.As(err, &pending) {
		t.Fatalf("bad timeout must not wait for network: %v", err)
	}
	if _, err := os.Stat(fixture.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("configuration validation touched supervisor state")
	}
}

func TestExplicitLoopbackTransportPreservesMaintenanceIdentity(t *testing.T) {
	cfg := configFixture(t)
	cfg.Communicate = true
	cfg.LocalHostIP = "198.18.0.46"
	cfg.GatewayInstanceID = "communication-test"
	cfg.MaintenanceEndpoint = "opc.tcp://198.18.0.46:4842"
	cfg.ReadyAddress = "198.18.0.46:4842"
	actual, err := cfg.normalized()
	if err != nil {
		t.Fatal(err)
	}
	if actual.MaintenanceEndpoint != cfg.MaintenanceEndpoint || actual.ReadyAddress != cfg.ReadyAddress {
		t.Fatal("local transport must not rewrite durable maintenance identity")
	}
	// An explicitly different machine never gets the local exemption.
	cfg.LocalHostIP = "198.18.0.58"
	_, err = cfg.normalized()
	var absent *maintenanceAddressUnavailable
	if !errors.As(err, &absent) {
		t.Fatalf("remote endpoint was treated as local: %v", err)
	}
}
