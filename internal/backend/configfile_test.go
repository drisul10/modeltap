package backend

import (
	"os"
	"path/filepath"
	"testing"
)

// FR-033.5: the search for settings covers the agent folder of the key and the whole repository, also from a
// submodule, whose .git is a file.
func TestFR033_5_ConfigFile(t *testing.T) {
	names := []string{".agents", ".codex"}
	base := t.TempDir()
	mk := func(p string) string {
		p = filepath.Join(base, p)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// No repository: the search ends at the agent folder.
	mk("home/.codex")
	folder, sub := mk("home/work"), mk("home/work/project/src")
	if f := ConfigFile(folder, sub, names); f != "" {
		t.Fatalf("a folder above the agent folder: %s", f)
	}
	want := mk("home/work/project/.agents")
	if f := ConfigFile(folder, sub, names); f != want {
		t.Fatalf("got %q, want %s", f, want)
	}
	// A submodule in a repository, with the agent folder below the settings.
	want = mk("repo/.agents")
	mk("repo/.git")
	mod := mk("repo/mod")
	if err := os.WriteFile(filepath.Join(mod, ".git"), []byte("gitdir: ../.git/modules/mod\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f := ConfigFile(mod, mod, names); f != want {
		t.Fatalf("got %q, want %s", f, want)
	}
	// A linked worktree outside of its repository ends the search too.
	mk("trees/.codex")
	tree := mk("trees/one")
	os.WriteFile(filepath.Join(tree, ".git"), []byte("gitdir: /x/.git/worktrees/one\n"), 0o600)
	if f := ConfigFile(tree, tree, names); f != "" {
		t.Fatalf("a folder above the worktree: %s", f)
	}
}
