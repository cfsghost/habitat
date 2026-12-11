// Package stream carries a session's terminal between the three programs it
// passes through: the helper in the Environment, habitatd, and the command
// line. Between the helper, habitatd and the command run in the Habitat
// container each hop is a WebSocket, and every message on it is one frame.
// The last hop, to the command line on the user's machine, carries the same
// frames over that command's standard input and output.
package stream

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/coder/websocket"
)

// Frame types. Towards the session: Input and Resize. From it: Output and
// Exit, which is the last frame of a stream.
const (
	Input  byte = 'i'
	Resize byte = 'r'
	Output byte = 'o'
	Exit   byte = 'x'
)

// Ping is sent by the command line on the user's machine to the command it
// runs in the Habitat container, to show it is still there. It goes no
// further than that.
const Ping byte = 'p'

// Hello opens a stream that is carried over a program's standard input and
// output: one line, Hello followed by the Environment's name and the
// session's ID, and frames from there on.
const Hello = "\x00habitat-stream/1 "

// MaxData is the most data one frame carries. Larger frames are refused by
// the receiving side, whoever sent them.
const MaxData = 32 << 10

// Frame is one message.
type Frame struct {
	Type byte
	Data []byte
}

// ResizeFrame tells the session the size of the user's terminal.
func ResizeFrame(rows, cols uint16) Frame {
	d := make([]byte, 4)
	binary.BigEndian.PutUint16(d, rows)
	binary.BigEndian.PutUint16(d[2:], cols)
	return Frame{Type: Resize, Data: d}
}

// Size reads a Resize frame.
func (f Frame) Size() (rows, cols uint16, ok bool) {
	if f.Type != Resize || len(f.Data) != 4 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint16(f.Data), binary.BigEndian.Uint16(f.Data[2:]), true
}

// Status says why a stream ended.
type Status struct {
	// Ended is true when the session's program is over. ExitCode and Signal
	// then say how.
	Ended    bool   `json:"ended"`
	ExitCode int    `json:"exitCode"`
	Signal   string `json:"signal,omitempty"`
	// Reason is set when the stream ended and the session did not.
	Reason string `json:"reason,omitempty"`
}

// ExitFrame is the last frame of a stream.
func ExitFrame(s Status) Frame {
	d, _ := json.Marshal(s)
	return Frame{Type: Exit, Data: d}
}

// Status reads an Exit frame.
func (f Frame) Status() (Status, error) {
	var s Status
	if f.Type != Exit {
		return s, errors.New("not an exit frame")
	}
	if err := json.Unmarshal(f.Data, &s); err != nil {
		return s, fmt.Errorf("invalid exit frame: %v", err)
	}
	return s, nil
}

// Conn is one end of a stream. Send and Recv may be used at the same time,
// from one goroutine each.
type Conn interface {
	Send(ctx context.Context, f Frame) error
	Recv(ctx context.Context) (Frame, error)
	Close() error
}

type wsConn struct{ c *websocket.Conn }

// WS makes a Conn of a WebSocket.
func WS(c *websocket.Conn) Conn {
	c.SetReadLimit(MaxData + 16)
	return wsConn{c}
}

func (w wsConn) Send(ctx context.Context, f Frame) error {
	if len(f.Data) > MaxData {
		return fmt.Errorf("frame of %d bytes is larger than %d", len(f.Data), MaxData)
	}
	msg := make([]byte, 1+len(f.Data))
	msg[0] = f.Type
	copy(msg[1:], f.Data)
	return w.c.Write(ctx, websocket.MessageBinary, msg)
}

func (w wsConn) Recv(ctx context.Context) (Frame, error) {
	typ, msg, err := w.c.Read(ctx)
	if err != nil {
		return Frame{}, err
	}
	if typ != websocket.MessageBinary || len(msg) == 0 {
		return Frame{}, errors.New("malformed frame")
	}
	return Frame{Type: msg[0], Data: msg[1:]}, nil
}

func (w wsConn) Close() error { return w.c.CloseNow() }

type ioConn struct {
	r     io.Reader
	mu    sync.Mutex
	w     io.Writer
	close func()
}

// IO makes a Conn of a pair of byte streams, such as a program's standard
// input and output. Each frame is preceded by its length. Recv does not
// heed its context: closing the reader is what interrupts it.
func IO(r io.Reader, w io.Writer, close func()) Conn {
	return &ioConn{r: r, w: w, close: close}
}

func (c *ioConn) Send(_ context.Context, f Frame) error {
	if len(f.Data) > MaxData {
		return fmt.Errorf("frame of %d bytes is larger than %d", len(f.Data), MaxData)
	}
	msg := make([]byte, 5+len(f.Data))
	binary.BigEndian.PutUint32(msg, uint32(1+len(f.Data)))
	msg[4] = f.Type
	copy(msg[5:], f.Data)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.w.Write(msg)
	return err
}

func (c *ioConn) Recv(context.Context) (Frame, error) {
	var head [5]byte
	if _, err := io.ReadFull(c.r, head[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n == 0 || n > MaxData+1 {
		return Frame{}, errors.New("malformed frame")
	}
	data := make([]byte, n-1)
	if _, err := io.ReadFull(c.r, data); err != nil {
		return Frame{}, err
	}
	return Frame{Type: head[4], Data: data}, nil
}

func (c *ioConn) Close() error {
	if c.close != nil {
		c.close()
	}
	return nil
}

// Pipe passes frames between the user's side and the session's side until
// either is done, then closes both. Only the frame types that belong to a
// direction are let through: what arrives from the session's side comes from
// inside an Environment.
func Pipe(ctx context.Context, user, session Conn) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	relay := func(from, to Conn, a, b byte) {
		defer wg.Done()
		defer cancel()
		for {
			f, err := from.Recv(ctx)
			if err != nil {
				return
			}
			if f.Type != a && f.Type != b || len(f.Data) > MaxData {
				return
			}
			if err := to.Send(ctx, f); err != nil {
				return
			}
			if f.Type == Exit {
				return
			}
		}
	}
	wg.Add(2)
	go relay(user, session, Input, Resize)
	go relay(session, user, Output, Exit)
	<-ctx.Done()
	user.Close()
	session.Close()
	wg.Wait()
}

// Pair returns two connected Conns that live in memory, for tests.
func Pair() (Conn, Conn) {
	ab, ba := make(chan Frame, 64), make(chan Frame, 64)
	done := make(chan struct{})
	var once sync.Once
	closer := func() { once.Do(func() { close(done) }) }
	return &memConn{in: ba, out: ab, done: done, close: closer}, &memConn{in: ab, out: ba, done: done, close: closer}
}

type memConn struct {
	in, out chan Frame
	done    chan struct{}
	close   func()
}

func (m *memConn) Send(ctx context.Context, f Frame) error {
	select {
	case <-m.done:
		return io.ErrClosedPipe
	default:
	}
	select {
	case m.out <- f:
		return nil
	case <-m.done:
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *memConn) Recv(ctx context.Context) (Frame, error) {
	// What was sent before the close is still delivered.
	select {
	case f := <-m.in:
		return f, nil
	default:
	}
	select {
	case f := <-m.in:
		return f, nil
	case <-m.done:
		return Frame{}, io.EOF
	case <-ctx.Done():
		return Frame{}, ctx.Err()
	}
}

func (m *memConn) Close() error { m.close(); return nil }
