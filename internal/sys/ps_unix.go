//go:build unix && !linux

package sys

import (
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// readTermios reads the settings of a terminal.
const readTermios = unix.TIOCGETA

// processes lists the processes of the computer with their parents.
func processes() map[process]int {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,lstart=").Output()
	if err != nil {
		return nil
	}
	list := map[process]int{}
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Fields(l); len(f) > 2 {
			pid, _ := strconv.Atoi(f[0])
			parent, _ := strconv.Atoi(f[1])
			list[process{pid, strings.Join(f[2:], " ")}] = parent
		}
	}
	return list
}

// groupHas reports whether a process of the group has the marker on its command line.
func groupHas(id int, marker string) bool {
	out, err := exec.Command("ps", "-ww", "-A", "-o", "pgid=,command=").Output()
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && f[0] == strconv.Itoa(id) && strings.Contains(l, marker) {
			return true
		}
	}
	return false
}
