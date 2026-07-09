package mux

import "errors"

// State is a per-stream lifecycle state. Each stream is a bidirectional byte
// pipe with independent half-close in each direction, mirroring TCP's FIN
// semantics so the split preserves end-to-end close behaviour.
type State int

// Stream states. See the state diagram in docs/mux-protocol.md.
const (
	StateIdle         State = iota // no OPEN seen yet
	StateOpen                      // OPEN sent/received, dial pending
	StateEstablished               // both directions open
	StateLocalClosed               // local FIN sent, remote still open
	StateRemoteClosed              // remote FIN received, local still open
	StateClosed                    // both directions closed or reset
)

// Event drives a stream state transition.
type Event int

// Stream events.
const (
	EventOpen        Event = iota // OPEN sent (originator) or received (re-originator)
	EventDialOK                   // re-originator dialled dst successfully
	EventDialFail                 // re-originator dial failed (peer will RESET)
	EventLocalClose               // local side half-closed (send CLOSE)
	EventRemoteClose              // remote side half-closed (recv CLOSE)
	EventReset                    // RESET in any state
)

// ErrInvalidTransition is returned by Fire for an event that is not legal in
// the stream's current state.
var ErrInvalidTransition = errors.New("mux: invalid state transition")

// transitions is the table-driven state machine: transitions[state][event]
// gives the resulting state. A missing entry is an illegal transition.
var transitions = map[State]map[Event]State{
	StateIdle: {
		EventOpen:  StateOpen,
		EventReset: StateClosed,
	},
	StateOpen: {
		EventDialOK:   StateEstablished,
		EventDialFail: StateClosed,
		EventReset:    StateClosed,
	},
	StateEstablished: {
		EventLocalClose:  StateLocalClosed,
		EventRemoteClose: StateRemoteClosed,
		EventReset:       StateClosed,
	},
	StateLocalClosed: {
		EventRemoteClose: StateClosed,
		EventReset:       StateClosed,
	},
	StateRemoteClosed: {
		EventLocalClose: StateClosed,
		EventReset:      StateClosed,
	},
	StateClosed: {}, // terminal
}

// Stream tracks the lifecycle state of a single multiplexed stream. It is pure
// bookkeeping: it owns no sockets and performs no I/O.
type Stream struct {
	ID    uint16
	state State
}

// NewStream returns a stream in the idle state with the given id.
func NewStream(id uint16) *Stream {
	return &Stream{ID: id, state: StateIdle}
}

// State returns the stream's current state.
func (s *Stream) State() State { return s.state }

// Closed reports whether the stream has reached its terminal state.
func (s *Stream) Closed() bool { return s.state == StateClosed }

// Fire applies an event, advancing the state machine. It returns
// ErrInvalidTransition (leaving the state unchanged) if the event is not legal
// in the current state.
func (s *Stream) Fire(ev Event) error {
	next, ok := transitions[s.state][ev]
	if !ok {
		return ErrInvalidTransition
	}
	s.state = next
	return nil
}

// String renders a state name for readable test output and logs.
func (s State) String() string {
	switch s {
	case StateIdle:
		return "idle"
	case StateOpen:
		return "open"
	case StateEstablished:
		return "established"
	case StateLocalClosed:
		return "local-closed"
	case StateRemoteClosed:
		return "remote-closed"
	case StateClosed:
		return "closed"
	default:
		return "unknown"
	}
}

// String renders an event name for readable test output and logs.
func (e Event) String() string {
	switch e {
	case EventOpen:
		return "open"
	case EventDialOK:
		return "dial-ok"
	case EventDialFail:
		return "dial-fail"
	case EventLocalClose:
		return "local-close"
	case EventRemoteClose:
		return "remote-close"
	case EventReset:
		return "reset"
	default:
		return "unknown"
	}
}
