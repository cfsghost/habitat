package helper

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// An agent says what it is doing through its hooks: Habitat starts it with
// hooks that run this program's "claude-code hook" command, which writes the
// session's activity into the file the helper named in the session's
// environment. The helper reports what the file says with the session.
//
// The file is written by a process of the session, so it says what the
// session likes. It is read in a fixed form and size, and what it says
// decides nothing but when that same session is started again.

// ActivityVar names the file a session's activity is written to.
const ActivityVar = "HABITAT_SESSION_ACTIVITY"

// What an agent session is doing.
const (
	ActivityIdle        = "idle"        // waiting for the user, by its own account
	ActivityBusy        = "busy"        // working on a prompt
	ActivityFinished    = "finished"    // a turn ended, and nothing runs in the background
	ActivityWaiting     = "waiting"     // a turn ended, and work it started runs on or is scheduled
	ActivityInterrupted = "interrupted" // a turn was interrupted or failed: what runs on is not known
)

// ValidActivity reports whether a state is one of the above.
func ValidActivity(state string) bool {
	switch state {
	case ActivityIdle, ActivityBusy, ActivityFinished, ActivityWaiting, ActivityInterrupted:
		return true
	}
	return false
}

// Activity is what an agent last said about itself.
type Activity struct {
	State string `json:"state"`
	// Conversation is the ID the agent gives its conversation.
	Conversation string `json:"conversation,omitempty"`
	// At is when the state began.
	At string `json:"at"`
	// Tasks and Crons are, in the state waiting, how many pieces of work
	// were still running and how many wakeups were scheduled when the turn
	// ended. Only the numbers are kept.
	Tasks int `json:"tasks,omitempty"`
	Crons int `json:"crons,omitempty"`
	// Submitted is when the last prompt was sent, and Prompted when the
	// first one was.
	Submitted string `json:"submitted,omitempty"`
	Prompted  string `json:"prompted,omitempty"`
}

// maxActivity bounds the file. maxHookInput bounds what a hook is given,
// which holds Claude Code's whole last message.
const (
	maxActivity  = 64 << 10
	maxHookInput = 16 << 20
)

var conversationRef = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)

// RecordHook reads what Claude Code gives a hook on its standard input and
// writes the activity it means to path. An event that says nothing about
// activity changes nothing.
func RecordHook(in io.Reader, path string, now time.Time) error {
	var ev struct {
		Event        string            `json:"hook_event_name"`
		Session      string            `json:"session_id"`
		Source       string            `json:"source"`
		Notification string            `json:"notification_type"`
		Tasks        []json.RawMessage `json:"background_tasks"`
		Crons        []json.RawMessage `json:"session_crons"`
	}
	if err := json.NewDecoder(io.LimitReader(in, maxHookInput)).Decode(&ev); err != nil {
		return err
	}
	at := now.UTC().Format(time.RFC3339Nano)
	a := Activity{}
	if was := readActivity(path); was != nil {
		a = *was
	}
	state := ""
	switch ev.Event {
	case "SessionStart":
		// A conversation that was compacted is the same conversation, in
		// the middle of whatever it was doing.
		if ev.Source != "compact" || a.State == "" {
			state = ActivityIdle
		}
	case "UserPromptSubmit":
		state = ActivityBusy
		a.Submitted = at
		if a.Prompted == "" {
			a.Prompted = at
		}
	case "Stop":
		state = ActivityFinished
		if len(ev.Tasks) > 0 || len(ev.Crons) > 0 {
			state = ActivityWaiting
		}
	case "StopFailure", "Interrupt":
		state = ActivityInterrupted
	case "Notification":
		// Asked for with the matcher idle_prompt: about a minute without a
		// prompt after a turn, and no agent in the background. It does not
		// know about commands in the background, so it only confirms a turn
		// that ended with nothing running.
		if ev.Notification != "idle_prompt" || a.State != ActivityFinished {
			return nil
		}
		state = ActivityIdle
	default:
		return nil
	}
	if state != "" {
		a.State, a.At = state, at
		a.Tasks, a.Crons = 0, 0
		if state == ActivityWaiting {
			a.Tasks, a.Crons = len(ev.Tasks), len(ev.Crons)
		}
	}
	if conversationRef.MatchString(ev.Session) {
		a.Conversation = ev.Session
	}
	if a.State == "" {
		return nil
	}
	out, err := json.Marshal(a)
	if err != nil {
		return err
	}
	// Replaced in one step, so that a reader never sees half of it.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".activity-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// readActivity returns what the file says, or nil when it says nothing
// that can be used.
func readActivity(path string) *Activity {
	// Not through a link, and without waiting for a pipe to be written.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxActivity))
	if err != nil {
		return nil
	}
	var a Activity
	if json.Unmarshal(data, &a) != nil || !ValidActivity(a.State) || !validTime(a.At) {
		return nil
	}
	if !conversationRef.MatchString(a.Conversation) {
		a.Conversation = ""
	}
	if !validTime(a.Submitted) {
		a.Submitted = ""
	}
	if !validTime(a.Prompted) {
		a.Prompted = ""
	}
	a.Tasks, a.Crons = max(a.Tasks, 0), max(a.Crons, 0)
	return &a
}

func validTime(s string) bool {
	_, err := time.Parse(time.RFC3339Nano, s)
	return err == nil
}

// keys follows what is sent to a session's terminal and tells whether text
// was typed that Enter has not sent since: a draft in an input box. Text,
// pasted text and keys that make text start a draft; Enter ends it. What a
// terminal answers by itself to a program's questions (colours, the
// cursor's place, the keyboard modes it supports), the mouse, focus
// changes, arrows and keys such as Escape and Backspace change nothing. A
// sequence may be split between two writes, so the state is kept from one
// to the next.
//
// Enter is what counts, not the prompt Claude Code reports: work that ends
// in the background makes it start a turn by itself, and a draft stays in
// the input box through that.
type keys struct {
	draft  bool
	state  int
	params []byte
	skip   int  // bytes of an old-style mouse report still to come
	paste  bool // inside a bracketed paste, where Enter is text
	slash  bool // the last key was a backslash, which makes Enter a new line
}

const (
	kGround = iota
	kEscape
	kCSI
	kString       // OSC, DCS, APC, PM, SOS: up to BEL or ESC \
	kStringEscape // ESC seen inside a string
	kSS3
)

// feed follows p.
func (k *keys) feed(p []byte) {
	for _, b := range p {
		if k.skip > 0 {
			k.skip--
			continue
		}
		slash := k.slash
		k.slash = false
		switch k.state {
		case kGround:
			switch {
			case b == 0x1b:
				k.state = kEscape
			case b >= 0x20 && b != 0x7f:
				k.draft = true // text, also in UTF-8, and text that is pasted
				k.slash = b == '\\'
			case b == '\r' && !k.paste && !slash:
				// Enter. Ctrl+J, a line feed, makes a new line in Claude
				// Code, and so does Enter after a backslash.
				k.draft = false
			}
		case kEscape:
			switch b {
			case '[':
				k.state, k.params = kCSI, k.params[:0]
			case ']', 'P', '_', '^', 'X':
				k.state = kString
			case 'O':
				k.state = kSS3
			case 0x1b:
				// Escape, then the start of something else.
			default:
				k.state = kGround // Alt and a key: a shortcut, or a new line
			}
		case kCSI:
			if b >= 0x40 && b <= 0x7e {
				k.state = kGround
				switch {
				case b == 'u' && enterKey(k.params):
					k.draft = false
				case b == 'u' && typedKey(k.params):
					k.draft = true
				case b == 'M' && len(k.params) == 0:
					k.skip = 3
				case b == '~' && string(k.params) == "200":
					k.paste = true
				case b == '~' && string(k.params) == "201":
					k.paste = false
				}
				continue
			}
			if len(k.params) < 64 {
				k.params = append(k.params, b)
			}
		case kString:
			switch b {
			case 0x07:
				k.state = kGround
			case 0x1b:
				k.state = kStringEscape
			}
		case kStringEscape:
			if b == '\\' {
				k.state = kGround
			} else if b != 0x1b {
				k.state = kString
			}
		case kSS3:
			k.state = kGround
		}
	}
}

// enterKey reports whether a key in the kitty keyboard protocol is Enter
// with no modifier but the lock keys: with Shift or Alt it makes a new
// line.
func enterKey(params []byte) bool {
	code, mods, _ := strings.Cut(string(params), ";")
	if code != "13" {
		return false
	}
	mods, _, _ = strings.Cut(mods, ":")
	return mods == "" || mods == "1" || mods == "65" || mods == "129" || mods == "193"
}

// typedKey reports whether a key in the kitty keyboard protocol,
// CSI code[:alternates][;modifiers[:event][;text]] u, is one that puts text
// in an input box. CSI ? flags u is a terminal's answer, not a key.
func typedKey(params []byte) bool {
	if len(params) == 0 || params[0] < '0' || params[0] > '9' {
		return false
	}
	number := func(p []byte) (n int, rest []byte) {
		for len(p) > 0 && p[0] >= '0' && p[0] <= '9' && n < 1<<21 {
			n = n*10 + int(p[0]-'0')
			p = p[1:]
		}
		return n, p
	}
	code, rest := number(params)
	// Below space are Enter, Tab and Escape, 127 is Backspace, and from
	// 57344 on are keys without text: arrows, function keys, modifiers.
	if code < 0x20 || code == 0x7f || code >= 57344 {
		return false
	}
	for len(rest) > 0 && rest[0] != ';' {
		rest = rest[1:] // alternate codes
	}
	if len(rest) == 0 {
		return true
	}
	mods, _ := number(rest[1:])
	// With Alt, Ctrl, Super, Hyper or Meta held, a key is a shortcut. Shift
	// and the lock keys still make text.
	return mods <= 1 || (mods-1)&(2|4|8|16|32) == 0
}
