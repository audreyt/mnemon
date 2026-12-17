// Package shadow compares a second ranker with the actual candidate order.
// It never writes to the memory store and never returns a replacement ranking.
package shadow

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/memory/store"
)

// Journal is local to one named store. Only IDs, bounded features and decisions
// are retained. No prompts, insight text or embedding coordinates are logged.
type Journal struct {
	db   *sql.DB
	root string
	name string
}

// Available is the cheap off path shared with the OmO extension. The database
// switch is checked again inside the transaction before any observation.
func Available(base, name string) bool {
	if !store.ValidStoreName(name) {
		return false
	}
	root := filepath.Join(base, "shadow")
	_, err := os.Stat(filepath.Join(root, "enabled"))
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(root, name+".sqlite3"))
	return err == nil
}

// Open opens a private local journal. Only enable may create a database.
func Open(base, name string, create bool) (*Journal, error) {
	if !store.ValidStoreName(name) {
		return nil, fmt.Errorf("invalid store name")
	}
	root, err := filepath.Abs(filepath.Join(base, "shadow"))
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, name+".sqlite3")
	if create {
		if err = os.MkdirAll(root, 0700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err == nil {
			if err = f.Close(); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	if _, err = os.Stat(path); err != nil {
		return nil, err
	}
	uri := filepath.ToSlash(path)
	if !strings.HasPrefix(uri, "/") {
		uri = "/" + uri
	}
	dsn := url.URL{Scheme: "file", Path: uri, RawQuery: "mode=rw&_txlock=immediate&_pragma=foreign_keys(1)&_pragma=busy_timeout(100)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &Journal{db: db, root: root, name: name}, nil
}

// Close releases the journal connection.
func (j *Journal) Close() error { return j.db.Close() }

const schema = `
CREATE TABLE IF NOT EXISTS policy (
    id INTEGER PRIMARY KEY CHECK(id=1), enabled INTEGER NOT NULL,
    seed BLOB NOT NULL, head BLOB NOT NULL, generation INTEGER NOT NULL DEFAULT 0,
    pending INTEGER NOT NULL DEFAULT 0, trained INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS events (
    id INTEGER PRIMARY KEY AUTOINCREMENT, source TEXT NOT NULL,
    recorded INTEGER NOT NULL DEFAULT (unixepoch()), generation INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS candidates (
    event INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
    memory TEXT NOT NULL, original INTEGER NOT NULL, proposal INTEGER NOT NULL,
    margin REAL NOT NULL, features BLOB NOT NULL,
    outcome TEXT NOT NULL DEFAULT 'unknown' CHECK(outcome IN ('used','skipped','unknown')),
    PRIMARY KEY(event,memory)
);`

// decodeSeed rejects short or oversized matrices: decoding directly into
// fixed Go arrays would silently pad or discard weights.
func decodeSeed(raw []byte) (Head, error) {
	var wire struct {
		Left  [][]float64 `json:"left"`
		Right [][]float64 `json:"right"`
	}
	var h Head
	if err := json.Unmarshal(raw, &wire); err != nil {
		return h, fmt.Errorf("decode seed: %w", err)
	}
	if len(wire.Left) != len(h.Left) || len(wire.Right) != len(h.Right) {
		return h, fmt.Errorf("expected two rank-16 matrices")
	}
	for i := range h.Left {
		if len(wire.Left[i]) != len(h.Left[i]) || len(wire.Right[i]) != len(h.Right[i]) {
			return h, fmt.Errorf("expected 8 features and two options")
		}
		copy(h.Left[i][:], wire.Left[i])
		copy(h.Right[i][:], wire.Right[i])
	}
	return h, h.validate()
}

// Enable imports the two matrices of a Venn binary head once. Resuming does
// not reset labels, overwrite learned weights or relabel past predictions.
func (j *Journal) Enable(seed []byte) error {
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(schema); err != nil {
		return err
	}
	var exists bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM policy)").Scan(&exists); err != nil {
		return err
	}
	if exists {
		if len(seed) > 0 {
			return fmt.Errorf("journal already initialized; resume without --seed")
		}
		if _, err = tx.Exec("UPDATE policy SET enabled=1"); err != nil {
			return err
		}
	} else {
		if len(seed) == 0 {
			return fmt.Errorf("initial enable requires --seed")
		}
		h, err := decodeSeed(seed)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(h)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO policy(id,enabled,seed,head) VALUES(1,1,?,?)", encoded, encoded); err != nil {
			return err
		}
	}
	if err = os.WriteFile(filepath.Join(j.root, "enabled"), nil, 0600); err != nil {
		return err
	}
	return tx.Commit()
}

// Disable leaves the observations available for review. The marker is just
// a fast path: never turn off another named store when disabling this one.
func (j *Journal) Disable() error {
	if _, err := j.db.Exec("UPDATE policy SET enabled=0"); err != nil {
		return err
	}
	files, err := os.ReadDir(j.root)
	if err != nil {
		return err
	}
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".sqlite3") && f.Name() != j.name+".sqlite3" {
			return nil
		}
	}
	if err = os.Remove(filepath.Join(j.root, "enabled")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
