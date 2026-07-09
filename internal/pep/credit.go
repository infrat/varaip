package pep

import "sync"

// creditGate is a per-stream send window measured in bytes. A sender must
// acquire credit before emitting DATA for a stream; the receiver replenishes the
// window with CREDIT deltas as it drains bytes into the local destination. This
// couples each stream's on-air send rate to how fast the remote application is
// actually consuming it (end-to-end backpressure), independent of the aggregate
// BUFFER watermark gate. It is safe for concurrent use.
type creditGate struct {
	mu     sync.Mutex
	cond   *sync.Cond
	avail  int64
	closed bool
}

// newCreditGate seeds the window with the initial per-stream credit implied by
// OPEN, so the originator can start sending without an air round-trip.
func newCreditGate(initial int64) *creditGate {
	g := &creditGate{avail: initial}
	g.cond = sync.NewCond(&g.mu)
	return g
}

// add returns credit to the window (an incoming CREDIT delta or a refund of
// reserved-but-unused credit) and wakes a waiting sender.
func (g *creditGate) add(n int64) {
	if n <= 0 {
		return
	}
	g.mu.Lock()
	g.avail += n
	g.cond.Signal()
	g.mu.Unlock()
}

// close permanently unblocks acquire; used when the stream is torn down so a
// sender parked on an empty window does not leak.
func (g *creditGate) close() {
	g.mu.Lock()
	g.closed = true
	g.cond.Broadcast()
	g.mu.Unlock()
}

// acquire blocks until credit is available or the gate is closed. It reserves up
// to max bytes and returns the amount reserved; ok is false only if the gate was
// closed. The caller must refund (via add) any reserved credit it does not use.
func (g *creditGate) acquire(max int) (int, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for g.avail <= 0 && !g.closed {
		g.cond.Wait()
	}
	if g.closed {
		return 0, false
	}
	n := int64(max)
	if n > g.avail {
		n = g.avail
	}
	g.avail -= n
	return int(n), true
}
