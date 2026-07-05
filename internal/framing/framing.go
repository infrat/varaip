// Package framing implements the length-prefixed, CRC-protected frame format
// used to packetize IP packets over the VARA FM data byte stream.
//
// Frame layout:
//
//	+--------+--------+--------+------------------+--------+--------+
//	| 0xC5   | LEN_HI | LEN_LO | payload (IP pkt) | CRC_HI | CRC_LO |
//	+--------+--------+--------+------------------+--------+--------+
//
//   - 0xC5 is the frame start marker and resynchronization point.
//   - LEN is the 16-bit big-endian payload length.
//   - CRC is CRC-16/CCITT-FALSE (poly 0x1021, init 0xFFFF) over the payload.
//
// The package is pure: it performs no I/O. Encode produces a frame, and Decoder
// is an incremental state machine fed arbitrary-size chunks from the socket.
package framing

// StartMarker is the frame start byte and resynchronization point.
const StartMarker byte = 0xC5

const (
	headerLen = 3 // marker + 2 length bytes
	crcLen    = 2
	// Overhead is the number of bytes Encode adds around a payload.
	Overhead = headerLen + crcLen
)

// Encode wraps a single payload (an IP packet) in a frame.
func Encode(payload []byte) []byte {
	n := len(payload)
	out := make([]byte, 0, Overhead+n)
	out = append(out, StartMarker, byte(n>>8), byte(n))
	out = append(out, payload...)
	crc := crc16(payload)
	out = append(out, byte(crc>>8), byte(crc))
	return out
}

// crc16 computes CRC-16/CCITT-FALSE (poly 0x1021, init 0xFFFF, no reflection).
func crc16(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
