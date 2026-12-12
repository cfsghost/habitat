// Package termstate follows what a program asked of a terminal: the
// alternate screen, how keys and the mouse are reported, and the like. A
// program in a session keeps running when its terminal leaves, so nobody
// undoes these for the terminal that left, and nobody asks for them again
// from one that arrives later. With a Tracker both can be done.
package termstate

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The modes a program turns on with ESC [ ? n h, apart from the alternate
// screen, that are followed. All of them are off in a terminal at rest,
// except the cursor (25), which is on.
var followed = []int{
	1,                                        // cursor keys send application sequences
	1000, 1002, 1003, 1005, 1006, 1015, 1016, // mouse reports
	1004, // focus reports
	2004, // bracketed paste
	2026, // synchronized output
}

const cursor = 25

// maxPartial is the longest unfinished control sequence kept for the next
// piece of output.
const maxPartial = 64

// maxSaved is how many sets of key flags put aside are remembered for one
// screen. Terminals have such a limit too and forget the oldest beyond it.
// It keeps what Enter and Restore return to a fixed size, whatever a program
// writes.
const maxSaved = 16

// allFlags are the key reporting flags there are; other bits are dropped.
const allFlags = 1<<5 - 1

// keys is how keys are reported on one screen, in the kitty keyboard
// protocol: the flags in force and those a program put aside before them.
type keys struct {
	now     int
	saved   []int
	dropped bool // more were put aside than are remembered
}

func (k *keys) push(flags int) {
	if len(k.saved) == maxSaved {
		k.saved = append(k.saved[:0], k.saved[1:]...)
		k.dropped = true
	}
	k.saved = append(k.saved, k.now)
	k.now = flags
}

// Tracker follows a terminal's state through the output written to it.
// The zero value is a terminal at rest.
type Tracker struct {
	partial []byte
	on      map[int]bool
	hidden  bool    // the cursor
	alt     int     // the mode that switched to the alternate screen, or 0
	keys    [2]keys // main screen, alternate screen
	other   int     // xterm's modifyOtherKeys level
}

// Clone returns a copy that can be fed on its own.
func (t *Tracker) Clone() *Tracker {
	c := *t
	c.partial = slices.Clone(t.partial)
	c.on = make(map[int]bool, len(t.on))
	for k, v := range t.on {
		c.on[k] = v
	}
	for i := range c.keys {
		c.keys[i].saved = slices.Clone(t.keys[i].saved)
	}
	return &c
}

// Write takes the next piece of output. It never fails.
func (t *Tracker) Write(p []byte) (int, error) {
	data := p
	if len(t.partial) > 0 {
		data = append(t.partial, p...)
		t.partial = nil
	}
	for i := 0; i < len(data); i++ {
		if data[i] != 0x1b {
			continue
		}
		n, done := t.sequence(data[i:])
		if !done {
			if len(data)-i <= maxPartial {
				t.partial = slices.Clone(data[i:])
			}
			break
		}
		i += n - 1
	}
	return len(p), nil
}

// sequence looks at the control sequence at the start of in, which begins
// with ESC. It returns its length, and false if the rest has yet to come.
func (t *Tracker) sequence(in []byte) (int, bool) {
	if len(in) < 2 {
		return 0, false
	}
	if in[1] != '[' {
		return 1, true
	}
	i := 2
	var mark byte
	if i < len(in) && strings.IndexByte("?<>=", in[i]) >= 0 {
		mark = in[i]
		i++
	}
	start := i
	for i < len(in) && (in[i] >= '0' && in[i] <= '9' || in[i] == ';' || in[i] == ':') {
		i++
	}
	if i == len(in) {
		return 0, false
	}
	var args []int
	for _, a := range strings.Split(string(in[start:i]), ";") {
		v, _ := strconv.Atoi(a)
		args = append(args, v)
	}
	arg := func(n, def int) int {
		if n < len(args) && args[n] != 0 {
			return args[n]
		}
		return def
	}
	screen := &t.keys[0]
	if t.alt != 0 {
		screen = &t.keys[1]
	}
	switch final := in[i]; {
	case mark == '?' && (final == 'h' || final == 'l'):
		for _, m := range args {
			switch {
			case m == 47 || m == 1047 || m == 1049:
				if final == 'h' {
					t.alt = m
				} else {
					t.alt = 0
				}
			case m == cursor:
				t.hidden = final == 'l'
			case slices.Contains(followed, m):
				if t.on == nil {
					t.on = map[int]bool{}
				}
				t.on[m] = final == 'h'
			}
		}
	case mark == '>' && final == 'u': // put the flags aside and set new ones
		screen.push(arg(0, 0) & allFlags)
	case mark == '<' && final == 'u': // take back what was put aside
		for n := arg(0, 1); n > 0; n-- {
			if len(screen.saved) == 0 {
				screen.now, screen.dropped = 0, false
				break
			}
			screen.now = screen.saved[len(screen.saved)-1]
			screen.saved = screen.saved[:len(screen.saved)-1]
		}
	case mark == '=' && final == 'u':
		switch flags := arg(0, 0) & allFlags; arg(1, 1) {
		case 1:
			screen.now = flags
		case 2:
			screen.now |= flags
		case 3:
			screen.now &^= flags
		}
	case mark == '>' && final == 'm' && arg(0, 0) == 4:
		t.other = min(max(arg(1, 0), 0), 9)
	}
	return i + 1, true
}

// leave and enter write one screen's key reporting.
func (k keys) leave(b *strings.Builder) {
	if len(k.saved) > 0 {
		fmt.Fprintf(b, "\x1b[<%du", len(k.saved))
	}
	// What the terminal has left after that is not known when some were
	// forgotten here.
	if first := append(slices.Clone(k.saved), k.now)[0]; first != 0 || k.dropped {
		b.WriteString("\x1b[=0u")
	}
}

func (k keys) enter(b *strings.Builder) {
	all := append(slices.Clone(k.saved), k.now)
	if all[0] != 0 {
		fmt.Fprintf(b, "\x1b[=%du", all[0])
	}
	for _, flags := range all[1:] {
		fmt.Fprintf(b, "\x1b[>%du", flags)
	}
}

// Restore returns what puts a terminal in this state back at rest. It is
// empty for a terminal at rest.
func (t *Tracker) Restore() []byte {
	var b strings.Builder
	for _, m := range followed {
		if t.on[m] {
			fmt.Fprintf(&b, "\x1b[?%dl", m)
		}
	}
	if t.other != 0 {
		b.WriteString("\x1b[>4;0m")
	}
	if t.alt != 0 {
		t.keys[1].leave(&b)
		fmt.Fprintf(&b, "\x1b[?%dl", t.alt)
	}
	t.keys[0].leave(&b)
	if t.hidden {
		fmt.Fprintf(&b, "\x1b[?%dh", cursor)
	}
	if b.Len() > 0 {
		b.WriteString("\x1b[0m") // colours and the like
	}
	return []byte(b.String())
}

// Enter returns what puts a terminal at rest into this state.
func (t *Tracker) Enter() []byte {
	var b strings.Builder
	t.keys[0].enter(&b)
	if t.alt != 0 {
		fmt.Fprintf(&b, "\x1b[?%dh", t.alt)
		t.keys[1].enter(&b)
	}
	if t.other != 0 {
		fmt.Fprintf(&b, "\x1b[>4;%dm", t.other)
	}
	for _, m := range followed {
		if t.on[m] && m != 2026 { // an update under way is not resumed
			fmt.Fprintf(&b, "\x1b[?%dh", m)
		}
	}
	if t.hidden {
		fmt.Fprintf(&b, "\x1b[?%dl", cursor)
	}
	return []byte(b.String())
}
