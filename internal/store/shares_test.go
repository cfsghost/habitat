package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestShares(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, id := range []string{"a", "b"} {
		if err := s.InsertEnvironment(ctx, &Environment{ID: id, Name: "env-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	add := func(env, target string, ro bool) error {
		return s.InsertShare(ctx, &Share{EnvironmentID: env, HostPath: "/host" + target, Target: target, ReadOnly: ro})
	}
	if add("a", "/z", true) != nil || add("a", "/m", false) != nil || add("b", "/z", true) != nil {
		t.Fatal("insert failed")
	}
	if err := add("a", "/z", false); !errors.Is(err, ErrShareExists) {
		t.Errorf("a second share at the same path: %v", err)
	}
	got, err := s.Shares(ctx, "a")
	if err != nil || len(got) != 2 || got[0].Target != "/m" || got[0].ReadOnly || got[1].Target != "/z" || !got[1].ReadOnly || got[1].HostPath != "/host/z" {
		t.Fatalf("%+v, %v", got, err)
	}
	if ok, err := s.DeleteShare(ctx, "a", "/m"); !ok || err != nil {
		t.Errorf("delete: %v, %v", ok, err)
	}
	if ok, _ := s.DeleteShare(ctx, "a", "/m"); ok {
		t.Error("deleted what was not there")
	}
	// An Environment's shares go with it, and only its own.
	if err := s.DeleteEnvironment(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Shares(ctx, "a"); len(got) != 0 {
		t.Errorf("shares of a deleted environment: %+v", got)
	}
	if got, _ := s.Shares(ctx, "b"); len(got) != 1 {
		t.Errorf("another environment's shares: %+v", got)
	}
}

// A database from before shares is upgraded in place, and a copy of it as
// it was is kept next to it.
func TestUpgradeKeepsACopy(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertEnvironment(ctx, &Environment{ID: "a", Name: "web"}); err != nil {
		t.Fatal(err)
	}
	// Back to what schema version 2 was.
	for _, table := range []string{"shares", "profile_files", "profile_vars", "profiles", "environment_vars"} {
		if _, err := s.db.ExecContext(ctx, "DROP TABLE "+table); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 2"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	saved := filepath.Join(root, "metadata", "habitat.db.schema-2")
	os.WriteFile(saved, []byte("an older copy"), 0o644)

	s, err = Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, schema, _ := s.Versions(ctx); schema != SchemaVersion {
		t.Errorf("schema %d after the upgrade", schema)
	}
	if e, err := s.EnvironmentByName(ctx, "web"); err != nil || e.ID != "a" {
		t.Errorf("the environment after the upgrade: %+v, %v", e, err)
	}
	if err := s.InsertShare(ctx, &Share{EnvironmentID: "a", HostPath: "/h", Target: "/t"}); err != nil {
		t.Errorf("shares after the upgrade: %v", err)
	}
	// The copy opens as a database of its own and has the old content.
	old, err := Open(ctx, copyAsRoot(t, saved))
	if err == nil {
		defer old.Close()
		_, err = old.EnvironmentByName(ctx, "web")
	}
	if err != nil {
		t.Errorf("the saved copy: %v", err)
	}
}

// copyAsRoot puts a database file where Open looks for one.
func copyAsRoot(t *testing.T, db string) string {
	t.Helper()
	root := t.TempDir()
	data, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(root, "metadata"), 0o755)
	if err := os.WriteFile(filepath.Join(root, "metadata", "habitat.db"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}
