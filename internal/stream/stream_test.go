package stream

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"testing"
)

func TestFramesOverByteStreams(t *testing.T) {
	ctx := context.Background()
	r, w := io.Pipe()
	closed := false
	a, b := IO(nil, w, func() { closed = true }), IO(r, nil, nil)
	big := bytes.Repeat([]byte("x"), MaxData)
	go func() {
		a.Send(ctx, Frame{Type: Input, Data: []byte("typed")})
		a.Send(ctx, Frame{Type: Ping})
		a.Send(ctx, ResizeFrame(40, 120))
		a.Send(ctx, Frame{Type: Output, Data: big})
	}()
	if f, err := b.Recv(ctx); err != nil || f.Type != Input || string(f.Data) != "typed" {
		t.Fatalf("%+v, %v", f, err)
	}
	if f, err := b.Recv(ctx); err != nil || f.Type != Ping || len(f.Data) != 0 {
		t.Fatalf("%+v, %v", f, err)
	}
	if f, _ := b.Recv(ctx); f.Type != Resize {
		t.Fatalf("%+v", f)
	} else if rows, cols, ok := f.Size(); !ok || rows != 40 || cols != 120 {
		t.Errorf("%d x %d", rows, cols)
	}
	if f, err := b.Recv(ctx); err != nil || !bytes.Equal(f.Data, big) {
		t.Fatalf("large frame: %d bytes, %v", len(f.Data), err)
	}
	if err := a.Send(ctx, Frame{Type: Input, Data: append(big, 'x')}); err == nil {
		t.Error("a frame over the limit was sent")
	}
	a.Close()
	if !closed {
		t.Error("close was not passed on")
	}

	// A length that is zero, or beyond the limit, is refused before anything
	// is allocated for it; a stream cut short is an error, not a frame.
	for name, raw := range map[string][]byte{
		"zero length": {0, 0, 0, 0, 'i'},
		"too long":    binary.BigEndian.AppendUint32(nil, MaxData+2),
		"huge":        {0xff, 0xff, 0xff, 0xff, 'o'},
		"cut short":   {0, 0, 0, 9, 'o', 'a'},
		"empty":       {},
	} {
		if len(raw) == 4 {
			raw = append(raw, 'o')
		}
		if f, err := IO(bytes.NewReader(raw), nil, nil).Recv(ctx); err == nil {
			t.Errorf("%s: accepted as %+v", name, f)
		}
	}
}
