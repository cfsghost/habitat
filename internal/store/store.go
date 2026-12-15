// Package store owns Habitat's persistent state: the data volume layout and
// the SQLite metadata database.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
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
	`CREATE TABLE shares (
		environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
		target         TEXT NOT NULL,
		host_path      TEXT NOT NULL,
		read_only      INTEGER NOT NULL,
		workspace      INTEGER NOT NULL DEFAULT 0,
		created_at     TEXT NOT NULL,
		PRIMARY KEY (environment_id, target)
	)`,
	`CREATE TABLE profiles (
		name       TEXT PRIMARY KEY,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE TABLE profile_files (
		profile TEXT NOT NULL REFERENCES profiles(name) ON DELETE CASCADE,
		path    TEXT NOT NULL,
		mode    INTEGER NOT NULL,
		content BLOB NOT NULL,
		PRIMARY KEY (profile, path)
	)`,
	`CREATE TABLE profile_vars (
		profile TEXT NOT NULL REFERENCES profiles(name) ON DELETE CASCADE,
		key     TEXT NOT NULL,
		value   TEXT NOT NULL,
		PRIMARY KEY (profile, key)
	)`,
	`CREATE TABLE environment_vars (
		environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
		key            TEXT NOT NULL,
		value          TEXT NOT NULL,
		PRIMARY KEY (environment_id, key)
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
	if err := s.migrate(ctx, filepath.Join(root, "metadata")); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// migrate brings the schema up to this build's. A database that already
// holds data is first copied, whole, to a file next to it named after the
// schema version it had, replacing an earlier copy of that version.
func (s *Store) migrate(ctx context.Context, dir string) error {
	var current int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if current > SchemaVersion {
		return fmt.Errorf("database has schema version %d, but this build supports up to %d: upgrade Habitat", current, SchemaVersion)
	}
	if current > 0 && current < SchemaVersion {
		copyTo := filepath.Join(dir, fmt.Sprintf("habitat.db.schema-%d", current))
		if err := os.Remove(copyTo); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("save a copy of the database before upgrading it: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", copyTo); err != nil {
			return fmt.Errorf("save a copy of the database before upgrading it: %w", err)
		}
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
