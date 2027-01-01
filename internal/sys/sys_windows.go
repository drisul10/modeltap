//go:build windows

package sys

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var homeVars = []string{"HOME", "USERPROFILE"}

// NeededEnv names the variables that a child process needs on this system and that the allowlist of the
// config does not have to name.
var NeededEnv = []string{"SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PATHEXT", "TEMP", "TMP", "USERPROFILE",
	"USERNAME", "APPDATA", "LOCALAPPDATA", "PROGRAMDATA", "PROGRAMFILES", "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS"}

// EnvName returns the form in which two names of the same variable are equal: Windows does not look at
// the case.
func EnvName(k string) string { return strings.ToUpper(k) }

// Group is the job object of a run. Windows ends its processes when modeltap ends, so no run outlives it.
type Group struct {
	pid    int
	mu     sync.Mutex
	closed bool
	job    windows.Handle
}

func prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW}
}

func track(cmd *exec.Cmd) *Group {
	g := &Group{pid: cmd.Process.Pid}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return g
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE}}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return g
	}
	p, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(g.pid))
	if err != nil {
		windows.CloseHandle(job)
		return g
	}
	defer windows.CloseHandle(p)
	if err := windows.AssignProcessToJobObject(job, p); err != nil {
		windows.CloseHandle(job)
		return g
	}
	g.job = job
	return g
}

// ID is the process ID of the first process of the run.
func (g *Group) ID() int { return g.pid }

// IsTerminal reports whether f is a console in which a person can type.
func IsTerminal(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

// interrupt asks the first process to stop. A process without a console does not get the event, and
// then terminate ends it after the grace time.
func (g *Group) interrupt() {
	windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(g.pid))
}

// terminate ends the group. Windows has no softer signal for a whole job.
func (g *Group) terminate() { g.Kill() }

// mark finds nothing on Windows: a process cannot leave the job.
func (g *Group) mark() {}

// Kill ends the group at once.
func (g *Group) Kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	if g.job != 0 {
		windows.TerminateJobObject(g.job, 1)
		return
	}
	killTree(g.pid)
}

// Close frees the job object.
func (g *Group) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job != 0 {
		windows.CloseHandle(g.job)
		g.job = 0
	}
	g.closed = true
}

func killTree(pid int) error {
	cmd := exec.Command(filepath.Join(os.Getenv("SYSTEMROOT"), "System32", "taskkill.exe"), "/T", "/F", "/PID", strconv.Itoa(pid))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.Run()
}

// KillOnCancel starts cmd in its own group, and ends the process and its children when the context of
// cmd ends.
func KillOnCancel(cmd *exec.Cmd) {
	prepare(cmd)
	cmd.Cancel = func() error {
		if err := killTree(cmd.Process.Pid); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

// KillStale finds nothing on Windows: the job object ends the runs of a modeltap process with it.
func KillStale(int, string) bool { return false }

// lockAt is the locked byte. It lies behind the content, because Windows does not let another process
// read a locked part of a file.
const lockAt = 1 << 30

// Lock takes an exclusive lock on f without waiting. The lock lasts while f stays open.
func Lock(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{Offset: lockAt})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return ErrLocked
	}
	return err
}

// canStart accepts .exe files only. A .cmd or .bat file starts cmd.exe, which can run parts of an
// argument as commands, and the arguments of a run hold text of the client.
func canStart(path string, _ os.FileInfo) bool { return strings.EqualFold(filepath.Ext(path), ".exe") }

// OnlyOwner cannot read the access list of Windows from the file mode. The user folder is private.
func OnlyOwner(os.FileInfo) bool { return true }

// OpenPart cannot tell on Windows. The mode bits say nothing there.
func OpenPart(string, bool) string { return "" }

// Mine cannot tell on Windows. The folders that modeltap uses are in the user folder.
func Mine(os.FileInfo) bool { return true }

// PortInUse reports whether err says that another program has the port.
func PortInUse(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE) || errors.Is(err, windows.WSAEACCES)
}

// LinkDir makes a link to a folder. A junction needs no special rights, a symbolic link does.
func LinkDir(target, link string) error {
	if err := os.Symlink(target, link); err == nil {
		return nil
	}
	cmd := exec.Command(filepath.Join(os.Getenv("SYSTEMROOT"), "System32", "cmd.exe"))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW, CmdLine: `cmd /d /c mklink /J "` + link + `" "` + target + `"`}
	if strings.ContainsAny(link+target, `"%`) {
		return fmt.Errorf("cannot link the folder %s", target)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mklink: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

// StartAtLogin starts a program at each login of this user, or stops doing so when exe is empty. It
// needs no administrator.
func StartAtLogin(name, exe string, args ...string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if exe == "" {
		if err := k.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	return k.SetStringValue(name, windows.ComposeCommandLine(append([]string{exe}, args...)))
}

// StartDetached starts cmd and lets its process run on after this program and its terminal end.
func StartDetached(cmd *exec.Cmd) (*exec.Cmd, error) {
	const flags = windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: flags | windows.CREATE_BREAKAWAY_FROM_JOB}
	err := cmd.Start()
	if err == nil {
		return cmd, nil
	}
	// The job of the terminal can forbid its processes to leave it.
	again := &exec.Cmd{Path: cmd.Path, Args: cmd.Args, Env: cmd.Env, Dir: cmd.Dir, Stdout: cmd.Stdout, Stderr: cmd.Stderr,
		SysProcAttr: &syscall.SysProcAttr{HideWindow: true, CreationFlags: flags}}
	return again, again.Start()
}
