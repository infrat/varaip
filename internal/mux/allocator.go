package mux

// Allocator hands out stream ids partitioned by parity so the two ends of a
// point-to-point link never collide when opening streams concurrently, with no
// negotiation round-trip on the high-latency link.
//
// The caller side (--connect) allocates odd ids; the listener side (--listen)
// allocates even ids. Id 0 is reserved for session-level control (RAW/PING/
// PONG) and is never handed out.
type Allocator struct {
	odd  bool
	next uint16
}

// NewAllocator returns an allocator. Pass odd=true on the caller (--connect)
// side and odd=false on the listener (--listen) side.
func NewAllocator(odd bool) *Allocator {
	a := &Allocator{odd: odd}
	a.Reset()
	return a
}

// Next returns the next stream id in this allocator's parity class, skipping 0
// and wrapping around the 16-bit space (which reuses ids only after the whole
// class is exhausted).
func (a *Allocator) Next() uint16 {
	id := a.next
	a.next += 2
	if a.next == 0 { // even class wrapped past 65534 to 0 (reserved)
		a.next = 2
	}
	return id
}

// Reset restarts allocation at the first id of the parity class. Call it at a
// new VARA session boundary, mirroring hdrcomp's per-session state reset.
func (a *Allocator) Reset() {
	if a.odd {
		a.next = 1
	} else {
		a.next = 2
	}
}
