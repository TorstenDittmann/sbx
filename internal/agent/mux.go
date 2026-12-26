package agent

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
)

// Limits on what a client stream may queue before its reader takes it, when
// the agent does not speak flow control.
// The host's read loop serves every stream of a sandbox, so it must never
// wait on one slow reader, such as a browser that stops reading a preview:
// that would stall exec, files, and terminals for the whole sandbox. A
// client stream that goes past either limit is reset instead.
var (
	maxQueuedBytes  = 4 << 20
	maxQueuedFrames = 4096
)

// Flow control. When both ends speak it (the agent lists "window" in its
// hello and the host answers with a MsgWindow frame on stream 0), each
// stream may have at most streamWindow bytes in flight in each direction.
// A receiver grants more with MsgWindow frames as its reader takes frames,
// and a sender waits in Send until it has credit. That keeps one slow
// stream from stalling the connection in either direction: an upload to a
// slow disk in the guest no longer blocks the agent's read loop, and a
// slow browser on a preview or archive download no longer makes the host
// reset the stream. Each frame costs its payload plus frameCost, so a
// stream of tiny frames is bounded too.
var streamWindow = 2 << 20

const frameCost = 64

// ErrStreamOverflow means a client stream's reader fell too far behind and
// the stream was reset.
var ErrStreamOverflow = errors.New("stream reset: reader fell too far behind")

// Mux multiplexes frames over one connection. A client mux allocates stream
// ids. A server mux accepts them and calls onStream for each new one.
type Mux struct {
	bw      *bufio.Writer
	writeMu sync.Mutex
	mu      sync.Mutex
	streams map[uint32]*Stream
	// highest is the largest stream id a server mux has seen. Client ids
	// only grow, so an unknown id at or below it belongs to a stream that
	// already closed. This replaces a set of closed ids that grew forever.
	highest  uint32
	onStream func(*Stream)
	client   bool
	next     uint32
	done     chan struct{}
	err      error
	// Queue limits for client streams, copied from maxQueuedBytes and
	// maxQueuedFrames when the mux is made.
	maxBytes  int
	maxFrames int
	// window is the per-stream window, or 0 when the peer does not speak
	// flow control.
	window int
}

// Stream is one multiplexed conversation.
type Stream struct {
	id     uint32
	mux    *Mux
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once

	// A server stream hands frames over on ch, which blocks the read loop
	// when full; that backpressure is what keeps a fast uploader from
	// outrunning a slow disk in the guest. A client stream queues in q
	// instead, up to the limits above, and never blocks the read loop.
	ch       chan Frame
	qmu      sync.Mutex
	q        []Frame
	qBytes   int
	qCost    int
	ready    chan struct{}
	overflow bool
	// consumed is what the reader has taken since the last grant.
	consumed int

	// credit is what this side may still send; it can go negative by one
	// frame. creditc is signalled when the peer grants more.
	cmu     sync.Mutex
	credit  int
	creditc chan struct{}
}

// NewMux wraps w. client muxes allocate stream ids; server muxes do not.
func NewMux(w io.Writer, client bool) *Mux {
	return &Mux{
		bw:        bufio.NewWriterSize(w, 64<<10),
		streams:   map[uint32]*Stream{},
		client:    client,
		done:      make(chan struct{}),
		maxBytes:  maxQueuedBytes,
		maxFrames: maxQueuedFrames,
	}
}

// EnableWindow turns on flow control for streams made from now on. Call it
// before the first stream exists, once both ends have agreed to it.
func (m *Mux) EnableWindow() {
	m.mu.Lock()
	m.window = streamWindow
	m.mu.Unlock()
}

// Done is closed when the read loop stops.
func (m *Mux) Done() <-chan struct{} { return m.done }

// ReadLoop reads frames until the connection fails. It does not return otherwise.
func (m *Mux) ReadLoop(r io.Reader) {
	defer m.fail(io.EOF)
	for {
		f, err := ReadFrame(r)
		if err != nil {
			m.fail(err)
			return
		}
		if f.Stream == 0 {
			// The host asks for flow control before it opens any stream.
			if f.Type == MsgWindow && !m.client {
				m.EnableWindow()
			}
			continue
		}
		m.mu.Lock()
		s, ok := m.streams[f.Stream]
		if !ok {
			if m.client || m.onStream == nil || f.Stream <= m.highest || f.Type == MsgWindow {
				m.mu.Unlock()
				continue
			}
			m.highest = f.Stream
			s = newStream(m, f.Stream)
			m.streams[f.Stream] = s
			go m.onStream(s)
		}
		m.mu.Unlock()
		if f.Type == MsgWindow {
			s.grant(f.Data)
			continue
		}
		s.deliver(f)
	}
}

// Open allocates a client stream. It is not used by the server.
func (m *Mux) Open() (*Stream, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.done:
		return nil, ErrClosed
	default:
	}
	m.next++
	if m.next == 0 {
		m.next = 1
	}
	s := newStream(m, m.next)
	m.streams[m.next] = s
	return s, nil
}

// Send writes one frame and flushes it.
func (m *Mux) Send(stream uint32, typ uint8, data []byte) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	select {
	case <-m.done:
		return ErrClosed
	default:
	}
	if err := WriteFrame(m.bw, stream, typ, data); err != nil {
		return err
	}
	return m.bw.Flush()
}

func (m *Mux) remove(id uint32) {
	m.mu.Lock()
	s := m.streams[id]
	delete(m.streams, id)
	m.mu.Unlock()
	if s != nil {
		s.cancel()
	}
}

func (m *Mux) fail(err error) {
	m.mu.Lock()
	if m.err != nil {
		m.mu.Unlock()
		return
	}
	m.err = err
	close(m.done)
	streams := make([]*Stream, 0, len(m.streams))
	for _, s := range m.streams {
		streams = append(streams, s)
	}
	m.mu.Unlock()
	for _, s := range streams {
		s.cancel()
	}
}

func newStream(m *Mux, id uint32) *Stream {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Stream{id: id, mux: m, ctx: ctx, cancel: cancel, credit: m.window, creditc: make(chan struct{}, 1)}
	// A server stream without flow control keeps the old blocking hand-off,
	// which is the only backpressure an older host gets.
	if m.client || m.window > 0 {
		s.ready = make(chan struct{}, 1)
	} else {
		s.ch = make(chan Frame, 64)
	}
	return s
}

func cost(f Frame) int { return len(f.Data) + frameCost }

// grant adds credit the peer sent in a MsgWindow frame.
func (s *Stream) grant(data []byte) {
	if len(data) != 4 {
		return
	}
	n := int(binary.BigEndian.Uint32(data))
	s.cmu.Lock()
	s.credit += n
	if s.credit > 4*s.mux.window {
		// A peer may not grant without bound; this caps what a confused
		// or hostile one can make us queue on its side.
		s.credit = 4 * s.mux.window
	}
	s.cmu.Unlock()
	select {
	case s.creditc <- struct{}{}:
	default:
	}
}

// waitCredit blocks until this stream may send a frame of the given cost.
func (s *Stream) waitCredit(c int) error {
	for {
		s.cmu.Lock()
		if s.credit > 0 {
			s.credit -= c
			s.cmu.Unlock()
			return nil
		}
		s.cmu.Unlock()
		select {
		case <-s.creditc:
		case <-s.ctx.Done():
			return ErrClosed
		case <-s.mux.done:
			return ErrClosed
		}
	}
}

// queueLimit reports whether a queue of this size is over what the peer
// may send.
func (s *Stream) overLimit(frames, bytes, cost int) bool {
	if w := s.mux.window; w > 0 {
		// The peer may overshoot by one frame of at most MaxPayload.
		return cost > w+MaxPayload+frameCost
	}
	return frames >= s.mux.maxFrames || bytes > s.mux.maxBytes
}

func (s *Stream) deliver(f Frame) {
	if f.Type == MsgKill {
		s.cancel()
	}
	if s.ready == nil {
		select {
		case s.ch <- f:
		case <-s.ctx.Done():
		}
		return
	}
	s.qmu.Lock()
	if s.overflow {
		s.qmu.Unlock()
		return
	}
	if s.overLimit(len(s.q)+1, s.qBytes+len(f.Data), s.qCost+cost(f)) {
		s.overflow = true
		s.q, s.qBytes, s.qCost = nil, 0, 0
		s.qmu.Unlock()
		// Reset the stream: the reader sees ErrStreamOverflow and the peer
		// is told to stop. Send can wait on the connection, so it runs off
		// the read loop.
		s.cancel()
		go s.Close()
		return
	}
	s.q = append(s.q, f)
	s.qBytes += len(f.Data)
	s.qCost += cost(f)
	s.qmu.Unlock()
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// pop takes the next queued frame and, with flow control, grants the peer
// credit for what has been read.
func (s *Stream) pop() (Frame, bool, error) {
	s.qmu.Lock()
	if s.overflow {
		s.qmu.Unlock()
		return Frame{}, false, ErrStreamOverflow
	}
	if len(s.q) == 0 {
		s.qmu.Unlock()
		return Frame{}, false, nil
	}
	f := s.q[0]
	s.q[0] = Frame{}
	s.q = s.q[1:]
	s.qBytes -= len(f.Data)
	s.qCost -= cost(f)
	if len(s.q) == 0 {
		s.q = nil
	}
	grant := 0
	if w := s.mux.window; w > 0 {
		s.consumed += cost(f)
		if s.consumed >= w/4 {
			grant, s.consumed = s.consumed, 0
		}
	}
	s.qmu.Unlock()
	if grant > 0 {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(grant))
		_ = s.mux.Send(s.id, MsgWindow, b[:])
	}
	return f, true, nil
}

// Recv waits for the next frame.
func (s *Stream) Recv(ctx context.Context) (Frame, error) {
	if s.ready != nil {
		return s.recvQueued(ctx)
	}
	select {
	case f := <-s.ch:
		return f, nil
	case <-ctx.Done():
		return Frame{}, ctx.Err()
	case <-s.ctx.Done():
		select {
		case f := <-s.ch:
			return f, nil
		default:
			return Frame{}, ErrClosed
		}
	case <-s.mux.done:
		select {
		case f := <-s.ch:
			return f, nil
		default:
			return Frame{}, ErrClosed
		}
	}
}

func (s *Stream) recvQueued(ctx context.Context) (Frame, error) {
	for {
		if f, ok, err := s.pop(); err != nil || ok {
			return f, err
		}
		select {
		case <-s.ready:
		case <-ctx.Done():
			return Frame{}, ctx.Err()
		case <-s.ctx.Done():
			// Frames that arrived before the close are still delivered.
			if f, ok, err := s.pop(); err != nil || ok {
				return f, err
			}
			return Frame{}, ErrClosed
		case <-s.mux.done:
			if f, ok, err := s.pop(); err != nil || ok {
				return f, err
			}
			return Frame{}, ErrClosed
		}
	}
}

// Send writes a frame on this stream. With flow control it waits until the
// peer has room for it. Kill frames never wait.
func (s *Stream) Send(typ uint8, data []byte) error {
	if s.mux.window > 0 && typ != MsgKill && typ != MsgWindow {
		if err := s.waitCredit(len(data) + frameCost); err != nil {
			return err
		}
	}
	return s.mux.Send(s.id, typ, data)
}

// Close signals the peer and forgets the stream.
func (s *Stream) Close() {
	s.once.Do(func() {
		s.cancel()
		_ = s.mux.Send(s.id, MsgKill, nil)
		s.mux.remove(s.id)
	})
}
