// Package store owns Habitat's persistent state: the data volume layout and
// the SQLite metadata database.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// migrations are applied in order. The index plus one is the schema version.
// Never edit an entry that has been released; append a new one.
var migrations = []string{
	`CREATE TABLE settings (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE environments (
		id            TEXT PRIMARY KEY,
		name          TEXT NOT NULL UNIQUE,
		desired_state TEXT NOT NULL,
		phase         TEXT NOT NULL,
		container_id  TEXT NOT NULL DEFAULT '',
		last_error    TEXT NOT NULL DEFAULT '',
		created_at    TEXT NOT NULL,
		updated_at    TEXT NOT NULL
	)`,
}

// SchemaVersion is the schema version this build expects.
var SchemaVersion = len(migrations)

// Store is the open metadata database.
type Store struct {
	db          *sql.DB
	dataVersion int
}

// Open prepares the data volume at root and opens the metadata database,
// applying any pending migrations.
func Open(ctx context.Context, root string) (*Store, error) {
	dv, err := InitLayout(root)
	if err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.Join(root, "metadata", "habitat.db") +
		"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dataVersion: dv}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate(ctx context.Context) error {
	var current int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if current > SchemaVersion {
		return fmt.Errorf("database has schema version %d, but this build supports up to %d: upgrade Habitat", current, SchemaVersion)
	}
	for v := current; v < SchemaVersion; v++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", v+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
	}
	return nil
}

// Versions returns the data layout version and the schema version on disk.
func (s *Store) Versions(ctx context.Context) (data, schema int, err error) {
	err = s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema)
	return s.dataVersion, schema, err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }
