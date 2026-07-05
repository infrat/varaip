package hdrcomp

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"
)

// makeTCP builds a plain IPv4/TCP packet (no options) with the given fields.
func makeTCP(srcIP, dstIP [4]byte, sport, dport uint16, id uint16, seq, ack uint32, flags byte, win, urg uint16, payload []byte) []byte {
	pkt := make([]byte, hdrLen+len(payload))
	pkt[0] = 0x45
	pkt[1] = 0x00 // TOS
	binary.BigEndian.PutUint16(pkt[2:4], uint16(hdrLen+len(payload)))
	binary.BigEndian.PutUint16(pkt[4:6], id)
	binary.BigEndian.PutUint16(pkt[6:8], 0x4000) // DF
	pkt[8] = 64                                  // TTL
	pkt[9] = 6                                   // TCP
	copy(pkt[12:16], srcIP[:])
	copy(pkt[16:20], dstIP[:])
	binary.BigEndian.PutUint16(pkt[20:22], sport)
	binary.BigEndian.PutUint16(pkt[22:24], dport)
	binary.BigEndian.PutUint32(pkt[24:28], seq)
	binary.BigEndian.PutUint32(pkt[28:32], ack)
	pkt[32] = 0x50 // data offset 5
	pkt[33] = flags
	binary.BigEndian.PutUint16(pkt[34:36], win)
	binary.BigEndian.PutUint16(pkt[38:40], urg)
	// IP header checksum
	binary.BigEndian.PutUint16(pkt[10:12], ipChecksum(pkt[:ipHdrLen]))
	// TCP checksum: arbitrary but fixed value (carried verbatim, not validated).
	binary.BigEndian.PutUint16(pkt[36:38], 0xBEEF)
	copy(pkt[hdrLen:], payload)
	return pkt
}

func roundTrip(t *testing.T, enc, dec *Codec, pkt []byte) {
	t.Helper()
	got, err := dec.Decompress(enc.Compress(pkt))
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if !bytes.Equal(got, pkt) {
		t.Fatalf("round-trip mismatch:\n got  %x\n want %x", got, pkt)
	}
}

func TestRoundTripSingleTCP(t *testing.T) {
	enc, dec := New(), New()
	pkt := makeTCP([4]byte{10, 0, 0, 1}, [4]byte{10, 0, 0, 2}, 1234, 80,
		1, 1000, 2000, 0x18, 512, 0, []byte("GET / HTTP/1.0\r\n"))
	roundTrip(t, enc, dec, pkt)
}

func TestRoundTripSequenceDeltas(t *testing.T) {
	enc, dec := New(), New()
	src, dst := [4]byte{10, 0, 0, 1}, [4]byte{10, 0, 0, 2}
	seq, ack := uint32(1000), uint32(5000)
	for i := 0; i < 50; i++ {
		payload := bytes.Repeat([]byte{byte(i)}, i%40)
		pkt := makeTCP(src, dst, 1234, 80, uint16(i+1), seq, ack, 0x10, 500, 0, payload)
		roundTrip(t, enc, dec, pkt)
		seq += uint32(len(payload))
		ack += uint32(i % 7)
	}
}

func TestCompressedIsSmaller(t *testing.T) {
	enc, dec := New(), New()
	src, dst := [4]byte{10, 0, 0, 1}, [4]byte{10, 0, 0, 2}
	// First packet registers a full header.
	first := makeTCP(src, dst, 1234, 80, 1, 1000, 2000, 0x10, 500, 0, nil)
	if enc.Compress(first)[0] != typeFull {
		t.Fatal("first packet should be a full-header registration")
	}
	// A following pure ACK should compress well below 40 bytes of header.
	dec.Decompress(enc.Compress(first)) // keep dec in sync (unused error ok)
	ack := makeTCP(src, dst, 1234, 80, 2, 1000, 2100, 0x10, 500, 0, nil)
	wire := enc.Compress(ack)
	if wire[0] != typeComp {
		t.Fatalf("expected compressed tag, got %d", wire[0])
	}
	if len(wire) >= hdrLen {
		t.Fatalf("compressed header not smaller: %d bytes", len(wire))
	}
}

func TestPassthroughNonTCP(t *testing.T) {
	enc, dec := New(), New()
	// UDP packet (proto 17).
	udp := make([]byte, 28)
	udp[0] = 0x45
	udp[9] = 17
	copy(udp[12:16], []byte{10, 0, 0, 1})
	copy(udp[16:20], []byte{10, 0, 0, 2})
	for i := 20; i < 28; i++ {
		udp[i] = byte(i)
	}
	wire := enc.Compress(udp)
	if wire[0] != typeRawIP {
		t.Fatalf("expected raw passthrough, got tag %d", wire[0])
	}
	got, err := dec.Decompress(wire)
	if err != nil || !bytes.Equal(got, udp) {
		t.Fatalf("udp passthrough failed: %v", err)
	}
}

func TestPassthroughTCPOptions(t *testing.T) {
	enc, _ := New(), New()
	pkt := makeTCP([4]byte{10, 0, 0, 1}, [4]byte{10, 0, 0, 2}, 1, 2, 1, 1, 1, 0x10, 1, 0, nil)
	pkt[32] = 0x60 // pretend TCP data offset 6 (options present)
	if enc.Compress(pkt)[0] != typeRawIP {
		t.Fatal("TCP-with-options should pass through verbatim")
	}
}

func TestStaticChangeReRegisters(t *testing.T) {
	enc, dec := New(), New()
	src, dst := [4]byte{10, 0, 0, 1}, [4]byte{10, 0, 0, 2}
	p1 := makeTCP(src, dst, 1234, 80, 1, 1000, 2000, 0x10, 500, 0, nil)
	roundTrip(t, enc, dec, p1)
	// Change TTL (a "static" field): must re-register and still round-trip.
	p2 := makeTCP(src, dst, 1234, 80, 2, 1000, 2000, 0x10, 500, 0, nil)
	p2[8] = 32
	binary.BigEndian.PutUint16(p2[10:12], 0)
	binary.BigEndian.PutUint16(p2[10:12], ipChecksum(p2[:ipHdrLen]))
	if enc.Compress(p2)[0] != typeFull {
		t.Fatal("static change should force full-header re-registration")
	}
	enc2, dec2 := New(), New()
	roundTrip(t, enc2, dec2, p1)
	roundTrip(t, enc2, dec2, p2)
}

func TestMultipleConnections(t *testing.T) {
	enc, dec := New(), New()
	for i := 0; i < 10; i++ {
		src := [4]byte{10, 0, 0, byte(i)}
		dst := [4]byte{10, 0, 1, byte(i)}
		for j := 0; j < 5; j++ {
			pkt := makeTCP(src, dst, uint16(1000+i), 80, uint16(j+1),
				uint32(j*100), uint32(j*10), 0x10, 500, 0, bytes.Repeat([]byte{byte(j)}, j))
			roundTrip(t, enc, dec, pkt)
		}
	}
}

func TestDesyncOnUnknownSlot(t *testing.T) {
	dec := New()
	// A compressed packet for slot 3 with no prior full header.
	wire := []byte{typeComp, 3, 0x00, 0x00, 0x00}
	if _, err := dec.Decompress(wire); err != ErrDesync {
		t.Fatalf("expected ErrDesync, got %v", err)
	}
}

func TestResetForcesReRegistration(t *testing.T) {
	enc := New()
	src, dst := [4]byte{10, 0, 0, 1}, [4]byte{10, 0, 0, 2}
	p := makeTCP(src, dst, 1234, 80, 1, 1000, 2000, 0x10, 500, 0, nil)
	enc.Compress(p)
	next := makeTCP(src, dst, 1234, 80, 2, 1000, 2000, 0x10, 500, 0, nil)
	if enc.Compress(next)[0] != typeComp {
		t.Fatal("expected compressed after registration")
	}
	enc.Reset()
	if enc.Compress(next)[0] != typeFull {
		t.Fatal("after Reset the next packet must re-register a full header")
	}
}

func TestFuzzRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	enc, dec := New(), New()
	for i := 0; i < 5000; i++ {
		src := [4]byte{10, 0, byte(r.Intn(4)), byte(r.Intn(4))}
		dst := [4]byte{10, 1, byte(r.Intn(4)), byte(r.Intn(4))}
		payload := make([]byte, r.Intn(60))
		r.Read(payload)
		pkt := makeTCP(src, dst,
			uint16(r.Intn(4)+1000), 80,
			uint16(r.Uint32()), r.Uint32(), r.Uint32(),
			byte(r.Intn(256)), uint16(r.Uint32()), uint16(r.Uint32()), payload)
		roundTrip(t, enc, dec, pkt)
	}
}
