// Package config defines SimpleAgent's runtime configuration: built-in
// defaults, JSON file overrides, API key resolution, and validation.
//
// The precedence implemented here matches DESIGN.md §7.3:
//
//	built-in defaults < JSON config file < explicit command-line flags
//
// Command-line overrides are intentionally left to the CLI layer; this
// package only provides the defaults and the JSON file layer on top of them.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

// ErrInvalidConfig marks every configuration failure (unreadable file,
// malformed JSON, unknown fields, or failed validation). The CLI maps it to
// exit code 2.
var ErrInvalidConfig = errors.New("invalid configuration")

// Config is the root configuration object loaded from JSON.
type Config struct {
	LLM       LLMConfig       `json:"llm" mapstructure:"llm"`
	Agent     AgentConfig     `json:"agent" mapstructure:"agent"`
	Tools     ToolsConfig     `json:"tools" mapstructure:"tools"`
	Server    ServerConfig    `json:"server" mapstructure:"server"`
	Store     StoreConfig     `json:"store" mapstructure:"store"`
	Worker    WorkerConfig    `json:"worker" mapstructure:"worker"`
	Retention RetentionConfig `json:"retention" mapstructure:"retention"`
}

// LLMConfig configures the OpenAI-compatible Chat Completions adapter.
type LLMConfig struct {
	BaseURL         string  `json:"base_url" mapstructure:"base_url"`
	APIKey          string  `json:"api_key" mapstructure:"api_key"`
	APIKeyEnv       string  `json:"api_key_env" mapstructure:"api_key_env"`
	Model           string  `json:"model" mapstructure:"model"`
	Temperature     float64 `json:"temperature" mapstructure:"temperature"`
	MaxTokens       int     `json:"max_tokens" mapstructure:"max_tokens"`
	TimeoutSeconds  int     `json:"timeout_seconds" mapstructure:"timeout_seconds"`
	ReasoningEffort string  `json:"reasoning_effort" mapstructure:"reasoning_effort"`
}

// AgentConfig configures the ReAct loop and its termination guards.
type AgentConfig struct {
	MinSteps            int     `json:"min_steps" mapstructure:"min_steps"`
	MaxSteps            int     `json:"max_steps" mapstructure:"max_steps"`
	MaxRepeatedActions  int     `json:"max_repeated_actions" mapstructure:"max_repeated_actions"`
	NoProgressThreshold float64 `json:"no_progress_threshold" mapstructure:"no_progress_threshold"`
	NoProgressMinChars  int     `json:"no_progress_min_chars" mapstructure:"no_progress_min_chars"`
	MaxHistoryChars     int     `json:"max_history_chars" mapstructure:"max_history_chars"` // UTF-8 bytes; name kept for compatibility.
	TimeoutSeconds      int     `json:"timeout_seconds" mapstructure:"timeout_seconds"`
	Verbose             bool    `json:"verbose" mapstructure:"verbose"`
}

// ToolsConfig configures the read-only file tools.
type ToolsConfig struct {
	AllowedRoot  string `json:"allowed_root" mapstructure:"allowed_root"`
	MaxFileBytes int64  `json:"max_file_bytes" mapstructure:"max_file_bytes"`
}

// DefaultMaxInputBytes is the shared limit for one question, measured in
// UTF-8 bytes after trimming surrounding whitespace. CLI and server use it so
// the two entry points accept exactly the same inputs.
const DefaultMaxInputBytes = 64 << 10

// ServerConfig configures the HTTP server (Phase 1).
type ServerConfig struct {
	Addr              string                  `json:"addr" mapstructure:"addr"`
	MaxConcurrentRuns int                     `json:"max_concurrent_runs" mapstructure:"max_concurrent_runs"`
	QueueSize         int                     `json:"queue_size" mapstructure:"queue_size"`
	RunTimeoutSeconds int                     `json:"run_timeout_seconds" mapstructure:"run_timeout_seconds"`
	ShutdownSeconds   int                     `json:"shutdown_seconds" mapstructure:"shutdown_seconds"`
	APIKeysEnv        string                  `json:"api_keys_env" mapstructure:"api_keys_env"`
	MetricsEnabled    bool                    `json:"metrics_enabled" mapstructure:"metrics_enabled"`
	Tenants           map[string]TenantConfig `json:"tenants" mapstructure:"tenants"`
}

// TenantConfig maps one tenant to the filesystem roots its runs may read.
type TenantConfig struct {
	AllowedRoots []string `json:"allowed_roots" mapstructure:"allowed_roots"`
}

// WorkerConfig tunes queue polling and the run lease.
type WorkerConfig struct {
	PollIntervalMS    int `json:"poll_interval_ms" mapstructure:"poll_interval_ms"`
	HeartbeatSeconds  int `json:"heartbeat_seconds" mapstructure:"heartbeat_seconds"`
	QueueTTLSeconds   int `json:"queue_ttl_seconds" mapstructure:"queue_ttl_seconds"`
	StaleAfterSeconds int `json:"stale_after_seconds" mapstructure:"stale_after_seconds"`
}

// RetentionConfig bounds how long a finished run keeps its events and prose.
// The run header and the billing ledger are never removed.
type RetentionConfig struct {
	Days         int `json:"days" mapstructure:"days"`
	SweepMinutes int `json:"sweep_minutes" mapstructure:"sweep_minutes"`
}

// StoreConfig selects where runs and their events are persisted.
type StoreConfig struct {
	Driver   string         `json:"driver" mapstructure:"driver"`
	Postgres PostgresConfig `json:"postgres" mapstructure:"postgres"`
}

// PostgresConfig points at the database. Secrets are never stored here:
// dsn_env and password_env name environment variables that are resolved at
// use time, so the config struct and its logs stay clean.
type PostgresConfig struct {
	DSNEnv                string `json:"dsn_env" mapstructure:"dsn_env"`
	Host                  string `json:"host" mapstructure:"host"`
	Port                  int    `json:"port" mapstructure:"port"`
	Database              string `json:"database" mapstructure:"database"`
	User                  string `json:"user" mapstructure:"user"`
	SSLMode               string `json:"sslmode" mapstructure:"sslmode"`
	PasswordEnv           string `json:"password_env" mapstructure:"password_env"`
	MaxConns              int32  `json:"max_conns" mapstructure:"max_conns"`
	MinConns              int32  `json:"min_conns" mapstructure:"min_conns"`
	ConnectTimeoutSeconds int    `json:"connect_timeout_seconds" mapstructure:"connect_timeout_seconds"`
}

// reservedLocalTenant is the deployment-mode identifier used by dev-local
// mode. It is not a tenant and must not appear in server.tenants.
const reservedLocalTenant = "local"

var tenantNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Default returns the built-in configuration described in DESIGN.md §7.2.
// The returned value is fully populated and passes Validate.
func Default() *Config {
	return &Config{
		LLM: LLMConfig{ //nolint:gosec // 默认值不含密钥；key 由 llm.api_key_env 指向的变量提供
			BaseURL:        "https://api.openai.com/v1",
			APIKey:         "",
			APIKeyEnv:      "OPENAI_API_KEY",
			Model:          "gpt-4o-mini",
			Temperature:    0,
			MaxTokens:      1024,
			TimeoutSeconds: 60,
		},
		Agent: AgentConfig{
			MinSteps:            1,
			MaxSteps:            8,
			MaxRepeatedActions:  2,
			NoProgressThreshold: 0.95,
			NoProgressMinChars:  80,
			MaxHistoryChars:     200000,
			TimeoutSeconds:      120,
			Verbose:             false,
		},
		Tools: ToolsConfig{
			AllowedRoot:  ".",
			MaxFileBytes: 65536,
		},
		Server: ServerConfig{
			Addr:              "127.0.0.1:8080",
			MaxConcurrentRuns: 4,
			QueueSize:         32,
			RunTimeoutSeconds: 120,
			ShutdownSeconds:   15,
			APIKeysEnv:        "SIMPLEAGENT_API_KEYS",
			MetricsEnabled:    true,
		},
		Worker: WorkerConfig{
			PollIntervalMS:    500,
			HeartbeatSeconds:  10,
			QueueTTLSeconds:   600,
			StaleAfterSeconds: 30,
		},
		Retention: RetentionConfig{
			Days:         30,
			SweepMinutes: 60,
		},
		Store: StoreConfig{
			Driver: "memory",
			Postgres: PostgresConfig{
				Host:                  "127.0.0.1",
				Port:                  5432,
				SSLMode:               "disable",
				MaxConns:              8,
				ConnectTimeoutSeconds: 5,
			},
		},
	}
}

// Load reads a JSON config file over the built-in defaults and validates the
// result. An empty path means "no config file": the defaults are returned.
//
// Decoding is strict: unknown fields, a non-object top level, and trailing
// JSON values are rejected rather than silently ignored. Fields omitted from
// the file keep their default value; fields explicitly set to a zero value
// (for example "no_progress_threshold": 0) override the default as expected.
func Load(path string) (*Config, error) {
	cfg := Default()

	if path != "" {
		if err := decodeFile(path, cfg); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, path, err)
		}
	}

	if err := cfg.Validate(); err != nil {
		if path == "" {
			return nil, err
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// decodeFile overlays one YAML document onto cfg. JSON is still accepted by
// extension so existing config files keep working.
//
// Decoding is strict: unknown keys, values of the wrong type, and a document
// that is not a mapping are rejected rather than silently ignored. Fields
// omitted from the file keep their default value.
func decodeFile(path string, cfg *Config) error {
	//nolint:gosec // -config 就是操作者指定的文件路径，读它正是这个函数的职责
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read file: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("file is empty")
	}

	v := viper.New()
	v.SetConfigType(configType(path))
	if err := v.ReadConfig(bytes.NewReader(data)); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}
	if len(v.AllSettings()) == 0 {
		return errors.New("file is empty")
	}
	// Weak typing is off: "4" must not silently become 4, and 4 must not
	// become true. A type mismatch is a configuration error.
	if err := v.UnmarshalExact(cfg, func(dc *mapstructure.DecoderConfig) {
		dc.WeaklyTypedInput = false
	}); err != nil {
		// mapstructure reports stray keys as "has invalid keys"; name the
		// problem the way the user sees it.
		if strings.Contains(err.Error(), "invalid keys") {
			return fmt.Errorf("unknown field: %w", err)
		}
		return fmt.Errorf("decode config: %w", err)
	}
	return nil
}

// configType picks the parser by extension. YAML is the documented format;
// JSON stays readable so old config files do not break on upgrade.
func configType(path string) string {
	if strings.EqualFold(filepath.Ext(path), ".json") {
		return "json"
	}
	return "yaml"
}

// Validate checks every documented constraint in DESIGN.md §7.2 and reports
// all violations at once. The returned error matches ErrInvalidConfig.
func (c *Config) Validate() error {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	if !validHTTPURL(c.LLM.BaseURL) {
		add("llm.base_url must be an absolute http(s) URL, got %q", c.LLM.BaseURL)
	}
	if strings.TrimSpace(c.LLM.Model) == "" {
		add("llm.model is required")
	}
	if t := c.LLM.Temperature; !(t >= 0 && t <= 2) {
		add("llm.temperature must be within [0, 2], got %v", c.LLM.Temperature)
	}
	if c.LLM.MaxTokens < 0 {
		add("llm.max_tokens must be >= 0, got %d", c.LLM.MaxTokens)
	}
	if c.LLM.TimeoutSeconds <= 0 {
		add("llm.timeout_seconds must be > 0, got %d", c.LLM.TimeoutSeconds)
	}
	if !validReasoningEffort(c.LLM.ReasoningEffort) {
		add("llm.reasoning_effort is invalid: %q", c.LLM.ReasoningEffort)
	}

	if c.Agent.MinSteps < 1 {
		add("agent.min_steps must be >= 1, got %d", c.Agent.MinSteps)
	}
	if c.Agent.MaxSteps < 1 {
		add("agent.max_steps must be >= 1, got %d", c.Agent.MaxSteps)
	}
	if c.Agent.MinSteps >= 1 && c.Agent.MaxSteps >= 1 && c.Agent.MinSteps > c.Agent.MaxSteps {
		add("agent.min_steps (%d) must be <= agent.max_steps (%d)", c.Agent.MinSteps, c.Agent.MaxSteps)
	}
	if c.Agent.MaxRepeatedActions < 1 {
		add("agent.max_repeated_actions must be >= 1, got %d", c.Agent.MaxRepeatedActions)
	}
	if t := c.Agent.NoProgressThreshold; !(t >= 0 && t <= 1) {
		add("agent.no_progress_threshold must be within [0, 1], got %v", c.Agent.NoProgressThreshold)
	}
	if c.Agent.NoProgressMinChars < 0 {
		add("agent.no_progress_min_chars must be >= 0, got %d", c.Agent.NoProgressMinChars)
	}
	if c.Agent.MaxHistoryChars <= 0 {
		add("agent.max_history_chars must be > 0, got %d", c.Agent.MaxHistoryChars)
	}
	if c.Agent.TimeoutSeconds <= 0 {
		add("agent.timeout_seconds must be > 0, got %d", c.Agent.TimeoutSeconds)
	}

	if strings.TrimSpace(c.Tools.AllowedRoot) == "" {
		add("tools.allowed_root is required")
	}
	if c.Tools.MaxFileBytes <= 0 {
		add("tools.max_file_bytes must be > 0, got %d", c.Tools.MaxFileBytes)
	}

	c.validateServer(add)
	c.validateStore(add)
	c.validateWorker(add)
	c.validateRetention(add)

	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%w:\n  - %s", ErrInvalidConfig, strings.Join(problems, "\n  - "))
}

// validateServer checks the HTTP server section. Roots are not touched here:
// the server validates their existence at startup.
func (c *Config) validateServer(add func(string, ...any)) {
	s := c.Server
	if hostPort := strings.TrimSpace(s.Addr); hostPort == "" {
		add("server.addr is required")
	} else if _, port, err := net.SplitHostPort(hostPort); err != nil || port == "" {
		add("server.addr must be host:port, got %q", s.Addr)
	} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		add("server.addr port must be 1-65535, got %q", port)
	}
	if s.MaxConcurrentRuns <= 0 {
		add("server.max_concurrent_runs must be > 0, got %d", s.MaxConcurrentRuns)
	}
	if s.QueueSize < 0 {
		add("server.queue_size must be >= 0, got %d", s.QueueSize)
	}
	if s.RunTimeoutSeconds <= 0 {
		add("server.run_timeout_seconds must be > 0, got %d", s.RunTimeoutSeconds)
	}
	if s.ShutdownSeconds <= 0 {
		add("server.shutdown_seconds must be > 0, got %d", s.ShutdownSeconds)
	}
	if strings.TrimSpace(s.APIKeysEnv) == "" {
		add("server.api_keys_env is required")
	}
	for name, tenant := range s.Tenants {
		if !tenantNameRE.MatchString(name) {
			add("server.tenants[%q] name must match %s", name, tenantNameRE.String())
		}
		if name == reservedLocalTenant {
			add("server.tenants[%q] is reserved for dev-local mode", name)
		}
		if len(tenant.AllowedRoots) == 0 {
			add("server.tenants[%q].allowed_roots must not be empty", name)
		}
		for i, root := range tenant.AllowedRoots {
			if strings.TrimSpace(root) == "" {
				add("server.tenants[%q].allowed_roots[%d] is empty", name, i)
			}
		}
	}
}

// validateWorker checks the polling and lease settings.
func (c *Config) validateWorker(add func(string, ...any)) {
	w := c.Worker
	if w.PollIntervalMS < 50 || w.PollIntervalMS > 5000 {
		add("worker.poll_interval_ms must be 50-5000, got %d", w.PollIntervalMS)
	}
	if w.HeartbeatSeconds < 1 {
		add("worker.heartbeat_seconds must be >= 1, got %d", w.HeartbeatSeconds)
	}
	if w.QueueTTLSeconds < 1 {
		add("worker.queue_ttl_seconds must be >= 1, got %d", w.QueueTTLSeconds)
	}
	if w.StaleAfterSeconds < 3*w.HeartbeatSeconds {
		add("worker.stale_after_seconds must be >= 3 * heartbeat_seconds (%d), got %d",
			3*w.HeartbeatSeconds, w.StaleAfterSeconds)
	}
}

// validateRetention keeps the sweeper from being configured into a no-op:
// days 0 would delete everything the moment it finished.
func (c *Config) validateRetention(add func(string, ...any)) {
	r := c.Retention
	if r.Days < 1 {
		add("retention.days must be >= 1, got %d", r.Days)
	}
	if r.SweepMinutes < 1 {
		add("retention.sweep_minutes must be >= 1, got %d", r.SweepMinutes)
	}
}

// validateStore checks the persistence section. The database itself is not
// contacted here: startup does that so a bad host fails before serving.
func (c *Config) validateStore(add func(string, ...any)) {
	s := c.Store
	switch s.Driver {
	case "memory":
		return
	case "postgres":
	default:
		add("store.driver must be memory or postgres, got %q", s.Driver)
		return
	}

	pg := s.Postgres
	if pg.MaxConns <= 0 {
		add("store.postgres.max_conns must be > 0, got %d", pg.MaxConns)
	}
	if pg.MinConns < 0 {
		add("store.postgres.min_conns must be >= 0, got %d", pg.MinConns)
	}
	if pg.MinConns > pg.MaxConns {
		add("store.postgres.min_conns (%d) must be <= max_conns (%d)", pg.MinConns, pg.MaxConns)
	}
	if pg.ConnectTimeoutSeconds <= 0 {
		add("store.postgres.connect_timeout_seconds must be > 0, got %d", pg.ConnectTimeoutSeconds)
	}
	switch pg.SSLMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		add("store.postgres.sslmode is invalid: %q", pg.SSLMode)
	}

	// Either a DSN from the environment, or structured fields; not both.
	if pg.DSNEnv != "" && pg.Database != "" {
		add("store.postgres.dsn_env and database are mutually exclusive")
		return
	}
	if pg.DSNEnv == "" && pg.Database == "" {
		add("store.postgres needs dsn_env or database")
		return
	}
	if pg.Database != "" {
		if strings.TrimSpace(pg.Host) == "" {
			add("store.postgres.host is required")
		}
		if pg.Port < 1 || pg.Port > 65535 {
			add("store.postgres.port must be 1-65535, got %d", pg.Port)
		}
		if strings.TrimSpace(pg.User) == "" {
			add("store.postgres.user is required")
		}
	}
}

// validHTTPURL reports whether raw is an absolute http/https URL with a host.
func validHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")
}

// validReasoningEffort accepts the DeepSeek/OpenAI reasoning effort values we
// know about. An empty value means "do not send the field".
func validReasoningEffort(v string) bool {
	switch v {
	case "", "none", "low", "high", "max", "minimal", "medium", "xhigh":
		return true
	default:
		return false
	}
}

// ResolveAPIKey returns the effective API key using the process environment.
// An explicitly configured llm.api_key always wins over llm.api_key_env.
// The key is resolved on demand and is never written back into Config, which
// keeps accidental logging of the struct from leaking it.
func (c *Config) ResolveAPIKey() string {
	return c.LLM.ResolveAPIKey()
}

// ResolveAPIKeyWithEnv is ResolveAPIKey with an injectable environment lookup,
// so tests do not need to mutate the real process environment.
func (c *Config) ResolveAPIKeyWithEnv(getenv func(string) string) string {
	return c.LLM.ResolveAPIKeyWithEnv(getenv)
}

// ResolvePostgresDSN returns the connection string using the process
// environment. An explicit dsn_env wins; otherwise the structured fields are
// assembled with the password read from password_env on demand.
func (c *Config) ResolvePostgresDSN() (string, error) {
	return c.ResolvePostgresDSNWithEnv(os.Getenv)
}

// ResolvePostgresDSNWithEnv is ResolvePostgresDSN with an injectable lookup.
func (c *Config) ResolvePostgresDSNWithEnv(getenv func(string) string) (string, error) {
	pg := c.Store.Postgres
	if pg.DSNEnv != "" {
		dsn := getenv(pg.DSNEnv)
		if dsn == "" {
			return "", fmt.Errorf("store.postgres.dsn_env %q is not set", pg.DSNEnv)
		}
		return dsn, nil
	}

	u := &url.URL{
		Scheme: "postgres",
		Host:   net.JoinHostPort(pg.Host, strconv.Itoa(pg.Port)),
		Path:   "/" + pg.Database,
	}
	if pg.PasswordEnv != "" {
		u.User = url.UserPassword(pg.User, getenv(pg.PasswordEnv))
	} else {
		u.User = url.User(pg.User)
	}
	query := url.Values{}
	query.Set("sslmode", pg.SSLMode)
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// ResolveAPIKey returns the effective API key using the process environment.
func (l LLMConfig) ResolveAPIKey() string {
	return l.ResolveAPIKeyWithEnv(os.Getenv)
}

// ResolveAPIKeyWithEnv is LLMConfig.ResolveAPIKey with an injectable lookup.
func (l LLMConfig) ResolveAPIKeyWithEnv(getenv func(string) string) string {
	if l.APIKey != "" {
		return l.APIKey
	}
	if l.APIKeyEnv == "" || getenv == nil {
		return ""
	}
	return getenv(l.APIKeyEnv)
}
