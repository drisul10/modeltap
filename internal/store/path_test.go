package store

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// NFR-005: the database is at its path with mode 0600, also when the path has characters with a meaning in a URI.
func TestPathWithURICharacters(t *testing.T) {
	name, mode := "a%20b?mode=memory#c", os.FileMode(0o600)
	if runtime.GOOS == "windows" { // no ? in a name, and no mode bits
		name, mode = "a%20b#c", 0o666
	}
	p := filepath.Join(t.TempDir(), name, "modeltap.db")
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO requests(id, time) VALUES ('r', 't')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if db, err = Open(p); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM requests`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d rows, %v", n, err)
	}
	if st, err := os.Stat(p); err != nil || st.Size() == 0 || st.Mode().Perm() != mode {
		t.Fatalf("%v %v", st, err)
	}
}
