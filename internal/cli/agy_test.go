package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/fake"
	"modeltap/internal/server"
	"modeltap/internal/sys"
)

// FR-029.2: `modeltap hook agy` answers from the policy file and needs no modeltap config, because
// agy starts it with HOME set to the agy home.
func TestFR029_2_HookCommandNeedsNoConfig(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", filepath.Join(dir, "agy-home")) // no modeltap config there
	img := filepath.Join(dir, "image-1.png")
	os.WriteFile(img, []byte("x"), 0o600)
	pol := filepath.Join(dir, "modeltap-policy.json")
	os.WriteFile(pol, []byte(fmt.Sprintf(`{"mode":"pure","root":%q,"files":[%q]}`, dir, img)), 0o600)
	for tool, want := range map[string]string{"read_file": "allow", "run_command": "deny"} {
		in := filepath.Join(dir, tool+".json")
		os.WriteFile(in, []byte(`{"toolCall":{"name":"`+tool+`","args":{"Path":"`+img+`"}},"hookEventName":"PreToolUse","cwd":"`+dir+`"}`), 0o600)
		f, _ := os.Open(in)
		old := os.Stdin
		os.Stdin = f
		var out, errb bytes.Buffer
		code := Run([]string{"hook", "agy", "--policy", pol}, &out, &errb)
		os.Stdin = old
		f.Close()
		var d map[string]string
		if code != 0 || errb.Len() != 0 || json.Unmarshal(out.Bytes(), &d) != nil || d["decision"] != want {
			t.Fatalf("%s: exit %d out %q err %q", tool, code, out.String(), errb.String())
		}
	}
}

// FR-025.2 and FR-028.1 in modeltap serve: with an agy home, serve reads the agy version, serves the agy
// models through the fake agy with the modeltap executable as the tool hook, and ends a stale agy run of
// an earlier process (FR-013.4, FR-028.8).
func TestFR028_8_ServeWithAgy(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	dir := t.TempDir()
	link := fake.InstallAgy(t, dir, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}})
	home, _ := os.UserHomeDir()
	if strings.HasPrefix(link, filepath.Join(home, ".local", "bin")) {
		t.Fatal("tests must not start the real agy (NFR-008.4)")
	}
	agyHome := filepath.Join(dir, "agy-home")
	os.MkdirAll(agyHome, 0o700)
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	b, _ := os.ReadFile(e.cfg) // the agy keys go above the [limits] table
	os.WriteFile(e.cfg, append([]byte(fmt.Sprintf("agy_path = %q\nagy_home = %q\n", link, agyHome)), b...), 0o600)
	c, err := config.Load(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	runs := agyRunsDir(&c)
	t.Cleanup(func() { os.RemoveAll(runs) })
	stale := filepath.Join(runs, "old-run")
	os.MkdirAll(stale, 0o700)
	old := exec.Command(link, "-p", "", "--log-file", filepath.Join(stale, "agy.log"))
	sys.Prepare(old)
	fake.SetScenario(t, link, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", Hang: true, IgnoreSignals: true}, {Fixture: "plain"}}})
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	go old.Wait()
	t.Cleanup(func() { fake.KillGroup(old.Process.Pid) })
	os.WriteFile(filepath.Join(stale, "pgid"), []byte(strconv.Itoa(old.Process.Pid)), 0o600)
	time.Sleep(200 * time.Millisecond)

	srv := e.serve(t)
	if !strings.Contains(srv.err.String(), "ended 1 run process groups") {
		t.Fatalf("stale run not ended: %s", srv.err.String())
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale run folder left")
	}
	st, err := server.Call(filepath.Join(e.data, "modeltap.sock"), server.ControlRequest{Cmd: "status"})
	if err != nil || st.Status.BackendVersions["agy"] != "1.5.25" {
		t.Fatalf("status %+v %v", st, err)
	}
	key := e.key(t, "k")
	req, _ := http.NewRequest("POST", "http://"+e.listen+"/v1/messages", strings.NewReader(`{"model":"gemini-4-neon-low","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`))
	req.Header.Set("x-api-key", key)
	req.Header.Set("content-type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("x-modeltap-backend-version") != "1.5.25" {
		t.Fatalf("agy request %d %v", resp.StatusCode, resp.Header)
	}
	ec := fake.Echoes(t, link)
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	last := ec[len(ec)-1]
	if !strings.Contains(last.FileText[".agents/hooks.json"], "'"+exe+"' hook agy --policy ") || !strings.HasPrefix(last.Cwd, filepath.Dir(mustEval(runs))) {
		t.Fatalf("hook %q cwd %s", last.FileText[".agents/hooks.json"], last.Cwd)
	}
	if last.Env["HOME"] != agyHome {
		t.Fatalf("HOME %q", last.Env["HOME"])
	}
}

func mustEval(p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return p
	}
	return r
}
