package store

import (
	"context"
	"errors"
	"testing"
)

func TestProfiles(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := &Profile{
		Name:  "github",
		Files: []ProfileFile{{Path: ".gitconfig", Mode: 0o644, Content: []byte("[user]\n")}, {Path: ".ssh/id_ed25519", Mode: 0o600, Content: []byte("key")}},
		Vars:  map[string]string{"GITHUB_TOKEN": "t"},
	}
	if err := s.SaveProfile(ctx, p, false); !errors.Is(err, ErrNoProfile) {
		t.Errorf("update of a missing profile: %v", err)
	}
	if err := s.SaveProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveProfile(ctx, p, true); !errors.Is(err, ErrProfileExists) {
		t.Errorf("second create: %v", err)
	}
	got, err := s.Profile(ctx, "github")
	if err != nil || len(got.Files) != 2 || got.Files[1].Path != ".ssh/id_ed25519" || got.Files[1].Mode != 0o600 ||
		string(got.Files[1].Content) != "key" || got.Vars["GITHUB_TOKEN"] != "t" || got.CreatedAt.IsZero() {
		t.Fatalf("%+v, %v", got, err)
	}
	// A save replaces the files and variables.
	got.Files = got.Files[:1]
	got.Vars = map[string]string{"A": "1", "B": "2"}
	if err := s.SaveProfile(ctx, &got, false); err != nil {
		t.Fatal(err)
	}
	list, err := s.Profiles(ctx)
	if err != nil || len(list) != 1 || list[0].Files != 1 || list[0].Size != 7 || list[0].Vars != 2 {
		t.Fatalf("%+v, %v", list, err)
	}
	if _, err := s.Profile(ctx, "nope"); !errors.Is(err, ErrNoProfile) {
		t.Errorf("missing profile: %v", err)
	}
	if ok, err := s.DeleteProfile(ctx, "github"); !ok || err != nil {
		t.Fatalf("delete: %v, %v", ok, err)
	}
	if ok, _ := s.DeleteProfile(ctx, "github"); ok {
		t.Error("deleted what was not there")
	}
	var n int
	s.db.QueryRow("SELECT (SELECT COUNT(*) FROM profile_files) + (SELECT COUNT(*) FROM profile_vars)").Scan(&n)
	if n != 0 {
		t.Errorf("%d rows left behind", n)
	}
}

func TestEnvironmentVars(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SaveEnvironmentVars(ctx, "a", map[string]string{"X": "1"}); !errors.Is(err, ErrNoEnvironment) {
		t.Errorf("vars of a missing environment: %v", err)
	}
	if err := s.InsertEnvironment(ctx, &Environment{ID: "a", Name: "web"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveEnvironmentVars(ctx, "a", map[string]string{"X": "1", "Y": "2"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveEnvironmentVars(ctx, "a", map[string]string{"Y": "3"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.EnvironmentVars(ctx, "a")
	if err != nil || len(got) != 1 || got["Y"] != "3" {
		t.Fatalf("%v, %v", got, err)
	}
	if err := s.DeleteEnvironment(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	var n int
	s.db.QueryRow("SELECT COUNT(*) FROM environment_vars").Scan(&n)
	if n != 0 {
		t.Errorf("%d variables left behind", n)
	}
}
