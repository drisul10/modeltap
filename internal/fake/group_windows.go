package fake

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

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

// Processes counts the running fakes of a link, with the children that they started.
func Processes(link string) int {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		panic(err)
	}
	defer windows.CloseHandle(snap)
	dir, err := os.Stat(filepath.Dir(link))
	if err != nil {
		panic(err)
	}
	n := 0
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err := windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if !strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), filepath.Base(link)) || !Alive(int(e.ProcessID)) {
			continue
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if err != nil {
			continue
		}
		buf := make([]uint16, 1<<12)
		size := uint32(len(buf))
		err = windows.QueryFullProcessImageName(h, 0, &buf[0], &size)
		windows.CloseHandle(h)
		if st, serr := os.Stat(filepath.Dir(windows.UTF16ToString(buf[:size]))); err == nil && serr == nil && os.SameFile(st, dir) {
			n++
		}
	}
	return n
}

// Mode returns the file mode that a file or a folder with the mode m shows on this system. Windows has no mode bits.
func Mode(m os.FileMode) os.FileMode {
	if m&0o111 != 0 {
		return 0o777
	}
	return 0o666
}

var homeVars = []string{"HOME", "USERPROFILE"}

// shortDir is the parent of a data folder: the default one of the system.
const shortDir = ""

const exeSuffix = ".exe"
