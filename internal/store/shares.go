package store

import (
	"context"
	"errors"
	"time"
)

// Share is a folder of the host that the user opened to one Environment
// (design 8.1). A host path means something on this host only, which is why
// shares are kept here and not in the manifest.
type Share struct {
	EnvironmentID string
	// HostPath is the folder as the Docker host names it.
	HostPath string
	// Target is where it is mounted in the Environment's container.
	Target   string
	ReadOnly bool
	// Workspace marks the share that takes the place of the Environment's
	// own workspace directory.
	Workspace bool
	CreatedAt time.Time
}

// ErrShareExists means the Environment already has a share at that target.
var ErrShareExists = errors.New("a share with that path already exists")

// InsertShare records a share. It returns ErrShareExists if the Environment
// has one at the same target.
func (s *Store) InsertShare(ctx context.Context, sh *Share) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM shares WHERE environment_id = ? AND target = ?", sh.EnvironmentID, sh.Target).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrShareExists
	}
	sh.CreatedAt = time.Now().UTC()
	if _, err := tx.ExecContext(ctx, "INSERT INTO shares (environment_id, target, host_path, read_only, workspace, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		sh.EnvironmentID, sh.Target, sh.HostPath, sh.ReadOnly, sh.Workspace, sh.CreatedAt.Format(timeFormat)); err != nil {
		return err
	}
	return tx.Commit()
}

// Shares returns the shares of one Environment, ordered by target.
func (s *Store) Shares(ctx context.Context, environmentID string) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT environment_id, target, host_path, read_only, workspace, created_at FROM shares WHERE environment_id = ? ORDER BY target", environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Share
	for rows.Next() {
		var sh Share
		var created string
		if err := rows.Scan(&sh.EnvironmentID, &sh.Target, &sh.HostPath, &sh.ReadOnly, &sh.Workspace, &created); err != nil {
			return nil, err
		}
		if sh.CreatedAt, err = time.Parse(timeFormat, created); err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// DeleteShare removes the share at target and reports whether there was one.
func (s *Store) DeleteShare(ctx context.Context, environmentID, target string) (bool, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM shares WHERE environment_id = ? AND target = ?", environmentID, target)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
