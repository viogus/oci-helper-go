package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// TestFileDBPragmasAndPool verifies the DSN pragmas are applied and that the
// read pool works for a file-backed DB (WAL, foreign keys, busy timeout).
func TestFileDBPragmasAndPool(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	var journal string
	if err := store.DB().QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if journal != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journal)
	}
	var fk int
	if err := store.DB().QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys = %d, want 1", fk)
	}

	// Concurrent reads and writes must not deadlock or fail with SQLITE_BUSY.
	const n = 32
	var wg sync.WaitGroup
	errs := make(chan error, n*2)
	for i := 0; i < n; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("k%d", i)
			if err := store.SetConfig(key, "v"); err != nil {
				errs <- fmt.Errorf("set %s: %w", key, err)
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			if _, err := store.GetConfig(fmt.Sprintf("k%d", i)); err != nil {
				errs <- fmt.Errorf("get %d: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestWithContextCancelsQuery(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.WithContext(ctx).GetConfig("anything"); err == nil {
		t.Fatal("canceled context did not abort the query")
	}
}
