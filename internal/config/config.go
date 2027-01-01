// Package config loads and checks the modeltap config file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// Duration is a time.Duration that reads and writes strings such as "30s".
type Duration struct{ time.Duration }

// UnmarshalText parses a Go duration string.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return fmt.Errorf("not a duration: %q", string(b))
	}
	if v < 0 {
		return fmt.Errorf("negative duration: %q", string(b))
	}
	d.Duration = v
	return nil
}

// MarshalText writes the duration as a Go duration string.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// D makes a Duration.
func D(v time.Duration) Duration { return Duration{v} }

// Config is the effective modeltap config.
type Config struct {
	Profile             string               `toml:"profile"`
	ClaudePath          string               `toml:"claude_path"`
	CodexPath           string               `toml:"codex_path"`
	CodexHome           string               `toml:"codex_home"`
	CodexDriver         string               `toml:"codex_driver"`
	AgyPath             string               `toml:"agy_path"`
	AgyHome             string               `toml:"agy_home"`
	AgySignIn           string               `toml:"agy_sign_in"` // own or shared (FR-044.3)
	OpenCodePath        string               `toml:"opencode_path"`
	OpenCodeHome        string               `toml:"opencode_home"`
	OpenCodeProvider    string               `toml:"opencode_provider"`
	DiscoverAccounts    bool                 `toml:"discover_accounts"` // FR-040.1
	AccountFolders      map[string]string    `toml:"account_folders"`   // account name -> folder (FR-040.6)
	JevURL              string               `toml:"jev_url"`           // FR-041
	JevKeyFile          string               `toml:"jev_key_file"`
	Listen              string               `toml:"listen"`
	DataDir             string               `toml:"data_dir"`
	DefaultSystemPrompt string               `toml:"default_system_prompt"`
	AllowedHosts        []string             `toml:"allowed_hosts"`
	AllowedOrigins      []string             `toml:"allowed_origins"`
	EnvAllowlist        []string             `toml:"env_allowlist"`
	Limits              Limits               `toml:"limits"`
	Media               Media                `toml:"media"`
	Log                 Log                  `toml:"log"`
	Models              []Model              `toml:"models"`
	Keys                map[string]KeyConfig `toml:"keys"`
}

// Limits holds the run, queue, and stream limits.
type Limits struct {
	MaxParallel     int      `toml:"max_parallel"`
	MaxQueue        int      `toml:"max_queue"`
	QueueTimeout    Duration `toml:"queue_timeout"`
	RunTimeout      Duration `toml:"run_timeout"`
	AgentRunTimeout Duration `toml:"agent_run_timeout"`
	IdleTimeout     Duration `toml:"idle_timeout"`
	ShutdownGrace   Duration `toml:"shutdown_grace"`
	CancelGrace     Duration `toml:"cancel_grace"`
	CommitDelay     Duration `toml:"commit_delay"`
	PingInterval    Duration `toml:"ping_interval"`
	MaxBodyBytes    int64    `toml:"max_body_bytes"`
	MaxStdinBytes   int64    `toml:"max_stdin_bytes"`
	MaxLineBytes    int64    `toml:"max_line_bytes"`
}

// Media holds the image limits.
type Media struct {
	MaxImageBytes       int64    `toml:"max_image_bytes"`
	MaxImages           int      `toml:"max_images"`
	MaxRedirects        int      `toml:"max_redirects"`
	DownloadTimeout     Duration `toml:"download_timeout"`
	AllowLocalImageURLs bool     `toml:"allow_local_image_urls"`
}

// Log holds the request log and process log settings.
type Log struct {
	LogContent      bool   `toml:"log_content"`
	RetentionDays   int    `toml:"retention_days"`
	ProcessLogBytes int64  `toml:"process_log_bytes"`
	ProcessLogFiles int    `toml:"process_log_files"`
	ProcessLogLevel string `toml:"process_log_level"`
}

// Model is one entry of the model list.
type Model struct {
	ID          string   `toml:"id"`
	Backend     string   `toml:"backend"` // claude, codex, agy, or opencode. Empty means claude (FR-025.1)
	ClaudeModel string   `toml:"claude_model"`
	Aliases     []string `toml:"aliases"`
	DisplayName string   `toml:"display_name"`
	CreatedAt   string   `toml:"created_at"`
	ThinkingOff bool     `toml:"thinking_off"`
	Account     string   `toml:"-"` // the account of the request (FR-040), "" for the default one
}

// KeyConfig holds the settings of one key, by key name.
type KeyConfig struct {
	LogContent        bool     `toml:"log_content"`
	MaxParallel       int      `toml:"max_parallel"`
	RequestsPerMinute int      `toml:"requests_per_minute"`
	Agent             bool     `toml:"agent"`
	AgentFolders      []string `toml:"agent_folders"`
	AgentTools        []string `toml:"agent_tools"`
	PermissionMode    string   `toml:"permission_mode"`
	MaxBudgetUSD      float64  `toml:"max_budget_usd"`
	CodexSandbox      string   `toml:"codex_sandbox"`   // codex agent mode (FR-033.2)
	AgyAgentTools     []string `toml:"agy_agent_tools"` // agy agent mode (FR-033.3)
}

// Backend names (FR-025.1).
const (
	BackendClaude   = "claude"
	BackendCodex    = "codex"
	BackendAgy      = "agy"
	BackendOpenCode = "opencode"
)

// Values of agy_sign_in. own: the sign-in is in agy_home. shared: agy uses the sign-in of the user, which
// macOS keeps outside of the data folder of agy.
const (
	SignInOwn    = "own"
	SignInShared = "shared"
)

// ProfileOff is the profile of a modeltap without Claude Code (FR-042.3).
const ProfileOff = "off"

// Backends lists the backend names that a model entry may use.
var Backends = []string{BackendClaude, BackendCodex, BackendAgy, BackendOpenCode}

// DefaultAgentTools is the read-only tool list of FR-011.2.
var DefaultAgentTools = []string{"Read", "Grep", "Glob"}

// DefaultCodexSandbox is the codex sandbox mode of an agent run when the key sets none (FR-033.2).
const DefaultCodexSandbox = "read-only"

// codexSandboxes are the codex sandbox modes that a key may set. danger-full-access is refused,
// because it turns the sandbox off.
var codexSandboxes = map[string]bool{"read-only": true, "workspace-write": true}

// DefaultAgyAgentTools is the read-only agy tool list of FR-033.3.
var DefaultAgyAgentTools = []string{"read_file", "view_file", "grep_search", "find_by_name", "list_dir"}

// DefaultEnvAllowlist names the parent variables that a run may get (FR-003.3).
var DefaultEnvAllowlist = []string{"HOME", "USER", "LOGNAME", "PATH", "SHELL", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TZ"}

// Default returns the built-in defaults. Profile has no default.
func Default() Config {
	return Config{
		Profile:             "",
		ClaudePath:          "~/.local/bin/claude",
		CodexPath:           "~/.local/bin/codex",
		CodexHome:           "",
		CodexDriver:         "app-server",
		AgyPath:             "~/.local/bin/agy",
		AgyHome:             "",
		AgySignIn:           SignInOwn,
		OpenCodePath:        "~/.opencode/bin/opencode",
		OpenCodeHome:        "",
		OpenCodeProvider:    "opencode-go",
		DiscoverAccounts:    true,
		AccountFolders:      map[string]string{},
		JevURL:              "https://api.typesafe.ai",
		JevKeyFile:          "~/.config/modeltap/jev.key",
		Listen:              "127.0.0.1:8723",
		DataDir:             "~/.local/share/modeltap",
		DefaultSystemPrompt: "You are a helpful assistant.",
		AllowedHosts:        []string{},
		AllowedOrigins:      []string{},
		EnvAllowlist:        append([]string(nil), DefaultEnvAllowlist...),
		Limits: Limits{
			MaxParallel:     3,
			MaxQueue:        20,
			QueueTimeout:    D(30 * time.Second),
			RunTimeout:      D(300 * time.Second),
			AgentRunTimeout: D(900 * time.Second),
			IdleTimeout:     D(180 * time.Second),
			ShutdownGrace:   D(15 * time.Second),
			CancelGrace:     D(3 * time.Second),
			CommitDelay:     D(2 * time.Second),
			PingInterval:    D(10 * time.Second),
			MaxBodyBytes:    32 << 20,
			MaxStdinBytes:   9_500_000,
			MaxLineBytes:    32 << 20,
		},
		Media: Media{
			MaxImageBytes:       5 << 20,
			MaxImages:           10,
			MaxRedirects:        3,
			DownloadTimeout:     D(10 * time.Second),
			AllowLocalImageURLs: false,
		},
		Log: Log{
			LogContent:      false,
			RetentionDays:   90,
			ProcessLogBytes: 10 << 20,
			ProcessLogFiles: 5,
			ProcessLogLevel: "info",
		},
		Models: []Model{
			{ID: "claude-opus-5-5", Backend: BackendClaude, Aliases: []string{"opus"}, DisplayName: "Claude Opus 5.5", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "claude-sonnet-5-5", Backend: BackendClaude, Aliases: []string{"sonnet"}, DisplayName: "Claude Sonnet 5.5", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "claude-haiku-5-5", Backend: BackendClaude, Aliases: []string{"haiku"}, DisplayName: "Claude Haiku 5.5", CreatedAt: "2026-01-01T00:00:00Z"},
			// FR-025.6: the default codex and agy models. No claude-* model of agy.
			{ID: "gpt-6.2-sol", Backend: BackendCodex, DisplayName: "GPT-6.2 Sol", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "gpt-6.2-astra", Backend: BackendCodex, DisplayName: "GPT-6.2 Astra", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "gpt-6-luna", Backend: BackendCodex, DisplayName: "GPT-6 Luna", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "gemini-4-neon-high", Backend: BackendAgy, DisplayName: "Gemini 4 Neon (High)", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "gemini-4-neon-medium", Backend: BackendAgy, DisplayName: "Gemini 4 Neon (Medium)", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "gemini-4-neon-low", Backend: BackendAgy, DisplayName: "Gemini 4 Neon (Low)", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "gemini-4-carbon-medium", Backend: BackendAgy, DisplayName: "Gemini 4 Carbon (Medium)", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "gemini-4-hydrogen-medium", Backend: BackendAgy, DisplayName: "Gemini 4 Hydrogen (Medium)", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "opencode/deepseek-v4.1-flash", Backend: BackendOpenCode, DisplayName: "DeepSeek V4.1 Flash", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: "opencode/deepseek-v4-pro", Backend: BackendOpenCode, DisplayName: "DeepSeek V4 Pro", CreatedAt: "2026-01-01T00:00:00Z"},
		},
		Keys: map[string]KeyConfig{},
	}
}

// DefaultPath is the default config file path.
func DefaultPath() string { return ExpandHome("~/.config/modeltap/config.toml") }

// ExpandHome replaces a leading "~" with the home folder.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// Error is a config problem that stops modeltap. Key names the config key when one applies.
type Error struct {
	Key string
	Msg string
}

func (e *Error) Error() string {
	if e.Key == "" {
		return "config: " + e.Msg
	}
	return fmt.Sprintf("config: %s: %s", e.Key, e.Msg)
}

// Load reads the file at path over the defaults and runs the static checks.
func Load(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, &Error{Msg: fmt.Sprintf("no config file at %s. Run `modeltap` in a terminal to set it up", path)}
		}
		return Config{}, &Error{Msg: err.Error()}
	}
	return Parse(b)
}

// Parse decodes TOML over the defaults and runs the static checks (FR-017.10, FR-010.3, FR-011.13).
func Parse(b []byte) (Config, error) {
	c := Default()
	d := toml.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		var sm *toml.StrictMissingError
		var de *toml.DecodeError
		switch {
		case errors.As(err, &sm):
			keys := make([]string, 0, len(sm.Errors))
			for _, e := range sm.Errors {
				keys = append(keys, strings.Join(e.Key(), "."))
			}
			return Config{}, &Error{Key: strings.Join(keys, ", "), Msg: "unknown key"}
		case errors.As(err, &de):
			row, col := de.Position()
			return Config{}, &Error{Key: strings.Join(de.Key(), "."), Msg: fmt.Sprintf("%s (line %d, column %d)", de.Error(), row, col)}
		default:
			return Config{}, &Error{Msg: err.Error()}
		}
	}
	if c.Keys == nil {
		c.Keys = map[string]KeyConfig{}
	}
	for i := range c.Models {
		if c.Models[i].Backend == "" {
			c.Models[i].Backend = BackendClaude // FR-025.1
		}
		if c.Models[i].ClaudeModel == "" {
			c.Models[i].ClaudeModel = strings.TrimPrefix(c.Models[i].ID, c.Models[i].Backend+"/")
		}
	}
	for name, k := range c.Keys {
		c.Keys[name] = keyDefaults(k)
	}
	return c, c.Check()
}

// permissionModes are the --permission-mode values of Claude Code 2.1.337 that modeltap accepts.
// bypassPermissions is refused (FR-011.13), and auto is left out because it approves actions by itself.
var permissionModes = map[string]bool{"dontAsk": true, "manual": true, "acceptEdits": true, "plan": true}

// Check runs the checks that need no file system access.
func (c *Config) Check() error {
	if err := checkListen(c.Listen); err != nil {
		return err
	}
	if !filepath.IsAbs(ExpandHome(c.ClaudePath)) {
		return &Error{Key: "claude_path", Msg: "must be an absolute path (FR-003.1)"}
	}
	if !filepath.IsAbs(ExpandHome(c.CodexPath)) {
		return &Error{Key: "codex_path", Msg: "must be an absolute path (FR-026.1)"}
	}
	if !filepath.IsAbs(ExpandHome(c.AgyPath)) {
		return &Error{Key: "agy_path", Msg: "must be an absolute path (FR-028.1)"}
	}
	if !filepath.IsAbs(ExpandHome(c.OpenCodePath)) {
		return &Error{Key: "opencode_path", Msg: "must be an absolute path (FR-037.1)"}
	}
	if c.OpenCodeProvider == "" || strings.Contains(c.OpenCodeProvider, "/") {
		return &Error{Key: "opencode_provider", Msg: "must be an OpenCode provider ID, such as opencode-go"}
	}
	if e := checkJevURL(c.JevURL); e != nil {
		return e
	}
	if c.AgySignIn != SignInOwn && c.AgySignIn != SignInShared {
		return &Error{Key: "agy_sign_in", Msg: fmt.Sprintf("%q is not a value. Use own or shared", c.AgySignIn)}
	}
	for name, dir := range c.AccountFolders {
		p, n, _ := strings.Cut(name, "-")
		if !slices.Contains(AccountProviders, p) || !accountName.MatchString(n) {
			return &Error{Key: "account_folders." + name, Msg: "the name must be claude-<name>, codex-<name>, or agy-<name>"}
		}
		if !filepath.IsAbs(ExpandHome(dir)) {
			return &Error{Key: "account_folders." + name, Msg: "must be an absolute path"}
		}
	}
	if c.CodexDriver != "app-server" && c.CodexDriver != "exec" {
		return &Error{Key: "codex_driver", Msg: fmt.Sprintf("%q is not a codex driver. Use app-server or exec", c.CodexDriver)}
	}
	for _, h := range []struct{ key, val string }{{"codex_home", c.CodexHome}, {"agy_home", c.AgyHome}, {"opencode_home", c.OpenCodeHome}} {
		if h.val != "" && !filepath.IsAbs(ExpandHome(h.val)) {
			return &Error{Key: h.key, Msg: "must be an absolute path"}
		}
	}
	if c.DataDir == "" {
		return &Error{Key: "data_dir", Msg: "must not be empty"}
	}
	if len(c.Models) == 0 {
		return &Error{Key: "models", Msg: "the model list is empty"}
	}
	seen := map[string]bool{}
	for i, m := range c.Models {
		if m.ID == "" {
			return &Error{Key: fmt.Sprintf("models[%d].id", i), Msg: "must not be empty"}
		}
		if !knownBackend(m.BackendName()) { // FR-025.3
			return &Error{Key: fmt.Sprintf("models[%d].backend", i), Msg: fmt.Sprintf("the model %q names the unknown backend %q. Use claude, codex, agy, or opencode", m.ID, m.Backend)}
		}
		for _, n := range append([]string{m.ID}, m.Aliases...) {
			if seen[n] {
				return &Error{Key: fmt.Sprintf("models[%d]", i), Msg: fmt.Sprintf("model name %q is listed twice", n)}
			}
			seen[n] = true
		}
		if m.CreatedAt != "" {
			if _, err := time.Parse(time.RFC3339, m.CreatedAt); err != nil {
				return &Error{Key: fmt.Sprintf("models[%d].created_at", i), Msg: "must be an RFC 3339 time"}
			}
		}
	}
	l := c.Limits
	switch {
	case l.MaxParallel < 1:
		return &Error{Key: "limits.max_parallel", Msg: "must be 1 or more"}
	case l.MaxQueue < 0:
		return &Error{Key: "limits.max_queue", Msg: "must be 0 or more"}
	case l.MaxLineBytes < 1024:
		return &Error{Key: "limits.max_line_bytes", Msg: "must be 1024 or more"}
	case l.MaxStdinBytes < 1:
		return &Error{Key: "limits.max_stdin_bytes", Msg: "must be 1 or more"}
	case l.MaxBodyBytes < 1:
		return &Error{Key: "limits.max_body_bytes", Msg: "must be 1 or more"}
	case l.RunTimeout.Duration <= 0 || l.IdleTimeout.Duration <= 0:
		return &Error{Key: "limits", Msg: "run_timeout and idle_timeout must be above 0"}
	case l.PingInterval.Duration <= 0:
		return &Error{Key: "limits.ping_interval", Msg: "must be above 0"}
	}
	if c.Log.RetentionDays < 1 || c.Log.RetentionDays > 36500 { // a larger number would reach a date in the future and delete every row
		return &Error{Key: "log.retention_days", Msg: "must be from 1 to 36500"}
	}
	for name, k := range c.Keys {
		if k.PermissionMode == "bypassPermissions" {
			return &Error{Key: "keys." + name + ".permission_mode", Msg: fmt.Sprintf("key %q sets bypassPermissions, which modeltap refuses (FR-011.13)", name)}
		}
		if !permissionModes[k.PermissionMode] {
			return &Error{Key: "keys." + name + ".permission_mode", Msg: fmt.Sprintf("key %q has unknown permission mode %q. Use dontAsk, manual, acceptEdits, or plan", name, k.PermissionMode)}
		}
		if k.MaxParallel < 0 || k.RequestsPerMinute < 0 || k.MaxBudgetUSD < 0 {
			return &Error{Key: "keys." + name, Msg: "limits must be 0 or more"}
		}
		if k.CodexSandbox != "" && !codexSandboxes[k.CodexSandbox] {
			return &Error{Key: "keys." + name + ".codex_sandbox", Msg: fmt.Sprintf("key %q has the codex sandbox mode %q. Use read-only or workspace-write. danger-full-access is refused", name, k.CodexSandbox)}
		}
	}
	return nil
}

// checkJevURL accepts https only, because the TypeSafe key goes to this address (FR-041.2). Plain http
// is for a test server on this computer.
func checkJevURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || (u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "127.0.0.1")) {
		return &Error{Key: "jev_url", Msg: fmt.Sprintf("%q is not an https address", s)}
	}
	return nil
}

func checkListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return &Error{Key: "listen", Msg: fmt.Sprintf("%q is not host:port", addr)}
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return &Error{Key: "listen", Msg: fmt.Sprintf("%q has no valid port", addr)}
	}
	if host != "127.0.0.1" {
		return &Error{Key: "listen", Msg: fmt.Sprintf("%q is not the loopback address 127.0.0.1. modeltap listens on this computer only (FR-010.3)", addr)}
	}
	return nil
}

// CheckRuntime runs the checks that look at the file system before `serve` starts (FR-003.6).
func (c *Config) CheckRuntime() error {
	if c.Profile == "" {
		return &Error{Key: "profile", Msg: "no profile folder is set. Run `modeltap setup`, or set it to the Claude Code config folder of your login, \"default\", or \"off\""}
	}
	if c.Profile == ProfileOff && len(c.Providers()) == 0 {
		return &Error{Key: "profile", Msg: "Claude Code is off, and no other tool has a home folder. Run `modeltap setup`"}
	}
	if c.Profile != "default" && c.Profile != ProfileOff {
		st, err := os.Stat(ExpandHome(c.Profile))
		if err != nil || !st.IsDir() {
			return &Error{Key: "profile", Msg: fmt.Sprintf("the folder %s does not exist", c.Profile)}
		}
	}
	// FR-026.2, FR-028.2, FR-037.2: a backend home must be a folder in which the owner signed in.
	for _, h := range []struct{ key, val string }{{"codex_home", c.CodexHome}, {"agy_home", c.AgyHome}, {"opencode_home", c.OpenCodeHome}} {
		if h.val == "" {
			continue
		}
		if st, err := os.Stat(ExpandHome(h.val)); err != nil || !st.IsDir() {
			return &Error{Key: h.key, Msg: fmt.Sprintf("the folder %s does not exist", h.val)}
		}
	}
	return nil
}

// Port returns the listen port.
func (c *Config) Port() string {
	_, p, _ := net.SplitHostPort(c.Listen)
	return p
}

// ProfileDir returns the expanded profile folder, or "" for "default".
func (c *Config) ProfileDir() string {
	if c.Profile == "default" || c.Profile == ProfileOff {
		return ""
	}
	return ExpandHome(c.Profile)
}

// Claude returns the expanded claude path.
func (c *Config) Claude() string { return ExpandHome(c.ClaudePath) }

// Codex returns the expanded codex path.
func (c *Config) Codex() string { return ExpandHome(c.CodexPath) }

// Agy returns the expanded agy path.
func (c *Config) Agy() string { return ExpandHome(c.AgyPath) }

// CodexHomeDir returns the expanded codex home folder, or "" when the config sets none.
func (c *Config) CodexHomeDir() string { return expandOpt(c.CodexHome) }

// OpenCode returns the expanded opencode path.
func (c *Config) OpenCode() string { return ExpandHome(c.OpenCodePath) }

// OpenCodeHomeDir returns the expanded OpenCode home folder, or "" when the config sets none.
func (c *Config) OpenCodeHomeDir() string { return expandOpt(c.OpenCodeHome) }

// AgyHomeDir returns the expanded agy home folder, or "" when the config sets none.
func (c *Config) AgyHomeDir() string { return expandOpt(c.AgyHome) }

func expandOpt(p string) string {
	if p == "" {
		return ""
	}
	return ExpandHome(p)
}

// BackendName returns the backend of the model. An entry without one uses claude (FR-025.1).
func (m Model) BackendName() string {
	if m.Backend == "" {
		return BackendClaude
	}
	return m.Backend
}

func knownBackend(b string) bool {
	for _, k := range Backends {
		if k == b {
			return true
		}
	}
	return false
}

// system is the operating system. Tests change it.
var system = runtime.GOOS

// Runs reports whether the runs of a provider work on this system. agy runs a tool when the hook that checks its tool
// calls fails, and on Windows that hook does not start (FR-047.7).
func Runs(provider string) bool { return provider != BackendAgy || system != "windows" }

// HasBackend reports whether a backend can run: claude unless the profile is "off", the others only with
// a home folder in the config (FR-025.2).
func (c *Config) HasBackend(b string) bool {
	switch b {
	case BackendClaude:
		return c.Profile != ProfileOff
	case BackendCodex:
		return c.CodexHome != ""
	case BackendAgy:
		return c.AgyHome != "" && Runs(BackendAgy)
	case BackendOpenCode:
		return c.OpenCodeHome != ""
	}
	return false
}

// Providers lists the backends that can run, in the order of Backends.
func (c *Config) Providers() []string {
	var out []string
	for _, b := range Backends {
		if c.HasBackend(b) {
			out = append(out, b)
		}
	}
	return out
}

// ActiveModels returns the model list without the models of backends that have no home folder
// (FR-025.2).
func (c *Config) ActiveModels() []Model {
	out := make([]Model, 0, len(c.Models))
	for _, m := range c.Models {
		if c.HasBackend(m.BackendName()) {
			out = append(out, m)
		}
	}
	return out
}

// Data returns the expanded data folder.
func (c *Config) Data() string { return ExpandHome(c.DataDir) }

// DBPath is the SQLite file for keys and the request log.
func (c *Config) DBPath() string { return filepath.Join(c.Data(), "modeltap.db") }

// RunsDir holds one folder per run.
func (c *Config) RunsDir() string { return filepath.Join(c.Data(), "runs") }

// SocketPath is the control socket of status, ps, and kill (FR-023.3).
func (c *Config) SocketPath() string { return filepath.Join(c.Data(), "modeltap.sock") }

// LogDir holds the process log files.
func (c *Config) LogDir() string { return filepath.Join(c.Data(), "logs") }

// FindModel looks up a model by ID or alias. A model of a backend without a home folder is not
// found, so that its request gets the error of FR-006.8 (FR-025.2).
func (c *Config) FindModel(name string) (Model, bool) { return findModel(c.ActiveModels(), name) }

func findModel(models []Model, name string) (Model, bool) {
	for _, m := range models {
		if m.ID == name {
			return m, true
		}
		for _, a := range m.Aliases {
			if a == name {
				return m, true
			}
		}
	}
	return Model{}, false
}

// Key returns the settings of a key. A key with no section gets the defaults.
func (c *Config) Key(name string) KeyConfig {
	if k, ok := c.Keys[name]; ok {
		return k
	}
	return keyDefaults(KeyConfig{})
}

// keyDefaults fills the settings that a key section leaves out.
func keyDefaults(k KeyConfig) KeyConfig {
	if k.PermissionMode == "" {
		k.PermissionMode = "dontAsk"
	}
	if k.AgentTools == nil {
		k.AgentTools = append([]string(nil), DefaultAgentTools...)
	}
	if k.CodexSandbox == "" {
		k.CodexSandbox = DefaultCodexSandbox // FR-033.2
	}
	if k.AgyAgentTools == nil {
		k.AgyAgentTools = append([]string(nil), DefaultAgyAgentTools...) // FR-033.3
	}
	return k
}

// Marshal writes the effective config as TOML (FR-017.9).
func (c *Config) Marshal() ([]byte, error) {
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	enc.SetIndentTables(true)
	if err := enc.Encode(c); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteDefault writes the commented default config. It does not replace a file unless force is true (FR-017.8).
func WriteDefault(path string, force bool) error {
	if !force {
		if _, err := os.Stat(path); err == nil {
			return &Error{Msg: fmt.Sprintf("%s exists. Add --force to replace it", path)}
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(Template), 0o600)
}
