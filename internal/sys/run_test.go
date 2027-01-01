//go:build unix

package sys

import (
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func init() {
	if os.Getenv("SYS_TEST_AWAY") == "1" { // a child that leaves the process group of its parent
		cmd := exec.Command("sh", "-c", os.Getenv("SYS_TEST_CHILD"))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Stdout = os.Stdout
		if err := cmd.Start(); err != nil {
			panic(err)
		}
		os.Stdout.WriteString(strconv.Itoa(cmd.Process.Pid) + "\n")
		if os.Getenv("SYS_TEST_STAY") == "1" {
			time.Sleep(time.Minute)
		}
		os.Exit(0)
	}
}

func startAway(t *testing.T, stay, child string) (*Run, int, func() string) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "SYS_TEST_AWAY=1", "SYS_TEST_STAY="+stay, "SYS_TEST_CHILD="+child)
	run, err := Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 100)
	n, err := run.Stdout.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b[:n])))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL); run.Close() })
	return run, pid, func() string {
		rest, err := io.ReadAll(run.Stdout)
		if err != nil {
			t.Error(err)
		}
		return string(rest)
	}
}

// NFR-002: a child that left the process group and holds the output pipe does not hold the run. When the run
// ends early, that child ends too.
func TestNFR002_ChildThatLeftTheGroup(t *testing.T) {
	run, _, rest := startAway(t, "0", "sleep 60")
	start := time.Now()
	if rest(); time.Since(start) > drain+2*time.Second {
		t.Fatalf("the output ended after %s", time.Since(start))
	}
	<-run.Ended

	// A child that goes on writing does not make the drain time longer.
	_, _, rest = startAway(t, "0", "while sleep 0.2; do echo x; done")
	start = time.Now()
	if rest(); time.Since(start) > drain+2*time.Second {
		t.Fatalf("the output ended after %s", time.Since(start))
	}

	// The pipe closes before the drain time only when the child is gone. Its process ID does not show this, because an
	// ended process keeps the ID until its parent looks at it.
	run, _, rest = startAway(t, "1", "exec sleep 60")
	start = time.Now()
	go run.End(200 * time.Millisecond)
	if rest(); time.Since(start) > drain-500*time.Millisecond {
		t.Fatalf("the child still runs after %s", time.Since(start))
	}
}

// The rest of the output is not lost when the reader is slower than the end of the process.
func TestSlowReaderGetsTheRest(t *testing.T) {
	run, err := Start(exec.Command("sh", "-c", "head -c 4000 /dev/zero"))
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	<-run.Ended
	time.Sleep(drain + 200*time.Millisecond)
	if b, err := io.ReadAll(run.Stdout); err != nil || len(b) != 4000 {
		t.Fatalf("%d bytes, %v", len(b), err)
	}
	run.Group.Close()
	run.Group.Kill() // does nothing after Close
}
