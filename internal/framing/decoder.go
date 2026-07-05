package framing

// decoderState enumerates the incremental parser states.
type decoderState int

const (
	stateStart decoderState = iota
	stateLenHi
	stateLenLo
	statePayload
	stateCRCHi
	stateCRCLo
)

// Stats holds cumulative decoder counters. All counts are best-effort and are
// only mutated from the goroutine that calls Feed.
type Stats struct {
	FramesDecoded   uint64
	DroppedCRC      uint64
	DroppedOversize uint64
	Resyncs         uint64
}

// Decoder is an incremental frame decoder. It is fed arbitrary-size chunks of
// the VARA data byte stream and emits complete payloads. It is not safe for
// concurrent use.
type Decoder struct {
	maxPayload int
	state      decoderState
	lenHi      byte
	need       int
	payload    []byte
	crcHi      byte

	Stats Stats
}

// NewDecoder returns a decoder that rejects frames whose declared payload
// length exceeds maxPayload (dropping bytes until the next start marker).
func NewDecoder(maxPayload int) *Decoder {
	if maxPayload < 0 {
		maxPayload = 0
	}
	return &Decoder{
		maxPayload: maxPayload,
		state:      stateStart,
		payload:    make([]byte, 0, maxPayload),
	}
}

// Reset returns the decoder to its initial hunting state, discarding any
// partially decoded frame. Call this when the underlying stream is known to
// have a discontinuity (e.g. after an ARQ session ends).
func (d *Decoder) Reset() {
	d.state = stateStart
	d.payload = d.payload[:0]
}

// Feed consumes a chunk of stream bytes and returns any complete payloads
// decoded from it. The returned slices are freshly allocated and owned by the
// caller. Feed never returns an error: malformed input triggers a
// resynchronization to the next start marker.
func (d *Decoder) Feed(chunk []byte) [][]byte {
	var frames [][]byte
	for _, b := range chunk {
		if f, ok := d.step(b); ok {
			frames = append(frames, f)
		}
	}
	return frames
}

// step advances the state machine by one byte, returning a decoded payload when
// a frame completes with a valid CRC.
func (d *Decoder) step(b byte) ([]byte, bool) {
	switch d.state {
	case stateStart:
		if b == StartMarker {
			d.state = stateLenHi
		}
	case stateLenHi:
		d.lenHi = b
		d.state = stateLenLo
	case stateLenLo:
		d.beginPayload(b)
	case statePayload:
		d.payload = append(d.payload, b)
		if len(d.payload) == d.need {
			d.state = stateCRCHi
		}
	case stateCRCHi:
		d.crcHi = b
		d.state = stateCRCLo
	case stateCRCLo:
		return d.finishFrame(b)
	}
	return nil, false
}

// beginPayload processes the low length byte, rejecting oversize frames.
func (d *Decoder) beginPayload(lenLo byte) {
	n := int(d.lenHi)<<8 | int(lenLo)
	if n > d.maxPayload {
		d.Stats.DroppedOversize++
		d.Stats.Resyncs++
		d.state = stateStart
		return
	}
	d.need = n
	d.payload = d.payload[:0]
	if n == 0 {
		d.state = stateCRCHi
	} else {
		d.state = statePayload
	}
}

// finishFrame validates the CRC and returns the payload on success.
func (d *Decoder) finishFrame(crcLo byte) ([]byte, bool) {
	d.state = stateStart
	got := uint16(d.crcHi)<<8 | uint16(crcLo)
	if got != crc16(d.payload) {
		d.Stats.DroppedCRC++
		d.Stats.Resyncs++
		return nil, false
	}
	f := make([]byte, len(d.payload))
	copy(f, d.payload)
	d.Stats.FramesDecoded++
	return f, true
}
