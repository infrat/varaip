package vara

import (
	"strconv"
	"strings"
)

// msgKind classifies an asynchronous message received on the command port.
type msgKind int

const (
	msgUnknown msgKind = iota
	msgOK
	msgWrong
	msgConnected
	msgDisconnected
	msgPTTOn
	msgPTTOff
	msgBuffer
	msgPending
	msgCancelPending
	msgIAmAlive
	msgBusyOn
	msgBusyOff
	msgRegistered
)

// message is a parsed command-port line.
type message struct {
	kind msgKind
	raw  string
	// buffer holds the byte count for msgBuffer.
	buffer int
	// src, dst, bw are populated for msgConnected.
	src, dst, bw string
}

// simpleKinds maps single-word async messages to their kind.
var simpleKinds = map[string]msgKind{
	"OK":            msgOK,
	"WRONG":         msgWrong,
	"DISCONNECTED":  msgDisconnected,
	"PENDING":       msgPending,
	"CANCELPENDING": msgCancelPending,
	"IAMALIVE":      msgIAmAlive,
	"REGISTERED":    msgRegistered,
}

// parseLine classifies a single command-port line (without the trailing \r).
func parseLine(line string) message {
	m := message{kind: msgUnknown, raw: line}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return m
	}
	head := strings.ToUpper(fields[0])
	if k, ok := simpleKinds[head]; ok {
		m.kind = k
		return m
	}
	switch head {
	case "CONNECTED":
		parseConnected(&m, fields)
	case "PTT":
		m.kind = onOffKind(fields, msgPTTOn, msgPTTOff)
	case "BUSY":
		m.kind = onOffKind(fields, msgBusyOn, msgBusyOff)
	case "BUFFER":
		parseBuffer(&m, fields)
	}
	return m
}

func parseConnected(m *message, fields []string) {
	m.kind = msgConnected
	if len(fields) >= 3 {
		m.src, m.dst = fields[1], fields[2]
	}
	if len(fields) >= 4 {
		m.bw = fields[3]
	}
}

func parseBuffer(m *message, fields []string) {
	m.kind = msgBuffer
	if len(fields) >= 2 {
		if n, err := strconv.Atoi(fields[1]); err == nil {
			m.buffer = n
		}
	}
}

// onOffKind returns onKind when the second field is "ON", otherwise offKind.
func onOffKind(fields []string, onKind, offKind msgKind) msgKind {
	if len(fields) >= 2 && strings.EqualFold(fields[1], "ON") {
		return onKind
	}
	return offKind
}
