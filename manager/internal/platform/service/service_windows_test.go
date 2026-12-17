//go:build windows

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

func TestServiceHandlerSendsStopPendingHeartbeatsAndHandlesInterrogate(t *testing.T) {
	release := make(chan struct{})
	h := &handler{
		heartbeatInterval: 15 * time.Millisecond,
		runner: func(ctx context.Context) error {
			<-ctx.Done()
			<-release
			return nil
		},
	}

	changes := make(chan svc.ChangeRequest, 4)
	status := make(chan svc.Status, 32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Execute(nil, changes, status)
	}()

	// Expect StartPending then Running.
	first := <-status
	second := <-status
	if first.State != svc.StartPending || second.State != svc.Running {
		t.Fatalf("startup states = %v, %v", first.State, second.State)
	}

	// Trigger Stop and wait for initial StopPending + heartbeat + Interrogate response.
	changes <- svc.ChangeRequest{Cmd: svc.Stop}
	stop1 := <-status
	if stop1.State != svc.StopPending || stop1.CheckPoint != 1 || stop1.WaitHint == 0 {
		t.Fatalf("first StopPending = %+v", stop1)
	}

	// Wait for at least one periodic checkpoint increment.
	deadline := time.After(time.Second)
	var latest svc.Status
	for latest.CheckPoint < 2 {
		select {
		case latest = <-status:
			if latest.State != svc.StopPending {
				t.Fatalf("unexpected state during stop = %+v", latest)
			}
		case <-deadline:
			t.Fatalf("did not receive StopPending heartbeat checkpoint; latest=%+v", latest)
		}
	}

	// Interrogate while stopping must reply with StopPending and current checkpoint.
	changes <- svc.ChangeRequest{Cmd: svc.Interrogate}
	select {
	case reply := <-status:
		if reply.State != svc.StopPending || reply.CheckPoint < latest.CheckPoint || reply.WaitHint == 0 {
			t.Fatalf("interrogate reply during stop = %+v, latest=%+v", reply, latest)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Interrogate response during StopPending")
	}

	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Execute did not exit after runner returned")
	}
}

func TestServiceHandlerWaitsForReadyAndHandlesPreShutdownAndClosedChanges(t *testing.T) {
	allowReady := make(chan struct{})
	releaseStop := make(chan struct{})
	h := &handler{
		heartbeatInterval: 15 * time.Millisecond,
		readyRunner: func(ctx context.Context, ready func()) error {
			<-allowReady
			ready()
			<-ctx.Done()
			<-releaseStop
			return nil
		},
	}

	changes := make(chan svc.ChangeRequest, 4)
	status := make(chan svc.Status, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Execute(nil, changes, status)
	}()

	first := <-status
	if first.State != svc.StartPending || first.CheckPoint != 1 || first.WaitHint == 0 {
		t.Fatalf("first status = %+v, want StartPending", first)
	}

	// Wait for a StartPending heartbeat before signaling ready.
	deadline := time.After(time.Second)
	var latest svc.Status
	for latest.CheckPoint < 2 {
		select {
		case latest = <-status:
			if latest.State != svc.StartPending {
				t.Fatalf("unexpected state before ready = %+v", latest)
			}
		case <-deadline:
			t.Fatalf("did not receive StartPending heartbeat; latest=%+v", latest)
		}
	}

	close(allowReady)
	var running svc.Status
	deadline = time.After(time.Second)
	for running.State != svc.Running {
		select {
		case running = <-status:
		case <-deadline:
			t.Fatalf("did not transition to Running; last=%+v", running)
		}
	}
	if running.Accepts&svc.AcceptPreShutdown == 0 || running.Accepts&svc.AcceptStop == 0 || running.Accepts&svc.AcceptShutdown == 0 {
		t.Fatalf("Running accepts = %v, want Stop|Shutdown|PreShutdown", running.Accepts)
	}

	// Trigger PreShutdown and close changes immediately to verify waitForStop
	// disables the closed channel instead of busy-looping.
	changes <- svc.ChangeRequest{Cmd: svc.PreShutdown}
	close(changes)
	stopStatus := <-status
	if stopStatus.State != svc.StopPending {
		t.Fatalf("status after PreShutdown = %+v, want StopPending", stopStatus)
	}
	close(releaseStop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Execute did not exit after PreShutdown")
	}
}

func TestServiceHandlerFailsStartupWithoutReportingRunning(t *testing.T) {
	h := &handler{
		heartbeatInterval: 15 * time.Millisecond,
		readyRunner: func(context.Context, func()) error {
			return errors.New("bind failed")
		},
	}

	changes := make(chan svc.ChangeRequest, 2)
	status := make(chan svc.Status, 16)
	svcSpecific, exitCode := h.Execute(nil, changes, status)
	if !svcSpecific || exitCode != 1 {
		t.Fatalf("Execute() = (%v, %d), want (true, 1)", svcSpecific, exitCode)
	}
	close(status)
	for st := range status {
		if st.State == svc.Running {
			t.Fatalf("reported Running despite startup error: %+v", st)
		}
	}
}

func TestServiceHandlerHandlesClosedChangesWhileRunning(t *testing.T) {
	finish := make(chan struct{})
	h := &handler{
		runner: func(context.Context) error {
			<-finish
			return nil
		},
	}

	changes := make(chan svc.ChangeRequest)
	status := make(chan svc.Status, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Execute(nil, changes, status)
	}()

	<-status // StartPending
	<-status // Running
	close(changes)
	time.Sleep(20 * time.Millisecond)
	close(finish)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Execute did not exit cleanly after closed changes channel")
	}
}

type fakeServiceController struct {
	states       []svc.State
	queryIndex   int
	controlCalls int
	controlErr   error
}

func (f *fakeServiceController) Query() (svc.Status, error) {
	idx := f.queryIndex
	if idx >= len(f.states) {
		idx = len(f.states) - 1
	}
	f.queryIndex++
	return svc.Status{State: f.states[idx]}, nil
}

func (f *fakeServiceController) Control(c svc.Cmd) (svc.Status, error) {
	f.controlCalls++
	if f.controlErr != nil {
		return svc.Status{}, f.controlErr
	}
	return svc.Status{State: svc.StopPending}, nil
}

func TestStopServiceWaitsDirectlyWhenAlreadyStopPending(t *testing.T) {
	t.Run("StopPending skips Control(Stop) and waits for Stopped", func(t *testing.T) {
		ctrl := &fakeServiceController{
			states:     []svc.State{svc.StopPending, svc.StopPending, svc.Stopped},
			controlErr: errors.New("Control(Stop) must not be called when already StopPending"),
		}
		if err := stopService(ctrl, time.Second, 5*time.Millisecond); err != nil {
			t.Fatalf("stopService(StopPending) err = %v", err)
		}
		if ctrl.controlCalls != 0 {
			t.Fatalf("Control calls = %d, want 0", ctrl.controlCalls)
		}
	})

	t.Run("Already Stopped returns nil without Control", func(t *testing.T) {
		ctrl := &fakeServiceController{
			states:     []svc.State{svc.Stopped},
			controlErr: errors.New("Control(Stop) must not be called when already Stopped"),
		}
		if err := stopService(ctrl, time.Second, 5*time.Millisecond); err != nil {
			t.Fatalf("stopService(Stopped) err = %v", err)
		}
		if ctrl.controlCalls != 0 {
			t.Fatalf("Control calls = %d, want 0", ctrl.controlCalls)
		}
	})

	t.Run("Running sends Control(Stop) and waits for Stopped", func(t *testing.T) {
		ctrl := &fakeServiceController{
			states: []svc.State{svc.Running, svc.StopPending, svc.Stopped},
		}
		if err := stopService(ctrl, time.Second, 5*time.Millisecond); err != nil {
			t.Fatalf("stopService(Running) err = %v", err)
		}
		if ctrl.controlCalls != 1 {
			t.Fatalf("Control calls = %d, want 1", ctrl.controlCalls)
		}
	})
}
