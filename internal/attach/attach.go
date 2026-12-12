// Package attach is the user's end of a session: it connects a terminal to a
// stream until the user leaves, the session ends, or the stream is lost.
package attach

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/cfsghost/habitat/internal/stream"
	"github.com/cfsghost/habitat/internal/termstate"
)

// Keys that leave a session without ending it.
const (
	detachPrefix = 0x1d // Ctrl-]
	detachKey    = 'd'
)

// What a key is to the detacher.
const (
	keyOther   = iota
	keyPrefix  // Ctrl-]
	keyDetach  // d
	keyIgnored // a key going up, or Ctrl, Shift and the like on their own
	keyRepeat  // Ctrl-] held down
	keyPaste   // the start of pasted text
	keyPartial // the start of a sequence whose rest has not arrived
)

// The marks a terminal puts around pasted text when the program asked for
// them (bracketed paste).
var pasteStart, pasteEnd = []byte("\x1b[200~"), []byte("\x1b[201~")

// escWait is how long the rest of an escape sequence may take to arrive
// before what is there is taken as keys of their own, the Escape key above
// all. A terminal writes a sequence at once; over a slow connection the
// pieces can come apart.
const escWait = 50 * time.Millisecond

// maxSequence is the longest escape sequence waited for.
const maxSequence = 64

// detacher looks for the detach keys in what the user types. The prefix is
// held back until the next key shows what was meant.
//
// A terminal sends Ctrl-] as the single byte 0x1d, unless the program in
// the session asked it to report keys in full, as Claude Code does. Then the
// same key arrives as an escape sequence: ESC [ 93 ; 5 u (the kitty keyboard
// protocol) or ESC [ 27 ; 5 ; 93 ~ (xterm's modifyOtherKeys). All of these
// are the prefix.
//
// Pasted text is not keys: between the marks of a paste everything passes.
type detacher struct {
	pending bool
	held    []byte // the prefix as it was typed
	partial []byte // the start of a sequence, or of the mark that ends a paste
	paste   bool
}

// waiting reports whether the start of a sequence is held back, to be
// given up with flush if the rest does not come.
func (d *detacher) waiting() bool { return len(d.partial) > 0 && !d.paste }

// flush takes what is held back as it is.
func (d *detacher) flush() (out []byte, detach bool) { return d.take(nil, true) }

// feed returns what is to be sent on to the session, and whether the user
// asked to leave. Input after the detach keys is dropped.
func (d *detacher) feed(in []byte) (out []byte, detach bool) { return d.take(in, false) }

func (d *detacher) take(in []byte, last bool) (out []byte, detach bool) {
	if len(d.partial) > 0 {
		in = append(d.partial, in...)
		d.partial = nil
	}
	out = make([]byte, 0, len(in)+len(d.held))
	for len(in) > 0 {
		if d.paste {
			if i := bytes.Index(in, pasteEnd); i >= 0 {
				i += len(pasteEnd)
				out, in, d.paste = append(out, in[:i]...), in[i:], false
				continue
			}
			// The mark may be cut by the end of this piece.
			keep := 0
			for n := min(len(pasteEnd)-1, len(in)); n > 0; n-- {
				if bytes.HasPrefix(pasteEnd, in[len(in)-n:]) {
					keep = n
					break
				}
			}
			out = append(out, in[:len(in)-keep]...)
			d.partial = bytes.Clone(in[len(in)-keep:])
			return out, false
		}
		n, kind := nextKey(in)
		if kind == keyPartial {
			if !last {
				d.partial = bytes.Clone(in)
				return out, false
			}
			n, kind = 1, keyOther
			if in[0] == detachPrefix || in[0] == detachKey {
				n, kind = nextKey(in[:1])
			}
		}
		key := in[:n]
		in = in[n:]
		switch {
		case d.pending && kind == keyRepeat:
			// Still the same press.
		case d.pending && kind == keyIgnored:
			out = append(out, key...)
		case d.pending && kind == keyDetach:
			d.pending = false
			return out, true
		case d.pending && kind == keyPrefix:
			// Twice: one goes to the program.
			d.pending = false
			out = append(out, d.held...)
		case d.pending:
			d.pending = false
			out = append(append(out, d.held...), key...)
			d.paste = kind == keyPaste
		case kind == keyPrefix:
			d.pending, d.held = true, append(d.held[:0], key...)
		default:
			out = append(out, key...)
			d.paste = kind == keyPaste
		}
	}
	return out, false
}

// nextKey returns the length of the key at the start of in and what it is.
func nextKey(in []byte) (int, int) {
	switch in[0] {
	case detachPrefix:
		return 1, keyPrefix
	case detachKey:
		return 1, keyDetach
	case 0x1b:
	default:
		return 1, keyOther
	}
	if len(in) == 1 {
		return 0, keyPartial
	}
	if in[1] != '[' {
		return 1, keyOther
	}
	// ESC [ numbers separated by ; and : then one letter or ~. Reports that
	// are not keys (the mouse, answers to questions) start with a mark.
	end, mark := 2, false
	if end < len(in) && strings.IndexByte("?<>=", in[end]) >= 0 {
		end, mark = end+1, true
	}
	start := end
	for end < len(in) && (in[end] >= '0' && in[end] <= '9' || in[end] == ';' || in[end] == ':') {
		end++
	}
	if end == len(in) {
		if end > maxSequence {
			return 1, keyOther
		}
		return 0, keyPartial
	}
	if in[end] < 0x40 || in[end] > 0x7e {
		return 1, keyOther // not a sequence after all
	}
	if bytes.HasPrefix(in, pasteStart) {
		return len(pasteStart), keyPaste
	}
	if mark || end == start {
		return end + 1, keyOther
	}
	var f [3][]int // up to three fields, each with its sub-fields
	fields := strings.Split(string(in[start:end]), ";")
	if len(fields) > len(f) {
		return end + 1, keyOther
	}
	for i, field := range fields {
		for _, sub := range strings.Split(field, ":") {
			v, _ := strconv.Atoi(sub) // empty means the default
			f[i] = append(f[i], v)
		}
	}
	first := func(v []int, def int) int {
		if len(v) == 0 || v[0] == 0 {
			return def
		}
		return v[0]
	}
	var code, mods int
	event := 1 // 1 down, 2 held, 3 up
	switch in[end] {
	case 'u': // key ; modifiers : event
		code, mods = first(f[0], 0), first(f[1], 1)-1
		if len(f[1]) > 1 && f[1][1] != 0 {
			event = f[1][1]
		}
		if event == 3 || code >= 57441 && code <= 57454 { // Shift, Ctrl and the like
			return end + 1, keyIgnored
		}
	case '~': // 27 ; modifiers ; key
		if len(fields) != 3 || first(f[0], 0) != 27 {
			return end + 1, keyOther
		}
		code, mods = first(f[2], 0), first(f[1], 1)-1
	default:
		return end + 1, keyOther
	}
	const ctrl, locks = 4, 64 | 128 // Caps Lock and Num Lock change nothing here
	switch mods &^= locks; {
	case code == ']' && mods == ctrl && event == 2:
		return end + 1, keyRepeat
	case code == ']' && mods == ctrl:
		return end + 1, keyPrefix
	case code == detachKey && mods == 0:
		return end + 1, keyDetach
	}
	return end + 1, keyOther
}

// plainTerminal undoes what a fullscreen program usually asks of a
// terminal, for when what this one asked is not known.
var plainTerminal = []byte("\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?2004l\x1b[?1004l\x1b[>4;0m\x1b[=0u\x1b[?1049l\x1b[=0u\x1b[?25h\x1b[0m")

// Login, in place of an Environment's name, says that the stream is not a
// session but Claude Code's login command. Nothing of it stays behind when
// the user leaves.
const Login = "-"

// Ending describes how a session's program ended.
func Ending(st stream.Status) string {
	if st.Signal != "" {
		return "ended by signal " + st.Signal
	}
	return fmt.Sprintf("ended with exit code %d", st.ExitCode)
}

// Run connects this process's standard input and output to a session. When
// the input is a terminal it is put in raw mode, its size is passed on, and
// Ctrl-] d leaves; otherwise the end of the input leaves. A ping, if not
// zero, is how often to tell the other side that this one is still there.
//
// A signal that would end this process (SIGTERM, SIGHUP, SIGINT, SIGQUIT)
// leaves the session in the same way, with the terminal restored.
//
// The session is not affected by how this ends, except when it is the session
// that ended: the result is then its exit code.
func Run(conn stream.Conn, env, session string, ping time.Duration) (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer conn.Close()

	fd := int(os.Stdin.Fd())
	interactive := term.IsTerminal(fd)
	restore := func() {}
	if interactive {
		old, err := term.MakeRaw(fd)
		if err != nil {
			return 1, fmt.Errorf("cannot prepare the terminal: %w", err)
		}
		restore = func() { term.Restore(fd, old) }
		defer restore()
		size := func() {
			if w, h, err := term.GetSize(fd); err == nil {
				conn.Send(ctx, stream.ResizeFrame(uint16(h), uint16(w)))
			}
		}
		size()
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				size()
			}
		}()
	}
	if ping > 0 {
		go func() {
			t := time.NewTicker(ping)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					conn.Send(ctx, stream.Frame{Type: stream.Ping})
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	type outcome struct {
		status   stream.Status
		detached bool
		signal   syscall.Signal
		err      error
	}
	done := make(chan outcome, 3)
	// Being told to end, or losing the terminal, is a way of leaving: the
	// terminal is put back as it was, which would not happen if the signal
	// simply ended this process, and the session stays.
	ending := make(chan os.Signal, 1)
	signal.Notify(ending, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(ending)
	go func() {
		select {
		case sig := <-ending:
			done <- outcome{detached: true, signal: sig.(syscall.Signal)}
		case <-ctx.Done():
		}
	}()
	type input struct {
		data []byte
		err  error
	}
	typed := make(chan input)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			select {
			case typed <- input{bytes.Clone(buf[:n]), err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		var keys detacher
		var wait <-chan time.Time
		for {
			var in input
			var data []byte
			leave := false
			select {
			case in = <-typed:
				data = in.data
				if interactive {
					data, leave = keys.feed(data)
				}
			case <-wait:
				data, leave = keys.flush()
			case <-ctx.Done():
				return
			}
			wait = nil
			if keys.waiting() {
				wait = time.After(escWait)
			}
			if len(data) > 0 {
				if conn.Send(ctx, stream.Frame{Type: stream.Input, Data: data}) != nil {
					return // the other goroutine reports it
				}
			}
			// The end of the input is the terminal going away, or the end of
			// what was piped in. Either way the session stays.
			if leave || in.err != nil {
				done <- outcome{detached: true}
				return
			}
		}
	}()
	// What the program asked of this terminal. It keeps running when this
	// terminal leaves, so it does not take any of it back: that is done here.
	var screen termstate.Tracker
	shown := make(chan struct{})
	go func() {
		defer close(shown)
		for {
			f, err := conn.Recv(ctx)
			if err != nil {
				done <- outcome{err: err}
				return
			}
			switch f.Type {
			case stream.Output:
				os.Stdout.Write(f.Data)
				screen.Write(f.Data)
			case stream.Exit:
				st, err := f.Status()
				done <- outcome{status: st, err: err}
				return
			}
		}
	}()

	res := <-done
	cancel()
	conn.Close()
	// Nothing more is written to the terminal after this.
	select {
	case <-shown:
	case <-time.After(time.Second):
	}
	if interactive {
		select {
		case <-shown:
			os.Stdout.Write(screen.Restore())
		default:
			// The output is stuck; the usual is undone without knowing more.
			os.Stdout.Write(plainTerminal)
		}
	}
	restore()
	nl := ""
	if interactive {
		nl = "\r\n"
	}
	if env == Login {
		switch {
		case res.detached:
			fmt.Fprintf(os.Stderr, "%s[the login was cancelled]\n", nl)
			if res.signal != 0 {
				return 128 + int(res.signal), nil
			}
			return 1, nil
		case res.err != nil || !res.status.Ended:
			return 1, fmt.Errorf("the connection was lost and the login was cancelled. Start again with: habitat agent login")
		}
		if res.status.ExitCode != 0 || res.status.Signal != "" {
			fmt.Fprintf(os.Stderr, "%s[Claude Code's login %s]\n", nl, Ending(res.status))
			return min(max(res.status.ExitCode, 1), 255), nil
		}
		return 0, nil
	}
	back := fmt.Sprintf("Return with: habitat session attach %s %s", env, session)
	switch {
	case res.detached:
		fmt.Fprintf(os.Stderr, "%s[left session %s running. %s]\n", nl, session, back)
		if res.signal != 0 {
			return 128 + int(res.signal), nil // as a shell reports it
		}
		return 0, nil
	case res.err != nil:
		return 1, fmt.Errorf("the connection to session %s was lost; the session itself is not affected. %s", session, back)
	case !res.status.Ended:
		return 1, fmt.Errorf("disconnected from session %s: %s. %s", session, res.status.Reason, back)
	}
	fmt.Fprintf(os.Stderr, "%s[session %s %s]\n", nl, session, Ending(res.status))
	if res.status.ExitCode != 0 {
		return min(max(res.status.ExitCode, 1), 255), nil
	}
	return 0, nil
}
