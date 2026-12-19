// Package state is the one store of a gateway (docs/design.md, section 11): one SQLite database in WAL mode, in the
// state folder. Every fact that must survive a restart is a document of a collection or a row of the outbox. A change
// that touches more than one fact is one transaction, so a failed save changes nothing (developer guide, section 14).
package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	_ "modernc.org/sqlite" // The pure Go driver, so that the binary needs no C library.
)

// schema makes the tables. A collection is a set of JSON documents by key. The outbox holds the commands for the
// relay, written in the same transaction as the change that causes them.
const schema = `
CREATE TABLE IF NOT EXISTS docs (
	coll TEXT NOT NULL,
	key  TEXT NOT NULL,
	body BLOB NOT NULL,
	PRIMARY KEY (coll, key)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS outbox (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	type    TEXT NOT NULL,
	project TEXT NOT NULL,
	branch  TEXT NOT NULL DEFAULT ''
);`

// Store is the database. Its methods are safe for concurrent use. One transaction writes at a time.
type Store struct {
	db *sql.DB

	mu   sync.Mutex
	made bool
	// changed closes at each commit that wrote, for readers that wait for a change.
	changed chan struct{}
}

// Open opens or makes the database at path. A new database has mode 0600, and SQLite gives its journal files the
// same mode: the store holds the hashes of keys.
func Open(path string) (*Store, error) {
	if err := create(path); err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)" +
		"&_pragma=synchronous(FULL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	// One connection: SQLite has one writer, and a second connection would only wait on the file lock.
	db.SetMaxOpenConns(1)
	return &Store{db: db, changed: make(chan struct{})}, nil
}

// create makes the file of a new database with mode 0600. An existing one keeps its mode.
func create(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(filepath.Base(path), os.O_RDONLY|os.O_CREATE, 0o600)
	// Close of a nil file gives os.ErrInvalid, so a failed open still fails.
	return errors.Join(err, f.Close())
}

// ready makes the tables at the first transaction, so that Open needs no context.
func (s *Store) ready(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.made {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	s.made = true
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Tx is one transaction. It is valid only in the function that Update or View gives it to.
type Tx struct {
	tx       *sql.Tx
	readOnly bool
	// query, row and write run a statement with the context of the transaction.
	query func(q string, args ...any) (*sql.Rows, error)
	row   func(q string, args ...any) *sql.Row
	write func(q string, args ...any) (sql.Result, error)
	// wrote is true when the transaction changed a row, so that a commit wakes the readers.
	wrote bool
}

// Update runs f in a write transaction. When f returns an error, nothing that f wrote stays.
func (s *Store) Update(ctx context.Context, f func(*Tx) error) error {
	return s.run(ctx, f, false)
}

// View runs f in a read transaction.
func (s *Store) View(ctx context.Context, f func(*Tx) error) error {
	return s.run(ctx, f, true)
}

func (s *Store) run(ctx context.Context, f func(*Tx) error, readOnly bool) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("state: %w", err)
	}
	tx := &Tx{
		tx: sqlTx, readOnly: readOnly,
		query: func(q string, args ...any) (*sql.Rows, error) { return sqlTx.QueryContext(ctx, q, args...) },
		row:   func(q string, args ...any) *sql.Row { return sqlTx.QueryRowContext(ctx, q, args...) },
		write: func(q string, args ...any) (sql.Result, error) { return sqlTx.ExecContext(ctx, q, args...) },
	}
	if err := f(tx); err != nil {
		return errors.Join(err, ignoreDone(sqlTx.Rollback()))
	}
	if err := sqlTx.Commit(); err != nil {
		return fmt.Errorf("state: %w", err)
	}
	if tx.wrote {
		s.mu.Lock()
		close(s.changed)
		s.changed = make(chan struct{})
		s.mu.Unlock()
	}
	return nil
}

func ignoreDone(err error) error {
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return err
}

// Changed gives a channel that closes at the next commit that writes.
func (s *Store) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// errReadOnly refuses a write in View.
var errReadOnly = errors.New("state: a write in a read transaction")

func (tx *Tx) exec(query string, args ...any) (sql.Result, error) {
	if tx.readOnly {
		return nil, errReadOnly
	}
	res, err := tx.write(query, args...)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		tx.wrote = true
	}
	return res, nil
}

// Coll is a collection of documents of type T, by key. The name is the collection's name in the database. Each
// package that owns a collection declares it once, as a package variable. The name of a collection of a project's
// state starts with ProjectScope, and its keys are the project's name or start with the name and a slash. DropProject
// then removes the documents of a project from all of them.
type Coll[T any] string

// ProjectScope starts the name of each collection that holds the state of projects.
const ProjectScope = "project/"

// DropProject removes the documents and the commands of a project, in every collection of ProjectScope.
func (tx *Tx) DropProject(project string) error {
	_, err := tx.exec("DELETE FROM docs WHERE substr(coll, 1, ?) = ? AND (key = ? OR substr(key, 1, ?) = ?)",
		len(ProjectScope), ProjectScope, project, len(project)+1, project+"/")
	if err == nil {
		_, err = tx.exec("DELETE FROM outbox WHERE project = ?", project)
	}
	return err
}

// Get reads the document of key. It reports false when there is none.
func (c Coll[T]) Get(tx *Tx, key string) (T, bool, error) {
	var v T
	var body []byte
	err := tx.row("SELECT body FROM docs WHERE coll = ? AND key = ?",
		string(c), key).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return v, false, nil
	}
	if err == nil {
		err = json.Unmarshal(body, &v)
	}
	if err != nil {
		return v, false, fmt.Errorf("state %s/%s: %w", c, key, err)
	}
	return v, true, nil
}

// Put writes the document of key.
func (c Coll[T]) Put(tx *Tx, key string, v T) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("state %s/%s: %w", c, key, err)
	}
	_, err = tx.exec("INSERT INTO docs (coll, key, body) VALUES (?, ?, ?) "+
		"ON CONFLICT (coll, key) DO UPDATE SET body = excluded.body", string(c), key, body)
	return err
}

// Delete removes the document of key. A key with no document is not an error.
func (c Coll[T]) Delete(tx *Tx, key string) error {
	_, err := tx.exec("DELETE FROM docs WHERE coll = ? AND key = ?", string(c), key)
	return err
}

// DeletePrefix removes every document whose key starts with prefix.
func (c Coll[T]) DeletePrefix(tx *Tx, prefix string) error {
	_, err := tx.exec("DELETE FROM docs WHERE coll = ? AND substr(key, 1, ?) = ?", string(c), len(prefix), prefix)
	return err
}

// Each calls f for each document whose key starts with prefix, in the order of the keys. An error of f stops it.
func (c Coll[T]) Each(tx *Tx, prefix string, f func(key string, v T) error) error {
	rows, err := tx.query("SELECT key, body FROM docs WHERE coll = ? AND substr(key, 1, ?) = ? ORDER BY key", string(c), len(prefix), prefix)
	if err != nil {
		return fmt.Errorf("state %s: %w", c, err)
	}
	type doc struct {
		key  string
		body []byte
	}
	var docs []doc
	for rows.Next() {
		var d doc
		if err := rows.Scan(&d.key, &d.body); err != nil {
			_ = rows.Close()
			return fmt.Errorf("state %s: %w", c, err)
		}
		docs = append(docs, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("state %s: %w", c, err)
	}
	// f may use the transaction, so the rows are closed before the first call.
	for _, d := range docs {
		var v T
		if err := json.Unmarshal(d.body, &v); err != nil {
			return fmt.Errorf("state %s/%s: %w", c, d.key, err)
		}
		if err := f(d.key, v); err != nil {
			return err
		}
	}
	return nil
}

// All gives the documents whose key starts with prefix, by key.
func (c Coll[T]) All(tx *Tx, prefix string) (map[string]T, error) {
	out := map[string]T{}
	err := c.Each(tx, prefix, func(k string, v T) error { out[k] = v; return nil })
	return out, err
}

// Change reads the document of key, lets change edit it, and writes it when change reports true, in one
// transaction. found is false when there was no document: v is then the zero value. It gives the document as it is
// after the transaction.
func (c Coll[T]) Change(ctx context.Context, s *Store, key string, change func(v *T, found bool) (bool, error)) (T, error) {
	var out T
	err := s.Update(ctx, func(tx *Tx) error {
		v, found, err := c.Get(tx, key)
		if err != nil {
			return err
		}
		write, err := change(&v, found)
		if err != nil {
			return err
		}
		out = v
		if !write {
			return nil
		}
		return c.Put(tx, key, v)
	})
	return out, err
}

// Read gives the document of key in a read transaction of its own.
func (c Coll[T]) Read(ctx context.Context, s *Store, key string) (T, bool, error) {
	var v T
	var found bool
	err := s.View(ctx, func(tx *Tx) error {
		var err error
		v, found, err = c.Get(tx, key)
		return err
	})
	return v, found, err
}

// ReadAll gives the documents whose key starts with prefix, in a read transaction of its own.
func (c Coll[T]) ReadAll(ctx context.Context, s *Store, prefix string) (map[string]T, error) {
	var out map[string]T
	err := s.View(ctx, func(tx *Tx) error {
		var err error
		out, err = c.All(tx, prefix)
		return err
	})
	return out, err
}

// Key joins parts into one key with a slash. No part may hold a slash, so that a prefix of whole parts selects
// exactly their documents.
func Key(parts ...string) string { return strings.Join(parts, "/") }
