package framing

import (
	"bytes"
	"math/rand"
	"testing"
)

func TestEncodeRoundTrip(t *testing.T) {
	dec := NewDecoder(1500)
	payload := []byte("hello radio world")
	frames := dec.Feed(Encode(payload))
	if len(frames) != 1 {
		t.Fatalf("got %d frames, want 1", len(frames))
	}
	if !bytes.Equal(frames[0], payload) {
		t.Fatalf("payload mismatch: got %q want %q", frames[0], payload)
	}
}

func TestEmptyPayload(t *testing.T) {
	dec := NewDecoder(1500)
	frames := dec.Feed(Encode(nil))
	if len(frames) != 1 || len(frames[0]) != 0 {
		t.Fatalf("empty payload not round-tripped: %v", frames)
	}
}

func TestBackToBackFramesInOneChunk(t *testing.T) {
	dec := NewDecoder(1500)
	var stream []byte
	want := [][]byte{[]byte("aaa"), []byte("bb"), []byte("ccccc")}
	for _, p := range want {
		stream = append(stream, Encode(p)...)
	}
	frames := dec.Feed(stream)
	if len(frames) != len(want) {
		t.Fatalf("got %d frames, want %d", len(frames), len(want))
	}
	for i := range want {
		if !bytes.Equal(frames[i], want[i]) {
			t.Fatalf("frame %d mismatch: got %q want %q", i, frames[i], want[i])
		}
	}
}

func TestTornFrameAcrossChunks(t *testing.T) {
	dec := NewDecoder(1500)
	payload := bytes.Repeat([]byte{0xAB}, 300)
	full := Encode(payload)
	var frames [][]byte
	// Feed one byte at a time to stress the state machine.
	for _, b := range full {
		frames = append(frames, dec.Feed([]byte{b})...)
	}
	if len(frames) != 1 || !bytes.Equal(frames[0], payload) {
		t.Fatalf("torn frame not reassembled")
	}
}

func TestGarbagePrefixResync(t *testing.T) {
	dec := NewDecoder(1500)
	payload := []byte("payload")
	// Leading non-marker garbage must simply be skipped while hunting for 0xC5.
	stream := append([]byte{0x00, 0x11, 0x22, 0x33, 0x44}, Encode(payload)...)
	frames := dec.Feed(stream)
	if len(frames) != 1 || !bytes.Equal(frames[0], payload) {
		t.Fatalf("did not resync past garbage: %v", frames)
	}
}

func TestOversizeRejected(t *testing.T) {
	dec := NewDecoder(10)
	// Declare a length of 1000 which exceeds maxPayload; must be dropped.
	stream := []byte{StartMarker, 0x03, 0xE8, 0xDE, 0xAD}
	good := []byte("ok")
	stream = append(stream, Encode(good)...)
	frames := dec.Feed(stream)
	if len(frames) != 1 || !bytes.Equal(frames[0], good) {
		t.Fatalf("oversize frame not skipped or good frame lost: %v", frames)
	}
	if dec.Stats.DroppedOversize != 1 {
		t.Fatalf("DroppedOversize = %d, want 1", dec.Stats.DroppedOversize)
	}
}

func TestCRCFailureDropped(t *testing.T) {
	dec := NewDecoder(1500)
	good := Encode([]byte("data"))
	corrupt := append([]byte(nil), good...)
	corrupt[len(corrupt)-1] ^= 0xFF // flip a CRC bit
	frames := dec.Feed(corrupt)
	if len(frames) != 0 {
		t.Fatalf("corrupt frame should not decode: %v", frames)
	}
	if dec.Stats.DroppedCRC != 1 {
		t.Fatalf("DroppedCRC = %d, want 1", dec.Stats.DroppedCRC)
	}
	// A subsequent good frame must still decode.
	frames = dec.Feed(Encode([]byte("next")))
	if len(frames) != 1 || !bytes.Equal(frames[0], []byte("next")) {
		t.Fatalf("decoder did not recover after CRC failure")
	}
}

func TestManyFramesRandomChunkBoundaries(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	dec := NewDecoder(1500)
	// A clean stream of valid frames must be recovered exactly, regardless of
	// how the byte stream is split into read chunks.
	var expected [][]byte
	var stream []byte
	for i := 0; i < 200; i++ {
		p := make([]byte, 1+rng.Intn(400))
		rng.Read(p)
		expected = append(expected, p)
		stream = append(stream, Encode(p)...)
	}
	var got [][]byte
	for len(stream) > 0 {
		n := 1 + rng.Intn(64)
		if n > len(stream) {
			n = len(stream)
		}
		got = append(got, dec.Feed(stream[:n])...)
		stream = stream[n:]
	}
	if len(got) != len(expected) {
		t.Fatalf("got %d frames, want %d", len(got), len(expected))
	}
	for i := range expected {
		if !bytes.Equal(got[i], expected[i]) {
			t.Fatalf("frame %d mismatch", i)
		}
	}
}

func TestRandomGarbageNeverPanics(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	dec := NewDecoder(1500)
	// Feeding arbitrary random bytes must never panic and must never emit a
	// payload that fails its own CRC check (guaranteed by construction).
	for i := 0; i < 1000; i++ {
		chunk := make([]byte, rng.Intn(128))
		rng.Read(chunk)
		for _, f := range dec.Feed(chunk) {
			_ = f // any emitted frame passed CRC; just ensure no panic
		}
	}
}
