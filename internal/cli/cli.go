// Package cli is the modeltap command tree (FR-017.5).
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"modeltap/internal/agy"
	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/codex"
	"modeltap/internal/config"
	"modeltap/internal/keys"
	"modeltap/internal/media"
	"modeltap/internal/opencode"
	"modeltap/internal/proc"
	"modeltap/internal/queue"
	"modeltap/internal/reqlog"
	"modeltap/internal/runner"
	"modeltap/internal/server"
	"modeltap/internal/store"
	"modeltap/internal/sys"
)

type command struct {
	name    string
	summary string
	run     func(a *app, args []string) int
}

// Commands lists every command of FR-017.5, in help order.
var Commands = []command{
	{"setup", "Find the tools and accounts, and set modeltap up: setup [what you want, in your own words]", (*app).setup},
	{"serve", "Run the server in the foreground", (*app).serve},
	{"install", "Install the background service, which starts at login", (*app).install},
	{"uninstall", "Stop and remove the background service. Keeps the config and logs", (*app).uninstall},
	{"start", "Start the background service", (*app).start},
	{"stop", "Stop the background service", (*app).stop},
	{"restart", "Restart the background service", (*app).restart},
	{"status", "Show state, port, runs, queue, Claude Code version, and profile", (*app).status},
	{"logs", "Show the request log: logs [-n 50] [--since <date>] [--key <name>] [--process]", (*app).logs},
	{"connect", "Give a project its key: connect [folder] [--model <model>] [--name <key name>] [--replace]", (*app).connect},
	{"projects", "List the projects that use modeltap, with their folders and models", (*app).projects},
	{"keys", "Manage keys: keys create <name> [--model <model>] [--env] | keys list [--all] | keys revoke <name>", (*app).keys},
	{"stats", "Show usage per key, model, and day: stats [--since <date>]", (*app).stats},
	{"doctor", "Check the binary, version, profile, port, and config: doctor [--live] [--model <name>]", (*app).doctor},
	{"config", "config init [--force] | config show", (*app).config},
	{"ps", "List running and queued requests", (*app).ps},
	{"kill", "End a request: kill <id> | kill --all", (*app).kill},
}

type app struct {
	configPath string
	stdout     io.Writer
	stderr     io.Writer
	ctx        context.Context // ends serve; tests set it
	stdin      *bufio.Reader   // answers to questions
	term       *os.File        // the terminal, for the sign-in of a tool
	tty        bool            // a person can answer questions
	dir        string          // working folder
}

// Run runs the command line and returns the exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	return RunContext(context.Background(), args, stdout, stderr)
}

// RunContext is Run with a context that ends `serve`, for tests.
func RunContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	// `modeltap hook agy` is the tool hook of agy runs. agy starts it once per tool call with
	// HOME set to the agy home, so it loads no config and opens no database or log file.
	if len(args) >= 2 && args[0] == "hook" && args[1] == "agy" {
		return agy.Hook(args[2:], os.Stdin, stdout, os.Getenv)
	}
	a := &app{configPath: config.DefaultPath(), stdout: stdout, stderr: stderr, ctx: ctx, stdin: bufio.NewReader(os.Stdin), term: os.Stdin}
	if out, ok := stdout.(*os.File); ok {
		a.tty = sys.IsTerminal(os.Stdin) && sys.IsTerminal(out)
	}
	a.dir, _ = os.Getwd()
	return a.main(args)
}

// main runs one command line. Without a command it sets modeltap up, or starts it and shows its state (FR-046).
func (a *app) main(args []string) int {
	stdout, stderr := a.stdout, a.stderr
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--config" || args[i] == "-config":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "modeltap: --config needs a path")
				return 2
			}
			a.configPath = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--config="):
			a.configPath = strings.TrimPrefix(args[i], "--config=")
		default:
			rest = append(rest, args[i])
		}
	}
	if len(rest) == 0 {
		return a.home()
	}
	if rest[0] == "help" || rest[0] == "-h" || rest[0] == "--help" {
		a.usage(stdout)
		return 0
	}
	if rest[0] == "version" || rest[0] == "--version" {
		fmt.Fprintln(stdout, "modeltap", server.Version)
		return 0
	}
	for _, c := range Commands {
		if c.name == rest[0] {
			return c.run(a, rest[1:])
		}
	}
	fmt.Fprintf(stderr, "modeltap: unknown command %q\n\n", rest[0])
	a.usage(stderr)
	return 2
}

func (a *app) usage(w io.Writer) {
	fmt.Fprintf(w, "modeltap %s: the Anthropic Messages API on this computer, served by claude, codex, agy, and opencode\n\n", server.Version)
	fmt.Fprintln(w, "Usage: modeltap [--config <path>] [<command> [arguments]]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Without a command, modeltap sets itself up the first time. After that it starts the service and shows its state.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, c := range Commands {
		fmt.Fprintf(tw, "  %s\t%s\n", c.name, c.summary)
	}
	tw.Flush()
	fmt.Fprintf(w, "\nConfig file: %s\n", a.configPath)
}

func (a *app) fail(err error) int {
	fmt.Fprintln(a.stderr, "modeltap:", clean(err.Error()))
	return 1
}

func (a *app) load() (config.Config, error) { return config.Load(a.configPath) }

func (a *app) config(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(a.stderr, "usage: modeltap config init [--force] | modeltap config show")
		return 2
	}
	switch args[0] {
	case "init":
		fs := flag.NewFlagSet("config init", flag.ContinueOnError)
		fs.SetOutput(a.stderr)
		force := fs.Bool("force", false, "replace an existing config file")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if err := config.WriteDefault(a.configPath, *force); err != nil {
			return a.fail(err)
		}
		fmt.Fprintf(a.stdout, "Wrote %s. Run `modeltap` to choose the tools.\n", a.configPath)
		return 0
	case "show":
		c, err := a.load()
		if err != nil {
			return a.fail(err)
		}
		b, err := c.Marshal()
		if err != nil {
			return a.fail(err)
		}
		fmt.Fprintf(a.stdout, "# Effective config from %s\n", a.configPath)
		a.stdout.Write(b)
		return 0
	}
	fmt.Fprintf(a.stderr, "modeltap config: unknown subcommand %q\n", args[0])
	return 2
}

func (a *app) keys(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(a.stderr, "usage: modeltap keys create <name> [--model <model>] [--env] | keys list [--all] | keys revoke <name>")
		return 2
	}
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	db, err := store.Open(c.DBPath())
	if err != nil {
		return a.fail(err)
	}
	defer db.Close()
	ks := keys.New(db)
	switch args[0] {
	case "create":
		return a.createKey(&c, ks, args[1:])
	case "list":
		all := len(args) > 1 && args[1] == "--all"
		list, err := ks.List(all)
		if err != nil {
			return a.fail(err)
		}
		tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tCREATED\tLAST USED\tSTATE\tSETTINGS")
		for _, k := range list {
			used := "never"
			if !k.LastUsed.IsZero() {
				used = k.LastUsed.Local().Format(time.DateTime)
			}
			state := "active"
			if k.Revoked {
				state = "revoked"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", k.Name, k.CreatedAt.Local().Format(time.DateTime), used, state, keySettings(c.Key(k.Name)))
		}
		tw.Flush()
		return 0
	case "revoke":
		if len(args) != 2 {
			fmt.Fprintln(a.stderr, "usage: modeltap keys revoke <name>")
			return 2
		}
		if err := ks.Revoke(args[1]); err != nil {
			return a.fail(fmt.Errorf("%s: %w", args[1], err))
		}
		fmt.Fprintf(a.stdout, "Key %q revoked. The next request with it gets HTTP 401.\n", args[1])
		// FR-009.8: the running server ends the key's active runs and queued requests.
		rep, err := server.Call(c.SocketPath(), server.ControlRequest{Cmd: "revoke", Key: args[1]})
		if err == nil && rep.Error != "" {
			err = errors.New(rep.Error)
		}
		if err != nil {
			if lock, e := lockInstance(c.Data()); e == nil {
				lock.Close()
				return 0 // no server runs, so no requests
			}
			return a.fail(fmt.Errorf("the running requests of the key could not be ended: %w. Run `modeltap restart` to end them", err))
		}
		if len(rep.Ended) > 0 {
			fmt.Fprintf(a.stdout, "Ended %d active or queued requests of the key: %s\n", len(rep.Ended), strings.Join(rep.Ended, ", "))
		}
		return 0
	}
	fmt.Fprintf(a.stderr, "modeltap keys: unknown subcommand %q\n", args[0])
	return 2
}

// createKey makes a key and prints the lines for the .env file of a project (FR-039).
func (a *app) createKey(c *config.Config, ks *keys.Store, args []string) int {
	usage := func() int {
		fmt.Fprintln(a.stderr, "usage: modeltap keys create <name> [--model <provider>/<model>[:<effort>]] [--env]")
		return 2
	}
	var name, model string
	envOnly := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--env":
			envOnly = true
		case args[i] == "--model" && i+1 < len(args):
			i++
			model = args[i]
		case strings.HasPrefix(args[i], "--model="):
			model = strings.TrimPrefix(args[i], "--model=")
		case strings.HasPrefix(args[i], "-") || name != "":
			return usage()
		default:
			name = args[i]
		}
	}
	if name == "" {
		return usage()
	}
	model, vars, err := projectModel(c, model) // before the key exists, so that a wrong name leaves no key behind
	if err != nil {
		return a.fail(err)
	}
	key, err := ks.Create(name)
	if err != nil {
		return a.fail(err)
	}
	env := vars.lines(c.Listen, key, model)
	if envOnly {
		fmt.Fprint(a.stdout, env)
		return 0
	}
	fmt.Fprintf(a.stdout, "Key %q created. Copy it now. modeltap shows it only this one time:\n\n%s\n\nLines for the .env file of the project:\n\n%s\n", name, key, env)
	if vars == jevVars {
		return 0
	}
	fmt.Fprintln(a.stdout, "MODELTAP_MODEL is <provider>/<model> or <provider>/<model>:<effort>. Send it as the \"model\" of each request.")
	fmt.Fprintf(a.stdout, "Providers of this modeltap: %s. Effort levels: %s.\n", strings.Join(c.Providers(), ", "), strings.Join(api.Efforts, ", "))
	if names := c.AccountNames(); len(names) > 0 {
		fmt.Fprintf(a.stdout, "Accounts, in place of the provider: %s.\n", strings.Join(names, ", "))
	}
	return 0
}

func keySettings(k config.KeyConfig) string {
	var p []string
	p = append(p, fmt.Sprintf("log_content=%t", k.LogContent))
	if k.MaxParallel > 0 {
		p = append(p, fmt.Sprintf("max_parallel=%d", k.MaxParallel))
	}
	if k.RequestsPerMinute > 0 {
		p = append(p, fmt.Sprintf("requests_per_minute=%d", k.RequestsPerMinute))
	}
	if k.Agent {
		folders := append([]string(nil), k.AgentFolders...)
		sort.Strings(folders)
		p = append(p, fmt.Sprintf("agent=true folders=%s tools=%s mode=%s", strings.Join(folders, ","), strings.Join(k.AgentTools, ","), k.PermissionMode))
	}
	if k.MaxBudgetUSD > 0 {
		p = append(p, fmt.Sprintf("max_budget_usd=%g", k.MaxBudgetUSD))
	}
	return strings.Join(p, " ")
}

// serve runs the server in the foreground until SIGTERM or SIGINT.
func (a *app) serve(args []string) int {
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	if err := c.CheckRuntime(); err != nil {
		return a.fail(err)
	}
	useClaude := c.HasBackend(config.BackendClaude)
	if useClaude && !sys.IsExecutable(c.Claude()) {
		return a.fail(fmt.Errorf("claude_path %s is not an executable file", c.Claude()))
	}
	if err := os.MkdirAll(c.Data(), 0o700); err != nil {
		return a.fail(err)
	}
	if err := os.Chmod(c.Data(), 0o700); err != nil { // the folder of the control socket, also when it is older
		return a.fail(err)
	}
	// FR-017.11: one modeltap process per data folder. The lock comes before CleanStale, so a second
	// process never ends the runs of the first.
	lock, err := lockInstance(c.Data())
	if err != nil {
		return a.fail(err)
	}
	defer lock.Close()
	rot, err := reqlog.OpenRotator(filepath.Join(c.LogDir(), "modeltap.log"), c.Log.ProcessLogBytes, c.Log.ProcessLogFiles)
	if err != nil {
		return a.fail(err)
	}
	defer rot.Close()
	var level slog.Level
	if err := level.UnmarshalText([]byte(c.Log.ProcessLogLevel)); err != nil {
		return a.fail(fmt.Errorf("log.process_log_level: %v", err))
	}
	plog := slog.New(slog.NewJSONHandler(rot, &slog.HandlerOptions{Level: level}))

	db, err := store.Open(c.DBPath())
	if err != nil {
		return a.fail(err)
	}
	defer db.Close()
	rl := reqlog.New(db, plog, c.Log.RetentionDays)
	if n, err := rl.Prune(); err == nil && n > 0 {
		plog.Info("deleted old request log rows", "rows", n)
	}
	run := runner.New(runner.Config{
		ClaudePath:   c.Claude(),
		ProfileDir:   c.ProfileDir(),
		EnvAllowlist: c.EnvAllowlist,
		RunsDir:      c.RunsDir(),
		CancelGrace:  c.Limits.CancelGrace.Duration,
		MaxLineBytes: int(c.Limits.MaxLineBytes),
		Log:          plog,
	})
	backends := map[string]backend.Backend{}
	if useClaude {
		backends[config.BackendClaude] = backend.NewClaude(run, c.Profile, plog)
	}
	versions := map[string]string{}
	if c.HasBackend(config.BackendCodex) { // FR-025.2: only with a codex home
		if !sys.IsExecutable(c.Codex()) {
			return a.fail(fmt.Errorf("codex_path %s is not an executable file", c.Codex()))
		}
		cx := codex.New(codexConfig(&c, c.CodexHomeDir(), plog))
		if v, err := codexVersion(c.Codex()); err == nil {
			cx.SetVersion(v)
			versions[config.BackendCodex] = v
		} else {
			plog.Warn("could not read the codex version", "error", err.Error())
		}
		backends[config.BackendCodex] = cx
	}
	agyRuns := agyRunsDir(&c)
	var ag *agy.Agy
	if c.HasBackend(config.BackendAgy) { // FR-025.2: only with an agy home
		if !sys.IsExecutable(c.Agy()) {
			return a.fail(fmt.Errorf("agy_path %s is not an executable file", c.Agy()))
		}
		exe, err := hookPath()
		if err != nil {
			return a.fail(err)
		}
		ag = agy.New(agyConfig(&c, c.AgyHomeDir(), exe, plog))
		if v, err := agyVersion(c.Agy(), c.AgyHomeDir()); err == nil {
			ag.SetVersion(v)
			versions[config.BackendAgy] = v
		} else {
			plog.Warn("could not read the agy version", "error", err.Error())
		}
		backends[config.BackendAgy] = ag
		// Conversation deletions that are still running when modeltap stops (FR-028.6).
		defer ag.Drain(5 * time.Second)
	}
	var oc *opencode.OpenCode
	if c.HasBackend(config.BackendOpenCode) { // FR-025.2: only with an opencode home
		if !sys.IsExecutable(c.OpenCode()) {
			return a.fail(fmt.Errorf("opencode_path %s is not an executable file", c.OpenCode()))
		}
		oc = newOpenCode(&c, plog)
		if v, err := openCodeVersion(c.OpenCode(), c.OpenCodeHomeDir()); err == nil {
			oc.SetVersion(v)
			versions[config.BackendOpenCode] = v
		} else {
			plog.Warn("could not read the opencode version", "error", err.Error())
		}
		backends[config.BackendOpenCode] = oc
		// Session deletions that are still running when modeltap stops (FR-037.5).
		defer oc.Drain(5 * time.Second)
	}
	accs := newAccounts(&c, plog)
	defer accs.drain(5 * time.Second)
	n := 0
	if oc == nil {
		n += proc.CleanStale(filepath.Join(c.RunsDir(), "opencode"), plog) // as for codex below
	}
	if ag == nil {
		// Runs of an agy backend that the config no longer has (FR-013.4, NFR-010.2).
		n += proc.CleanStale(agyRuns, plog)
	}
	if _, ok := backends[config.BackendCodex]; !ok {
		// Runs of a codex backend that the config no longer has: end them before the claude cleanup
		// deletes their folders (FR-013.4, NFR-010.2).
		n += proc.CleanStale(filepath.Join(c.RunsDir(), "codex"), plog)
	}
	n += backend.CleanStale(backends)
	if !useClaude {
		n += run.CleanStale() // runs of a claude backend that the config no longer has. The last one, as above
	}
	if n > 0 {
		fmt.Fprintf(a.stderr, "modeltap: ended %d run process groups from an earlier modeltap process\n", n)
	}
	ln, err := server.Listen(&c) // FR-017.11: a port in use stops the start
	if err != nil {
		return a.fail(err)
	}
	defer ln.Close()
	cln, err := server.ListenControl(c.SocketPath())
	if err != nil {
		return a.fail(fmt.Errorf("control socket %s: %w", c.SocketPath(), err))
	}
	defer os.Remove(c.SocketPath())
	ctx, stop := signal.NotifyContext(a.ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	srv := server.New(&c, server.Deps{
		Keys:     keys.New(db),
		Stop:     stop,
		Backends: backends,
		Account:  accs.get,
		Media:    media.New(media.Limits{MaxImageBytes: c.Media.MaxImageBytes, MaxImages: c.Media.MaxImages, MaxRedirects: c.Media.MaxRedirects, Timeout: c.Media.DownloadTimeout.Duration, AllowLocal: c.Media.AllowLocalImageURLs}),
		Queue:    queue.New(c.Limits.MaxParallel, c.Limits.MaxQueue, c.Limits.QueueTimeout.Duration),
		Log:      rl,
		PLog:     plog,
	})
	version := ""
	if useClaude {
		v, err := claudeVersion(c.Claude())
		if err != nil {
			plog.Warn("could not read the Claude Code version", "error", err.Error())
		}
		version = v
		srv.SetClaudeVersion(version)
	}
	for name, v := range versions {
		srv.SetBackendVersion(name, v)
	}
	for _, name := range config.Backends[1:] {
		if _, ok := backends[name]; !ok {
			continue
		}
		if w := backendVersionWarning(&c, name, versions[name]); w != "" { // FR-035.3
			plog.Warn(w, "backend", name, "version", versions[name])
			fmt.Fprintln(a.stderr, "modeltap: warning:", w)
		}
	}
	if w := versionWarning(&c, version); useClaude && w != "" { // FR-018.4
		plog.Warn(w, "claude_version", version)
		fmt.Fprintln(a.stderr, "modeltap: warning:", w)
	}
	go srv.ServeControl(ctx, cln)
	plog.Info("modeltap started", "version", server.Version, "listen", c.Listen, "profile", c.Profile, "claude_version", version)
	fmt.Fprintf(a.stdout, "modeltap %s listening on http://%s for %s\n", server.Version, c.Listen, strings.Join(c.Providers(), ", "))
	if err := srv.Serve(ctx, ln); err != nil && !errors.Is(err, context.Canceled) {
		return a.fail(err)
	}
	plog.Info("modeltap stopped")
	return 0
}
