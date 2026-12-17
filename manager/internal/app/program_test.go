package app

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"rcd_manager/internal/config"
)

func TestRunProgramWithReadyFailsSynchronouslyWhenOPCPortOccupied(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy OPC port: %v", err)
	}
	defer occupied.Close()

	dataDir := t.TempDir()
	cfg := config.Defaults()
	cfg.DataDir = dataDir
	cfg.DatabasePath = filepath.Join(dataDir, "manager.db")
	cfg.PKIDir = filepath.Join(dataDir, "pki")
	cfg.LogDir = filepath.Join(dataDir, "logs")
	cfg.HTTPListen = "127.0.0.1:0"
	cfg.OPCListen = occupied.Addr().String()
	cfg.OPCAdvertiseHost = "127.0.0.1"
	cfg.ShutdownTimeout = 2 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var readyCalled atomic.Bool
	runErr := RunProgramWithReady(ctx, cfg, func() {
		readyCalled.Store(true)
	})
	if runErr == nil {
		t.Fatal("RunProgramWithReady() unexpectedly succeeded while OPC port was occupied")
	}
	if readyCalled.Load() {
		t.Fatal("onReady() was invoked despite OPC TCP port bind failure")
	}
}
