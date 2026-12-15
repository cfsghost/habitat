package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type profileEnvs struct {
	Environments
	got []string
}

func (f *profileEnvs) ProfileApply(_ context.Context, name string, req ApplyProfile) (ApplyResult, error) {
	f.got = append(f.got, "apply "+name+" "+req.Profile+fmt.Sprint(req.Force))
	if req.Profile == "busy" {
		return ApplyResult{}, fmt.Errorf("%w: differs", ErrConflict)
	}
	return ApplyResult{Written: []string{".gitconfig"}}, nil
}

func (f *profileEnvs) Vars(_ context.Context, name string) (Vars, error) {
	f.got = append(f.got, "vars "+name)
	return Vars{Names: []string{"A"}}, nil
}

func (f *profileEnvs) VarsChange(_ context.Context, name string, req ChangeVars) (Vars, error) {
	f.got = append(f.got, "set "+name+" "+req.Set["A"])
	return Vars{Names: []string{"A"}}, nil
}

func (f *profileEnvs) ProfileChange(_ context.Context, name string, req ProfileChange) (Profile, error) {
	f.got = append(f.got, fmt.Sprintf("change %s %d", name, len(req.Files[0].Content)))
	return Profile{Name: name}, nil
}

// The routes of profiles and variables are taken before the one of
// Environment actions, which would match them too.
func TestProfileRoutes(t *testing.T) {
	f := &profileEnvs{}
	srv := httptest.NewServer((&Server{Environments: f, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler())
	defer srv.Close()
	call := func(method, path, body string) int {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if c := call("POST", "/v1/environments/web/profiles", `{"profile":"github","force":true}`); c != 200 {
		t.Errorf("apply: %d", c)
	}
	if c := call("POST", "/v1/environments/web/profiles", `{"profile":"busy"}`); c != http.StatusConflict {
		t.Errorf("conflict: %d", c)
	}
	if c := call("GET", "/v1/environments/web/vars", ""); c != 200 {
		t.Errorf("vars: %d", c)
	}
	if c := call("POST", "/v1/environments/web/vars", `{"set":{"A":"1"}}`); c != 200 {
		t.Errorf("set: %d", c)
	}
	// A profile larger than the usual limit of a request body is accepted.
	big, _ := json.Marshal(ProfileChange{Files: []ProfileFile{{Path: "x", Content: make([]byte, 3<<20)}}})
	if c := call("POST", "/v1/profiles/dev", string(big)); c != 200 {
		t.Errorf("large profile: %d", c)
	}
	want := []string{"apply web githubtrue", "apply web busyfalse", "vars web", "set web 1", fmt.Sprintf("change dev %d", 3<<20)}
	if fmt.Sprint(f.got) != fmt.Sprint(want) {
		t.Errorf("calls = %q", f.got)
	}
}
