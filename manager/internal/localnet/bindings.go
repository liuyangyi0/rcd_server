package localnet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
)

// Bindings is installed per machine, separately from the shared remote address
// book. Its keys are immutable identities, never display names or IP suffixes.
type Bindings struct {
	SchemaVersion int               `json:"schema_version"`
	Sources       map[string]string `json:"sources"`
	Agents        map[string]string `json:"agents"`
	PlatformURL   string            `json:"platform_url,omitempty"`
}

var bindingID = regexp.MustCompile(`^[A-Za-z0-9:_.-]{1,128}$`)

func ValidateLoopback(raw, scheme string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid local endpoint")
	}
	ip := net.ParseIP(u.Hostname())
	port, portErr := strconv.Atoi(u.Port())
	if u.Scheme != scheme || ip == nil || !ip.IsLoopback() || portErr != nil || port < 1 || port > 65535 || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("local endpoint must use %s, an explicit loopback IP and port", scheme)
	}
	return nil
}

func (b Bindings) Validate() error {
	if b.SchemaVersion != 1 || len(b.Sources) > 20 || len(b.Agents) > 20 {
		return fmt.Errorf("invalid local bindings version or capacity")
	}
	for _, group := range []struct {
		items  map[string]string
		scheme string
	}{{b.Sources, "opc.tcp"}, {b.Agents, "http"}} {
		seen := map[string]bool{}
		for id, endpoint := range group.items {
			if !bindingID.MatchString(id) || seen[endpoint] {
				return fmt.Errorf("invalid or duplicate local identity binding")
			}
			if err := ValidateLoopback(endpoint, group.scheme); err != nil {
				return err
			}
			seen[endpoint] = true
		}
	}
	if b.PlatformURL != "" {
		return ValidateLoopback(b.PlatformURL, "http")
	}
	return nil
}

func LoadBindings(path string) (Bindings, error) {
	var b Bindings
	if path == "" {
		return b, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return b, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil || len(raw) > 16384 {
		return b, fmt.Errorf("local bindings unreadable or too large")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err = d.Decode(&b); err != nil {
		return b, err
	}
	if d.Decode(new(any)) != io.EOF {
		return b, fmt.Errorf("trailing local bindings content")
	}
	return b, b.Validate()
}
