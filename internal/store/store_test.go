package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenCreatesLayoutAndSchema(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	data, schema, err := s.Versions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if data != DataVersion || schema != SchemaVersion {
		t.Fatalf("versions = %d, %d; want %d, %d", data, schema, DataVersion, SchemaVersion)
	}
	s.Close()
	for _, d := range dirs {
		if fi, err := os.Stat(filepath.Join(root, d.path)); err != nil || !fi.IsDir() {
			t.Errorf("%s missing: %v", d.path, err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(root, "credentials")); fi.Mode().Perm() != 0o700 {
		t.Errorf("credentials mode = %v", fi.Mode().Perm())
	}
	// Opening again must keep the data and not re-run migrations.
	s, err = Open(ctx, root)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	s.Close()
}

func TestNewerDataVersionIsRefused(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, versionFile), []byte("999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), root); err == nil {
		t.Fatal("expected an error for a newer data version")
	}
}

func TestNewerSchemaVersionIsRefused(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(ctx, root); err == nil {
		t.Fatal("expected an error for a newer schema version")
	}
}
