package sys

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// readTermios reads the settings of a terminal.
const readTermios = unix.TCGETS

// stat reads the fields of /proc/<pid>/stat after the program name, which stands in brackets and can hold spaces.
func stat(dir string) []string {
	b, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return nil
	}
	return strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
}

// processes lists the processes of the computer with their parents.
func processes() map[process]int {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	list := map[process]int{}
	for _, d := range dirs {
		if f := stat(d); len(f) > 19 {
			pid, _ := strconv.Atoi(filepath.Base(d))
			parent, _ := strconv.Atoi(f[1])
			list[process{pid, f[19]}] = parent
		}
	}
	return list
}

// groupHas reports whether a process of the group has the marker on its command line. It reads /proc,
// because the ps of a small Linux system does not have the options that this needs.
func groupHas(id int, marker string) bool {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, d := range dirs {
		if f := stat(d); len(f) < 3 || f[2] != strconv.Itoa(id) {
			continue
		}
		if args, err := os.ReadFile(filepath.Join(d, "cmdline")); err == nil && strings.Contains(string(args), marker) {
			return true
		}
	}
	return false
}
