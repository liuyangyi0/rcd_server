//go:build windows

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func IsService() (bool, error) { return svc.IsWindowsService() }

func Run(runner Runner) error {
	return svc.Run(Name, &handler{runner: runner})
}

func RunWithReady(runner ReadyRunner) error {
	return svc.Run(Name, &handler{readyRunner: runner})
}

func Install(extraArgs ...string) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find executable: %w", err)
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect service manager: %w", err)
	}
	defer m.Disconnect()
	if existing, openErr := m.OpenService(Name); openErr == nil {
		existing.Close()
		return fmt.Errorf("service %s is already installed", Name)
	}
	args := append([]string{"run"}, extraArgs...)
	s, err := m.CreateService(Name, executable, mgr.Config{
		DisplayName:      DisplayName,
		Description:      "Aggregates RCD OPC UA servers and exposes a session-aware management endpoint.",
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: true,
	}, args...)
	if err != nil {
		return fmt.Errorf("create service: %w", err)
	}
	return s.Close()
}

func Uninstall() error {
	m, s, err := openService()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	defer s.Close()
	status, queryErr := s.Query()
	if queryErr != nil {
		return fmt.Errorf("query service: %w", queryErr)
	}
	if status.State != svc.Stopped {
		return fmt.Errorf("service must be stopped before uninstall (state %v)", status.State)
	}
	if err := s.Delete(); err != nil {
		return fmt.Errorf("delete service: %w", err)
	}
	return nil
}

func Start() error {
	m, s, err := openService()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	defer s.Close()
	if err := s.Start(); err != nil {
		return fmt.Errorf("start service: %w", err)
	}
	return waitForState(s, svc.Running, 30*time.Second)
}

type serviceController interface {
	Query() (svc.Status, error)
	Control(c svc.Cmd) (svc.Status, error)
}

func Stop() error {
	m, s, err := openService()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	defer s.Close()
	return stopService(s, 30*time.Second, 300*time.Millisecond)
}

func stopService(s serviceController, timeout, pollInterval time.Duration) error {
	status, err := s.Query()
	if err != nil {
		return fmt.Errorf("query service: %w", err)
	}
	switch status.State {
	case svc.Stopped:
		return nil
	case svc.StopPending:
		return waitForStateWithInterval(s, svc.Stopped, timeout, pollInterval)
	default:
		if _, err := s.Control(svc.Stop); err != nil {
			return fmt.Errorf("stop service: %w", err)
		}
		return waitForStateWithInterval(s, svc.Stopped, timeout, pollInterval)
	}
}

func openService() (*mgr.Mgr, *mgr.Service, error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, nil, fmt.Errorf("connect service manager: %w", err)
	}
	s, err := m.OpenService(Name)
	if err != nil {
		m.Disconnect()
		return nil, nil, fmt.Errorf("open service %s: %w", Name, err)
	}
	return m, s, nil
}

func waitForState(s *mgr.Service, target svc.State, timeout time.Duration) error {
	return waitForStateWithInterval(s, target, timeout, 300*time.Millisecond)
}

func waitForStateWithInterval(s serviceController, target svc.State, timeout, pollInterval time.Duration) error {
	if pollInterval <= 0 {
		pollInterval = 300 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		status, err := s.Query()
		if err != nil {
			return fmt.Errorf("query service: %w", err)
		}
		if status.State == target {
			return nil
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(pollInterval)
	}
	return fmt.Errorf("service did not reach state %v within %s", target, timeout)
}

const (
	defaultStopHeartbeatInterval = 2 * time.Second
	defaultStopWaitHintMS        = 10000
	acceptedServiceControls      = svc.AcceptStop | svc.AcceptShutdown | svc.AcceptPreShutdown
)

type handler struct {
	runner            Runner
	readyRunner       ReadyRunner
	heartbeatInterval time.Duration
}

func (h *handler) Execute(_ []string, changes <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)

	if h.readyRunner != nil {
		var checkpoint uint32 = 1
		current := svc.Status{State: svc.StartPending, CheckPoint: checkpoint, WaitHint: defaultStopWaitHintMS}
		status <- current
		readyCh := make(chan struct{})
		var readyOnce sync.Once
		markReady := func() { readyOnce.Do(func() { close(readyCh) }) }
		go func() { done <- h.readyRunner(ctx, markReady) }()

		interval := h.heartbeatInterval
		if interval <= 0 {
			interval = defaultStopHeartbeatInterval
		}
		heartbeat := time.NewTicker(interval)
		started := false
		for !started {
			select {
			case <-readyCh:
				started = true
			case err := <-done:
				heartbeat.Stop()
				if err != nil && !errors.Is(err, context.Canceled) {
					return true, 1
				}
				return false, 0
			case <-heartbeat.C:
				checkpoint++
				current.CheckPoint = checkpoint
				status <- current
			case request, ok := <-changes:
				if !ok {
					changes = nil
					continue
				}
				switch request.Cmd {
				case svc.Interrogate:
					status <- current
				case svc.Stop, svc.Shutdown, svc.PreShutdown:
					heartbeat.Stop()
					return h.waitForStop(cancel, done, changes, status)
				}
			}
		}
		heartbeat.Stop()
	} else {
		status <- svc.Status{State: svc.StartPending}
		go func() { done <- h.runner(ctx) }()
	}

	status <- svc.Status{State: svc.Running, Accepts: acceptedServiceControls}

	for {
		select {
		case err := <-done:
			status <- svc.Status{State: svc.StopPending, CheckPoint: 1, WaitHint: defaultStopWaitHintMS}
			if err != nil && !errors.Is(err, context.Canceled) {
				return true, 1
			}
			return false, 0
		case request, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			switch request.Cmd {
			case svc.Interrogate:
				status <- request.CurrentStatus
			case svc.Stop, svc.Shutdown, svc.PreShutdown:
				return h.waitForStop(cancel, done, changes, status)
			}
		}
	}
}

func (h *handler) waitForStop(cancel context.CancelFunc, done <-chan error, changes <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	var checkpoint uint32 = 1
	current := svc.Status{State: svc.StopPending, CheckPoint: checkpoint, WaitHint: defaultStopWaitHintMS}
	status <- current
	cancel()

	interval := h.heartbeatInterval
	if interval <= 0 {
		interval = defaultStopHeartbeatInterval
	}
	heartbeat := time.NewTicker(interval)
	defer heartbeat.Stop()
	for {
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				return true, 1
			}
			return false, 0
		case <-heartbeat.C:
			checkpoint++
			current.CheckPoint = checkpoint
			status <- current
		case request, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			if request.Cmd == svc.Interrogate {
				status <- current
			}
		}
	}
}
