// Package store opens the modeltap SQLite file that holds the keys and the request log.
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS keys (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	name         TEXT NOT NULL,
	hash         BLOB NOT NULL,
	created_at   TEXT NOT NULL,
	last_used_at TEXT,
	revoked_at   TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS keys_active_name ON keys(name) WHERE revoked_at IS NULL;
CREATE TABLE IF NOT EXISTS requests (
	id                    TEXT PRIMARY KEY,
	time                  TEXT NOT NULL,
	key_name              TEXT NOT NULL DEFAULT '',
	mode                  TEXT NOT NULL DEFAULT '',
	model                 TEXT NOT NULL DEFAULT '',
	stream                INTEGER NOT NULL DEFAULT 0,
	status                INTEGER NOT NULL DEFAULT 0,
	error_type            TEXT NOT NULL DEFAULT '',
	stop_reason           TEXT NOT NULL DEFAULT '',
	message_count         INTEGER NOT NULL DEFAULT 0,
	image_count           INTEGER NOT NULL DEFAULT 0,
	input_tokens          INTEGER NOT NULL DEFAULT 0,
	output_tokens         INTEGER NOT NULL DEFAULT 0,
	cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
	cost_usd              REAL NOT NULL DEFAULT 0,
	queue_ms              INTEGER NOT NULL DEFAULT 0,
	duration_ms           INTEGER NOT NULL DEFAULT 0,
	run_ms                INTEGER NOT NULL DEFAULT 0,
	ttfb_ms               INTEGER NOT NULL DEFAULT 0,
	exit_code             INTEGER NOT NULL DEFAULT -1,
	claude_version        TEXT NOT NULL DEFAULT '',
	request_body          TEXT,
	reply_body            TEXT
);
CREATE INDEX IF NOT EXISTS requests_time ON requests(time);
`

// Open opens or creates the SQLite file with mode 0600 and applies the schema.
func Open(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	// A ? or a % in the path would end or change it.
	name := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", name)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlite schema: %w", err)
	}
	if err := Migrate(db, Version); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Version is the schema version that this modeltap uses. The v1 schema above is version 0.
const Version = 3

// migration is one schema change and its reverse. Each runs in a transaction.
type migration struct {
	up, down func(tx *sql.Tx) error
}

// migrations[i] moves the schema from version i to version i+1, and back.
var migrations = []migration{
	{
		// Version 1: the backend of each request (FR-025.4). The default names the only v1 backend,
		// so old rows read as claude, and a v1 binary, which names its columns, can still write rows.
		up: func(tx *sql.Tx) error {
			has, err := hasColumn(tx, "requests", "backend")
			if err != nil || has {
				return err
			}
			_, err = tx.Exec(`ALTER TABLE requests ADD COLUMN backend TEXT NOT NULL DEFAULT 'claude'`)
			return err
		},
		down: func(tx *sql.Tx) error {
			has, err := hasColumn(tx, "requests", "backend")
			if err != nil || !has {
				return err
			}
			_, err = tx.Exec(`ALTER TABLE requests DROP COLUMN backend`)
			return err
		},
	},
	{
		// Version 2: the actions that an agy run denied (FR-030.7). Old rows read as none.
		up: func(tx *sql.Tx) error {
			has, err := hasColumn(tx, "requests", "denied")
			if err != nil || has {
				return err
			}
			_, err = tx.Exec(`ALTER TABLE requests ADD COLUMN denied TEXT NOT NULL DEFAULT ''`)
			return err
		},
		down: func(tx *sql.Tx) error {
			has, err := hasColumn(tx, "requests", "denied")
			if err != nil || !has {
				return err
			}
			_, err = tx.Exec(`ALTER TABLE requests DROP COLUMN denied`)
			return err
		},
	},
	{
		// Version 3: the project of a key, its folder and the model in its .env file (FR-045.4). A key
		// that an older version made has none until modeltap sees it in a project folder.
		up: func(tx *sql.Tx) error {
			for _, col := range []string{"folder", "model"} {
				has, err := hasColumn(tx, "keys", col)
				if err != nil {
					return err
				}
				if !has {
					if _, err := tx.Exec(`ALTER TABLE keys ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
						return err
					}
				}
			}
			return nil
		},
		down: func(tx *sql.Tx) error {
			for _, col := range []string{"folder", "model"} {
				has, err := hasColumn(tx, "keys", col)
				if err != nil {
					return err
				}
				if has {
					if _, err := tx.Exec(`ALTER TABLE keys DROP COLUMN ` + col); err != nil {
						return err
					}
				}
			}
			return nil
		},
	},
}

// Migrate moves the schema up or down to the target version, one step per transaction.
func Migrate(db *sql.DB, target int) error {
	if target < 0 || target > len(migrations) {
		return fmt.Errorf("sqlite schema: no version %d", target)
	}
	for {
		var cur int
		if err := db.QueryRow(`PRAGMA user_version`).Scan(&cur); err != nil {
			return fmt.Errorf("sqlite schema version: %w", err)
		}
		if cur == target {
			return nil
		}
		if cur > len(migrations) {
			return fmt.Errorf("sqlite schema version %d is newer than this modeltap (%d)", cur, len(migrations))
		}
		var next int
		var step func(*sql.Tx) error
		if cur < target {
			next, step = cur+1, migrations[cur].up
		} else {
			next, step = cur-1, migrations[cur-1].down
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if err := step(tx); err != nil {
			tx.Rollback()
			return fmt.Errorf("sqlite schema %d to %d: %w", cur, next, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, next)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
}

func hasColumn(tx *sql.Tx, table, col string) (bool, error) {
	rows, err := tx.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return false, err
		}
		if n == col {
			return true, nil
		}
	}
	return false, rows.Err()
}
