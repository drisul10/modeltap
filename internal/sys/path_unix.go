//go:build unix

package sys

import (
	"os"
	"path/filepath"
	"strings"
)

// OpenPart returns the first part of an absolute path that another user of the computer can change, or "": a folder or a
// link that belongs to another user and not to the system, or a folder that every user can write to. Links are followed.
//
// With shared, a folder such as /tmp does not count when the next part of the path exists in it. There, every user can add
// files, but nobody can change the files of another user.
func OpenPart(path string, shared bool) string {
	rest := strings.Split(path, "/")
	links, open := 0, ""
	for real := "/"; ; {
		st, err := os.Lstat(real)
		if os.IsNotExist(err) {
			return open
		}
		if err != nil {
			return real
		}
		if !Mine(st) && !systemOwns(st) {
			return real
		}
		switch {
		case st.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(real)
			if links++; err != nil || links > 40 {
				return real
			}
			rest = append(strings.Split(target, "/"), rest...)
			if real = filepath.Dir(real); filepath.IsAbs(target) {
				real = "/"
			}
		case st.Mode().Perm()&0o002 == 0:
			open = ""
		case shared && st.Mode()&os.ModeSticky != 0:
			open = real
		default:
			return real
		}
		if len(rest) == 0 {
			return open
		}
		real, rest = filepath.Join(real, rest[0]), rest[1:]
	}
}
