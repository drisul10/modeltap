package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func columns(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info('requests')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		out[n] = true
	}
	return out
}

func version(t *testing.T, db *sql.DB) int {
	t.Helper()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// FR-025.4: the backend column of the request log. A database of the v1 schema with a row gets the
// column on open, the old row reads as claude, and the reverse migration removes the column again.
func TestFR025_4_BackendColumnMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "modeltap.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(schema); err != nil { // the v1 schema, version 0
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO requests(id, time, key_name, mode, model) VALUES('old', '2026-12-01T00:00:00Z', 'k', 'pure', 'claude-haiku-5-5')`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v := version(t, db); v != Version || Version != 3 {
		t.Fatalf("schema version %d after open, want %d", v, Version)
	}
	var b string
	if err := db.QueryRow(`SELECT backend FROM requests WHERE id='old'`).Scan(&b); err != nil || b != "claude" {
		t.Fatalf("old row backend %q %v", b, err)
	}
	// A v1 binary names its columns and does not know backend. Its insert still works.
	if _, err := db.Exec(`INSERT INTO requests(id, time, key_name, mode, model) VALUES('v1', '2026-12-02T00:00:00Z', 'k', 'pure', 'm')`); err != nil {
		t.Fatalf("v1 insert after the migration: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO requests(id, time, backend) VALUES('new', '2026-12-03T00:00:00Z', 'codex')`); err != nil {
		t.Fatal(err)
	}
	// Opening again changes nothing.
	db.Close()
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	if !columns(t, db)["backend"] || version(t, db) != Version {
		t.Fatal("second open changed the schema")
	}
	// The reverse migration (rollout section of the plan).
	if err := Migrate(db, 0); err != nil {
		t.Fatal(err)
	}
	if columns(t, db)["backend"] || version(t, db) != 0 {
		t.Fatal("the reverse migration left the backend column")
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&n)
	if n != 3 {
		t.Fatalf("the reverse migration lost rows: %d", n)
	}
	if err := Migrate(db, 1); err != nil || !columns(t, db)["backend"] {
		t.Fatalf("migrate up again: %v", err)
	}
	if err := Migrate(db, 7); err == nil {
		t.Fatal("an unknown target version was accepted")
	}
	db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, 9))
	if err := Migrate(db, 1); err == nil {
		t.Fatal("a newer schema version was accepted")
	}
	db.Close()
}

// FR-030.7: the denied column of the request log. Old rows read as none, and the reverse migration
// removes the column and keeps the rows.
func TestFR030_7_DeniedColumnMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "modeltap.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !columns(t, db)["denied"] || version(t, db) != Version {
		t.Fatalf("no denied column at version %d", version(t, db))
	}
	if _, err := db.Exec(`INSERT INTO requests(id, time) VALUES('old', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	var d string
	if err := db.QueryRow(`SELECT denied FROM requests WHERE id='old'`).Scan(&d); err != nil || d != "" {
		t.Fatalf("old row denied %q %v", d, err)
	}
	if err := Migrate(db, 1); err != nil {
		t.Fatal(err)
	}
	if columns(t, db)["denied"] || !columns(t, db)["backend"] || version(t, db) != 1 {
		t.Fatal("the reverse migration of version 2 is wrong")
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&n)
	if n != 1 {
		t.Fatalf("rows after the reverse migration: %d", n)
	}
	if err := Migrate(db, 2); err != nil || !columns(t, db)["denied"] {
		t.Fatalf("migrate up again: %v", err)
	}
}

// FR-045.4: the folder and the model of a key. An old key has none, and the reverse migration keeps the key.
func TestFR045_4_ProjectColumnsMigration(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "modeltap.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(db, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO keys(name, hash, created_at) VALUES('old', x'00', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db, 3); err != nil {
		t.Fatal(err)
	}
	var folder, model string
	if err := db.QueryRow(`SELECT folder, model FROM keys WHERE name='old'`).Scan(&folder, &model); err != nil || folder+model != "" {
		t.Fatalf("old key %q %q %v", folder, model, err)
	}
	if err := Migrate(db, 2); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM keys`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("keys after the reverse migration: %d %v", n, err)
	}
	if _, err := db.Exec(`SELECT folder FROM keys`); err == nil {
		t.Fatal("the folder column is still there")
	}
}
