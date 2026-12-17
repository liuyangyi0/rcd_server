// Package localnet separates a machine's public identity from its local transport.
// The address is explicitly installed per host, never inferred from live NICs.
package localnet

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

func Validate(host string) error {
	if host == "" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.Equal(net.IPv4bcast) {
		return fmt.Errorf("local-host-ip must be an explicit unicast IP")
	}
	return nil
}

func matches(host, local string) bool {
	a, b := net.ParseIP(host), net.ParseIP(local)
	return a != nil && b != nil && a.Equal(b)
}

func Address(address, local string) string {
	host, port, err := net.SplitHostPort(address)
	if err == nil && matches(host, local) {
		return net.JoinHostPort("127.0.0.1", port)
	}
	return address
}

// Endpoint only rewrites the explicitly configured host. Remote source IDs,
// credentials, paths and ports remain unchanged; this is not a failover policy.
func Endpoint(endpoint, local string) string {
	u, err := url.Parse(endpoint)
	if err != nil || !matches(u.Hostname(), local) {
		return endpoint
	}
	if u.Port() == "" {
		u.Host = "127.0.0.1"
	} else {
		u.Host = net.JoinHostPort("127.0.0.1", u.Port())
	}
	return u.String()
}

// Transport preserves HTTP Host and TLS identity while only changing the TCP
// destination. It does not consult proxies, DNS aliases, or current NIC state.
func Transport(local string) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, Address(address, local))
	}
	return t
}
