// Package sys holds the calls that differ between macOS, Linux, and Windows (FR-047): process groups,
// the file lock, links, and the start of a background process.
package sys

import (
	"errors"
	"os"
	"os/exec"
)

// ErrLocked means that another process holds the lock.
var ErrLocked = errors.New("another process holds the lock")

// IsExecutable reports whether path is a file that this user can start.
func IsExecutable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && canStart(path, st)
}

// SetHome sets the variables that name the home folder of a child process.
func SetHome(env map[string]string, home string) {
	for _, k := range homeVars {
		env[k] = home
	}
}

// Prepare puts the process of cmd in its own group, before the start.
func Prepare(cmd *exec.Cmd) { prepare(cmd) }
