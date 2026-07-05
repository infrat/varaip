package vara

import (
	"context"
	"sync"
)

// flowControl implements a high/low watermark gate over VARA's reported TX
// queue depth (BUFFER). It provides hysteresis so the sender stops feeding the
// modem once the queue exceeds the high watermark and only resumes once it
// drains below the low watermark. This bounds bufferbloat on the slow radio
// link and lets TCP self-clock.
type flowControl struct {
	mu     sync.Mutex
	buffer int
	high   int
	low    int
	gated  bool
	change chan struct{} // closed and replaced whenever state may have changed
}

func newFlowControl(high, low int) *flowControl {
	if low < 0 {
		low = 0
	}
	if high < low {
		high = low
	}
	return &flowControl{high: high, low: low, change: make(chan struct{})}
}

// set records an absolute BUFFER value reported by the modem.
func (f *flowControl) set(n int) {
	f.mu.Lock()
	f.buffer = n
	f.recompute()
	f.mu.Unlock()
}

// add increments the local estimate of the modem queue after writing n bytes.
// BUFFER reports are periodic, so the local estimate keeps the gate responsive
// between reports.
func (f *flowControl) add(n int) {
	f.mu.Lock()
	f.buffer += n
	f.recompute()
	f.mu.Unlock()
}

// recompute updates the gate with hysteresis and wakes any waiters. Must be
// called with the mutex held.
func (f *flowControl) recompute() {
	switch {
	case f.buffer > f.high:
		f.gated = true
	case f.buffer < f.low:
		f.gated = false
	}
	close(f.change)
	f.change = make(chan struct{})
}

// buffered returns the current buffer estimate.
func (f *flowControl) buffered() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buffer
}

// waitSendable blocks while the gate is closed, returning nil once sending is
// permitted or the context error if ctx is cancelled first.
func (f *flowControl) waitSendable(ctx context.Context) error {
	for {
		f.mu.Lock()
		if !f.gated {
			f.mu.Unlock()
			return nil
		}
		ch := f.change
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}
