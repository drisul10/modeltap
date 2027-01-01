package signin

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
)

func write(t *testing.T, p, text string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// FR-044.1: the codex home gets links to the sign-in and its lock, and nothing else of the account. A
// renewal that replaces the file behind the link keeps the link. A home with its own sign-in stays.
func TestFR044_1_CodexLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a link to a file needs a special right on Windows. The setup then asks for one sign-in")
	}
	acc, home := t.TempDir(), filepath.Join(t.TempDir(), "home")
	write(t, filepath.Join(acc, "auth.json"), "old")
	write(t, filepath.Join(acc, "AGENTS.md"), "personal")
	write(t, filepath.Join(home, "auth.lock"), "")
	for range 2 { // the second call changes nothing
		if err := LinkCodex(home, acc); err != nil {
			t.Fatal(err)
		}
	}
	ents, _ := os.ReadDir(home)
	if len(ents) != 2 || CodexFolder(home) != acc || !HasCodex(home) {
		t.Fatalf("the home has %v, folder %q", ents, CodexFolder(home))
	}
	write(t, filepath.Join(acc, "new"), "new")
	os.Rename(filepath.Join(acc, "new"), filepath.Join(acc, "auth.json"))
	if b, _ := os.ReadFile(filepath.Join(home, "auth.json")); string(b) != "new" {
		t.Fatalf("after a renewal the home reads %q", b)
	}
	os.Remove(filepath.Join(acc, "auth.json")) // codex logout
	if HasCodex(home) || CodexFolder(home) != acc {
		t.Fatal("the home counts as signed in after a sign-out")
	}
	moved := t.TempDir()
	if err := LinkCodex(home, moved); err != nil || CodexFolder(home) != moved {
		t.Fatalf("after a move: %v %q", err, CodexFolder(home))
	}
	own := t.TempDir()
	write(t, filepath.Join(own, "auth.json"), "own")
	if err := LinkCodex(own, acc); !errors.Is(err, ErrOwn) {
		t.Fatalf("a home with its own sign-in: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(own, "auth.json")); string(b) != "own" {
		t.Fatal("the own sign-in was replaced")
	}
}

// FR-044.2, FR-044.3: the data folders of OpenCode and agy are links, and a real folder stays.
func TestFR044_2_DataFolders(t *testing.T) {
	data, home := filepath.Join(t.TempDir(), "opencode"), t.TempDir()
	write(t, filepath.Join(data, "f"), "x")
	if err := LinkOpenCode(home, data); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".local", "share", "opencode", "f")); string(b) != "x" {
		t.Fatal("the data folder is not linked")
	}
	acc, agy := t.TempDir(), t.TempDir()
	write(t, filepath.Join(acc, "antigravity-cli", "antigravity-oauth-token"), "x")
	if AgyLinked(agy) || !HasAgyFile(acc) || HasAgyFile(agy) {
		t.Fatal("wrong state before the link")
	}
	if err := LinkAgy(agy, acc); err != nil || !AgyLinked(agy) {
		t.Fatalf("agy link: %v", err)
	}
	own := t.TempDir()
	write(t, filepath.Join(own, ".gemini", "antigravity-cli", "f"), "own")
	if err := LinkAgy(own, acc); !errors.Is(err, ErrOwn) || AgyLinked(own) {
		t.Fatalf("a home with its own sign-in: %v", err)
	}
}

// FR-026.4, FR-028.4: the package has no call that opens a file.
func TestFR026_4_OpensNoFile(t *testing.T) {
	b, err := os.ReadFile("signin.go")
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`os\.(Open|OpenFile|ReadFile|WriteFile|Create|Rename|Link)\b|io\.|exec\.`).Find(b); m != nil {
		t.Fatalf("signin.go uses %s", m)
	}
}
