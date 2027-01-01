package cli

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"modeltap/internal/config"
	"modeltap/internal/fake"
)

// FR-045.3: a cloned folder can name programs in its git config. connect does not start them.
func TestFR045_3_GitConfigStartsNoProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the program of this test is a shell script")
	}
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	d := gitRepo(t, map[string]string{"a.txt": "x"})
	mark := filepath.Join(t.TempDir(), "started")
	prog := filepath.Join(t.TempDir(), "monitor.sh")
	os.WriteFile(prog, []byte("#!/bin/sh\ntouch '"+mark+"'\n"), 0o755)
	for _, args := range [][]string{{"add", "a.txt"}, {"config", "core.fsmonitor", prog}} {
		if out, err := exec.Command("git", append([]string{"-C", d}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	// The trap works: a git command without the settings of modeltap starts the program.
	exec.Command("git", "-C", d, "status").Run()
	if _, err := os.Stat(mark); err != nil {
		t.Skip("this git starts no file monitor")
	}
	os.Remove(mark)
	if code, _, errs := e.run("connect", d); code != 0 {
		t.Fatal(errs)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("connect started the program of the folder")
	}
}

// FR-045.3: variables of the shell do not point the git check to another repository.
func TestFR045_3_GitVariablesDoNotCount(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	d, other := gitRepo(t, map[string]string{".env": "A=1\n"}), gitRepo(t, nil)
	exec.Command("git", "-C", d, "add", ".env").Run()
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	if code, _, errs := e.run("connect", d); code != 1 || !strings.Contains(errs, "git tracks the .env file") {
		t.Fatalf("%d %s", code, errs)
	}
}

// FR-045.3: a link, a folder, or a large file in the place of .env or .gitignore stops the connect, and no
// key goes anywhere.
func TestFR045_3_OnlyNormalFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need special rights on Windows")
	}
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	target := filepath.Join(t.TempDir(), "public.txt")
	os.WriteFile(target, []byte("A=1\n"), 0o644)
	for name, plant := range map[string]func(d string) error{
		"is a link":   func(d string) error { return os.Symlink(target, filepath.Join(d, ".env")) },
		"is a folder": func(d string) error { return os.Mkdir(filepath.Join(d, ".env"), 0o755) },
		"larger than": func(d string) error {
			return os.WriteFile(filepath.Join(d, ".env"), make([]byte, maxProjectFile+1), 0o600)
		},
		"to .gitignore: ": func(d string) error { return os.Symlink(target, filepath.Join(d, ".gitignore")) },
	} {
		d := gitRepo(t, nil)
		if err := plant(d); err != nil {
			t.Fatal(err)
		}
		if code, _, errs := e.run("connect", d); code != 1 || !strings.Contains(errs, name) {
			t.Errorf("%s: %d %s", name, code, errs)
		}
	}
	if got := read(t, target); got != "A=1\n" {
		t.Fatalf("connect wrote through a link: %q", got)
	}
	if _, out, _ := e.run("keys", "list"); strings.Contains(out, "my-app") {
		t.Fatalf("a failed connect left a key:\n%s", out)
	}
	// One bad project does not stop the list of all projects.
	d := gitRepo(t, nil)
	e.run("connect", d)
	os.Remove(filepath.Join(d, ".env"))
	os.Mkdir(filepath.Join(d, ".env"), 0o755)
	if code, out, errs := e.run("projects"); code != 0 || !strings.Contains(out, "my-app") {
		t.Fatalf("projects: %d %s %s", code, out, errs)
	}
}

// FR-045.3: a rule that publishes .env again, and a repository that git cannot read.
func TestFR045_3_IgnoreMustWork(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	d := gitRepo(t, map[string]string{".gitignore": "# none\n"})
	broken := filepath.Join(realPath(t.TempDir()), "broken")
	os.MkdirAll(filepath.Join(broken, ".git"), 0o755) // git says that this is no repository
	code, out, errs := e.run("connect", broken)
	if code != 0 || !strings.Contains(out, "git gave no answer for this folder") || read(t, filepath.Join(broken, ".gitignore")) != ".env\n" {
		t.Fatalf("a broken repository: %d %s %s", code, out, errs)
	}
	t.Setenv("PATH", t.TempDir()) // no git
	code, out, errs = e.run("connect", d)
	if code != 0 || !strings.Contains(out, "git gave no answer for this folder") || read(t, filepath.Join(d, ".gitignore")) != "# none\n.env\n" {
		t.Fatalf("without git: %d %s %s", code, out, errs)
	}
}

// FR-045.2: the .env file with the key is readable for the user only, also when it was open before.
func TestFR045_2_EnvFileIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no file mode")
	}
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	d := gitRepo(t, map[string]string{".env": "A=1\n", ".gitignore": "x\n"})
	os.Chmod(filepath.Join(d, ".env"), 0o644)
	os.Chmod(filepath.Join(d, ".gitignore"), 0o640)
	if code, _, errs := e.run("connect", d); code != 0 {
		t.Fatal(errs)
	}
	for n, want := range map[string]os.FileMode{".env": 0o600, ".gitignore": 0o640} {
		if st, _ := os.Stat(filepath.Join(d, n)); st.Mode().Perm() != want {
			t.Errorf("%s has the mode %v", n, st.Mode())
		}
	}
	// A folder that takes no new file: the old .env file stays as it is.
	os.Chmod(d, 0o500)
	defer os.Chmod(d, 0o700)
	before := read(t, filepath.Join(d, ".env"))
	if code, _, _ := e.run("connect", d, "--model", "claude/opus"); os.Getuid() != 0 && code != 1 {
		t.Fatal("the write worked")
	}
	if got := read(t, filepath.Join(d, ".env")); os.Getuid() != 0 && got != before {
		t.Fatalf("the .env file changed:\n%s", got)
	}
}

// FR-045.1: the home folder and the folders above it are no projects.
func TestFR045_1_HomeIsNoProject(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	home := realPath(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, d := range []string{home, filepath.Dir(home)} {
		if code, _, errs := e.run("connect", d); code != 1 || !strings.Contains(errs, "is not a project folder") {
			t.Fatalf("%s: %d %s", d, code, errs)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".env")); err == nil {
		t.Fatal("connect wrote into the home folder")
	}
}

// FR-045.1: a new model keeps the export and the comment of the line.
func TestSetEnvValueKeepsTheLine(t *testing.T) {
	for in, want := range map[string]string{
		"export M=a # mine\r\nB=1": "export M=b # mine\r\nB=1",
		"M='a # b' # c":            "M=b # c",
		"M=\"a\"":                  "M=b",
		"M=":                       "M=b",
		"M=a#b":                    "M=b",
	} {
		if got := setEnvValue(in, "M", "b"); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestCleanTakesControlCharacters(t *testing.T) {
	if got := clean("a\x1b[2J\rb\u202ec\n\td é 日"); got != "a[2Jbc\n\td é 日" {
		t.Fatalf("%q", got)
	}
}

// FR-045.3: git can have the .env file as .ENV, on a disk that ignores the case of a name.
func TestFR045_3_TrackedWithAnotherCase(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	d := gitRepo(t, map[string]string{".ENV": "A=1\n"})
	if _, err := os.Stat(filepath.Join(d, ".env")); err != nil {
		t.Skip("this disk does not ignore the case")
	}
	exec.Command("git", "-C", d, "add", ".ENV").Run()
	for range 2 { // the second time without the file
		if code, _, errs := e.run("connect", d); code != 1 || !strings.Contains(errs, "git tracks the .env file") {
			t.Fatalf("%d %s", code, errs)
		}
		os.Remove(filepath.Join(d, ".ENV"))
	}
}

// FR-018.2: only the control socket proves that modeltap has the port. The reply of another program does not count,
// and its text does not reach the terminal.
func TestFR018_2_OtherProgramOnThePort(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	c, err := config.Load(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp4", c.Listen)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"status":"ok","version":"\u001b]52;c;eA==\u00070.1.0"}`)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	code, out, _ := e.run("doctor")
	if code == 0 || !strings.Contains(out, "is in use by another program") || strings.Contains(out, "\x1b") {
		t.Fatalf("%d %q", code, out)
	}
}

// FR-040.6: an account folder that another user can change is refused, also when it does not exist yet, when a link leads
// to it, and when a folder above it is open.
func TestFR040_6_PlaceOfAnAccount(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no mode bits")
	}
	d, _ := filepath.EvalSymlinks(t.TempDir())
	at := func(p string) string { return filepath.Join(d, p) }
	for p, mode := range map[string]os.FileMode{"open": 0o777, "tmp": 0o777 | os.ModeSticky, "own": 0o755} {
		os.MkdirAll(at(p+"/mine"), 0o700)
		if err := os.Chmod(at(p), mode); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"link": at("open"), "in": "own/mine", "nowhere": at("none"), "open/back": at("own"), "loop": "loop"} {
		if err := os.Symlink(target, at(link)); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{"open/new": "open", "link/a/b": "open", "link": "open", "open/mine/x": "open", "open/back": "open", "open/back/x": "open", "nowhere/x": "nowhere", "loop/x": "loop",
		"tmp/new": "tmp", "tmp/mine/x": "", "in/a": "", "own/a/b": "", "own": "", "new/a": ""}
	if os.Getuid() == 0 { // links and folders of another user
		os.Symlink(at("own"), at("tmp/evil"))
		os.Lchown(at("tmp/evil"), 1234, 1234)
		os.MkdirAll(at("other/mine"), 0o755)
		os.Chown(at("other"), 1234, 1234)
		want["tmp/evil"], want["tmp/evil/x"], want["other/mine"] = "tmp/evil", "tmp/evil", "other"
	}
	for p, w := range want {
		if w != "" {
			w = at(w)
		}
		if real, open := placeOf(at(p)); open != w {
			t.Errorf("%s: %s %q, want %q", p, real, open, w)
		}
	}
	if real, _ := placeOf(at("in/a/b")); real != at("own/mine/a/b") {
		t.Errorf("%s", real)
	}
	if _, open := placeOf("/etc/modeltap-account"); open == "" && os.Getuid() != 0 {
		t.Error("a folder of the system counts as mine")
	}
}

// FR-013.4: the agy run folders are not below a folder that every user can write to, because agy can load hooks from the
// folders above.
func TestFR013_4_AgyRunsOutsideSharedFolders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no mode bits")
	}
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	c, err := config.Load(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(t.TempDir(), "tmp")
	mine := filepath.Join(shared, "mine")
	os.MkdirAll(mine, 0o700)
	os.Chmod(shared, 0o777|os.ModeSticky)
	t.Setenv("TMPDIR", mine)
	t.Setenv("XDG_RUNTIME_DIR", mine)
	if dir := agyRunsDir(&c); strings.HasPrefix(dir, shared) {
		t.Fatal(dir)
	}
	if runtime.GOOS == "darwin" { // the folder that macOS makes for the user
		own := filepath.Join(t.TempDir(), "own")
		os.Mkdir(own, 0o700)
		t.Setenv("TMPDIR", own)
		if dir := agyRunsDir(&c); filepath.Dir(dir) != own {
			t.Fatal(dir)
		}
	}
}

// FR-018.2: after a change of listen and before the restart, the old address of modeltap does not count for the new one.
func TestFR018_2_ListenChanged(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	e.serve(t)
	c, err := config.Load(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := checkPort(&c); err != nil || !strings.Contains(msg, "serves modeltap") {
		t.Fatal(msg, err)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer other.Close()
	c.Listen = other.Listener.Addr().String()
	if msg, err := checkPort(&c); err == nil {
		t.Fatal(msg)
	}
}

func TestFullVersion(t *testing.T) {
	for in, want := range map[string]string{"codex-cli 0.180.0-rc-1\n": "0.180.0-rc-1", "codex-cli 0.180.0-alpha.1": "0.180.0-alpha.1", "1.5.30\n": "1.5.30", "v1.2.3\x1b[0m": "", "a 1.2.3\x1b[0m": "1.2.3", "none": ""} {
		if got := fullVersionRE.FindString(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
