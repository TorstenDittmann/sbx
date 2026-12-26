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
	hostEnd, peerEnd := net.Pipe()
	t.Cleanup(func() { hostEnd.Close(); peerEnd.Close() })
	m := NewMux(hostEnd, true)
	// Set on this mux only: read loops left over from other tests still
	// read the package defaults.
	m.maxBytes, m.maxFrames = 64<<10, 16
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

// windowPair connects a host mux and an agent mux that agreed to flow
// control, the way Handshake and ServeConn do.
func windowPair(t *testing.T, window int, onStream func(*Stream)) (host, agent *Mux) {
	t.Helper()
	hostEnd, agentEnd := net.Pipe()
	t.Cleanup(func() { hostEnd.Close(); agentEnd.Close() })
	host = NewMux(hostEnd, true)
	agent = NewMux(agentEnd, false)
	host.window, agent.window = window, window
	agent.onStream = func(s *Stream) {
		defer agent.remove(s.id)
		onStream(s)
	}
	go host.ReadLoop(hostEnd)
	go agent.ReadLoop(agentEnd)
	return host, agent
}

// With flow control, a host reader that falls behind slows the agent's
// sender down instead of getting its stream reset, and other streams keep
// working meanwhile.
func TestWindowSlowHostReaderIsNotReset(t *testing.T) {
	const total = 8 << 20
	host, _ := windowPair(t, 256<<10, func(s *Stream) {
		f, err := s.Recv(context.Background())
		if err != nil {
			return
		}
		if f.Type == MsgOK {
			_ = s.Send(MsgOK, []byte("pong"))
			return
		}
		chunk := make([]byte, ChunkSize)
		for n := 0; n < total; n += len(chunk) {
			for i := range chunk {
				chunk[i] = byte(n/len(chunk) + i)
			}
			if err := s.Send(MsgData, append([]byte(nil), chunk...)); err != nil {
				return
			}
		}
		_ = s.Send(MsgEnd, nil)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	big, err := host.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := big.Send(MsgFileRead, nil); err != nil {
		t.Fatal(err)
	}
	// Let the agent fill the window while nobody reads.
	time.Sleep(200 * time.Millisecond)
	big.qmu.Lock()
	queued := big.qCost
	big.qmu.Unlock()
	if queued > 256<<10+MaxPayload+frameCost {
		t.Fatalf("queued %d bytes past the window", queued)
	}

	other, err := host.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Send(MsgOK, nil); err != nil {
		t.Fatal(err)
	}
	if f, err := other.Recv(ctx); err != nil || string(f.Data) != "pong" {
		t.Fatalf("other stream: %+v %v", f, err)
	}

	got := 0
	for {
		f, err := big.Recv(ctx)
		if err != nil {
			t.Fatalf("after %d bytes: %v", got, err)
		}
		if f.Type == MsgEnd {
			break
		}
		for i, b := range f.Data {
			if b != byte(got/ChunkSize+i) {
				t.Fatalf("byte %d corrupted", got+i)
			}
		}
		got += len(f.Data)
	}
	if got != total {
		t.Fatalf("got %d bytes, want %d", got, total)
	}
}

// With flow control, an agent handler that stops reading an upload no
// longer blocks the agent's read loop: other streams still get through.
func TestWindowStalledUploadDoesNotBlockAgent(t *testing.T) {
	release := make(chan struct{})
	host, _ := windowPair(t, 256<<10, func(s *Stream) {
		f, err := s.Recv(context.Background())
		if err != nil {
			return
		}
		if f.Type == MsgOK {
			_ = s.Send(MsgOK, []byte("pong"))
			return
		}
		// A slow disk: read nothing until released, then drain.
		<-release
		for {
			f, err := s.Recv(context.Background())
			if err != nil || f.Type == MsgEnd {
				_ = s.Send(MsgOK, nil)
				return
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	up, err := host.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := up.Send(MsgFileWrite, nil); err != nil {
		t.Fatal(err)
	}
	uploaded := make(chan error, 1)
	go func() {
		chunk := make([]byte, ChunkSize)
		for i := 0; i < 128; i++ {
			if err := up.Send(MsgData, chunk); err != nil {
				uploaded <- err
				return
			}
		}
		uploaded <- up.Send(MsgEnd, nil)
	}()
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-uploaded:
		t.Fatalf("upload finished while the agent read nothing: %v", err)
	default:
	}

	other, err := host.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Send(MsgOK, nil); err != nil {
		t.Fatal(err)
	}
	if f, err := other.Recv(ctx); err != nil || string(f.Data) != "pong" {
		t.Fatalf("agent read loop stalled behind the upload: %+v %v", f, err)
	}
	close(release)
	if err := <-uploaded; err != nil {
		t.Fatal(err)
	}
	if f, err := up.Recv(ctx); err != nil || f.Type != MsgOK {
		t.Fatalf("upload: %+v %v", f, err)
	}
}

// A peer that ignores the window still cannot make the host queue without
// bound: the stream is reset.
func TestWindowPeerThatIgnoresCreditIsReset(t *testing.T) {
	hostEnd, peerEnd := net.Pipe()
	t.Cleanup(func() { hostEnd.Close(); peerEnd.Close() })
	m := NewMux(hostEnd, true)
	m.window = 64 << 10
	go m.ReadLoop(hostEnd)
	go func() { _, _ = io.Copy(io.Discard, peerEnd) }()
	s, err := m.Open()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		chunk := make([]byte, ChunkSize)
		for i := 0; i < 64; i++ {
			if WriteFrame(peerEnd, s.id, MsgData, chunk) != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.qmu.Lock()
		over := s.overflow
		s.qmu.Unlock()
		if over {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for {
		if _, err := s.Recv(ctx); err != nil {
			if !errors.Is(err, ErrStreamOverflow) {
				t.Fatalf("got %v, want overflow", err)
			}
			return
		}
	}
}
