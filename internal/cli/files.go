package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"modeltap/internal/config"
)

// maxProjectFile is the largest .env or .gitignore file that modeltap reads.
const maxProjectFile = 1 << 20

// readProjectFile reads a file of a project folder. The folder can come from another person, so a link, a
// pipe, or a device gives an error, and is not opened (FR-045.3). A missing file gives fs.ErrNotExist.
func readProjectFile(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	switch {
	case st.Mode()&os.ModeSymlink != 0:
		return nil, fmt.Errorf("%s is a link to another file, so modeltap leaves it alone", tilde(path))
	case st.IsDir():
		return nil, fmt.Errorf("%s is a folder and not a file", tilde(path))
	case !st.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a normal file", tilde(path))
	case st.Size() > maxProjectFile:
		return nil, fmt.Errorf("%s is larger than 1 MB", tilde(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if now, err := f.Stat(); err != nil || !os.SameFile(st, now) {
		return nil, fmt.Errorf("%s changed while modeltap opened it", tilde(path))
	}
	return io.ReadAll(io.LimitReader(f, maxProjectFile))
}

// replaceFile puts text into a file in one step, so that a crash or a full disk keeps the old content.
func replaceFile(path, text string, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".modeltap-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // after an error. After the rename the name is gone
	_, err = f.WriteString(text)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// States of the .env file in git.
const (
	gitNone    = iota // no repository
	gitIgnored        // git ignores the file
	gitOpen           // git would publish the file
	gitTracked        // git already has the file
	gitUnknown        // a repository, but git is missing or does not answer
)

// gitDo runs a git command that only reads. The config of a cloned folder can name programs, and a git
// command can start them. These settings turn that off: no file monitor, no repository without a .git
// folder, and no download of missing objects (FR-045.3).
func gitDo(folder string, args ...string) error {
	_, err := gitOut(folder, args...)
	return err
}

func gitOut(folder string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-c", "core.fsmonitor=false", "-c", "safe.bareRepository=explicit", "-C", folder}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "GIT_") { // they can point to another repository
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=none", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	return cmd.Output()
}

func exitCode(err error) int {
	var e *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &e):
		return e.ExitCode()
	}
	return -1
}

// git reports what git does with the .env file of the folder.
func (p *project) git() int {
	if gitDo(p.folder, "rev-parse", "--is-inside-work-tree") != nil {
		if inRepository(p.folder) {
			return gitUnknown
		}
		return gitNone
	}
	tracked, err := gitOut(p.folder, "ls-files", "-z", "--", ":(icase).env")
	if err != nil {
		return gitUnknown
	}
	// On a disk that ignores the case, git can have the same file as .ENV. A file that is missing on the disk counts too.
	env, envErr := os.Stat(filepath.Join(p.folder, ".env"))
	for _, name := range strings.Split(strings.TrimRight(string(tracked), "\x00"), "\x00") {
		if name == "" {
			continue
		}
		st, err := os.Stat(filepath.Join(p.folder, name))
		if name == ".env" || envErr != nil || err == nil && os.SameFile(st, env) {
			return gitTracked
		}
	}
	switch exitCode(gitDo(p.folder, "check-ignore", "-q", ".env")) {
	case 0:
		return gitIgnored
	case 1:
		return gitOpen
	}
	return gitUnknown
}

// inRepository looks for a repository without git: a .git entry in the folder or above it, or a folder
// that has the layout of a repository itself.
func inRepository(folder string) bool {
	has := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	for d := folder; ; d = filepath.Dir(d) {
		if has(filepath.Join(d, ".git")) || has(filepath.Join(d, "HEAD")) && has(filepath.Join(d, "objects")) && has(filepath.Join(d, "refs")) {
			return true
		}
		if d == filepath.Dir(d) {
			return false
		}
	}
}

// ignore adds .env to the .gitignore file of the folder.
func (p *project) ignore() error {
	f := filepath.Join(p.folder, ".gitignore")
	mode := os.FileMode(0o644)
	b, err := readProjectFile(f)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("modeltap cannot add .env to .gitignore: %w", err)
	}
	if st, err := os.Lstat(f); err == nil {
		mode = st.Mode().Perm()
	}
	text := string(b)
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) == ".env" && p.git() == gitUnknown {
			return nil // git cannot check it, and the line is there
		}
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return replaceFile(f, text+".env\n", mode)
}

// workDir is the working folder of the commands that modeltap starts outside of a run, such as a status
// check. A tool loads settings from its working folder, so this is a folder of the user, and never a
// project or a shared folder such as /tmp.
func workDir() string {
	d := config.Default()
	if dir := d.Data(); os.MkdirAll(dir, 0o700) == nil {
		return dir
	}
	home, _ := os.UserHomeDir()
	return home
}
