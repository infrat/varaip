package mux

import (
	"errors"
	"testing"
)

func TestStreamHappyPathLocalThenRemoteClose(t *testing.T) {
	s := NewStream(3)
	steps := []struct {
		ev   Event
		want State
	}{
		{EventOpen, StateOpen},
		{EventDialOK, StateEstablished},
		{EventLocalClose, StateLocalClosed},
		{EventRemoteClose, StateClosed},
	}
	for _, st := range steps {
		if err := s.Fire(st.ev); err != nil {
			t.Fatalf("Fire(%v): %v", st.ev, err)
		}
		if s.State() != st.want {
			t.Fatalf("after %v: state = %v, want %v", st.ev, s.State(), st.want)
		}
	}
	if !s.Closed() {
		t.Fatal("stream should be Closed")
	}
}

func TestStreamRemoteThenLocalClose(t *testing.T) {
	s := NewStream(2)
	mustFire(t, s, EventOpen, StateOpen)
	mustFire(t, s, EventDialOK, StateEstablished)
	mustFire(t, s, EventRemoteClose, StateRemoteClosed)
	mustFire(t, s, EventLocalClose, StateClosed)
}

func TestStreamDialFail(t *testing.T) {
	s := NewStream(5)
	mustFire(t, s, EventOpen, StateOpen)
	mustFire(t, s, EventDialFail, StateClosed)
}

// TestStreamResetFromAnyState asserts a RESET always drives to Closed.
func TestStreamResetFromAnyState(t *testing.T) {
	reachable := []struct {
		name    string
		prepare []Event
	}{
		{"idle", nil},
		{"open", []Event{EventOpen}},
		{"established", []Event{EventOpen, EventDialOK}},
		{"local-closed", []Event{EventOpen, EventDialOK, EventLocalClose}},
		{"remote-closed", []Event{EventOpen, EventDialOK, EventRemoteClose}},
	}
	for _, rc := range reachable {
		s := NewStream(1)
		for _, ev := range rc.prepare {
			if err := s.Fire(ev); err != nil {
				t.Fatalf("%s prepare %v: %v", rc.name, ev, err)
			}
		}
		if err := s.Fire(EventReset); err != nil {
			t.Fatalf("%s reset: %v", rc.name, err)
		}
		if s.State() != StateClosed {
			t.Fatalf("%s: after reset state = %v, want closed", rc.name, s.State())
		}
	}
}

// TestStreamIllegalTransitions walks the full state×event matrix and asserts
// that exactly the table-defined transitions succeed and all others report
// ErrInvalidTransition without mutating state.
func TestStreamIllegalTransitions(t *testing.T) {
	allStates := []State{StateIdle, StateOpen, StateEstablished, StateLocalClosed, StateRemoteClosed, StateClosed}
	allEvents := []Event{EventOpen, EventDialOK, EventDialFail, EventLocalClose, EventRemoteClose, EventReset}
	for _, from := range allStates {
		for _, ev := range allEvents {
			s := &Stream{ID: 1, state: from}
			want, legal := transitions[from][ev]
			err := s.Fire(ev)
			if legal {
				if err != nil {
					t.Fatalf("%v/%v: unexpected err %v", from, ev, err)
				}
				if s.State() != want {
					t.Fatalf("%v/%v: state = %v, want %v", from, ev, s.State(), want)
				}
				continue
			}
			if !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("%v/%v: err = %v, want ErrInvalidTransition", from, ev, err)
			}
			if s.State() != from {
				t.Fatalf("%v/%v: illegal event mutated state to %v", from, ev, s.State())
			}
		}
	}
}

func TestClosedIsTerminal(t *testing.T) {
	s := &Stream{state: StateClosed}
	for _, ev := range []Event{EventOpen, EventDialOK, EventDialFail, EventLocalClose, EventRemoteClose, EventReset} {
		if err := s.Fire(ev); !errors.Is(err, ErrInvalidTransition) {
			t.Fatalf("closed + %v: err = %v, want ErrInvalidTransition", ev, err)
		}
	}
}

func mustFire(t *testing.T, s *Stream, ev Event, want State) {
	t.Helper()
	if err := s.Fire(ev); err != nil {
		t.Fatalf("Fire(%v): %v", ev, err)
	}
	if s.State() != want {
		t.Fatalf("after %v: state = %v, want %v", ev, s.State(), want)
	}
}
