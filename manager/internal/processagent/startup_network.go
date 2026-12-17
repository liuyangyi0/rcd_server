package processagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"time"
)

// This error is only retryable before the supervisor acquires state/starts a
// child. An unavailable NIC at boot is not a malformed configuration.
type maintenanceAddressUnavailable struct {
	endpoint string
	cause    error
}

func (e *maintenanceAddressUnavailable) Error() string {
	return fmt.Sprintf("maintenance address is not ready on this host: %s (%v)", e.endpoint, e.cause)
}

func localMaintenanceAddress(endpoint string, addresses func() ([]net.Addr, error)) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.Equal(net.IPv4bcast) {
		return errors.New("maintenance address must be an explicit unicast IP")
	}
	if ip.IsLoopback() {
		return nil
	}
	all, err := addresses()
	if err != nil {
		return &maintenanceAddressUnavailable{endpoint, err}
	}
	for _, address := range all {
		if own, _, err := net.ParseCIDR(address.String()); err == nil && own.Equal(ip) {
			return nil
		}
	}
	return &maintenanceAddressUnavailable{endpoint, errors.New("configured IP has not been assigned to a local interface")}
}

// RunCommand keeps one Agent process alive while a fixed local NIC address is
// absent. Load/Run/New all validate before side effects; repeating only this
// typed startup error cannot replay a lifecycle job or a child start. Do not
// retry transport, state, lock, listener or supervisor errors here.
func RunCommand(ctx context.Context, args []string) error {
	err := waitForLocalMaintenance(ctx, func() error {
		cfg, err := Load(args)
		if err != nil {
			return err
		}
		return Run(ctx, cfg)
	}, 2*time.Second, slog.Default())
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return err
}

func waitForLocalMaintenance(ctx context.Context, start func() error, interval time.Duration, logger *slog.Logger) error {
	var lastWarning time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := start()
		var unavailable *maintenanceAddressUnavailable
		if !errors.As(err, &unavailable) {
			return err
		}
		if lastWarning.IsZero() || time.Since(lastWarning) >= time.Minute {
			logger.Warn("waiting for local maintenance address; child not started; check NIC address if this persists", "error", err)
			lastWarning = time.Now()
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
