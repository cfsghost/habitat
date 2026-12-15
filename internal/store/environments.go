package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Environment is the local status of one Environment (design 7.2). The
// content of the Environment is in its manifest, not here.
type Environment struct {
	ID           string
	Name         string
	DesiredState string
	Phase        string
	ContainerID  string
	LastError    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

var (
	// ErrNoEnvironment means no Environment matched.
	ErrNoEnvironment = errors.New("no such environment")
	// ErrNameTaken means an Environment with that name already exists.
	ErrNameTaken = errors.New("environment name already in use")
)

const envColumns = "id, name, desired_state, phase, container_id, last_error, created_at, updated_at"

const timeFormat = time.RFC3339Nano

type scanner interface{ Scan(dest ...any) error }

func scanEnvironment(row scanner) (Environment, error) {
	var e Environment
	var created, updated string
	err := row.Scan(&e.ID, &e.Name, &e.DesiredState, &e.Phase, &e.ContainerID, &e.LastError, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNoEnvironment
	}
	if err != nil {
		return e, err
	}
	if e.CreatedAt, err = time.Parse(timeFormat, created); err != nil {
		return e, err
	}
	e.UpdatedAt, err = time.Parse(timeFormat, updated)
	return e, err
}

// InsertEnvironment adds an Environment, setting both timestamps to now.
// It returns ErrNameTaken if the name is in use.
func (s *Store) InsertEnvironment(ctx context.Context, e *Environment) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM environments WHERE name = ?", e.Name).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrNameTaken
	}
	now := time.Now().UTC()
	e.CreatedAt, e.UpdatedAt = now, now
	_, err = tx.ExecContext(ctx, "INSERT INTO environments ("+envColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		e.ID, e.Name, e.DesiredState, e.Phase, e.ContainerID, e.LastError,
		now.Format(timeFormat), now.Format(timeFormat))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Environment returns the Environment with the given ID.
func (s *Store) Environment(ctx context.Context, id string) (Environment, error) {
	return scanEnvironment(s.db.QueryRowContext(ctx, "SELECT "+envColumns+" FROM environments WHERE id = ?", id))
}

// EnvironmentByName returns the Environment with the given name.
func (s *Store) EnvironmentByName(ctx context.Context, name string) (Environment, error) {
	return scanEnvironment(s.db.QueryRowContext(ctx, "SELECT "+envColumns+" FROM environments WHERE name = ?", name))
}

// Environments returns every Environment, ordered by name.
func (s *Store) Environments(ctx context.Context) ([]Environment, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+envColumns+" FROM environments ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Environment
	for rows.Next() {
		e, err := scanEnvironment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// UpdateEnvironment saves the mutable fields of e and sets its update time.
func (s *Store) UpdateEnvironment(ctx context.Context, e *Environment) error {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx,
		"UPDATE environments SET desired_state = ?, phase = ?, container_id = ?, last_error = ?, updated_at = ? WHERE id = ?",
		e.DesiredState, e.Phase, e.ContainerID, e.LastError, now.Format(timeFormat), e.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNoEnvironment
	}
	e.UpdatedAt = now
	return nil
}

// DeleteEnvironment removes the Environment's record, its shares and its
// variables.
func (s *Store) DeleteEnvironment(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Said outright, so that it does not rest on a setting of the connection.
	if _, err := tx.ExecContext(ctx, "DELETE FROM shares WHERE environment_id = ?", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM environment_vars WHERE environment_id = ?", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM environments WHERE id = ?", id); err != nil {
		return err
	}
	return tx.Commit()
}
