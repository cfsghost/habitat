package main

import (
	"strings"
	"testing"

	"github.com/cfsghost/habitat/internal/api"
)

// What `session stop` says is what the helper answered. A helper from before
// the answer said it ends a running session and keeps it listed: the message
// then claims neither a stop nor a removal, and says how to clear the record.
func TestStopMessage(t *testing.T) {
	// It was stopped by its name. The name may mean another session by now,
	// so what the message says to run names the ID.
	ended := api.Session{ID: "1", Name: "bg", State: "ended", ExitCode: 129, Signal: "hangup"}

	s := ended
	s.Outcome = "stopped"
	if got := stopMessage("web", s); got != "Stopped session 1 in web." {
		t.Errorf("%q", got)
	}
	s.Outcome = "removed"
	if got := stopMessage("web", s); got != "Removed session 1 from the list of web (it had been stopped)." {
		t.Errorf("%q", got)
	}

	for _, outcome := range []string{"", "something else"} {
		s.Outcome = outcome
		got := stopMessage("web", s)
		for _, claim := range []string{"Stopped session", "Removed session"} {
			if strings.Contains(got, claim) {
				t.Errorf("outcome %q: says %q without knowing it: %q", outcome, claim, got)
			}
		}
		if strings.Contains(got, "bg") {
			t.Errorf("outcome %q: names the session by a name that can be used again: %q", outcome, got)
		}
		for _, want := range []string{"is not running", "may keep the session listed", "habitat session list --all web", "as ended", "habitat session stop web 1", "habitat env stop web"} {
			if !strings.Contains(got, want) {
				t.Errorf("outcome %q: %q is missing from %q", outcome, want, got)
			}
		}
	}
}
