package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modeltap/internal/agy"
	"modeltap/internal/backend"
	"modeltap/internal/codex"
	"modeltap/internal/config"
	"modeltap/internal/opencode"
	"modeltap/internal/prompt"
	"modeltap/internal/server"
	"modeltap/internal/sys"
)

// referenceMaxBackend are the NFR-009.1, NFR-009.2, and NFR-009.7 limits of the reference request, counted as
// input plus cache read.
var referenceMaxBackend = map[string]int64{config.BackendCodex: 3000, config.BackendAgy: 15000, config.BackendOpenCode: 1000}

// defaultBackendModel is the model of the live check of each backend, when it is on the list.
var defaultBackendModel = map[string]string{config.BackendCodex: "gpt-6-luna", config.BackendAgy: "gemini-4-neon-low",
	config.BackendOpenCode: "opencode/deepseek-v4.1-flash"}

// backendDoc is one backend with a home folder in the doctor run.
type backendDoc struct {
	name    string
	be      backend.Backend
	drain   func(time.Duration) bool // waits for the deletion of the conversation of a run
	version string
	ok      bool
}

// backendPass is the record of the last `doctor --live` pass of a backend (FR-035.3).
type backendPass struct {
	Version string    `json:"version"`
	Time    time.Time `json:"time"`
}

// backendChecks runs the checks of FR-035.1 for each backend with a home folder: the binary, the
// version, the home folder, and the sign-in, without a model request. It also shows the agent canary
// record of the version (FR-033.4).
func (d *doctorRun) backendChecks(c *config.Config) []*backendDoc {
	var out []*backendDoc
	st := readDoctorState(c)
	canary := backend.ReadCanary(filepath.Join(c.Data(), "canary.json"))
	for _, name := range config.Backends[1:] {
		if !c.HasBackend(name) {
			continue
		}
		bd := &backendDoc{name: name, ok: true}
		out = append(out, bd)
		fail := func(what, msg string) {
			bd.ok = false
			d.fail(name+" "+what, msg)
		}
		path, home := c.Codex(), c.CodexHomeDir()
		switch name {
		case config.BackendAgy:
			path, home = c.Agy(), c.AgyHomeDir()
		case config.BackendOpenCode:
			path, home = c.OpenCode(), c.OpenCodeHomeDir()
		}
		if !sys.IsExecutable(path) {
			fail("binary", fmt.Sprintf("%s is not an executable file", path))
			continue
		}
		d.ok(name+" binary", path)
		var err error
		switch name {
		case config.BackendCodex:
			bd.version, err = codexVersion(path)
		case config.BackendAgy:
			bd.version, err = agyVersion(path, home)
		case config.BackendOpenCode:
			bd.version, err = openCodeVersion(path, home)
		}
		if err != nil {
			fail("version", err.Error())
			continue
		}
		msg := name + " " + bd.version
		if p, ok := st.Backends[name]; ok {
			msg += fmt.Sprintf(". Last doctor --live pass: %s on %s", p.Version, p.Time.Local().Format(time.DateOnly))
		} else {
			msg += ". No doctor --live pass is recorded"
		}
		d.ok(name+" version", msg)
		if fi, err := os.Stat(home); err != nil || !fi.IsDir() {
			fail("home", fmt.Sprintf("the home folder %s does not exist", home))
			continue
		}
		d.ok(name+" home", home)
		global := codex.HomeConfig(home)
		switch name {
		case config.BackendAgy:
			global = agy.HomeConfig(home)
		case config.BackendOpenCode:
			global = opencode.HomeConfig(home)
		}
		if global != "" { // NFR-009.3: runs refuse until it is removed
			fail("home", fmt.Sprintf("%s loads %s into every run, and modeltap refuses %s runs until it is removed", name, global, name))
			continue
		}
		ctx := context.Background()
		var status string
		switch name {
		case config.BackendCodex:
			cx := codex.New(codexConfig(c, home, discardLog()))
			cx.SetVersion(bd.version)
			bd.be = cx
			s, e := cx.SignIn(ctx)
			if e != nil {
				fail("sign-in", e.Message)
				continue
			}
			status = s
		case config.BackendOpenCode:
			oc := newOpenCode(c, discardLog())
			oc.SetVersion(bd.version)
			bd.be, bd.drain = oc, oc.Drain
			s, e := oc.SignIn()
			if e != nil {
				fail("sign-in", e.Message)
				continue
			}
			d.ok(name+" sign-in", s)
			continue // no agent mode (FR-037.6)
		case config.BackendAgy:
			exe, _ := hookPath()
			ag := agy.New(agyConfig(c, home, exe, discardLog()))
			ag.SetVersion(bd.version)
			bd.be, bd.drain = ag, ag.Drain
			s, e := ag.Quota(ctx)
			if e != nil {
				fail("sign-in", e.Message)
				continue
			}
			status = s
		}
		d.ok(name+" sign-in", status)
		if canary[name] == bd.version {
			d.ok(name+" agent", fmt.Sprintf("%s %s passed the agent canary, so agent mode is on", name, bd.version))
		} else {
			d.skip(name+" agent", fmt.Sprintf("%s %s has not passed the agent canary, so agent mode is off (FR-033.4)", name, bd.version))
		}
	}
	return out
}

// backendLive runs the reference request of NFR-009.1 or NFR-009.2 on each backend whose checks
// passed, prints its result and token counts, and records the version that passed (FR-035.2).
func (d *doctorRun) backendLive(c *config.Config, bds []*backendDoc) {
	for _, bd := range bds {
		name := bd.name
		if !bd.ok {
			d.skip(name+" live", "an earlier check failed")
			continue
		}
		if b := server.SavedBackendBlock(c.Data(), name); b != nil { // FR-034.2: no run during a pause
			d.fail(name+" live", fmt.Sprintf("modeltap pauses %s runs until %s, so doctor --live starts no run", name, b.Until.Local().Format(time.DateTime)))
			continue
		}
		m, ok := backendModel(c, name)
		if !ok {
			d.fail(name+" live", fmt.Sprintf("the model list has no %s model", name))
			continue
		}
		in, err := bd.be.Encode(context.Background(), []prompt.Block{{"type": "text", "text": "Hi"}})
		if err != nil {
			d.fail(name+" live", err.Error())
			continue
		}
		req := &backend.Request{ID: "doctor-" + prompt.NewID(""), Model: m.ClaudeModel, System: "Reply with OK.", Input: in,
			Timeout: 2 * time.Minute, Idle: time.Minute}
		o := bd.be.Run(context.Background(), req, nil)
		if bd.drain != nil && !bd.drain(30*time.Second) { // the deletion of FR-028.6 and FR-037.5
			d.fail(name+" cleanup", "the conversation of the reference run was not deleted within 30 s")
		}
		switch {
		case o.Err != nil:
			d.fail(name+" reference", fmt.Sprintf("the run failed: %v. %s", o.Err, lastLine(o.Stderr)))
			continue
		case o.Failure != nil:
			d.fail(name+" reference", fmt.Sprintf("the run failed with HTTP %d %s: %s", o.Failure.Status, o.Failure.Type, o.Failure.Message))
			continue
		}
		u := o.Usage
		total := u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
		msg := fmt.Sprintf("%s replied %q. Input tokens %d (input %d, cache read %d), output tokens %d, %s",
			m.ID, strings.Join(o.Texts, ""), total, u.InputTokens, u.CacheReadInputTokens, u.OutputTokens, o.Duration.Round(10*time.Millisecond))
		if limit := referenceMaxBackend[name]; total > limit {
			nfr := "NFR-009.1"
			switch name {
			case config.BackendAgy:
				nfr = "NFR-009.2"
			case config.BackendOpenCode:
				nfr = "NFR-009.7"
			}
			d.fail(name+" reference", msg+fmt.Sprintf(". More than %d input tokens (%s)", limit, nfr))
			continue
		}
		d.ok(name+" reference", msg)
		version := bd.version
		if o.Version != "" {
			version = o.Version
		}
		st := readDoctorState(c)
		if st.Backends == nil {
			st.Backends = map[string]backendPass{}
		}
		st.Backends[name] = backendPass{Version: version, Time: time.Now()}
		if err := writeDoctorState(c, st); err != nil {
			d.fail(name+" record", err.Error())
		} else {
			d.ok(name+" record", fmt.Sprintf("%s %s passed doctor --live", name, version))
		}
	}
}

// backendModel picks the model of the live check of a backend.
func backendModel(c *config.Config, name string) (config.Model, bool) {
	if m, ok := c.FindModel(defaultBackendModel[name]); ok && m.BackendName() == name {
		return m, true
	}
	for _, m := range c.ActiveModels() {
		if m.BackendName() == name {
			return m, true
		}
	}
	return config.Model{}, false
}

// backendVersionWarning returns the start warning of FR-035.3, or "" when the version passed
// doctor --live on that backend.
func backendVersionWarning(c *config.Config, name, version string) string {
	p, ok := readDoctorState(c).Backends[name]
	switch {
	case version == "":
		return fmt.Sprintf("the %s version is not known. Run `modeltap doctor --live`", name)
	case !ok:
		return fmt.Sprintf("%s %s has not passed `modeltap doctor --live`. Run it to check the contract", name, version)
	case p.Version != version:
		return fmt.Sprintf("%s %s is not the version that last passed `modeltap doctor --live` (%s). Run it again to check the contract", name, version, p.Version)
	}
	return ""
}
