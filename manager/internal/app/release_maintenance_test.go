package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"rcd_manager/internal/domain"
)

func TestManagerReleaseFencePersistsAndDrainsWithoutChangingReads(t *testing.T) {
	r := seededRuntime(t)
	r.options.DataDir = t.TempDir()
	if err := r.loadReleaseState("manager-test"); err != nil {
		t.Fatal(err)
	}
	if err := r.openSession("client"); err != nil {
		t.Fatal(err)
	}
	before := r.ReadSample("client", testKey("KKS001"))
	pending, err := r.routes.BeginCommand("client", "line", "COM1", "Write")
	if err != nil {
		t.Fatal(err)
	}
	v, err := r.changeRelease(managerReleaseRequest{"enter", "manager-test", "release-1", 1})
	if err != nil || !v.Active || v.Drained || v.PendingCommands != 1 {
		t.Fatalf("enter: %+v %v", v, err)
	}
	status, err := r.WriteCommand(context.Background(), "client", testKey("COM1_Send"), "44 08")
	if err == nil || status != domain.StatusBadWaitingForResponse {
		t.Fatalf("new command admitted: %#x %v", status, err)
	}
	if after := r.ReadSample("client", testKey("KKS001")); after.StatusCode != before.StatusCode {
		t.Fatal("maintenance changed reads")
	}
	if _, err = r.changeRelease(managerReleaseRequest{"complete", "manager-test", "release-1", v.Revision}); err == nil {
		t.Fatal("completed before drain")
	}
	if _, err = r.routes.FinishCommand(pending.ID, domain.CommandFailed, domain.StatusBadTimeout, "test"); err != nil {
		t.Fatal(err)
	}
	r.releaseDispatches.Add(1)
	if r.releaseSnapshot().Drained {
		t.Fatal("dispatch ignored")
	}
	r.releaseDispatches.Add(-1)
	if !r.releaseSnapshot().Drained {
		t.Fatal("not drained")
	}
	if err = r.loadReleaseState("manager-test"); err != nil || !r.release.Active {
		t.Fatalf("restart fence lost: %v", err)
	}
	if _, err = r.changeRelease(managerReleaseRequest{"enter", "manager-test", "another", r.release.Revision}); err == nil {
		t.Fatal("new id bypassed fence")
	}
	v, err = r.changeRelease(managerReleaseRequest{"complete", "manager-test", "release-1", r.release.Revision})
	if err != nil || v.Active {
		t.Fatalf("complete: %+v %v", v, err)
	}
	if _, err = r.changeRelease(managerReleaseRequest{"enter", "manager-test", "release-1", v.Revision}); !errors.Is(err, domain.ErrRevisionConflict) {
		t.Fatalf("replay: %v", err)
	}
}

func TestManagerReleaseFenceRefusesCorruptStateAndDistinguishesCommitErrors(t *testing.T) {
	r := seededRuntime(t)
	validDir := t.TempDir()
	r.options.DataDir = validDir
	if err := r.loadReleaseState("m"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(validDir, "release-maintenance.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.loadReleaseState("m"); err == nil {
		t.Fatal("ignored broken fence")
	}
	// Pre-rename persistence failure must not leave half-mutated Active=true
	// state in memory that deadlocks subsequent enter/complete retries.
	r.options.DataDir = filepath.Join(validDir, "missing")
	if v, err := r.changeRelease(managerReleaseRequest{"enter", "m", "job-before-rename", 1}); err == nil || v.Active || r.release.Active || r.release.Revision != 1 || r.release.DeploymentID != "" {
		t.Fatalf("pre-rename failure mutated release state: snap=%+v state=%+v err=%v", v, r.release, err)
	}
	// Once storage is available again, the same deployment can enter cleanly.
	r.options.DataDir = validDir
	if err := os.Remove(filepath.Join(validDir, "release-maintenance.json")); err != nil {
		t.Fatal(err)
	}
	// Post-rename dir.Sync failure must fail closed AND commit full next state
	// (DeploymentID + Revision) so the same deployment can complete cleanly.
	r.releaseStateSaver = func(v managerReleaseState) error {
		if err := r.saveReleaseState(v); err != nil {
			return err
		}
		return &releaseStateCommitError{err: errors.New("injected dir.Sync failure")}
	}
	snap, err := r.changeRelease(managerReleaseRequest{"enter", "m", "job-sync", 1})
	if err == nil || !snap.Active || snap.DeploymentID != "job-sync" || snap.Revision != 2 {
		t.Fatalf("post-rename sync failure did not fail closed with full next state: snap=%+v err=%v", snap, err)
	}
	r.releaseStateSaver = nil
	completed, err := r.changeRelease(managerReleaseRequest{"complete", "m", "job-sync", snap.Revision})
	if err != nil || completed.Active || completed.Revision != 3 {
		t.Fatalf("same deployment could not complete after dir.Sync failure: snap=%+v err=%v", completed, err)
	}
}
