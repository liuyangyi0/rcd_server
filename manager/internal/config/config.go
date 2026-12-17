package config

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultOPCListen  = "0.0.0.0:4840"
	DefaultHTTPListen = "0.0.0.0:8080"
)

// Config contains process-level settings. Groups and lower OPC sources live in SQLite
// so they can be changed without restarting the service.
type Config struct {
	DataDir             string
	DatabasePath        string
	PKIDir              string
	LogDir              string
	OPCListen           string
	OPCAdvertiseHost    string
	OPCUsername         string
	OPCPassword         string
	HTTPListen          string
	HTTPAllowedHosts    []string
	CommandTimeout      time.Duration
	CommandPendingTTL   time.Duration
	DataStaleThreshold  time.Duration
	ShutdownTimeout     time.Duration
	AuditRetention      time.Duration
	MaxAuditRows        int
	MaxSources          int
	MaxUpstreamSessions int
	Development         bool
	ExplicitFlags       map[string]bool
}

func Defaults() Config {
	dataDir := defaultDataDir()
	host, _ := os.Hostname()
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}
	return Config{
		DataDir:             dataDir,
		DatabasePath:        filepath.Join(dataDir, "manager.db"),
		PKIDir:              filepath.Join(dataDir, "pki"),
		LogDir:              filepath.Join(dataDir, "logs"),
		OPCListen:           DefaultOPCListen,
		OPCAdvertiseHost:    host,
		OPCUsername:         "user1",
		OPCPassword:         "pwd",
		HTTPListen:          DefaultHTTPListen,
		CommandTimeout:      5 * time.Second,
		CommandPendingTTL:   30 * time.Second,
		DataStaleThreshold:  90 * time.Second,
		ShutdownTimeout:     15 * time.Second,
		AuditRetention:      90 * 24 * time.Hour,
		MaxAuditRows:        100000,
		MaxSources:          20,
		MaxUpstreamSessions: 10,
	}
}

// Load reads environment variables and then command-line flags. Flags take precedence.
func Load(args []string) (Config, error) {
	cfg := Defaults()
	if err := applyEnv(&cfg); err != nil {
		return Config{}, err
	}

	httpAllowedHostsRaw := strings.Join(cfg.HTTPAllowedHosts, ",")
	fs := flag.NewFlagSet("rcd-manager", flag.ContinueOnError)
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "directory for database, logs and PKI")
	fs.StringVar(&cfg.OPCListen, "opc-listen", cfg.OPCListen, "OPC UA listen address")
	fs.StringVar(&cfg.OPCAdvertiseHost, "opc-advertise-host", cfg.OPCAdvertiseHost, "host advertised in OPC UA endpoint URLs")
	fs.StringVar(&cfg.OPCUsername, "opc-username", cfg.OPCUsername, "legacy-compatible OPC username (anonymous access remains enabled)")
	fs.StringVar(&cfg.HTTPListen, "http-listen", cfg.HTTPListen, "HTTP listen address")
	fs.StringVar(&httpAllowedHostsRaw, "http-allowed-hosts", httpAllowedHostsRaw, "optional comma-separated HTTP Host allowlist (empty allows all hosts)")
	fs.DurationVar(&cfg.CommandTimeout, "command-timeout", cfg.CommandTimeout, "downstream OPC method/write timeout")
	fs.DurationVar(&cfg.CommandPendingTTL, "command-pending-timeout", cfg.CommandPendingTTL, "maximum time a _Send command locks source selection")
	fs.DurationVar(&cfg.DataStaleThreshold, "data-stale-threshold", cfg.DataStaleThreshold, "duration without new data before raising source.data_stale (0 disables)")
	fs.DurationVar(&cfg.ShutdownTimeout, "shutdown-timeout", cfg.ShutdownTimeout, "graceful shutdown timeout")
	fs.DurationVar(&cfg.AuditRetention, "audit-retention", cfg.AuditRetention, "retention period for command, management and source-state history")
	fs.IntVar(&cfg.MaxAuditRows, "max-audit-rows", cfg.MaxAuditRows, "maximum rows retained per operational history table")
	fs.BoolVar(&cfg.Development, "dev", cfg.Development, "enable development diagnostics")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})
	cfg.ExplicitFlags = explicit
	if explicit["http-allowed-hosts"] {
		cfg.HTTPAllowedHosts = parseCommaList(httpAllowedHostsRaw)
	}

	cfg.DataDir = filepath.Clean(cfg.DataDir)
	cfg.DatabasePath = filepath.Join(cfg.DataDir, "manager.db")
	cfg.PKIDir = filepath.Join(cfg.DataDir, "pki")
	cfg.LogDir = filepath.Join(cfg.DataDir, "logs")
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("data directory is required")
	}
	if err := validateListen("OPC", c.OPCListen); err != nil {
		return err
	}
	if err := validateListen("HTTP", c.HTTPListen); err != nil {
		return err
	}
	if strings.TrimSpace(c.OPCAdvertiseHost) == "" {
		return errors.New("OPC advertise host is required")
	}
	if c.CommandTimeout <= 0 || c.CommandPendingTTL <= 0 || c.ShutdownTimeout <= 0 || c.AuditRetention <= 0 {
		return errors.New("timeouts must be positive")
	}
	if c.DataStaleThreshold < 0 {
		return errors.New("data stale threshold must be non-negative")
	}
	if c.MaxAuditRows < 1000 {
		return errors.New("maximum audit rows must be at least 1000")
	}
	if c.CommandPendingTTL < c.CommandTimeout {
		return errors.New("command pending timeout must be greater than or equal to command timeout")
	}
	if c.MaxSources <= 0 || c.MaxUpstreamSessions <= 0 {
		return errors.New("capacity limits must be positive")
	}
	return nil
}

func (c Config) EnsureDirectories() error {
	for _, dir := range []string{c.DataDir, c.PKIDir, c.LogDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	return nil
}

// ServiceArguments returns an explicit, working-directory-independent command
// line for the Windows Service Control Manager. Only --data-dir and flags
// explicitly supplied to service install are persisted so machine-level
// environment variables (such as RCD_MANAGER_OPC_ADVERTISE_HOST) remain
// effective unless overridden on the command line. Passwords are intentionally
// never included.
func (c Config) ServiceArguments() ([]string, error) {
	dataDir, err := filepath.Abs(c.DataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve service data directory: %w", err)
	}
	args := []string{"--data-dir", dataDir}
	if c.ExplicitFlags["opc-listen"] {
		args = append(args, "--opc-listen", c.OPCListen)
	}
	if c.ExplicitFlags["opc-advertise-host"] {
		args = append(args, "--opc-advertise-host", c.OPCAdvertiseHost)
	}
	if c.ExplicitFlags["opc-username"] {
		args = append(args, "--opc-username", c.OPCUsername)
	}
	if c.ExplicitFlags["http-listen"] {
		args = append(args, "--http-listen", c.HTTPListen)
	}
	if c.ExplicitFlags["http-allowed-hosts"] {
		args = append(args, "--http-allowed-hosts", strings.Join(c.HTTPAllowedHosts, ","))
	}
	if c.ExplicitFlags["command-timeout"] {
		args = append(args, "--command-timeout", c.CommandTimeout.String())
	}
	if c.ExplicitFlags["command-pending-timeout"] {
		args = append(args, "--command-pending-timeout", c.CommandPendingTTL.String())
	}
	if c.ExplicitFlags["data-stale-threshold"] {
		args = append(args, "--data-stale-threshold", c.DataStaleThreshold.String())
	}
	if c.ExplicitFlags["shutdown-timeout"] {
		args = append(args, "--shutdown-timeout", c.ShutdownTimeout.String())
	}
	if c.ExplicitFlags["audit-retention"] {
		args = append(args, "--audit-retention", c.AuditRetention.String())
	}
	if c.ExplicitFlags["max-audit-rows"] {
		args = append(args, "--max-audit-rows", strconv.Itoa(c.MaxAuditRows))
	}
	if c.ExplicitFlags["dev"] {
		if c.Development {
			args = append(args, "--dev")
		} else {
			args = append(args, "--dev=false")
		}
	}
	return args, nil
}

func applyEnv(cfg *Config) error {
	setString := func(name string, dst *string) {
		if value, ok := os.LookupEnv(name); ok && strings.TrimSpace(value) != "" {
			*dst = value
		}
	}
	setString("RCD_MANAGER_DATA_DIR", &cfg.DataDir)
	setString("RCD_MANAGER_OPC_LISTEN", &cfg.OPCListen)
	setString("RCD_MANAGER_OPC_ADVERTISE_HOST", &cfg.OPCAdvertiseHost)
	setString("RCD_MANAGER_OPC_USERNAME", &cfg.OPCUsername)
	setString("RCD_MANAGER_OPC_PASSWORD", &cfg.OPCPassword)
	setString("RCD_MANAGER_HTTP_LISTEN", &cfg.HTTPListen)
	if value, ok := os.LookupEnv("RCD_MANAGER_HTTP_ALLOWED_HOSTS"); ok {
		cfg.HTTPAllowedHosts = parseCommaList(value)
	}
	if value, ok := os.LookupEnv("RCD_MANAGER_DEV"); ok && strings.TrimSpace(value) != "" {
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("invalid RCD_MANAGER_DEV %q: %w", value, err)
		}
		cfg.Development = parsed
	}
	if value, ok := os.LookupEnv("RCD_MANAGER_DATA_STALE_THRESHOLD"); ok && strings.TrimSpace(value) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("invalid RCD_MANAGER_DATA_STALE_THRESHOLD %q: %w", value, err)
		}
		cfg.DataStaleThreshold = parsed
	}
	if value, ok := os.LookupEnv("RCD_MANAGER_AUDIT_RETENTION"); ok && strings.TrimSpace(value) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("invalid RCD_MANAGER_AUDIT_RETENTION %q: %w", value, err)
		}
		cfg.AuditRetention = parsed
	}
	if value, ok := os.LookupEnv("RCD_MANAGER_MAX_AUDIT_ROWS"); ok && strings.TrimSpace(value) != "" {
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("invalid RCD_MANAGER_MAX_AUDIT_ROWS %q: %w", value, err)
		}
		cfg.MaxAuditRows = parsed
	}
	return nil
}

func parseCommaList(raw string) []string {
	parts := strings.Split(raw, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func validateListen(label, address string) error {
	if _, _, err := net.SplitHostPort(address); err != nil {
		return fmt.Errorf("invalid %s listen address %q: %w", label, address, err)
	}
	return nil
}

func defaultDataDir() string {
	if runtime.GOOS == "windows" {
		if base := os.Getenv("ProgramData"); base != "" {
			return filepath.Join(base, "RcdManager")
		}
	}
	if base, err := os.UserConfigDir(); err == nil {
		return filepath.Join(base, "RcdManager")
	}
	return filepath.Join(".", "data")
}
