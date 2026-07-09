// Package mux implements the stream-multiplexing message layer that rides
// inside a single VARA data-port byte stream, on top of internal/framing.
//
// Layering:
//
//	VARA data port : reliable, ordered byte stream (per session)
//	  └─ framing   : 0xC5 | LEN(16) | payload | CRC-16   (internal/framing)
//	       └─ mux  : TYPE | SID(16 BE) | body            (this package)
//
// One framing frame carries exactly one mux message, so the mux layer repeats
// neither length nor checksum: framing already delimits messages and verifies
// integrity. Because VARA guarantees in-order, loss-free delivery within a
// session, the mux layer needs no sequence numbers, retransmission, or
// reordering of its own — it is a pure framing/routing layer over a reliable
// pipe, and (like internal/framing and internal/hdrcomp) performs no I/O.
//
// Header layout:
//
//	+--------+--------+--------+= = = = = = = = =+
//	| TYPE   | SID_HI | SID_LO | body (variable) |
//	+--------+--------+--------+= = = = = = = = =+
//	   1 byte     2 bytes (big-endian)    0..N
//
// SID 0x0000 is reserved for session-level control messages (RAW/PING/PONG)
// that are not tied to a stream.
package mux

import (
	"encoding/binary"
	"errors"
)

// Type is a mux message type tag (the first header byte).
type Type byte

// Message types. See docs/mux-protocol.md.
const (
	TypeOpen   Type = 0x01 // new stream: dstIP(4)|dstPort(2)|srcPort(2)
	TypeData   Type = 0x02 // live stream: raw application bytes
	TypeCredit Type = 0x03 // live stream: credit_delta(4) BE
	TypeClose  Type = 0x04 // live stream: half-close (FIN), empty body
	TypeReset  Type = 0x05 // live stream: reason(1)
	TypeRaw    Type = 0x06 // SID 0: one verbatim IP packet (passthrough lane)
	TypePing   Type = 0x10 // SID 0: nonce(4) keepalive
	TypePong   Type = 0x11 // SID 0: nonce(4) keepalive reply
)

// Reason is a RESET reason code.
type Reason byte

// RESET reason codes. See docs/mux-protocol.md#teardown-mapping.
const (
	ReasonUnspecified     Reason = 0x00
	ReasonRefused         Reason = 0x01 // re-originated dial refused
	ReasonDialTimeout     Reason = 0x02 // re-originated dial timed out
	ReasonLocalAbort      Reason = 0x03 // local RST / hard abort
	ReasonSessionTeardown Reason = 0x04 // VARA session teardown
)

// headerLen is the fixed mux header size: TYPE(1) + SID(2).
const headerLen = 3

// Decode errors.
var (
	ErrShort       = errors.New("mux: message shorter than header")
	ErrUnknownType = errors.New("mux: unknown message type")
	ErrBadLength   = errors.New("mux: invalid body length for type")
	ErrBadSID      = errors.New("mux: stream id violates type constraint")
)

// Message is a decoded mux message. Only the fields relevant to Type are
// populated by Decode and consulted by Encode.
type Message struct {
	Type Type
	SID  uint16

	// OPEN
	DstIP   [4]byte
	DstPort uint16
	SrcPort uint16

	Credit uint32 // CREDIT
	Reason Reason // RESET
	Nonce  uint32 // PING/PONG

	// DATA (application bytes) and RAW (one verbatim IP packet).
	Payload []byte
}

// Encode serializes the message into a single mux message ready to be placed
// in an internal/framing payload. It does not add length or CRC.
func (m Message) Encode() []byte {
	body := m.body()
	out := make([]byte, 0, headerLen+len(body))
	out = append(out, byte(m.Type), byte(m.SID>>8), byte(m.SID))
	return append(out, body...)
}

// body returns the type-specific body bytes for encoding.
func (m Message) body() []byte {
	switch m.Type {
	case TypeOpen:
		b := make([]byte, 8)
		copy(b[0:4], m.DstIP[:])
		binary.BigEndian.PutUint16(b[4:6], m.DstPort)
		binary.BigEndian.PutUint16(b[6:8], m.SrcPort)
		return b
	case TypeData, TypeRaw:
		return m.Payload
	case TypeCredit:
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, m.Credit)
		return b
	case TypeReset:
		return []byte{byte(m.Reason)}
	case TypePing, TypePong:
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, m.Nonce)
		return b
	default: // TypeClose and any empty-body type
		return nil
	}
}

// Decode parses one mux message (the payload of one framing frame). The
// returned Message owns its Payload (a fresh copy), so the caller may reuse the
// input buffer.
func Decode(msg []byte) (Message, error) {
	if len(msg) < headerLen {
		return Message{}, ErrShort
	}
	m := Message{Type: Type(msg[0]), SID: binary.BigEndian.Uint16(msg[1:3])}
	parse, ok := decoders[m.Type]
	if !ok {
		return Message{}, ErrUnknownType
	}
	if err := parse(&m, msg[headerLen:]); err != nil {
		return Message{}, err
	}
	return m, nil
}

// decodeFunc parses a type-specific body into m.
type decodeFunc func(m *Message, body []byte) error

// decoders maps each known type to its body parser, keeping Decode flat.
var decoders = map[Type]decodeFunc{
	TypeOpen:   decodeOpen,
	TypeData:   decodeData,
	TypeCredit: decodeCredit,
	TypeClose:  decodeClose,
	TypeReset:  decodeReset,
	TypeRaw:    decodeRaw,
	TypePing:   decodePingPong,
	TypePong:   decodePingPong,
}

func decodeOpen(m *Message, b []byte) error {
	if m.SID == 0 {
		return ErrBadSID
	}
	if len(b) != 8 {
		return ErrBadLength
	}
	copy(m.DstIP[:], b[0:4])
	m.DstPort = binary.BigEndian.Uint16(b[4:6])
	m.SrcPort = binary.BigEndian.Uint16(b[6:8])
	return nil
}

func decodeData(m *Message, b []byte) error {
	if m.SID == 0 {
		return ErrBadSID
	}
	if len(b) == 0 { // a zero-length DATA is never sent; CLOSE signals EOF
		return ErrBadLength
	}
	m.Payload = append([]byte(nil), b...)
	return nil
}

func decodeCredit(m *Message, b []byte) error {
	if m.SID == 0 {
		return ErrBadSID
	}
	if len(b) != 4 {
		return ErrBadLength
	}
	m.Credit = binary.BigEndian.Uint32(b)
	return nil
}

func decodeClose(m *Message, b []byte) error {
	if m.SID == 0 {
		return ErrBadSID
	}
	if len(b) != 0 {
		return ErrBadLength
	}
	return nil
}

func decodeReset(m *Message, b []byte) error {
	if m.SID == 0 {
		return ErrBadSID
	}
	if len(b) != 1 {
		return ErrBadLength
	}
	m.Reason = Reason(b[0])
	return nil
}

func decodeRaw(m *Message, b []byte) error {
	if m.SID != 0 {
		return ErrBadSID
	}
	if len(b) == 0 {
		return ErrBadLength
	}
	m.Payload = append([]byte(nil), b...)
	return nil
}

func decodePingPong(m *Message, b []byte) error {
	if m.SID != 0 {
		return ErrBadSID
	}
	if len(b) != 4 {
		return ErrBadLength
	}
	m.Nonce = binary.BigEndian.Uint32(b)
	return nil
}
