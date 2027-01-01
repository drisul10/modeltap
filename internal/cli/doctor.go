package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/prompt"
	"modeltap/internal/runner"
	"modeltap/internal/server"
	"modeltap/internal/streamjson"
	"modeltap/internal/sys"
)

// referenceMaxInput is the NFR-003.1 limit for the reference request.
const referenceMaxInput = 1000

// errInitSeen ends the tool check run after its init event.
var errInitSeen = errors.New("init event read")

type doctorRun struct {
	a      *app
	failed bool
}

// The texts can hold the output of a CLI, so clean takes out the control characters of a terminal.
func (d *doctorRun) ok(name, msg string) {
	fmt.Fprintf(d.a.stdout, "ok    %-12s %s\n", name, clean(msg))
}
func (d *doctorRun) fail(name, msg string) {
	d.failed = true
	fmt.Fprintf(d.a.stdout, "FAIL  %-12s %s\n", name, clean(msg))
}
func (d *doctorRun) skip(name, msg string) {
	fmt.Fprintf(d.a.stdout, "skip  %-12s %s\n", name, clean(msg))
}

// doctor checks the binary, the Claude Code version, the profile folder, the port, and the config
// without a model request (FR-018.2). --live adds the reference request (FR-018.3) and the tool
// name check (FR-018.6). The exit code is 0 when all checks pass and 1 otherwise (FR-018.5).
func (a *app) doctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	live := fs.Bool("live", false, "also run the reference request and the tool name check (uses plan quota)")
	model := fs.String("model", "", "model for --live (default: claude-haiku-5-5 when listed, else the first model)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	d := &doctorRun{a: a}
	c, err := a.load()
	if err != nil {
		d.fail("config", err.Error())
		return 1
	}
	d.ok("config", a.configPath)

	version := ""
	useClaude := c.HasBackend(config.BackendClaude)
	if !useClaude {
		d.skip("binary", "Claude Code is off")
	} else if !sys.IsExecutable(c.Claude()) {
		d.fail("binary", fmt.Sprintf("%s is not an executable file", c.Claude()))
	} else {
		d.ok("binary", c.Claude())
		if v, err := claudeVersion(c.Claude()); err != nil {
			d.fail("version", err.Error())
		} else {
			version = v
			msg := "Claude Code " + v
			if st := readDoctorState(&c); st.LivePassedVersion != "" {
				msg += fmt.Sprintf(". Last doctor --live pass: %s on %s", st.LivePassedVersion, st.Time.Local().Format(time.DateOnly))
			} else {
				msg += ". No doctor --live pass is recorded"
			}
			d.ok("version", msg)
		}
	}
	if err := c.CheckRuntime(); err != nil {
		d.fail("profile", err.Error())
	} else if !useClaude {
		d.ok("profile", "off")
	} else if c.Profile == "default" {
		d.ok("profile", "default (CLAUDE_CONFIG_DIR unset)")
	} else {
		d.ok("profile", c.ProfileDir())
	}
	if err := os.MkdirAll(c.Data(), 0o700); err != nil {
		d.fail("data", err.Error())
	} else {
		d.ok("data", c.Data())
	}
	if msg, err := checkPort(&c); err != nil {
		d.fail("port", err.Error())
	} else {
		d.ok("port", msg)
	}
	claudeOK := !d.failed && useClaude
	backends := d.backendChecks(&c) // FR-035.1
	d.accountChecks(&c)
	d.jevCheck(&c)
	if *live {
		if b := server.SavedPlanBlock(c.Data()); b != nil && claudeOK { // FR-022.1, FR-024.1: no run during a block
			d.fail("live", fmt.Sprintf("modeltap refuses runs until %s (%s), so doctor --live starts no run", b.Until.Local().Format(time.DateTime), b.Reason))
			claudeOK = false
		}
		if !useClaude {
			d.skip("live", "Claude Code is off")
		} else if !claudeOK {
			d.skip("live", "an earlier check failed")
		} else {
			d.liveChecks(&c, *model, version)
		}
		d.backendLive(&c, backends) // FR-035.2
	}
	if d.failed {
		return 1
	}
	return 0
}

// checkPort passes when the port is free or when modeltap answers on it.
func checkPort(c *config.Config) (string, error) {
	ln, err := net.Listen("tcp4", c.Listen)
	if err == nil {
		ln.Close()
		return fmt.Sprintf("%s is free", c.Listen), nil
	}
	if !sys.PortInUse(err) {
		return "", fmt.Errorf("cannot listen on %s: %v", c.Listen, err)
	}
	if v := health(c); v != "" {
		return fmt.Sprintf("%s serves modeltap %s", c.Listen, v), nil
	}
	return "", fmt.Errorf("the port %s is in use by another program", c.Port())
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func (d *doctorRun) runner(c *config.Config) *runner.Runner {
	return runner.New(runner.Config{ClaudePath: c.Claude(), ProfileDir: c.ProfileDir(), EnvAllowlist: c.EnvAllowlist, RunsDir: c.RunsDir(),
		CancelGrace: c.Limits.CancelGrace.Duration, MaxLineBytes: int(c.Limits.MaxLineBytes), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

func (d *doctorRun) liveChecks(c *config.Config, modelName, version string) {
	m, ok := doctorModel(c, modelName)
	if !ok {
		d.fail("live", fmt.Sprintf("model %q is not on the model list, or is not a claude model", modelName))
		return
	}
	r := d.runner(c)
	stdin, _ := prompt.Encode([]prompt.Block{{"type": "text", "text": "Hi"}})
	spec := runner.Spec{ID: "doctor-" + prompt.NewID(""), Model: m.ClaudeModel, System: "Reply with OK.", Stdin: stdin, Timeout: 2 * time.Minute, Idle: time.Minute}
	tr := &streamjson.Tracker{}
	res, err := r.Run(context.Background(), spec, func(ev *streamjson.Event) error {
		if ev.Type == "system" && ev.Subtype == "init" {
			if err := streamjson.CheckAPIKeySource(ev); err != nil {
				return err
			}
			if err := streamjson.CheckPureInit(ev); err != nil {
				return err
			}
		}
		tr.Add(ev)
		return nil
	})
	if tr.Init != nil && tr.Init.ClaudeCodeVersion != "" {
		version = tr.Init.ClaudeCodeVersion
	}
	switch {
	case err != nil:
		d.fail("reference", fmt.Sprintf("the run failed: %v", err))
		return
	case tr.Result == nil:
		d.fail("reference", fmt.Sprintf("the run ended without a result (exit code %d): %s", res.ExitCode, lastLine(res.Stderr)))
		return
	case tr.Result.IsError || tr.Result.Subtype != "success":
		d.fail("reference", fmt.Sprintf("the run ended with an error: %s", tr.Result.Result))
		return
	}
	u := tr.Result.Usage
	if u == nil {
		u = &streamjson.Usage{}
	}
	total := u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
	msg := fmt.Sprintf("%s replied %q. Input tokens %d (input %d, cache creation %d, cache read %d), output tokens %d, cost estimate USD %.6f, %s",
		m.ID, tr.Result.Result, total, u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens, u.OutputTokens, tr.Result.TotalCostUSD, res.Duration.Round(10*time.Millisecond))
	if total > referenceMaxInput {
		d.fail("reference", msg+fmt.Sprintf(". More than %d input tokens (NFR-003.1)", referenceMaxInput))
	} else {
		d.ok("reference", msg)
	}
	d.toolCheck(c, r, m, version)
	if !d.failed && version != "" {
		st := readDoctorState(c) // keeps the records of the other backends
		st.LivePassedVersion, st.Time = version, time.Now()
		if err := writeDoctorState(c, st); err != nil {
			d.fail("record", err.Error())
		} else {
			d.ok("record", fmt.Sprintf("Claude Code %s passed doctor --live", version))
		}
	}
}

// toolCheck starts an agent-mode run with the tool names of the agent keys and compares them with
// the tools that its init event lists (FR-018.6). The run ends after the init event.
func (d *doctorRun) toolCheck(c *config.Config, r *runner.Runner, m config.Model, version string) {
	names := map[string]bool{}
	for _, k := range c.Keys {
		if k.Agent {
			for _, t := range k.AgentTools {
				names[t] = true
			}
		}
	}
	if len(names) == 0 {
		d.skip("tools", "no key uses agent mode")
		return
	}
	var list []string
	for n := range names {
		list = append(list, n)
	}
	sort.Strings(list)
	wd, err := os.MkdirTemp(c.Data(), "doctor-wd-")
	if err != nil {
		d.fail("tools", err.Error())
		return
	}
	defer os.RemoveAll(wd)
	stdin, _ := prompt.Encode([]prompt.Block{{"type": "text", "text": "Hi"}})
	spec := runner.Spec{ID: "doctor-" + prompt.NewID(""), Model: m.ClaudeModel, System: "Reply with OK.", Stdin: stdin, Timeout: 2 * time.Minute, Idle: time.Minute,
		Agent: &runner.Agent{WorkDir: wd, Tools: list, PermissionMode: "dontAsk"}}
	var init *streamjson.Event
	res, err := r.Run(context.Background(), spec, func(ev *streamjson.Event) error {
		if ev.Type == "system" && ev.Subtype == "init" {
			init = ev
			return errInitSeen
		}
		return nil
	})
	if init == nil {
		d.fail("tools", fmt.Sprintf("the tool check run sent no init event (exit code %d, %v): %s", res.ExitCode, err, lastLine(res.Stderr)))
		return
	}
	known := map[string]bool{}
	for _, t := range init.Tools {
		known[t] = true
	}
	var unknown []string
	for _, n := range list {
		if !known[n] {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) > 0 {
		for _, n := range unknown {
			d.fail("tools", fmt.Sprintf("Claude Code %s does not list the key tool %q", version, n))
		}
		return
	}
	d.ok("tools", fmt.Sprintf("Claude Code lists every key tool: %s", strings.Join(list, ", ")))
}

// doctorModel picks the model of the live checks. They run on the claude backend only, so a codex or
// agy model is not found.
func doctorModel(c *config.Config, name string) (config.Model, bool) {
	if name == "" {
		name = "claude-haiku-5-5"
		if _, ok := c.FindModel(name); !ok {
			for _, m := range c.ActiveModels() {
				if m.BackendName() == config.BackendClaude {
					return m, true
				}
			}
			return config.Model{}, false
		}
	}
	m, ok := c.FindModel(name)
	if !ok || m.BackendName() != config.BackendClaude {
		return config.Model{}, false
	}
	return m, true
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
