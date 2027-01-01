// Package signin lets a tool use, in a home folder of modeltap, the sign-in that the owner already has
// (FR-044). It makes links and looks at names. It never opens a sign-in file (FR-003.5, FR-026.4, FR-028.4).
package signin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"modeltap/internal/sys"
)

// ErrOwn means that the home already has a sign-in of its own.
var ErrOwn = errors.New("the home folder has its own sign-in")

const (
	codexFile = "auth.json"
	codexLock = "auth.lock" // Codex takes it for the time of a renewal
)

// linkTo makes link point to target. It replaces an older link of modeltap, and never a real file or
// folder.
func linkTo(target, link string, make func(target, link string) error) error {
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		return err
	}
	if t, err := os.Readlink(link); err == nil {
		if filepath.Clean(t) == filepath.Clean(target) {
			return nil
		}
		if err := os.Remove(link); err != nil { // the account moved
			return err
		}
	} else if _, err := os.Lstat(link); err == nil {
		return fmt.Errorf("%w: %s is not a link of modeltap", ErrOwn, link)
	}
	if err := make(target, link); err != nil && !os.IsExist(err) {
		return err
	}
	return nil
}

// LinkFolder makes link point to the folder target.
func LinkFolder(target, link string) error { return linkTo(target, link, sys.LinkDir) }

// LinkCodex makes home a codex home that uses the sign-in of the folder account (FR-044.1). The AGENTS.md,
// the config, the skills, and the sessions of the account stay outside. Codex writes a renewed sign-in
// through the link, and the common lock stops two processes from renewing it at the same time.
func LinkCodex(home, account string) error {
	if err := linkTo(filepath.Join(account, codexFile), filepath.Join(home, codexFile), os.Symlink); err != nil {
		return err
	}
	lock := filepath.Join(home, codexLock)
	if st, err := os.Lstat(lock); err == nil && st.Mode().IsRegular() {
		if err := os.Remove(lock); err != nil { // of an earlier sign-in in this home. It has no content
			return err
		}
	}
	return linkTo(filepath.Join(account, codexLock), lock, os.Symlink)
}

// CodexFolder returns the folder in which the owner signs in to Codex: the account behind the link, or
// the home itself.
func CodexFolder(home string) string {
	if t, err := os.Readlink(filepath.Join(home, codexFile)); err == nil {
		return filepath.Dir(t)
	}
	return home
}

// HasCodex reports whether the folder has a Codex sign-in file.
func HasCodex(folder string) bool { return isFile(filepath.Join(folder, codexFile)) }

// OpenCodeData is the data folder of OpenCode in a home folder. It holds the sign-in.
func OpenCodeData(home string) string { return filepath.Join(home, ".local", "share", "opencode") }

// LinkOpenCode makes home an OpenCode home that uses the data folder data (FR-044.2). The config, the
// agents, and the plugins of the owner stay outside.
func LinkOpenCode(home, data string) error { return LinkFolder(data, OpenCodeData(home)) }

// AgyData is the folder in which agy keeps its conversations, and on some systems its sign-in.
const AgyData = "antigravity-cli"

// LinkAgy makes home an agy home that uses the data folder of account, a folder such as ~/.gemini
// (FR-040.3, FR-044.3). The GEMINI.md, the skills, the hooks, and the MCP servers of the account stay
// outside.
func LinkAgy(home, account string) error {
	return LinkFolder(filepath.Join(account, AgyData), filepath.Join(home, ".gemini", AgyData))
}

// AgyLinked reports whether the agy home uses the data folder of an account.
func AgyLinked(home string) bool {
	_, err := os.Readlink(filepath.Join(home, ".gemini", AgyData))
	return err == nil
}

// HasAgyFile reports whether agy keeps the sign-in of the folder account in a file. On macOS the default
// sign-in is in a store of the system instead.
func HasAgyFile(account string) bool {
	return isFile(filepath.Join(account, AgyData, "antigravity-oauth-token"))
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}
