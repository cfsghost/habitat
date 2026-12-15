package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Profile is a set of files for an Environment's HOME and of environment
// variables, kept so that it can be copied into Environments (design 6.4).
type Profile struct {
	Name      string
	Files     []ProfileFile // ordered by path
	Vars      map[string]string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ProfileFile is one file of a Profile. Path is relative to HOME, with
// slashes.
type ProfileFile struct {
	Path    string
	Mode    uint32
	Content []byte
}

// ProfileInfo is what a list of Profiles says about each one.
type ProfileInfo struct {
	Name      string
	Files     int
	Size      int64
	Vars      int
	UpdatedAt time.Time
}

var (
	// ErrNoProfile means no Profile has that name.
	ErrNoProfile = errors.New("no such profile")
	// ErrProfileExists means a Profile with that name already exists.
	ErrProfileExists = errors.New("a profile with that name already exists")
)

// SaveProfile stores p whole, replacing the files and variables it had. With
// create it adds a new Profile and returns ErrProfileExists if the name is
// taken; without, the Profile must exist (ErrNoProfile).
func (s *Store) SaveProfile(ctx context.Context, p *Profile, create bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var created string
	err = tx.QueryRowContext(ctx, "SELECT created_at FROM profiles WHERE name = ?", p.Name).Scan(&created)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	switch {
	case create && exists:
		return ErrProfileExists
	case !create && !exists:
		return ErrNoProfile
	}
	now := time.Now().UTC()
	if create {
		if _, err := tx.ExecContext(ctx, "INSERT INTO profiles (name, created_at, updated_at) VALUES (?, ?, ?)",
			p.Name, now.Format(timeFormat), now.Format(timeFormat)); err != nil {
			return err
		}
		p.CreatedAt = now
	} else {
		if _, err := tx.ExecContext(ctx, "UPDATE profiles SET updated_at = ? WHERE name = ?", now.Format(timeFormat), p.Name); err != nil {
			return err
		}
		if p.CreatedAt, err = time.Parse(timeFormat, created); err != nil {
			return err
		}
	}
	p.UpdatedAt = now
	for _, q := range []string{"DELETE FROM profile_files WHERE profile = ?", "DELETE FROM profile_vars WHERE profile = ?"} {
		if _, err := tx.ExecContext(ctx, q, p.Name); err != nil {
			return err
		}
	}
	for _, f := range p.Files {
		if _, err := tx.ExecContext(ctx, "INSERT INTO profile_files (profile, path, mode, content) VALUES (?, ?, ?, ?)",
			p.Name, f.Path, f.Mode, f.Content); err != nil {
			return err
		}
	}
	for k, v := range p.Vars {
		if _, err := tx.ExecContext(ctx, "INSERT INTO profile_vars (profile, key, value) VALUES (?, ?, ?)", p.Name, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Profile returns one Profile with its files and variables.
func (s *Store) Profile(ctx context.Context, name string) (Profile, error) {
	p := Profile{Name: name, Vars: map[string]string{}}
	var created, updated string
	err := s.db.QueryRowContext(ctx, "SELECT created_at, updated_at FROM profiles WHERE name = ?", name).Scan(&created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNoProfile
	}
	if err != nil {
		return p, err
	}
	if p.CreatedAt, err = time.Parse(timeFormat, created); err != nil {
		return p, err
	}
	if p.UpdatedAt, err = time.Parse(timeFormat, updated); err != nil {
		return p, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT path, mode, content FROM profile_files WHERE profile = ? ORDER BY path", name)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var f ProfileFile
		if err := rows.Scan(&f.Path, &f.Mode, &f.Content); err != nil {
			return p, err
		}
		p.Files = append(p.Files, f)
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	vars, err := s.vars(ctx, "SELECT key, value FROM profile_vars WHERE profile = ?", name)
	p.Vars = vars
	return p, err
}

// Profiles lists every Profile, ordered by name.
func (s *Store) Profiles(ctx context.Context) ([]ProfileInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.name, p.updated_at,
		(SELECT COUNT(*) FROM profile_files f WHERE f.profile = p.name),
		(SELECT COALESCE(SUM(LENGTH(f.content)), 0) FROM profile_files f WHERE f.profile = p.name),
		(SELECT COUNT(*) FROM profile_vars v WHERE v.profile = p.name)
		FROM profiles p ORDER BY p.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProfileInfo
	for rows.Next() {
		var p ProfileInfo
		var updated string
		if err := rows.Scan(&p.Name, &updated, &p.Files, &p.Size, &p.Vars); err != nil {
			return nil, err
		}
		if p.UpdatedAt, err = time.Parse(timeFormat, updated); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteProfile removes a Profile and reports whether there was one.
func (s *Store) DeleteProfile(ctx context.Context, name string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Said outright, so that it does not rest on a setting of the connection.
	for _, q := range []string{"DELETE FROM profile_files WHERE profile = ?", "DELETE FROM profile_vars WHERE profile = ?"} {
		if _, err := tx.ExecContext(ctx, q, name); err != nil {
			return false, err
		}
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM profiles WHERE name = ?", name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

// EnvironmentVars returns the environment variables that the Environment's
// sessions and commands are started with.
func (s *Store) EnvironmentVars(ctx context.Context, environmentID string) (map[string]string, error) {
	return s.vars(ctx, "SELECT key, value FROM environment_vars WHERE environment_id = ?", environmentID)
}

// SaveEnvironmentVars replaces the Environment's variables with vars.
func (s *Store) SaveEnvironmentVars(ctx context.Context, environmentID string, vars map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM environments WHERE id = ?", environmentID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNoEnvironment
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM environment_vars WHERE environment_id = ?", environmentID); err != nil {
		return err
	}
	for k, v := range vars {
		if _, err := tx.ExecContext(ctx, "INSERT INTO environment_vars (environment_id, key, value) VALUES (?, ?, ?)", environmentID, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) vars(ctx context.Context, query, arg string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}
