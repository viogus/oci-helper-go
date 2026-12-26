// Package db provides a pure-Go SQLite data layer for oci-helper.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
	// secret state is shared by every WithContext copy (a pointer, not a value,
	// so copying the Store does not copy a mutex or lose a rotated key).
	secret *secretState
	// ctx is optional and set via WithContext. It lets a request/operation
	// cancel database work without changing every method signature.
	ctx context.Context
}

// secretState holds the at-rest AES key. A pointer keeps WithContext copies
// consistent and avoids copying a mutex.
type secretState struct {
	mu  sync.RWMutex
	key []byte
}

// WithContext returns a shallow copy of the store whose queries use ctx. The
// underlying *sql.DB is shared, so callers can keep using the original store
// for unrelated work; only the returned value carries the cancellation.
func (s *Store) WithContext(ctx context.Context) *Store {
	if ctx == nil {
		ctx = context.Background()
	}
	cp := *s
	cp.ctx = ctx
	return &cp
}

func (s *Store) qctx() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// CloneWithSecretKey returns a shallow copy of the store carrying an isolated
// secretState initialized with key (or disabled if len(key) != 32). Used by
// backup restore so rows encrypted inside a transaction use the target key
// without mutating the live store before Commit succeeds.
func (s *Store) CloneWithSecretKey(key []byte) *Store {
	cp := *s
	st := &secretState{}
	if len(key) == 32 {
		st.key = append([]byte(nil), key...)
	}
	cp.secret = st
	return &cp
}

func New(path string) (*Store, error) {
	// Apply pragmas on every pooled connection, not just the one that ran the
	// migrations. WAL allows concurrent readers while SQLite still serializes
	// writers; _txlock=immediate avoids a deferred read→write lock upgrade
	// returning SQLITE_BUSY.
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	dsn := path + sep + "_journal=WAL&_busy_timeout=5000&_foreign_keys=on&_synchronous=NORMAL&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// :memory: databases are per-connection, so pooling would give each query
	// a different schema. File-backed DBs can safely use a small read pool.
	if path == ":memory:" {
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)
	}

	s := &Store{db: db, secret: &secretState{}}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	return s.runMigrations()
}

func (s *Store) DB() *sql.DB { return s.db }
