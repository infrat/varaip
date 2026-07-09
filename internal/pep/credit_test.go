package pep

import (
	"testing"
	"time"
)

// TestCreditGateReserveAndRefill checks that acquire never grants more than is
// available or more than the requested max, and that add reopens the window.
func TestCreditGateReserveAndRefill(t *testing.T) {
	g := newCreditGate(100)

	if n, ok := g.acquire(40); !ok || n != 40 {
		t.Fatalf("acquire(40) = (%d, %v), want (40, true)", n, ok)
	}
	// 60 left; a request for 100 is capped at the available 60.
	if n, ok := g.acquire(100); !ok || n != 60 {
		t.Fatalf("acquire(100) = (%d, %v), want (60, true)", n, ok)
	}

	// Window is now empty; a waiter must block until add() replenishes it.
	done := make(chan int, 1)
	go func() {
		n, ok := g.acquire(50)
		if !ok {
			done <- -1
			return
		}
		done <- n
	}()

	select {
	case <-done:
		t.Fatal("acquire returned while the window was empty")
	case <-time.After(50 * time.Millisecond):
	}

	g.add(30)
	select {
	case n := <-done:
		if n != 30 {
			t.Fatalf("acquire after add(30) = %d, want 30", n)
		}
	case <-time.After(time.Second):
		t.Fatal("acquire did not wake after add")
	}
}

// TestCreditGateCloseUnblocks checks that close releases a parked sender with
// ok == false so the pump goroutine cannot leak on teardown.
func TestCreditGateCloseUnblocks(t *testing.T) {
	g := newCreditGate(0)

	done := make(chan bool, 1)
	go func() {
		_, ok := g.acquire(10)
		done <- ok
	}()

	select {
	case <-done:
		t.Fatal("acquire returned before the window opened or closed")
	case <-time.After(50 * time.Millisecond):
	}

	g.close()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("acquire on a closed gate returned ok == true")
		}
	case <-time.After(time.Second):
		t.Fatal("acquire did not wake after close")
	}

	// A closed gate keeps returning ok == false.
	if _, ok := g.acquire(10); ok {
		t.Fatal("acquire on a closed gate returned ok == true")
	}
}

// TestStreamCreditResidualFlush covers the flow-control deadlock fix: bytes
// drained below the hysteresis threshold are withheld by noteDrained (to batch
// CREDIT and avoid a turnaround storm), but must still be released by
// flushDrained once the deliver loop catches up — otherwise a peer sender
// blocked on those last bytes hangs forever, the stall seen under --profile bulk.
func TestStreamCreditResidualFlush(t *testing.T) {
	sc := &streamConn{p: &PEP{creditThreshold: 100}}

	// Below the threshold: no inline grant.
	if d := sc.noteDrained(60); d != 0 {
		t.Fatalf("noteDrained(60) with threshold 100 = %d, want 0 (below threshold)", d)
	}
	// The idle flush must release the withheld residual so the sender resumes.
	if d := sc.flushDrained(); d != 60 {
		t.Fatalf("flushDrained residual = %d, want 60", d)
	}
	// A flush resets the counter; a second flush grants nothing.
	if d := sc.flushDrained(); d != 0 {
		t.Fatalf("flushDrained after reset = %d, want 0", d)
	}
	// Crossing the threshold still grants inline and resets the counter, leaving
	// the next sub-threshold remainder for a later flush.
	if d := sc.noteDrained(140); d != 140 {
		t.Fatalf("noteDrained(140) = %d, want 140 (threshold crossed)", d)
	}
	if d := sc.noteDrained(30); d != 0 {
		t.Fatalf("noteDrained(30) after reset = %d, want 0", d)
	}
	if d := sc.flushDrained(); d != 30 {
		t.Fatalf("flushDrained residual = %d, want 30", d)
	}
}
