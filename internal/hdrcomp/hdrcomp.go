// Package hdrcomp implements optional Van Jacobson-style compression of IPv4/TCP
// headers (in the spirit of RFC 1144) for tunnelling over the VARA data port.
//
// On a link measured in a few kbit/s, a 40-byte TCP/IPv4 header is often larger
// than the payload it carries. This package replaces the header of an
// established TCP connection with a small delta against the previous packet of
// that connection, typically shrinking 40 bytes to a handful.
//
// # Safety model
//
// The VARA data port is a reliable, ordered byte stream (VARA's ARQ never loses
// or reorders delivered bytes within a session). That guarantee is what makes
// stateful delta compression safe here: the receiver always sees a connection's
// "full header" packet before any of its compressed packets, so the delta base
// is always present and in sync. The transmit state is reset at the start of
// every ARQ session so a modem reconnect re-registers full headers.
//
// Only plain IPv4/TCP segments with no IP options and no TCP options (the common
// case) are compressed; everything else (UDP, ICMP, IPv6, fragments, option-
// bearing headers) is passed through verbatim with a one-byte tag. The TCP
// checksum is always carried verbatim and the IPv4 header checksum is
// recomputed, so a decompressed packet is byte-for-byte identical to the
// original — this is verified by round-trip tests.
package hdrcomp

import (
	"encoding/binary"
	"errors"
	"sync"
)

// Wire tags, written as the first byte of every codec output.
const (
	typeRawIP = 0x00 // verbatim IP packet (non-compressible)
	typeFull  = 0x01 // slot register: [tag][slot][verbatim IP packet]
	typeComp  = 0x02 // compressed: [tag][slot][mask][deltas][tcpcksum][payload]
)

const (
	ipHdrLen = 20
	hdrLen   = 40 // IPv4 (20) + TCP (20), no options
	maxSlots = 256
)

// Presence bits in the compressed mask byte.
const (
	mIPID  = 1 << 0
	mSeq   = 1 << 1
	mAck   = 1 << 2
	mWin   = 1 << 3
	mFlags = 1 << 4
	mUrg   = 1 << 5
)

// ErrDesync is returned when a compressed packet references a slot for which no
// full header has been seen. On the reliable VARA data port this should not
// happen within a session; the caller should drop the packet (TCP recovers).
var ErrDesync = errors.New("hdrcomp: compressed packet for unknown connection slot")

// Codec holds per-connection delta state for both directions. The transmit and
// receive halves touch independent state, and all entry points are mutex-guarded
// so Reset may be called from another goroutine at session boundaries.
type Codec struct {
	mu sync.Mutex

	txKeyToSlot map[[12]byte]int
	txSlotKey   [][12]byte
	txHdr       [][]byte // last sent 40-byte header per slot
	txNext      int

	rxHdr [][]byte // last reconstructed 40-byte header per slot
}

// New returns an empty codec.
func New() *Codec {
	return &Codec{
		txKeyToSlot: make(map[[12]byte]int),
		rxHdr:       make([][]byte, maxSlots),
	}
}

// Reset clears all delta state. Call it when a new ARQ session connects so the
// transmit side re-registers full headers after a modem reconnect.
func (c *Codec) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.txKeyToSlot = make(map[[12]byte]int)
	c.txSlotKey = nil
	c.txHdr = nil
	c.txNext = 0
	for i := range c.rxHdr {
		c.rxHdr[i] = nil
	}
}

// Compress returns the wire encoding of an outgoing IP packet.
func (c *Codec) Compress(pkt []byte) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !compressible(pkt) {
		return prepend(typeRawIP, pkt)
	}
	var key [12]byte
	copy(key[0:4], pkt[12:16])   // src IP
	copy(key[4:8], pkt[16:20])   // dst IP
	copy(key[8:10], pkt[20:22])  // src port
	copy(key[10:12], pkt[22:24]) // dst port

	s := c.txSlotFor(key)
	prev := c.txHdr[s]
	if prev == nil || !staticEqual(pkt, prev) {
		c.txHdr[s] = append([]byte(nil), pkt[:hdrLen]...)
		out := make([]byte, 0, len(pkt)+2)
		out = append(out, typeFull, byte(s))
		return append(out, pkt...)
	}
	out := buildCompressed(s, prev, pkt)
	c.txHdr[s] = append(prev[:0], pkt[:hdrLen]...)
	return out
}

// Decompress reverses Compress, returning the original IP packet.
func (c *Codec) Decompress(wire []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(wire) == 0 {
		return nil, errors.New("hdrcomp: empty input")
	}
	switch wire[0] {
	case typeRawIP:
		return wire[1:], nil
	case typeFull:
		if len(wire) < 2+hdrLen {
			return nil, errors.New("hdrcomp: truncated full header")
		}
		s := int(wire[1])
		pkt := wire[2:]
		c.rxHdr[s] = append([]byte(nil), pkt[:hdrLen]...)
		return pkt, nil
	case typeComp:
		return c.decompress(wire)
	default:
		return nil, errors.New("hdrcomp: unknown wire tag")
	}
}

// txSlotFor returns the slot for key, assigning a new one (evicting the oldest
// round-robin when full) if necessary.
func (c *Codec) txSlotFor(key [12]byte) int {
	if s, ok := c.txKeyToSlot[key]; ok {
		return s
	}
	if len(c.txHdr) < maxSlots {
		s := len(c.txHdr)
		c.txHdr = append(c.txHdr, nil)
		c.txSlotKey = append(c.txSlotKey, key)
		c.txKeyToSlot[key] = s
		return s
	}
	s := c.txNext % maxSlots
	c.txNext++
	delete(c.txKeyToSlot, c.txSlotKey[s])
	c.txSlotKey[s] = key
	c.txHdr[s] = nil
	c.txKeyToSlot[key] = s
	return s
}

func (c *Codec) decompress(wire []byte) ([]byte, error) {
	if len(wire) < 3 {
		return nil, errors.New("hdrcomp: truncated compressed header")
	}
	s := int(wire[1])
	mask := wire[2]
	prev := c.rxHdr[s]
	if prev == nil {
		return nil, ErrDesync
	}
	p := wire[3:]

	id := binary.BigEndian.Uint16(prev[4:6])
	seq := binary.BigEndian.Uint32(prev[24:28])
	ack := binary.BigEndian.Uint32(prev[28:32])
	win := binary.BigEndian.Uint16(prev[34:36])
	flags := prev[33]
	urg := binary.BigEndian.Uint16(prev[38:40])

	var err error
	if id, p, err = applyU16(mask&mIPID != 0, id, p); err != nil {
		return nil, err
	}
	if seq, p, err = applyU32(mask&mSeq != 0, seq, p); err != nil {
		return nil, err
	}
	if ack, p, err = applyU32(mask&mAck != 0, ack, p); err != nil {
		return nil, err
	}
	if win, p, err = applyU16(mask&mWin != 0, win, p); err != nil {
		return nil, err
	}
	if mask&mFlags != 0 {
		if len(p) < 1 {
			return nil, errors.New("hdrcomp: truncated flags")
		}
		flags, p = p[0], p[1:]
	}
	if mask&mUrg != 0 {
		if len(p) < 2 {
			return nil, errors.New("hdrcomp: truncated urgent pointer")
		}
		urg, p = binary.BigEndian.Uint16(p[0:2]), p[2:]
	}
	if len(p) < 2 {
		return nil, errors.New("hdrcomp: truncated checksum")
	}
	cksum := p[0:2]
	payload := p[2:]

	out := make([]byte, hdrLen+len(payload))
	copy(out, prev)
	binary.BigEndian.PutUint16(out[2:4], uint16(hdrLen+len(payload)))
	binary.BigEndian.PutUint16(out[4:6], id)
	binary.BigEndian.PutUint32(out[24:28], seq)
	binary.BigEndian.PutUint32(out[28:32], ack)
	out[33] = flags
	binary.BigEndian.PutUint16(out[34:36], win)
	copy(out[36:38], cksum)
	binary.BigEndian.PutUint16(out[38:40], urg)
	copy(out[hdrLen:], payload)

	binary.BigEndian.PutUint16(out[10:12], 0)
	binary.BigEndian.PutUint16(out[10:12], ipChecksum(out[:ipHdrLen]))

	c.rxHdr[s] = append(prev[:0], out[:hdrLen]...)
	return out, nil
}

func buildCompressed(s int, prev, pkt []byte) []byte {
	var mask byte
	var body []byte
	tmp := make([]byte, binary.MaxVarintLen64)

	put := func(bit byte, delta int64) {
		mask |= bit
		body = append(body, tmp[:binary.PutVarint(tmp, delta)]...)
	}

	prevID := binary.BigEndian.Uint16(prev[4:6])
	curID := binary.BigEndian.Uint16(pkt[4:6])
	if curID != prevID {
		put(mIPID, int64(int16(curID-prevID)))
	}
	prevSeq := binary.BigEndian.Uint32(prev[24:28])
	curSeq := binary.BigEndian.Uint32(pkt[24:28])
	if curSeq != prevSeq {
		put(mSeq, int64(int32(curSeq-prevSeq)))
	}
	prevAck := binary.BigEndian.Uint32(prev[28:32])
	curAck := binary.BigEndian.Uint32(pkt[28:32])
	if curAck != prevAck {
		put(mAck, int64(int32(curAck-prevAck)))
	}
	prevWin := binary.BigEndian.Uint16(prev[34:36])
	curWin := binary.BigEndian.Uint16(pkt[34:36])
	if curWin != prevWin {
		put(mWin, int64(int16(curWin-prevWin)))
	}

	if pkt[33] != prev[33] {
		mask |= mFlags
		body = append(body, pkt[33])
	}
	if !equal2(pkt[38:40], prev[38:40]) {
		mask |= mUrg
		body = append(body, pkt[38], pkt[39])
	}

	out := make([]byte, 0, 3+len(body)+2+len(pkt)-hdrLen)
	out = append(out, typeComp, byte(s), mask)
	out = append(out, body...)
	out = append(out, pkt[36], pkt[37]) // TCP checksum, verbatim
	return append(out, pkt[hdrLen:]...) // payload
}

// applyU16 consumes a signed varint delta from p when present and adds it to v.
func applyU16(present bool, v uint16, p []byte) (uint16, []byte, error) {
	if !present {
		return v, p, nil
	}
	d, n := binary.Varint(p)
	if n <= 0 {
		return 0, nil, errors.New("hdrcomp: bad varint")
	}
	return v + uint16(int16(d)), p[n:], nil
}

// applyU32 consumes a signed varint delta from p when present and adds it to v.
func applyU32(present bool, v uint32, p []byte) (uint32, []byte, error) {
	if !present {
		return v, p, nil
	}
	d, n := binary.Varint(p)
	if n <= 0 {
		return 0, nil, errors.New("hdrcomp: bad varint")
	}
	return v + uint32(int32(d)), p[n:], nil
}

// compressible reports whether pkt is a plain IPv4/TCP segment with no IP or TCP
// options and no fragmentation — the only shape this codec delta-encodes.
func compressible(pkt []byte) bool {
	if len(pkt) < hdrLen {
		return false
	}
	if pkt[0] != 0x45 { // IPv4, IHL == 5 (no IP options)
		return false
	}
	if pkt[9] != 6 { // TCP
		return false
	}
	if binary.BigEndian.Uint16(pkt[6:8])&0x3FFF != 0 { // MF set or fragment offset (DF allowed)
		return false
	}
	if pkt[32]>>4 != 5 { // TCP data offset == 5 (no TCP options)
		return false
	}
	return true
}

// staticEqual reports whether the non-volatile header fields of a and b match:
// addresses, ports, protocol, TTL, TOS, IP flags and TCP data-offset byte.
func staticEqual(a, b []byte) bool {
	return a[0] == b[0] && a[1] == b[1] &&
		a[6] == b[6] && a[7] == b[7] && a[8] == b[8] && a[9] == b[9] &&
		a[32] == b[32] && equalN(a[12:24], b[12:24])
}

func equalN(a, b []byte) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equal2(a, b []byte) bool { return a[0] == b[0] && a[1] == b[1] }

func prepend(tag byte, pkt []byte) []byte {
	out := make([]byte, len(pkt)+1)
	out[0] = tag
	copy(out[1:], pkt)
	return out
}

// ipChecksum computes the standard IPv4 header checksum over hdr (which must
// have its checksum field already zeroed).
func ipChecksum(hdr []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(hdr); i += 2 {
		sum += uint32(hdr[i])<<8 | uint32(hdr[i+1])
	}
	for sum>>16 != 0 {
		sum = (sum & 0xFFFF) + (sum >> 16)
	}
	return ^uint16(sum)
}
