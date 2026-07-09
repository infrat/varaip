package mux

// These constructors build the mux messages named in docs/mux-protocol.md.
// They are the encoder half of the codec; each returns the serialized message
// ready to be wrapped by internal/framing.

// Open builds an OPEN message announcing a new stream to the peer.
func Open(sid uint16, dstIP [4]byte, dstPort, srcPort uint16) []byte {
	return Message{Type: TypeOpen, SID: sid, DstIP: dstIP, DstPort: dstPort, SrcPort: srcPort}.Encode()
}

// Data builds a DATA message carrying application bytes for a live stream.
func Data(sid uint16, payload []byte) []byte {
	return Message{Type: TypeData, SID: sid, Payload: payload}.Encode()
}

// Credit builds a CREDIT message granting delta more bytes of window.
func Credit(sid uint16, delta uint32) []byte {
	return Message{Type: TypeCredit, SID: sid, Credit: delta}.Encode()
}

// Close builds a CLOSE message (half-close / FIN) for a live stream.
func Close(sid uint16) []byte {
	return Message{Type: TypeClose, SID: sid}.Encode()
}

// Reset builds a RESET message aborting a live stream with the given reason.
func Reset(sid uint16, reason Reason) []byte {
	return Message{Type: TypeReset, SID: sid, Reason: reason}.Encode()
}

// Raw builds a RAW passthrough message carrying one verbatim IP packet (SID 0).
func Raw(pkt []byte) []byte {
	return Message{Type: TypeRaw, Payload: pkt}.Encode()
}

// Ping builds a PING keepalive message (SID 0).
func Ping(nonce uint32) []byte {
	return Message{Type: TypePing, Nonce: nonce}.Encode()
}

// Pong builds a PONG keepalive reply message (SID 0).
func Pong(nonce uint32) []byte {
	return Message{Type: TypePong, Nonce: nonce}.Encode()
}
