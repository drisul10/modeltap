package sys

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The test binary is its own child: "parent" starts "child" and prints its process ID.
func TestMain(m *testing.M) {
	switch os.Getenv("SYS_TEST") {
	case "parent":
		c := exec.Command(os.Args[0])
		c.Env = append(os.Environ(), "SYS_TEST=child")
		c.Stdout = os.Stdout
		if err := c.Start(); err != nil {
			os.Exit(1)
		}
		c.Wait()
		os.Exit(0)
	case "child":
		os.Stdout.WriteString("ready\n")
		time.Sleep(time.Minute)
		os.Exit(0)
	case "lock":
		f, err := os.OpenFile(os.Getenv("SYS_LOCK"), os.O_RDWR, 0)
		if err != nil || !errors.Is(Lock(f), ErrLocked) {
			os.Exit(1)
		}
		b, _ := os.ReadFile(os.Getenv("SYS_LOCK"))
		if strings.TrimSpace(string(b)) != "123" {
			os.Exit(2)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// FR-047.4: the end of a run ends the processes that it started. The child holds the output pipe, so
// the pipe closes only when the child is gone too.
func TestFR047_4_KillEndsTheWholeGroup(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "SYS_TEST=parent")
	Prepare(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	g := track(cmd)
	defer g.Close()
	r := bufio.NewReader(out)
	if l, err := r.ReadString('\n'); err != nil || strings.TrimSpace(l) != "ready" {
		t.Fatalf("the child did not start: %q %v", l, err)
	}
	g.Kill()
	done := make(chan struct{})
	go func() { r.ReadString('\n'); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the child still runs")
	}
	cmd.Wait()
}

// FR-017.11: one process holds the lock, and another process can still read the file.
func TestFR017_11_LockAcrossProcesses(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pid")
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := Lock(f); err != nil {
		t.Fatal(err)
	}
	f.WriteString("123\n")
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "SYS_TEST=lock", "SYS_LOCK="+p)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the other process: %v %s", err, out)
	}
}

// FR-044: a link to a folder shows the files of the folder, and its removal keeps them.
func TestFR044_LinkDir(t *testing.T) {
	d := t.TempDir()
	target, link := filepath.Join(d, "data"), filepath.Join(d, "link")
	os.Mkdir(target, 0o700)
	os.WriteFile(filepath.Join(target, "f"), []byte("x"), 0o600)
	if err := LinkDir(target, link); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(link, "f")); err != nil || string(b) != "x" {
		t.Fatalf("through the link: %q %v", b, err)
	}
	if got, err := os.Readlink(link); err != nil || !strings.EqualFold(filepath.Clean(got), target) {
		t.Fatalf("readlink %q %v", got, err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "f")); err != nil {
		t.Fatal("the removal of the link removed the file")
	}
}

func TestIsExecutable(t *testing.T) {
	d := t.TempDir()
	if IsExecutable(d) || IsExecutable(filepath.Join(d, "none")) {
		t.Fatal("a folder or a missing file counts as a program")
	}
	exe, _ := os.Executable()
	if !IsExecutable(exe) {
		t.Fatalf("%s does not count as a program", exe)
	}
	cmdFile := filepath.Join(d, "tool.cmd")
	os.WriteFile(cmdFile, []byte("x"), 0o755)
	if runtime.GOOS == "windows" && IsExecutable(cmdFile) {
		t.Fatal("a .cmd file counts as a program")
	}
}
