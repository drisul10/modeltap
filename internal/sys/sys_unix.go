//go:build unix

package sys

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

var homeVars = []string{"HOME"}

// NeededEnv names the variables that a child process needs on this system and that the allowlist of the
// config does not have to name.
var NeededEnv []string

// EnvName returns the form in which two names of the same variable are equal.
func EnvName(k string) string { return k }

// IsTerminal reports whether f is a terminal in which a person can type.
func IsTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), readTermios)
	return err == nil
}

// Group is the process group of a run.
type Group struct {
	id     int
	first  *os.Process
	mu     sync.Mutex
	closed bool
	away   map[process]bool // children that left the group, for example with setsid
}

// process is one process. The start time tells it from a later process with the same number.
type process struct {
	pid   int
	start string
}

func prepare(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func track(cmd *exec.Cmd) *Group {
	return &Group{id: cmd.Process.Pid, first: cmd.Process, away: map[process]bool{}}
}

// ID is the number that KillStale takes after a restart of modeltap.
func (g *Group) ID() int { return g.id }

// interrupt does nothing when the process has ended, because its number can belong to another process then.
func (g *Group) interrupt() { g.first.Signal(syscall.SIGINT) }

func (g *Group) terminate() { syscall.Kill(-g.id, syscall.SIGTERM) }

// mark finds the processes that the first process started and that are in another group. This works only
// while their parents run.
func (g *Group) mark() {
	children := map[int][]process{}
	for p, parent := range processes() {
		children[parent] = append(children[parent], p)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := map[int]bool{g.id: true}
	for next := []int{g.id}; len(next) > 0; next = next[1:] {
		for _, p := range children[next[0]] {
			if seen[p.pid] {
				continue
			}
			seen[p.pid], g.away[p] = true, true
			next = append(next, p.pid)
		}
	}
}

// Kill ends the group and the marked processes at once.
func (g *Group) Kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	syscall.Kill(-g.id, syscall.SIGKILL)
	if len(g.away) == 0 {
		return
	}
	now := processes()
	for p := range g.away {
		if _, runs := now[p]; runs {
			syscall.Kill(p.pid, syscall.SIGKILL)
		}
	}
	clear(g.away)
}

// Close ends the use of the group, after the run. The system can then give its number to another program.
func (g *Group) Close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}

// KillOnCancel starts cmd in its own group, and ends the whole group when the context of cmd ends.
func KillOnCancel(cmd *exec.Cmd) {
	prepare(cmd)
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}

// KillStale ends the group id that an earlier modeltap process left (FR-013.4). It does so only when a
// process of the group has the marker on its command line, so that a group ID that the system gave
// again to another program is safe.
func KillStale(id int, marker string) bool {
	if id <= 1 {
		return false
	}
	if !groupHas(id, marker) {
		return false
	}
	syscall.Kill(-id, syscall.SIGKILL)
	return true
}

// Lock takes an exclusive lock on f without waiting. The lock lasts while f stays open.
func Lock(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrLocked
	}
	return err
}

func canStart(_ string, st os.FileInfo) bool { return st.Mode()&0o111 != 0 }

// OnlyOwner reports whether no other user can read the file.
func OnlyOwner(st os.FileInfo) bool { return st.Mode().Perm()&0o077 == 0 }

// Mine reports whether the file belongs to this user.
func Mine(st os.FileInfo) bool {
	s, ok := st.Sys().(*syscall.Stat_t)
	return ok && int(s.Uid) == os.Getuid()
}

func systemOwns(st os.FileInfo) bool {
	s, ok := st.Sys().(*syscall.Stat_t)
	return ok && s.Uid == 0
}

// PortInUse reports whether err says that another program has the port.
func PortInUse(err error) bool { return errors.Is(err, syscall.EADDRINUSE) }

// LinkDir makes a link to a folder.
func LinkDir(target, link string) error { return os.Symlink(target, link) }

// StartAtLogin starts nothing: launchd and systemd do it on these systems.
func StartAtLogin(name, exe string, args ...string) error { return nil }

// StartDetached starts cmd and lets its process run on after this program and its terminal end.
func StartDetached(cmd *exec.Cmd) (*exec.Cmd, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, cmd.Start()
}
