//go:build unix

package fake

import "syscall"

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

// shortDir is the parent of a data folder, whose path must be short for the control socket.
const shortDir = "/tmp"

const exeSuffix = ""
