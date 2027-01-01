package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"modeltap/internal/backend"
	"modeltap/internal/config"
	"modeltap/internal/opencode"
	"modeltap/internal/server"
	"modeltap/internal/sys"
)

// lockInstance takes the instance lock of the data folder, so that a second modeltap process with the
// same data folder does not start (FR-017.11). The lock lasts while the returned file stays open.
func lockInstance(dataDir string) (*os.File, error) {
	p := filepath.Join(dataDir, "modeltap.pid")
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := sys.Lock(f); err != nil {
		b, _ := os.ReadFile(p)
		f.Close()
		pid := strings.TrimSpace(string(b))
		if pid == "" {
			pid = "unknown"
		}
		return nil, fmt.Errorf("another modeltap process (pid %s) runs with the data folder %s, so modeltap does not start", pid, dataDir)
	}
	f.Truncate(0)
	f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	return f, nil
}

var versionRE = regexp.MustCompile(`\b\d+\.\d+\.\d+\b`)

// fullVersionRE takes the name of a test version too, for example 0.180.0-alpha.1.
var fullVersionRE = regexp.MustCompile(`\b\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?`)

// codexVersion runs `codex --version`, which makes no model request, and returns "0.173.0" from
// "codex-cli 0.173.0".
func codexVersion(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Dir = workDir()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	v := fullVersionRE.FindString(string(out))
	if v == "" {
		return "", fmt.Errorf("codex --version printed no version")
	}
	return v, nil
}

// homeEnv is the environment of a command that runs in another home folder.
func homeEnv(home string, extra ...string) []string {
	set := map[string]string{}
	sys.SetHome(set, home)
	return backend.ChildEnv(os.Environ(), []string{"PATH"}, nil, set, extra)
}

// agyVersion runs `agy --version` in the agy home, which makes no model request.
func agyVersion(path, home string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env, cmd.Dir = homeEnv(home), workDir()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s --version failed: %v", path, err)
	}
	v := fullVersionRE.FindString(string(out))
	if v == "" {
		return "", fmt.Errorf("agy --version printed no version")
	}
	return v, nil
}

// openCodeVersion runs `opencode --version` in the opencode home, which makes no model request.
func openCodeVersion(path, home string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env, cmd.Dir = homeEnv(home, "OPENCODE_DISABLE_AUTOUPDATE=1"), workDir()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s --version failed: %v", path, err)
	}
	v := versionRE.FindString(strings.ReplaceAll(string(out), "v", " "))
	if v == "" {
		return "", fmt.Errorf("%s --version printed no version", path)
	}
	return v, nil
}

// newOpenCode makes the opencode backend of a config.
func newOpenCode(c *config.Config, log *slog.Logger) *opencode.OpenCode {
	return opencode.New(opencode.Config{Path: c.OpenCode(), Home: c.OpenCodeHomeDir(), Provider: c.OpenCodeProvider, EnvAllowlist: c.EnvAllowlist,
		RunsDir: c.RunsDir(), CancelGrace: c.Limits.CancelGrace.Duration, MaxLineBytes: int(c.Limits.MaxLineBytes), Log: log})
}

// agyRunsDir is the folder of the agy run folders: outside the home, under the temporary folder, or on Linux in the
// folder that the system makes for this user. agy can load rules, skills, and hooks from the folders above its
// working folder. So a temporary folder that all users share, or a folder in it, is not an option, and the data folder
// takes its place.
// The name holds a hash of the data folder, so that modeltap processes with other data folders, such as tests, never
// end or delete each other's runs (FR-013.4).
func agyRunsDir(c *config.Config) string {
	sum := sha256.Sum256([]byte(c.Data()))
	name := "modeltap-agy-runs-" + hex.EncodeToString(sum[:4])
	dirs := []string{os.TempDir()}
	if runtime.GOOS == "linux" {
		dirs = []string{os.Getenv("XDG_RUNTIME_DIR"), fmt.Sprintf("/run/user/%d", os.Getuid()), os.TempDir()}
	}
	for _, d := range dirs {
		if st, err := os.Stat(d); err == nil && filepath.IsAbs(d) && st.IsDir() && sys.Mine(st) && sys.OnlyOwner(st) && sys.OpenPart(d, false) == "" {
			return filepath.Join(d, name)
		}
	}
	return filepath.Join(c.RunsDir(), "agy")
}

// claudeVersion runs `claude --version`, which makes no model request.
func claudeVersion(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	home, _ := os.UserHomeDir()
	cmd.Env, cmd.Dir = homeEnv(home), workDir()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s --version failed: %v", path, err)
	}
	v := versionRE.FindString(string(out))
	if v == "" {
		return "", fmt.Errorf("%s --version printed no version", path)
	}
	return v, nil
}

// doctorState is the record of the last `doctor --live` pass (FR-018.4).
type doctorState struct {
	LivePassedVersion string    `json:"live_passed_version"`
	Time              time.Time `json:"time"`
	// Backends holds the last doctor --live pass of codex and agy (FR-035.3).
	Backends map[string]backendPass `json:"backends,omitempty"`
}

func doctorStatePath(c *config.Config) string { return filepath.Join(c.Data(), "doctor.json") }

func readDoctorState(c *config.Config) doctorState {
	var st doctorState
	if b, err := os.ReadFile(doctorStatePath(c)); err == nil {
		json.Unmarshal(b, &st)
	}
	return st
}

func writeDoctorState(c *config.Config, st doctorState) error {
	b, _ := json.MarshalIndent(st, "", "  ")
	return os.WriteFile(doctorStatePath(c), append(b, '\n'), 0o600)
}

// versionWarning returns the start warning of FR-018.4, or "" when the version passed doctor --live.
func versionWarning(c *config.Config, version string) string {
	st := readDoctorState(c)
	switch {
	case version == "":
		return "the Claude Code version is not known. Run `modeltap doctor --live`"
	case st.LivePassedVersion == "":
		return fmt.Sprintf("Claude Code %s has not passed `modeltap doctor --live`. Run it to check the contract", version)
	case st.LivePassedVersion != version:
		return fmt.Sprintf("Claude Code %s is not the version that last passed `modeltap doctor --live` (%s). Run it again to check the contract", version, st.LivePassedVersion)
	}
	return ""
}

// call sends a control request to the running server (FR-023.3).
func (a *app) call(c *config.Config, req server.ControlRequest) (server.ControlReply, error) {
	rep, err := server.Call(c.SocketPath(), req)
	if err != nil {
		return rep, fmt.Errorf("modeltap is not running (no answer on %s)", c.SocketPath())
	}
	if rep.Error != "" {
		return rep, errors.New(rep.Error)
	}
	return rep, nil
}

func localTime(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") }

// status shows the server state (FR-017.4, FR-022.2, FR-024.2).
func (a *app) status(args []string) int {
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	defer tw.Flush()
	rep, err := a.call(&c, server.ControlRequest{Cmd: "status"})
	if err != nil {
		v, verr := "off", error(nil)
		if c.HasBackend(config.BackendClaude) {
			v, verr = claudeVersion(c.Claude())
		}
		if verr != nil {
			v = "unknown (" + verr.Error() + ")"
		}
		fmt.Fprintf(tw, "State:\tstopped\n")
		fmt.Fprintf(tw, "Port:\t%s (%s)\n", c.Port(), c.Listen)
		fmt.Fprintf(tw, "Claude Code:\t%s\n", v)
		fmt.Fprintf(tw, "Profile:\t%s\n", c.Profile)
		return 1
	}
	st := rep.Status
	fmt.Fprintf(tw, "State:\t%s\n", st.State)
	fmt.Fprintf(tw, "Port:\t%s (%s)\n", st.Port, st.Listen)
	fmt.Fprintf(tw, "Active runs:\t%d\n", st.Active)
	fmt.Fprintf(tw, "Queued requests:\t%d\n", st.Queued)
	if st.Profile == config.ProfileOff {
		st.ClaudeVersion = "off"
	}
	fmt.Fprintf(tw, "Claude Code:\t%s\n", or(st.ClaudeVersion, "unknown"))
	fmt.Fprintf(tw, "Profile:\t%s\n", st.Profile)
	fmt.Fprintf(tw, "modeltap:\t%s, pid %d, started %s\n", st.Version, st.PID, localTime(st.Started))
	if b := st.Block; b != nil {
		switch b.Reason {
		case "overage":
			fmt.Fprintf(tw, "Runs refused:\tpaid overage is in use, until %s\n", localTime(b.Until))
		default:
			fmt.Fprintf(tw, "Runs paused:\tthe Claude plan limit is reached, until %s\n", localTime(b.Until))
		}
	}
	for _, name := range config.Backends[1:] {
		if v, ok := st.BackendVersions[name]; ok {
			fmt.Fprintf(tw, "%s version:\t%s\n", name, v)
		}
		if b := st.BackendBlocks[name]; b != nil { // FR-034.3
			fmt.Fprintf(tw, "%s runs paused:\tthe %s plan limit is reached, until %s\n", name, name, localTime(b.Until))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(st.BackendBlocks)) { // the accounts (FR-040.4)
		if !slices.Contains(config.Backends, name) {
			fmt.Fprintf(tw, "%s runs paused:\tthe %s plan limit is reached, until %s\n", name, name, localTime(st.BackendBlocks[name].Until))
		}
	}
	return 0
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// ps lists the queued and running requests (FR-023.1).
func (a *app) ps(args []string) int {
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	rep, err := a.call(&c, server.ControlRequest{Cmd: "ps"})
	if err != nil {
		return a.fail(err)
	}
	if len(rep.Requests) == 0 {
		fmt.Fprintln(a.stdout, "No queued or running requests.")
		return 0
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tKEY\tMODE\tBACKEND\tMODEL\tSTATE\tELAPSED")
	for _, r := range rep.Requests {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Key, r.Mode, or(r.Backend, "-"), r.Model, r.State, (time.Duration(r.ElapsedMS) * time.Millisecond).Round(100*time.Millisecond))
	}
	tw.Flush()
	return 0
}

// kill ends a request or all requests (FR-023.2).
func (a *app) kill(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(a.stderr, "usage: modeltap kill <id> | modeltap kill --all")
		return 2
	}
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	req := server.ControlRequest{Cmd: "kill", ID: args[0]}
	if args[0] == "--all" {
		req = server.ControlRequest{Cmd: "kill", All: true}
	}
	rep, err := a.call(&c, req)
	if err != nil {
		return a.fail(err)
	}
	if len(rep.Ended) == 0 {
		fmt.Fprintln(a.stdout, "No queued or running requests.")
	}
	for _, id := range rep.Ended {
		fmt.Fprintf(a.stdout, "Ended %s\n", id)
	}
	return 0
}
