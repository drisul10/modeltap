// Package keys creates, lists, revokes, and checks modeltap keys (FR-009).
package keys

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Prefix starts every modeltap key, so that a key is easy to spot in a config file.
const Prefix = "mt-"

// KeyBytes is the number of random bytes in a key (FR-009.6).
const KeyBytes = 32

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Info describes a stored key. It never holds the key.
type Info struct {
	Name      string
	CreatedAt time.Time
	LastUsed  time.Time // zero when never used
	Revoked   bool
	Folder    string // folder of the project, "" when it is not known (FR-045.4)
	Model     string // model that modeltap wrote to the project
}

// Store keeps key hashes in SQLite.
type Store struct {
	db  *sql.DB
	now func() time.Time
	// compare is the hash comparison. Tests count its calls.
	compare func(a, b []byte) int
}

// New returns a store on an open database.
func New(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now, compare: subtle.ConstantTimeCompare}
}

// ErrExists means an active key has the name.
var ErrExists = errors.New("an active key has this name")

// ErrNotFound means no active key has the name.
var ErrNotFound = errors.New("no active key has this name")

func hash(key string) []byte {
	h := sha256.Sum256([]byte(key))
	return h[:]
}

// Create makes a key from 32 random bytes and stores only its hash (FR-009.2, FR-009.6).
func (s *Store) Create(name string) (string, error) {
	if !nameRe.MatchString(name) {
		return "", fmt.Errorf("key name %q: use 1 to 64 letters, digits, '.', '_', or '-'", name)
	}
	b := make([]byte, KeyBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	key := Prefix + base64.RawURLEncoding.EncodeToString(b)
	_, err := s.db.Exec(`INSERT INTO keys(name, hash, created_at) VALUES(?, ?, ?)`, name, hash(key), s.now().UTC().Format(time.RFC3339))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return "", ErrExists
		}
		return "", err
	}
	return key, nil
}

// List returns the active keys, and the revoked keys when all is true (FR-009.3).
func (s *Store) List(all bool) ([]Info, error) {
	q := `SELECT name, created_at, COALESCE(last_used_at, ''), revoked_at IS NOT NULL, folder, model FROM keys`
	if !all {
		q += ` WHERE revoked_at IS NULL`
	}
	rows, err := s.db.Query(q + ` ORDER BY name, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Info
	for rows.Next() {
		var i Info
		var created, used string
		if err := rows.Scan(&i.Name, &created, &used, &i.Revoked, &i.Folder, &i.Model); err != nil {
			return nil, err
		}
		i.CreatedAt, _ = time.Parse(time.RFC3339, created)
		if used != "" {
			i.LastUsed, _ = time.Parse(time.RFC3339, used)
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// Revoke marks the active key with the name as revoked (FR-009.4).
func (s *Store) Revoke(name string) error {
	res, err := s.db.Exec(`UPDATE keys SET revoked_at = ? WHERE name = ? AND revoked_at IS NULL`, s.now().UTC().Format(time.RFC3339), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetProject records the project of an active key (FR-045.4).
func (s *Store) SetProject(name, folder, model string) error {
	res, err := s.db.Exec(`UPDATE keys SET folder = ?, model = ? WHERE name = ? AND revoked_at IS NULL`, folder, model, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Check returns the name of the active key that matches, or "" (FR-009.1, FR-009.5).
// It reads the active hashes on each call, so a revoke from the CLI applies to the next request.
// It compares every hash in constant time and does not stop at the first match (FR-009.7).
func (s *Store) Check(key string) (string, error) {
	name, id, err := s.find(key)
	if name != "" {
		s.db.Exec(`UPDATE keys SET last_used_at = ? WHERE id = ?`, s.now().UTC().Format(time.RFC3339), id)
	}
	return name, err
}

// Name returns the name of the active key that matches, or "", and does not count as a use.
func (s *Store) Name(key string) (string, error) {
	name, _, err := s.find(key)
	return name, err
}

func (s *Store) find(key string) (string, int64, error) {
	if key == "" {
		return "", 0, nil
	}
	rows, err := s.db.Query(`SELECT id, name, hash FROM keys WHERE revoked_at IS NULL`)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	h := hash(key)
	var match string
	var matchID int64
	for rows.Next() {
		var id int64
		var name string
		var stored []byte
		if err := rows.Scan(&id, &name, &stored); err != nil {
			return "", 0, err
		}
		if s.compare(h, stored) == 1 {
			match, matchID = name, id
		}
	}
	return match, matchID, rows.Err()
}
