package fake

import (
	"os"
	"os/exec"
	"strconv"

	"golang.org/x/sys/windows"
)

func groupID() int { return os.Getpid() }

// KillGroup ends a process and the processes that it started.
func KillGroup(pid int) { exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run() }

// Interrupt does nothing, because Windows has no such signal for another process.
func Interrupt(int) {}

// Terminate does nothing, because Windows has no such signal.
func Terminate(int) {}

// Alive reports whether a process exists.
func Alive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == 259 // STILL_ACTIVE
}

// shortDir is the parent of a data folder: the default one of the system.
const shortDir = ""

const exeSuffix = ".exe"
