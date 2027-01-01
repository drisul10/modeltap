//go:build unix

package fake

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
)

func groupID() int {
	id, _ := syscall.Getpgid(0)
	return id
}

// KillGroup ends a process and the processes that it started.
func KillGroup(pid int) { syscall.Kill(-pid, syscall.SIGKILL) }

// Interrupt sends the signal of Ctrl-C.
func Interrupt(pid int) { syscall.Kill(pid, syscall.SIGINT) }

// Terminate asks a process to end.
func Terminate(pid int) { syscall.Kill(pid, syscall.SIGTERM) }

// Alive reports whether a process exists.
func Alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// Processes counts the running fakes of a link, with the children that they started.
func Processes(link string) int {
	out, _ := exec.Command("pgrep", "-f", link).Output()
	return len(strings.Fields(string(out)))
}

// Mode returns the file mode that a file or a folder with the mode m shows on this system.
func Mode(m os.FileMode) os.FileMode { return m }

var homeVars = []string{"HOME"}

// shortDir is the parent of a data folder, whose path must be short for the control socket.
const shortDir = "/tmp"

const exeSuffix = ""
