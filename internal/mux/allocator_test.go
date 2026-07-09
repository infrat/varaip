package mux

import "testing"

func TestAllocatorParity(t *testing.T) {
	odd := NewAllocator(true)
	even := NewAllocator(false)
	for i := 0; i < 1000; i++ {
		o := odd.Next()
		e := even.Next()
		if o == 0 || o%2 != 1 {
			t.Fatalf("caller id %d is not a non-zero odd", o)
		}
		if e == 0 || e%2 != 0 {
			t.Fatalf("listener id %d is not a non-zero even", e)
		}
	}
}

// TestAllocatorNoCollisionAcrossEnds asserts the odd/even partition guarantees
// the two ends never hand out the same id.
func TestAllocatorNoCollisionAcrossEnds(t *testing.T) {
	odd := NewAllocator(true)
	even := NewAllocator(false)
	seen := make(map[uint16]bool)
	for i := 0; i < 2000; i++ {
		for _, id := range []uint16{odd.Next(), even.Next()} {
			if seen[id] {
				t.Fatalf("id %d handed out twice", id)
			}
			seen[id] = true
		}
	}
}

// TestAllocatorNoRepeatWithinClass asserts a single allocator does not repeat an
// id until the whole 16-bit parity class is exhausted.
func TestAllocatorNoRepeatWithinClass(t *testing.T) {
	// The odd class has 32768 ids (1..65535); the even class has 32767
	// (2..65534, since 0 is reserved).
	for _, tc := range []struct {
		odd   bool
		count int
	}{{true, 1 << 15}, {false, 1<<15 - 1}} {
		a := NewAllocator(tc.odd)
		seen := make(map[uint16]bool, tc.count)
		for i := 0; i < tc.count; i++ {
			id := a.Next()
			if id == 0 {
				t.Fatalf("odd=%v produced reserved id 0", tc.odd)
			}
			if seen[id] {
				t.Fatalf("odd=%v repeated id %d before class exhausted", tc.odd, id)
			}
			seen[id] = true
		}
	}
}

func TestAllocatorWrapSkipsZero(t *testing.T) {
	a := NewAllocator(false) // even class wraps through 0
	for i := 0; i < 1<<15+10; i++ {
		if id := a.Next(); id == 0 {
			t.Fatalf("even allocator handed out reserved id 0 at step %d", i)
		}
	}
}

func TestAllocatorReset(t *testing.T) {
	a := NewAllocator(true)
	first := a.Next()
	a.Next()
	a.Next()
	a.Reset()
	if got := a.Next(); got != first {
		t.Fatalf("after Reset first id = %d, want %d", got, first)
	}
}
