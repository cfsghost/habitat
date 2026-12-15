package environment

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cfsghost/habitat/internal/api"
	"github.com/cfsghost/habitat/internal/helper"
)

// only returns the sessions of the one container the fixture has a helper
// for, to be changed in place.
func (fx *fixture) only(t *testing.T) []helper.Session {
	t.Helper()
	if len(fx.hp.sessions) != 1 {
		t.Fatalf("sessions of %d environments", len(fx.hp.sessions))
	}
	for _, list := range fx.hp.sessions {
		return list
	}
	return nil
}

func (fx *fixture) versions(t *testing.T) string {
	t.Helper()
	list, err := fx.m.AgentVersions(ctx, AgentClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, v := range list {
		out = append(out, v.Version)
	}
	return strings.Join(out, " ")
}

// A session is moved to the version it should run when it is quiet and
// nobody is at it, into the conversation it is in, and versions that
// nothing uses any more are removed.
func TestUpgrade(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: plain")
	fx.install(t, "2.1.100")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.100"); err != nil {
		t.Fatal(err)
	}
	const first = "11111111-2222-4333-8444-555555555555"
	const second = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	newConversationID = func() (string, error) { return first, nil }
	if _, err := fx.m.VarsChange(ctx, "plain", api.ChangeVars{Set: map[string]string{"GITHUB_TOKEN": "t"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.SessionStart(ctx, "plain", api.SessionRequest{Agent: AgentClaudeCode, Name: "cc", Term: "xterm-kitty"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	said := func(state string, d time.Duration) *helper.Activity {
		return &helper.Activity{State: state, At: ago(d)}
	}
	// Everything runs the default: nothing to do.
	fx.only(t)[0].Activity = said("idle", time.Hour)
	if left := fx.m.upgradeOnce(ctx, now); left != 0 || fx.hp.removals != 0 {
		t.Fatalf("left %d, removals %d", left, fx.hp.removals)
	}
	fx.install(t, "2.1.200")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fx.m.upgrade:
	default:
		t.Fatal("a new default does not make Upgrade look")
	}
	// Not while it works, has only just stopped, says nothing that can be
	// used, or has someone at it.
	zero, two := 0, 2
	for _, tc := range []struct {
		a        *helper.Activity
		attached int
		late     *int
		output   string
		draft    bool
	}{
		{a: nil},
		{a: said("busy", time.Hour)},
		{a: said("idle", 30*time.Second)},
		{a: said("finished", 2*time.Minute)},
		{a: said("idle", -time.Hour)},
		{a: said("asleep", time.Hour)},
		{a: &helper.Activity{State: "idle", At: "long ago"}},
		{a: said("idle", time.Hour), attached: 1},
		// Work it started runs on, or may.
		{a: said("waiting", 10*time.Hour)},
		{a: said("interrupted", 2*time.Minute), late: &zero},
		{a: said("interrupted", time.Hour)},
		{a: said("interrupted", time.Hour), late: &two},
		// Its screen changed lately.
		{a: said("idle", time.Hour), output: ago(10 * time.Second)},
		// Something was typed and not sent.
		{a: said("idle", time.Hour), draft: true},
	} {
		s := &fx.only(t)[0]
		s.Activity, s.Attached, s.Late, s.Output, s.Draft = tc.a, tc.attached, tc.late, tc.output, tc.draft
		if left := fx.m.upgradeOnce(ctx, now); left != 1 || fx.hp.removals != 0 {
			t.Fatalf("%+v attached %d: left %d, removals %d", tc.a, tc.attached, left, fx.hp.removals)
		}
	}
	if got := fx.versions(t); got != "2.1.200 2.1.100" {
		t.Fatalf("versions while a session is behind: %s", got)
	}
	// Quiet, in another conversation than it started in (after /clear).
	// The list says why it waits.
	listed, err := fx.m.Sessions(ctx, "plain")
	if err != nil || len(listed) != 1 || listed[0].UpgradeTo != "2.1.200" || !strings.Contains(listed[0].UpgradeWait, "typed") || listed[0].UpgradeNever {
		t.Fatalf("%+v, %v", listed, err)
	}
	// Interrupted long ago, with nothing it started left, no draft, a screen
	// that has been still for a while.
	s := &fx.only(t)[0]
	s.Activity = &helper.Activity{State: "interrupted", At: ago(6 * time.Minute)}
	s.Late, s.Draft, s.Output = &zero, false, ago(2*time.Minute)
	e, err := fx.m.byName(ctx, "plain")
	if err != nil {
		t.Fatal(err)
	}
	if why := fx.m.waits(&e, Agent{}, *s, now, false); why != "" {
		t.Fatalf("waits: %s", why)
	}
	s.Late, s.Output = nil, ""
	s.Attached, s.Activity = 0, &helper.Activity{State: "finished", At: ago(6 * time.Minute), Conversation: second}
	if left := fx.m.upgradeOnce(ctx, now); left != 0 {
		t.Fatalf("left %d", left)
	}
	list := fx.only(t)
	want := []string{"/opt/agents/claude-code/2.1.200/claude", "--name", "plain-cc", "--resume", second, "--settings", activityHooks}
	if len(list) != 1 || list[0].Name != "cc" || list[0].Kind != AgentClaudeCode || list[0].Term != "xterm-kitty" || !reflect.DeepEqual(list[0].Argv, want) {
		t.Fatalf("%+v", list)
	}
	if env := fx.hp.started[len(fx.hp.started)-1].Env; env["CLAUDE_CONFIG_DIR"] == "" || env["GITHUB_TOKEN"] != "t" {
		t.Errorf("started again without its environment: %v", env)
	}
	// With every session moved, the version nothing uses is gone.
	if got := fx.versions(t); got != "2.1.200" {
		t.Fatalf("versions after the move: %s", got)
	}

	// A resumed session is moved again like any other.
	fx.install(t, "2.1.300")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.300"); err != nil {
		t.Fatal(err)
	}
	// A session started with arguments of its own is left alone, and so is
	// the version it runs.
	if _, err := fx.m.SessionStart(ctx, "plain", api.SessionRequest{Agent: AgentClaudeCode, Name: "own", Argv: []string{"fix the bug"}}); err != nil {
		t.Fatal(err)
	}
	fx.install(t, "2.1.250") // nothing runs it, but someone asked for it
	list = fx.only(t)
	list[0].Activity = said("idle", time.Hour)
	list[1].Activity = said("idle", time.Hour)
	list[1].Argv[0] = "/opt/agents/claude-code/2.1.200/claude"
	// Not even by hand, which the list says.
	if listed, _ := fx.m.Sessions(ctx, "plain"); len(listed) != 2 || listed[0].UpgradeNever || !listed[1].UpgradeNever {
		t.Fatalf("%+v", listed)
	}
	// What its processes are is asked of the helper before a version goes.
	fx.hp.result = helper.ExecResult{Stdout: []byte("/opt/agents/claude-code/2.1.200/claude\n")}
	if left := fx.m.upgradeOnce(ctx, now); left != 1 {
		t.Fatalf("left %d", left)
	}
	list = fx.only(t)
	if len(list) != 2 || list[0].Name != "own" || list[1].Name != "cc" || list[1].Argv[0] != "/opt/agents/claude-code/2.1.300/claude" || list[1].Argv[4] != second {
		t.Fatalf("%+v", list)
	}
	if got := fx.versions(t); got != "2.1.300 2.1.250 2.1.200" {
		t.Fatalf("versions while one session stays behind: %s", got)
	}
	// Once that session is gone, so are the versions.
	if _, err := fx.m.SessionRemove(ctx, "plain", "own"); err != nil {
		t.Fatal(err)
	}
	fx.hp.result = helper.ExecResult{}
	if left := fx.m.upgradeOnce(ctx, now); left != 0 {
		t.Fatalf("left %d", left)
	}
	if got := fx.versions(t); got != "2.1.300 2.1.250" {
		t.Fatalf("versions at the end: %s", got)
	}
	// A version that is the default again is no longer one that was replaced.
	for _, v := range []string{"2.1.250", "2.1.300", "2.1.250"} {
		if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, v); err != nil {
			t.Fatal(err)
		}
	}
	if got := fx.m.cfg.ClaudeCode.Retired(); !reflect.DeepEqual(got, []string{"2.1.300"}) {
		t.Fatalf("retired: %v", got)
	}
}

// A version that a manifest names is the one its sessions should run, and
// it stays installed. A session that cannot be started with the new version
// runs the one it had again.
func TestUpgradeNamedVersionAndFailure(t *testing.T) {
	fx := setup(t)
	fx.install(t, "2.1.100")
	fx.install(t, "2.1.200")
	// 2.1.100 was the default once, and was replaced.
	for _, v := range []string{"2.1.100", "2.1.200"} {
		if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, v); err != nil {
			t.Fatal(err)
		}
	}
	fx.create(t, "name: pinned\nagents:\n  - type: claude-code\n    version: 2.1.100\n    model: opus\n")
	if _, err := fx.m.SessionStart(ctx, "pinned", api.SessionRequest{Agent: AgentClaudeCode}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	idle := &helper.Activity{State: "idle", At: now.Add(-time.Hour).Format(time.RFC3339)}
	fx.only(t)[0].Activity = idle
	if left := fx.m.upgradeOnce(ctx, now); left != 0 || fx.hp.removals != 0 {
		t.Fatalf("left %d, removals %d", left, fx.hp.removals)
	}
	if got := fx.versions(t); got != "2.1.200 2.1.100" {
		t.Fatalf("versions: %s", got)
	}

	fx2 := setup(t)
	fx2.create(t, "name: plain")
	fx2.install(t, "2.1.100")
	if _, err := fx2.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.100"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx2.m.SessionStart(ctx, "plain", api.SessionRequest{Agent: AgentClaudeCode}); err != nil {
		t.Fatal(err)
	}
	fx2.install(t, "2.1.200")
	if _, err := fx2.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}
	fx2.only(t)[0].Activity = idle
	conv, _ := conversationOf(fx2.only(t)[0].Argv)
	fx2.hp.refuse = "2.1.200"
	if left := fx2.m.upgradeOnce(ctx, now); left != 1 {
		t.Fatalf("left %d", left)
	}
	list := fx2.only(t)
	if len(list) != 1 || !reflect.DeepEqual(list[0].Argv, []string{"/opt/agents/claude-code/2.1.100/claude", "--name", "plain", "--resume", conv, "--settings", activityHooks}) {
		t.Fatalf("%+v", list)
	}
	if got := fx2.versions(t); got != "2.1.200 2.1.100" {
		t.Fatalf("versions: %s", got)
	}
}

// Moved by hand, a session is moved whatever it is doing, but not when it
// would come back as another session.
func TestSessionUpgrade(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: plain")
	fx.install(t, "2.1.100")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.100"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.SessionStart(ctx, "plain", api.SessionRequest{Agent: AgentClaudeCode, Name: "cc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.SessionStart(ctx, "plain", api.SessionRequest{Agent: AgentClaudeCode, Name: "own", Argv: []string{"fix the bug"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.SessionStart(ctx, "plain", api.SessionRequest{Name: "shell", Argv: []string{"sh"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.m.SessionUpgrade(ctx, "plain", "cc"); !errors.Is(err, api.ErrConflict) {
		t.Fatalf("already on the default: %v", err)
	}
	fx.install(t, "2.1.200")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.200"); err != nil {
		t.Fatal(err)
	}
	<-fx.m.upgrade
	conv, _ := conversationOf(fx.only(t)[0].Argv)
	s := &fx.only(t)[0]
	s.Activity, s.Attached = &helper.Activity{State: "busy", At: time.Now().UTC().Format(time.RFC3339)}, 1
	for ref, want := range map[string]error{"own": api.ErrConflict, "shell": api.ErrInvalid, "nobody": api.ErrNotFound} {
		if _, err := fx.m.SessionUpgrade(ctx, "plain", ref); !errors.Is(err, want) {
			t.Errorf("%s: %v", ref, err)
		}
	}
	got, err := fx.m.SessionUpgrade(ctx, "plain", "cc")
	if err != nil || got.Name != "cc" || got.AgentVersion != "2.1.200" || got.Conversation != conv {
		t.Fatalf("%+v, %v", got, err)
	}
	select {
	case <-fx.m.upgrade:
	default:
		t.Error("a session moved by hand does not make Upgrade look")
	}
}

// What the new session needs is read before the old one is ended: a
// database that does not answer leaves the session as it was.
func TestRestartKeepsTheSessionWhenItCannotBeStarted(t *testing.T) {
	fx := setup(t)
	fx.create(t, "name: plain")
	fx.install(t, "2.1.100")
	if _, err := fx.m.AgentSetDefault(ctx, AgentClaudeCode, "2.1.100"); err != nil {
		t.Fatal(err)
	}
	newConversationID = func() (string, error) { return "11111111-2222-4333-8444-555555555555", nil }
	if _, err := fx.m.SessionStart(ctx, "plain", api.SessionRequest{Agent: AgentClaudeCode, Name: "cc"}); err != nil {
		t.Fatal(err)
	}
	fx.install(t, "2.1.200")
	e, err := fx.m.byName(ctx, "plain")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s := &fx.only(t)[0]
	s.Activity = &helper.Activity{State: "idle", At: now.Add(-time.Hour).Format(time.RFC3339)}
	breakWrites(t, fx)
	if _, err := fx.m.restartSession(ctx, &e, Agent{}, *s, "2.1.200", now, true); err == nil {
		t.Fatal("restarted without its variables")
	}
	if fx.hp.removals != 0 || len(fx.only(t)) != 1 {
		t.Errorf("the session was ended: removals %d", fx.hp.removals)
	}
}
