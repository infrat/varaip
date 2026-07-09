package mux

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
)

// randMessage builds a random, structurally valid message of a random type,
// so Encode→Decode must round-trip it exactly.
func randMessage(rng *rand.Rand) Message {
	sid := uint16(1 + rng.Intn(0xFFFE)) // non-zero for stream types
	switch rng.Intn(8) {
	case 0:
		var ip [4]byte
		rng.Read(ip[:])
		return Message{Type: TypeOpen, SID: sid, DstIP: ip,
			DstPort: uint16(rng.Intn(0x10000)), SrcPort: uint16(rng.Intn(0x10000))}
	case 1:
		p := make([]byte, 1+rng.Intn(400))
		rng.Read(p)
		return Message{Type: TypeData, SID: sid, Payload: p}
	case 2:
		return Message{Type: TypeCredit, SID: sid, Credit: rng.Uint32()}
	case 3:
		return Message{Type: TypeClose, SID: sid}
	case 4:
		return Message{Type: TypeReset, SID: sid, Reason: Reason(rng.Intn(5))}
	case 5:
		p := make([]byte, 1+rng.Intn(400))
		rng.Read(p)
		return Message{Type: TypeRaw, Payload: p} // SID 0
	case 6:
		return Message{Type: TypePing, Nonce: rng.Uint32()} // SID 0
	default:
		return Message{Type: TypePong, Nonce: rng.Uint32()} // SID 0
	}
}

// equalMessage compares only the fields meaningful for the message's type.
func equalMessage(a, b Message) bool {
	if a.Type != b.Type || a.SID != b.SID {
		return false
	}
	switch a.Type {
	case TypeOpen:
		return a.DstIP == b.DstIP && a.DstPort == b.DstPort && a.SrcPort == b.SrcPort
	case TypeData, TypeRaw:
		return bytes.Equal(a.Payload, b.Payload)
	case TypeCredit:
		return a.Credit == b.Credit
	case TypeReset:
		return a.Reason == b.Reason
	case TypePing, TypePong:
		return a.Nonce == b.Nonce
	default: // TypeClose
		return true
	}
}

func TestEncodeDecodeRoundTripFuzz(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 5000; i++ {
		m := randMessage(rng)
		got, err := Decode(m.Encode())
		if err != nil {
			t.Fatalf("decode %v: %v", m.Type, err)
		}
		if !equalMessage(m, got) {
			t.Fatalf("round-trip mismatch for %v:\n sent %+v\n got  %+v", m.Type, m, got)
		}
	}
}

func TestDecodeOpenFields(t *testing.T) {
	wire := Open(0x1234, [4]byte{10, 44, 0, 2}, 80, 40001)
	m, err := Decode(wire)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if m.Type != TypeOpen || m.SID != 0x1234 {
		t.Fatalf("header mismatch: %+v", m)
	}
	if m.DstIP != [4]byte{10, 44, 0, 2} || m.DstPort != 80 || m.SrcPort != 40001 {
		t.Fatalf("body mismatch: %+v", m)
	}
}

func TestDecodeShortHeader(t *testing.T) {
	for _, b := range [][]byte{nil, {0x02}, {0x02, 0x00}} {
		if _, err := Decode(b); !errors.Is(err, ErrShort) {
			t.Fatalf("Decode(%x) err = %v, want ErrShort", b, err)
		}
	}
}

func TestDecodeUnknownType(t *testing.T) {
	if _, err := Decode([]byte{0x7F, 0x00, 0x01}); !errors.Is(err, ErrUnknownType) {
		t.Fatalf("err = %v, want ErrUnknownType", err)
	}
}

func TestDecodeBadLength(t *testing.T) {
	cases := map[string][]byte{
		"open short":   {byte(TypeOpen), 0x00, 0x01, 1, 2, 3},
		"credit short": {byte(TypeCredit), 0x00, 0x01, 0x00, 0x01},
		"close body":   {byte(TypeClose), 0x00, 0x01, 0xFF},
		"reset long":   {byte(TypeReset), 0x00, 0x01, 0x01, 0x02},
		"data empty":   {byte(TypeData), 0x00, 0x01},
		"raw empty":    {byte(TypeRaw), 0x00, 0x00},
		"ping short":   {byte(TypePing), 0x00, 0x00, 0x01},
	}
	for name, wire := range cases {
		if _, err := Decode(wire); !errors.Is(err, ErrBadLength) {
			t.Fatalf("%s: err = %v, want ErrBadLength", name, err)
		}
	}
}

func TestDecodeBadSID(t *testing.T) {
	// Stream types must not use SID 0.
	streamZero := map[string][]byte{
		"open":   {byte(TypeOpen), 0, 0, 1, 2, 3, 4, 5, 6, 7, 8},
		"data":   {byte(TypeData), 0, 0, 0xAA},
		"credit": {byte(TypeCredit), 0, 0, 0, 0, 0, 1},
		"close":  {byte(TypeClose), 0, 0},
		"reset":  {byte(TypeReset), 0, 0, 0x00},
	}
	for name, wire := range streamZero {
		if _, err := Decode(wire); !errors.Is(err, ErrBadSID) {
			t.Fatalf("%s SID 0: err = %v, want ErrBadSID", name, err)
		}
	}
	// Session-control types must use SID 0.
	sessionNonZero := map[string][]byte{
		"raw":  {byte(TypeRaw), 0, 1, 0xAA},
		"ping": {byte(TypePing), 0, 1, 0, 0, 0, 1},
		"pong": {byte(TypePong), 0, 1, 0, 0, 0, 1},
	}
	for name, wire := range sessionNonZero {
		if _, err := Decode(wire); !errors.Is(err, ErrBadSID) {
			t.Fatalf("%s SID!=0: err = %v, want ErrBadSID", name, err)
		}
	}
}

func TestDecodeOwnsPayload(t *testing.T) {
	wire := Data(1, []byte("abc"))
	m, err := Decode(wire)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Mutating the source buffer must not affect the decoded payload.
	for i := range wire {
		wire[i] = 0
	}
	if !bytes.Equal(m.Payload, []byte("abc")) {
		t.Fatalf("payload aliases input: %q", m.Payload)
	}
}
