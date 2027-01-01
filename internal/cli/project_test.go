package cli

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"modeltap/internal/fake"
)

func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	d := filepath.Join(realPath(t.TempDir()), "my app")
	os.MkdirAll(d, 0o755)
	if out, err := exec.Command("git", "-C", d, "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("no git here: %v %s", err, out)
	}
	for n, text := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(d, n)), 0o755)
		os.WriteFile(filepath.Join(d, n), []byte(text), 0o644)
	}
	return d
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// FR-045.1, FR-045.2: connect writes the key and the settings to the .env file, shows no key, and keeps the
// file out of git. The key works, and a second connect changes only the model.
func TestFR045_1_ConnectProject(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	d := gitRepo(t, map[string]string{".env": "PORT=3000", ".gitignore": "node_modules"})
	code, out, errs := e.run("connect", d, "--model", "claude/haiku:low")
	if code != 0 || strings.Contains(out+errs, "mt-") || !strings.Contains(out, "Added .env to .gitignore") {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	text := read(t, filepath.Join(d, ".env"))
	v := envValues(text)
	if !strings.HasPrefix(text, "PORT=3000\n\n# modeltap, key name: my-app\n") || v["ANTHROPIC_BASE_URL"] != "http://"+e.listen || v["MODELTAP_MODEL"] != "claude/haiku:low" || !strings.HasPrefix(v["ANTHROPIC_API_KEY"], "mt-") {
		t.Fatalf("the .env file:\n%s", text)
	}
	if got := read(t, filepath.Join(d, ".gitignore")); got != "node_modules\n.env\n" {
		t.Fatalf(".gitignore %q", got)
	}
	if out, _ := exec.Command("git", "-C", d, "status", "--porcelain").Output(); strings.Contains(string(out), ".env") {
		t.Fatalf("git would publish the key:\n%s", out)
	}

	code, out, _ = e.run("connect", d, "--model", "claude/opus")
	if v2 := envValues(read(t, filepath.Join(d, ".env"))); code != 0 || v2["MODELTAP_MODEL"] != "claude/opus" || v2["ANTHROPIC_API_KEY"] != v["ANTHROPIC_API_KEY"] {
		t.Fatalf("a new model: %d %s", code, out)
	}
	if _, out, _ := e.run("keys", "list"); strings.Count(out, "my-app") != 1 {
		t.Fatalf("a second key:\n%s", out)
	}

	e.serve(t)
	req, _ := http.NewRequest("POST", "http://"+e.listen+"/v1/messages", strings.NewReader(`{"model":"claude/haiku","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`))
	req.Header.Set("x-api-key", v["ANTHROPIC_API_KEY"])
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("the key of the project: %v %v", resp, err)
	}
	// FR-045.4: the list has the folder, the model of the .env file, and the other models that ran.
	code, out, _ = e.run("projects")
	if code != 0 || !has(out, "my-app "+tilde(d)+" claude/opus, claude/claude-haiku-5-5 1 20") || strings.Contains(out, "mt-") {
		t.Fatalf("projects %d:\n%s", code, out)
	}
	// A second project with the same folder name gets another key name.
	d2 := gitRepo(t, nil)
	if code, out, errs := e.run("connect", d2); code != 0 || !strings.Contains(out, "my-app-2") {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if st, _ := os.Stat(filepath.Join(d2, ".env")); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode of a new .env file %v", st.Mode())
	}
	if v := envValues(read(t, filepath.Join(d2, ".env"))); v["MODELTAP_MODEL"] != "claude/sonnet" {
		t.Fatalf("the default model %q", v["MODELTAP_MODEL"])
	}
}

// FR-045.3: connect does not replace Anthropic settings on its own, does not write a key into a file that
// git tracks, and leaves no key behind when it stops.
func TestFR045_3_ConnectIsCareful(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	old := "export ANTHROPIC_API_KEY=\"sk-ant-old\" # mine\r\nA=1\n"
	d := gitRepo(t, map[string]string{".env": old, ".gitignore": ".env\n"})
	code, out, errs := e.run("connect", d)
	if code != 1 || !strings.Contains(errs, "already sets ANTHROPIC_API_KEY") || !strings.Contains(errs, "--replace") || strings.Contains(out+errs, "sk-ant") || read(t, filepath.Join(d, ".env")) != old {
		t.Fatalf("%d %s", code, errs)
	}
	if code, _, errs := e.run("connect", d, "--replace"); code != 0 {
		t.Fatal(errs)
	}
	text := read(t, filepath.Join(d, ".env"))
	if !strings.HasPrefix(text, "# export ANTHROPIC_API_KEY=\"sk-ant-old\" # mine\r\nA=1\n") || !strings.HasPrefix(envValues(text)["ANTHROPIC_API_KEY"], "mt-") {
		t.Fatalf("after --replace:\n%s", text)
	}

	tracked := gitRepo(t, map[string]string{".env": "A=1\n"})
	exec.Command("git", "-C", tracked, "add", ".env").Run()
	if code, _, errs := e.run("connect", tracked); code != 1 || !strings.Contains(errs, "git tracks the .env file") || read(t, filepath.Join(tracked, ".env")) != "A=1\n" {
		t.Fatalf("a tracked file: %d %s", code, errs)
	}
	for _, model := range []string{"nope/x", "claude/x\nEVIL=1", "claude/x y"} {
		if code, _, _ := e.run("connect", gitRepo(t, nil), "--model", model); code != 1 {
			t.Fatalf("the model %q was accepted", model)
		}
	}
	if code, _, errs := e.run("connect", filepath.Join(d, "none")); code != 1 || !strings.Contains(errs, "is not a folder") {
		t.Fatalf("%d %s", code, errs)
	}
	if _, out, _ := e.run("keys", "list"); strings.Count(out, "\n") != 2 {
		t.Fatalf("a failed connect left a key:\n%s", out)
	}
	if code, _, errs := e.run("connect", gitRepo(t, nil), "--model", "jev"); code != 0 {
		t.Fatal(errs)
	}
}

// FR-045.4: a key without a known folder shows as unknown, and a folder that is gone shows as missing.
func TestFR045_4_ProjectList(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	if code, out, _ := e.run("projects"); code != 0 || !strings.Contains(out, "modeltap connect") {
		t.Fatalf("no project: %d %s", code, out)
	}
	e.key(t, "old")
	d := gitRepo(t, nil)
	e.run("connect", d)
	os.RemoveAll(d)
	_, out, _ := e.run("projects")
	if !has(out, "old unknown - 0 never") || !has(out, "my-app "+tilde(d)+" (missing) claude/sonnet 0 never") || !strings.Contains(out, "run `modeltap` in that project one time") {
		t.Fatalf("%s", out)
	}
}

func TestProjectRoot(t *testing.T) {
	home := realPath(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	os.WriteFile(filepath.Join(home, ".env"), nil, 0o600)
	os.MkdirAll(filepath.Join(home, "dev", "app", "src"), 0o755)
	os.WriteFile(filepath.Join(home, "dev", "app", "package.json"), nil, 0o600)
	for dir, want := range map[string]string{"dev/app/src": "dev/app", "dev/app": "dev/app", "dev": "", "": ""} {
		if want != "" {
			want = filepath.Join(home, want)
		}
		if got := projectRoot(filepath.Join(home, dir)); got != want {
			t.Errorf("%q: %q, want %q", dir, got, want)
		}
	}
	if got := tilde(filepath.Join(home, "dev")); got != "~"+string(filepath.Separator)+"dev" {
		t.Errorf("tilde %q", got)
	}
}
