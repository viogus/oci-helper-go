// Package db provides a pure-Go SQLite data layer for oci-helper.
package db

import (
	"database/sql"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
	// secretKey, when 32 bytes, encrypts sensitive columns at rest
	// (create_tasks.root_password). Nil/empty disables at-rest encryption.
	secretKey []byte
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

	s := &Store{db: db}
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
