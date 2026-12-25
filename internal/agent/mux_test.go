package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// A client stream whose reader stops must not stall the other streams on
// the same connection; it is reset once it queues too much.
func TestClientMuxSlowReaderDoesNotBlockOthers(t *testing.T) {
	oldBytes, oldFrames := maxQueuedBytes, maxQueuedFrames
	maxQueuedBytes, maxQueuedFrames = 64<<10, 16
	t.Cleanup(func() { maxQueuedBytes, maxQueuedFrames = oldBytes, oldFrames })

	hostEnd, peerEnd := net.Pipe()
	t.Cleanup(func() { hostEnd.Close(); peerEnd.Close() })
	m := NewMux(hostEnd, true)
	go m.ReadLoop(hostEnd)
	// The peer discards whatever the host sends (the kill for the reset).
	go func() { _, _ = io.Copy(io.Discard, peerEnd) }()

	slow, err := m.Open()
	if err != nil {
		t.Fatal(err)
	}
	fast, err := m.Open()
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, ChunkSize)
	go func() {
		// Far more than the slow stream may queue, then one frame for the
		// other stream. With a blocking read loop the last frame never
		// arrives.
		for i := 0; i < 64; i++ {
			if err := WriteFrame(peerEnd, slow.id, MsgStdout, chunk); err != nil {
				return
			}
		}
		_ = WriteFrame(peerEnd, fast.id, MsgOK, []byte("hi"))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f, err := fast.Recv(ctx)
	if err != nil {
		t.Fatalf("other stream stalled: %v", err)
	}
	if f.Type != MsgOK || string(f.Data) != "hi" {
		t.Fatalf("frame %+v", f)
	}
	if _, err := slow.Recv(ctx); !errors.Is(err, ErrStreamOverflow) {
		t.Fatalf("slow stream: %v, want overflow", err)
	}
}

// Frames that arrive before a stream closes are still delivered in order.
func TestClientMuxDrainsBeforeClose(t *testing.T) {
	hostEnd, peerEnd := net.Pipe()
	t.Cleanup(func() { hostEnd.Close(); peerEnd.Close() })
	m := NewMux(hostEnd, true)
	go m.ReadLoop(hostEnd)
	go func() { _, _ = io.Copy(io.Discard, peerEnd) }()
	s, err := m.Open()
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range []uint8{MsgStdout, MsgStderr, MsgKill} {
		if err := WriteFrame(peerEnd, s.id, typ, []byte{typ}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, want := range []uint8{MsgStdout, MsgStderr, MsgKill} {
		f, err := s.Recv(ctx)
		if err != nil || f.Type != want {
			t.Fatalf("got %+v, %v; want type %d", f, err, want)
		}
	}
	if _, err := s.Recv(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("after kill: %v", err)
	}
}

// A server mux ignores late frames for streams that already closed, without
// keeping a record of every closed id.
func TestServerMuxIgnoresClosedStreams(t *testing.T) {
	agentEnd, hostEnd := net.Pipe()
	t.Cleanup(func() { agentEnd.Close(); hostEnd.Close() })
	m := NewMux(agentEnd, false)
	var opened atomic.Int32
	got := make(chan *Stream, 4)
	m.onStream = func(s *Stream) {
		opened.Add(1)
		got <- s
	}
	go m.ReadLoop(agentEnd)
	go func() { _, _ = io.Copy(io.Discard, hostEnd) }()

	if err := WriteFrame(hostEnd, 1, MsgExec, nil); err != nil {
		t.Fatal(err)
	}
	s := <-got
	s.Close()
	// A late frame for stream 1, then a new stream 2.
	if err := WriteFrame(hostEnd, 1, MsgStdin, []byte("late")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(hostEnd, 2, MsgExec, nil); err != nil {
		t.Fatal(err)
	}
	s2 := <-got
	if s2.id != 2 || opened.Load() != 2 {
		t.Fatalf("opened %d streams, last id %d", opened.Load(), s2.id)
	}
}
