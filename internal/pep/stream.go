package pep

import (
	"errors"
	"io"
	"net"
	"sync"

	"varaip/internal/mux"
)

// streamConn binds one mux stream to a local net.Conn. For re-originated
// streams the conn is attached asynchronously (the dial happens off the receive
// path); inbound items that arrive before the dial completes wait in the
// delivery queue until the conn is ready.
type streamConn struct {
	id uint16
	st *mux.Stream
	p  *PEP

	send *creditGate // outbound send window, granted by the peer

	ready     chan struct{} // closed once conn is attached (pre-closed for terminator)
	readyOnce sync.Once     // guards ready against a double close

	mu          sync.Mutex
	cond        *sync.Cond    // signals the deliver loop of new items or teardown
	conn        net.Conn      // nil until attached (re-originator)
	inQueue     []inboundItem // ordered inbound items awaiting the local conn
	recvDrained int64         // inbound bytes drained since the last CREDIT grant
	closing     bool          // deliver loop should stop once the queue is drained
	hard        bool          // abortive teardown: discard the queue and stop now
}

// inboundItem is one ordered element of a stream's inbound delivery queue:
// either application data to write to the local conn, or a remote half-close
// (FIN) to apply after all preceding data has been written.
type inboundItem struct {
	data []byte // application bytes to write; nil for a FIN marker
	fin  bool   // true => apply the remote half-close after preceding data
}

// halfCloser is implemented by gonet.TCPConn to signal a local FIN.
type halfCloser interface{ CloseWrite() error }

// register records a new stream and starts its inbound deliver loop. It returns
// nil if the id is already in use, which the caller treats as a protocol error.
func (p *PEP) register(id uint16, st *mux.Stream, conn net.Conn) *streamConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.streams[id]; exists {
		return nil
	}
	sc := &streamConn{
		id:    id,
		st:    st,
		p:     p,
		conn:  conn,
		send:  newCreditGate(p.initCredit),
		ready: make(chan struct{}),
	}
	sc.cond = sync.NewCond(&sc.mu)
	if conn != nil {
		sc.markReady() // terminator: the conn exists from the outset
	}
	p.streams[id] = sc
	go p.deliverLoop(sc)
	return sc
}

// nextID allocates the next stream id in this endpoint's parity class under the
// registry lock, so it cannot race a concurrent ResetSession restarting the
// allocator or another originating connection.
func (p *PEP) nextID() uint16 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.alloc.Next()
}

// lookup returns the stream for id, or nil if unknown.
func (p *PEP) lookup(id uint16) *streamConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.streams[id]
}

// remove deletes a stream from the registry.
func (p *PEP) remove(id uint16) {
	p.mu.Lock()
	delete(p.streams, id)
	p.mu.Unlock()
}

// attach installs the dialed conn and releases the deliver loop, which then
// flushes any inbound items queued while the dial was in flight.
func (sc *streamConn) attach(conn net.Conn) {
	sc.mu.Lock()
	sc.conn = conn
	sc.mu.Unlock()
	sc.markReady()
}

// markReady unblocks the deliver loop's wait for an attached conn. It is safe to
// call more than once (attach on success, shutdown on a pre-attach abort).
func (sc *streamConn) markReady() {
	sc.readyOnce.Do(func() { close(sc.ready) })
}

// enqueue appends an inbound item for the deliver loop and wakes it, dropping
// the item if the stream is already tearing down. The receive goroutine never
// blocks here: the peer's credit window bounds how much undrained data can queue.
func (sc *streamConn) enqueue(it inboundItem) {
	sc.mu.Lock()
	if sc.closing || sc.hard {
		sc.mu.Unlock()
		return
	}
	sc.inQueue = append(sc.inQueue, it)
	sc.cond.Signal()
	sc.mu.Unlock()
}

// closeWrite propagates a remote FIN to the local conn as a half-close. The
// deliver loop only runs after the conn is attached, so it is never nil here.
func (sc *streamConn) closeWrite() {
	if hc, ok := sc.conn.(halfCloser); ok {
		_ = hc.CloseWrite()
	}
}

// fire applies a stream state event under the stream lock and reports whether it
// was legal and whether the stream is now fully closed. Serialising transitions
// keeps the state machine consistent across the pump, receive, and deliver
// goroutines.
func (sc *streamConn) fire(ev mux.Event) (fired, closed bool) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if err := sc.st.Fire(ev); err != nil {
		return false, false
	}
	return true, sc.st.Closed()
}

// noteDrained accumulates bytes drained into the local conn and returns a CREDIT
// delta to grant once the hysteresis threshold is crossed, else 0. The caller
// must not hold sc.mu.
func (sc *streamConn) noteDrained(n int) uint32 {
	if n <= 0 {
		return 0
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.recvDrained += int64(n)
	if sc.recvDrained < sc.p.creditThreshold {
		return 0
	}
	delta := sc.recvDrained
	sc.recvDrained = 0
	return uint32(delta)
}

// flushDrained returns all residual drained bytes as a CREDIT delta, ignoring
// the hysteresis threshold, and resets the counter. It releases the tail of a
// transfer so a peer sender is never left waiting on a withheld window update.
func (sc *streamConn) flushDrained() uint32 {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.recvDrained <= 0 {
		return 0
	}
	delta := sc.recvDrained
	sc.recvDrained = 0
	return uint32(delta)
}

// deliverLoop is the per-stream inbound writer. It runs on its own goroutine so
// a blocking local conn.Write never stalls the shared VARA receive path — which
// would freeze CREDIT and every other stream, the head-of-line block that
// deadlocked chatty bidirectional flows. It drains the ordered queue into the
// local conn, grants CREDIT as bytes are accepted, and on catching up flushes
// any residual CREDIT so a peer sender never hangs on a withheld window update.
func (p *PEP) deliverLoop(sc *streamConn) {
	select {
	case <-sc.ready:
	case <-p.ctx.Done():
		return
	}
	for {
		items, closing, hard := sc.nextBatch()
		if hard {
			return // shutdown owns conn.Close; hardTeardown owns the registry
		}
		if !p.writeBatch(sc, items) {
			return // local write failed or teardown began; cleanup is owned elsewhere
		}
		p.flushCredit(sc)
		if closing {
			_ = sc.conn.Close()
			p.remove(sc.id)
			return
		}
	}
}

// nextBatch blocks until inbound items are available or teardown is signalled,
// then atomically takes the whole queue along with the teardown flags.
func (sc *streamConn) nextBatch() (items []inboundItem, closing, hard bool) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for len(sc.inQueue) == 0 && !sc.closing && !sc.hard {
		sc.cond.Wait()
	}
	items = sc.inQueue
	sc.inQueue = nil
	return items, sc.closing, sc.hard
}

// writeBatch writes one drained batch to the local conn, granting credit as
// bytes are accepted and applying a FIN as a half-close. It returns false when
// the deliver loop must stop: a genuine local write error (which it reports via
// abort) or a teardown already in progress (whose owner handles cleanup).
func (p *PEP) writeBatch(sc *streamConn, items []inboundItem) bool {
	for _, it := range items {
		if it.fin {
			sc.closeWrite()
			continue
		}
		n, err := sc.conn.Write(it.data)
		if n > 0 {
			p.grantCredit(sc, n)
		}
		if err == nil {
			continue
		}
		sc.mu.Lock()
		stopping := sc.closing || sc.hard
		sc.mu.Unlock()
		if !stopping {
			p.log.Debug("pep: local write failed", "sid", sc.id, "err", err)
			p.abort(sc)
		}
		return false
	}
	return true
}

// pump reads application bytes from the local conn and forwards them as DATA
// messages until the local side closes (FIN) or errors, then signals the peer.
// A clean end-of-stream (EOF) maps to CLOSE (half-close); any other read error
// — a local RST/hard abort, or the conn being closed under it on session loss —
// maps to RESET. It may only send while it holds credit, so a slow remote
// reader throttles it without unbounded buffering.
func (p *PEP) pump(sc *streamConn) {
	buf := make([]byte, p.mtu)
	for {
		grant, ok := sc.send.acquire(p.mtu)
		if !ok {
			return // stream torn down; teardown handles cleanup
		}
		n, err := sc.conn.Read(buf[:grant])
		if n > 0 {
			if werr := p.link.WriteMux(mux.Data(sc.id, buf[:n])); werr != nil {
				p.log.Debug("pep: link write failed", "sid", sc.id, "err", werr)
				p.abort(sc)
				return
			}
		}
		if n < grant {
			sc.send.add(int64(grant - n)) // refund reserved-but-unused credit
		}
		if err != nil {
			p.pumpExit(sc, err)
			return
		}
	}
}

// pumpExit maps a terminal local-conn read error to a peer signal: a clean
// end-of-stream (EOF) is a half-close (CLOSE); any other error — a local
// RST/hard abort, or the conn closed under the pump on session loss — is a
// RESET.
func (p *PEP) pumpExit(sc *streamConn, err error) {
	if errors.Is(err, io.EOF) {
		p.localClose(sc)
		return
	}
	p.abort(sc)
}

// localClose handles the local half-close (the local app sent FIN): it emits a
// CLOSE and, if the remote already closed, finalizes the stream once its inbound
// queue has drained.
func (p *PEP) localClose(sc *streamConn) {
	fired, closed := sc.fire(mux.EventLocalClose)
	if !fired {
		return // already closed/reset; nothing to do
	}
	_ = p.link.WriteMux(mux.Close(sc.id))
	if closed {
		p.finalizeGraceful(sc)
	}
}

// onData queues an incoming DATA payload for the stream's deliver loop, which
// writes it to the local conn and grants credit off the shared receive path. The
// payload is copied because the decoder's frame buffer is handed to that loop.
func (p *PEP) onData(m mux.Message) {
	sc := p.lookup(m.SID)
	if sc == nil {
		return
	}
	sc.enqueue(inboundItem{data: append([]byte(nil), m.Payload...)})
}

// onCredit reopens a stream's send window by the granted delta.
func (p *PEP) onCredit(m mux.Message) {
	sc := p.lookup(m.SID)
	if sc == nil {
		return
	}
	sc.send.add(int64(m.Credit))
}

// grantCredit emits a CREDIT delta to the peer once enough bytes have drained
// into the local conn to cross the hysteresis threshold.
func (p *PEP) grantCredit(sc *streamConn, drained int) {
	delta := sc.noteDrained(drained)
	if delta == 0 {
		return
	}
	if err := p.link.WriteMux(mux.Credit(sc.id, delta)); err != nil {
		p.log.Debug("pep: credit write failed", "sid", sc.id, "err", err)
	}
}

// flushCredit grants any residual drained bytes still below the hysteresis
// threshold. The deliver loop calls it on catching up so a peer sender blocked
// on its send window is never left waiting for a CREDIT the threshold withheld —
// the flow-control deadlock that stalled chatty services under the bulk profile.
func (p *PEP) flushCredit(sc *streamConn) {
	delta := sc.flushDrained()
	if delta == 0 {
		return
	}
	if err := p.link.WriteMux(mux.Credit(sc.id, delta)); err != nil {
		p.log.Debug("pep: credit flush failed", "sid", sc.id, "err", err)
	}
}

// onClose handles a remote half-close: it queues a FIN so the deliver loop
// half-closes the local conn after all preceding data, and — if the local side
// already closed — finalizes the stream once that queue has drained.
func (p *PEP) onClose(m mux.Message) {
	sc := p.lookup(m.SID)
	if sc == nil {
		return
	}
	fired, closed := sc.fire(mux.EventRemoteClose)
	if !fired {
		return
	}
	sc.enqueue(inboundItem{fin: true})
	if closed {
		p.finalizeGraceful(sc)
	}
}

// onReset aborts a stream in response to a RESET from the peer.
func (p *PEP) onReset(m mux.Message) {
	sc := p.lookup(m.SID)
	if sc == nil {
		return
	}
	sc.fire(mux.EventReset)
	p.hardTeardown(sc)
}

// abort tears a stream down locally and tells the peer with a RESET.
func (p *PEP) abort(sc *streamConn) {
	fired, _ := sc.fire(mux.EventReset)
	if !fired {
		return // already terminal
	}
	_ = p.link.WriteMux(mux.Reset(sc.id, mux.ReasonLocalAbort))
	p.hardTeardown(sc)
}

// finalizeGraceful marks a cleanly closed stream (both halves closed) for
// teardown once its inbound queue has fully drained: the deliver loop performs
// the conn.Close and registry removal so no queued inbound bytes are truncated.
// Idempotent.
func (p *PEP) finalizeGraceful(sc *streamConn) {
	sc.mu.Lock()
	if sc.closing || sc.hard {
		sc.mu.Unlock()
		return
	}
	sc.closing = true
	sc.cond.Signal()
	sc.mu.Unlock()
	sc.send.close() // unblock a pump parked on an empty credit window
}

// hardTeardown aborts a stream immediately: it stops the deliver loop, closes
// the local conn (unblocking any parked write or read), and forgets the stream.
// Idempotent.
func (p *PEP) hardTeardown(sc *streamConn) {
	sc.shutdown()
	p.remove(sc.id)
}

// shutdown flags the deliver loop to stop at once, closes the local conn to
// unblock a parked write or read, releases a pre-attach deliver loop, and closes
// the send gate. It does not touch the registry. Idempotent.
func (sc *streamConn) shutdown() {
	sc.mu.Lock()
	if sc.hard {
		sc.mu.Unlock()
		return
	}
	sc.hard = true
	sc.closing = true
	conn := sc.conn
	sc.cond.Signal()
	sc.mu.Unlock()
	sc.markReady() // release a deliver loop still waiting for attach
	sc.send.close()
	if conn != nil {
		_ = conn.Close()
	}
}
