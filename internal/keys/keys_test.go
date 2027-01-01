package keys

import (
	"bytes"
	"crypto/subtle"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modeltap/internal/store"
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "modeltap.db")
	db, err := store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return New(db), p
}

// FR-009.2: create prints the key one time and stores only its hash.
func TestFR009_2_CreateStoresOnlyHash(t *testing.T) {
	s, p := newStore(t)
	key, err := s.Create("my-script")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, Prefix) {
		t.Fatalf("key %q", key)
	}
	s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	for _, f := range []string{p, p + "-wal"} {
		b, _ := os.ReadFile(f)
		if bytes.Contains(b, []byte(key)) || bytes.Contains(b, []byte(strings.TrimPrefix(key, Prefix))) {
			t.Fatalf("%s holds the key text", f)
		}
	}
	if _, err := s.Create("my-script"); err != ErrExists {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := s.Create("bad name"); err == nil {
		t.Fatal("bad name accepted")
	}
}

// FR-009.6: a key comes from at least 32 bytes of the secure random source.
func TestFR009_6_KeyHas32RandomBytes(t *testing.T) {
	s, _ := newStore(t)
	a, _ := s.Create("a")
	b, _ := s.Create("b")
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(a, Prefix))
	if err != nil || len(raw) < 32 {
		t.Fatalf("key has %d bytes: %v", len(raw), err)
	}
	if a == b {
		t.Fatal("two keys are equal")
	}
}

// FR-009.3: list shows name, creation date, and last use, without the key.
func TestFR009_3_ListShowsNamesAndDates(t *testing.T) {
	s, _ := newStore(t)
	key, _ := s.Create("cron")
	l, _ := s.List(false)
	if len(l) != 1 || l[0].Name != "cron" || l[0].CreatedAt.IsZero() || !l[0].LastUsed.IsZero() {
		t.Fatalf("%+v", l)
	}
	if name, _ := s.Check(key); name != "cron" {
		t.Fatal("check failed")
	}
	l, _ = s.List(false)
	if l[0].LastUsed.IsZero() {
		t.Fatal("last use not set")
	}
}

// FR-009.4: a revoked key is rejected from the next request. A new key can then reuse the name.
func TestFR009_4_RevokeRejectsNextRequest(t *testing.T) {
	s, _ := newStore(t)
	key, _ := s.Create("old")
	if name, _ := s.Check(key); name != "old" {
		t.Fatal("check before revoke")
	}
	if err := s.Revoke("old"); err != nil {
		t.Fatal(err)
	}
	if name, _ := s.Check(key); name != "" {
		t.Fatal("revoked key accepted")
	}
	if err := s.Revoke("old"); err != ErrNotFound {
		t.Fatalf("second revoke: %v", err)
	}
	if _, err := s.Create("old"); err != nil {
		t.Fatalf("name reuse after revoke: %v", err)
	}
	all, _ := s.List(true)
	if len(all) != 2 || !all[0].Revoked && !all[1].Revoked {
		t.Fatalf("%+v", all)
	}
}

// FR-009.7: the check compares hashes in constant time and compares every active hash.
func TestFR009_7_ConstantTimeCompareOfAllHashes(t *testing.T) {
	s, _ := newStore(t)
	first, _ := s.Create("first")
	s.Create("second")
	s.Create("third")
	calls := 0
	s.compare = func(a, b []byte) int { calls++; return subtle.ConstantTimeCompare(a, b) }
	if name, _ := s.Check(first); name != "first" {
		t.Fatal("no match")
	}
	if calls != 3 {
		t.Fatalf("compared %d hashes, want 3", calls)
	}
	if name, _ := s.Check("mt-unknown"); name != "" {
		t.Fatal("unknown key matched")
	}
	if name, _ := s.Check(""); name != "" {
		t.Fatal("empty key matched")
	}
}
