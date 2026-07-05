// Package fakevara implements a minimal in-process emulation of a VARA FM modem
// (command port + data port) for automated tests and manual integration runs.
//
// A Modem serves a single client (one command connection + one data
// connection), mirroring real VARA. It answers the handshake, negotiates an ARQ
// "connection", models a rate-limited transmit queue that it reports via BUFFER
// messages (so flow control can be exercised), and forwards data-port bytes
// either back to the same client (loopback) or to a linked peer modem (to
// bridge two varaip instances).
package fakevara

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"
)

// Options configures a fake modem.
type Options struct {
	// BW is the bandwidth reported in CONNECTED messages (1200 or 2400).
	BW int
	// RateBytesPerSec limits how fast the modem "transmits" queued data. 0
	// means unlimited (bytes are forwarded immediately, BUFFER stays 0).
	RateBytesPerSec int
	// ConnectDelay is the delay before emitting CONNECTED in response to a
	// CONNECT command (or a simulated incoming connection in listen mode).
	ConnectDelay time.Duration
	// AutoIncomingCall, when non-empty, makes the modem simulate an incoming
	// connection from this callsign shortly after the client sends LISTEN ON.
	AutoIncomingCall string
	// Version is the string reported for the VERSION command.
	Version string
	// Logger receives debug logs; defaults to a discard logger.
	Logger *slog.Logger
}

// Modem is a running fake VARA FM modem.
type Modem struct {
	opts    Options
	cmdLn   net.Listener
	dataLn  net.Listener
	cmdPort int

	mu        sync.Mutex
	cmdConn   net.Conn
	dataConn  net.Conn
	connected bool
	myCall    string
	queue     []byte
	peer      *Modem
	commands  []string

	closeOnce sync.Once
	done      chan struct{}
}

// Start binds the command and (command+1) data ports on 127.0.0.1 and begins
// serving. Call Close to stop.
func Start(opts Options) (*Modem, error) {
	cmdLn, dataLn, port, err := listenPair()
	if err != nil {
		return nil, err
	}
	return start(opts, cmdLn, dataLn, port)
}

// StartAt binds the command port at the given port (data at cmdPort+1) on the
// given host. Use this for manual runs against a fixed, well-known port.
func StartAt(host string, cmdPort int, opts Options) (*Modem, error) {
	cmdLn, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, cmdPort))
	if err != nil {
		return nil, err
	}
	dataLn, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, cmdPort+1))
	if err != nil {
		cmdLn.Close()
		return nil, err
	}
	return start(opts, cmdLn, dataLn, cmdPort)
}

func start(opts Options, cmdLn, dataLn net.Listener, port int) (*Modem, error) {
	if opts.BW == 0 {
		opts.BW = 2400
	}
	if opts.Version == "" {
		opts.Version = "VARA FM v4.0.6 (fake)"
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	m := &Modem{
		opts:    opts,
		cmdLn:   cmdLn,
		dataLn:  dataLn,
		cmdPort: port,
		done:    make(chan struct{}),
	}
	go m.acceptLoop()
	return m, nil
}

// Link cross-connects the data paths of two modems so that data written by one
// client is delivered to the other, bridging two varaip instances.
func Link(a, b *Modem) {
	a.mu.Lock()
	a.peer = b
	a.mu.Unlock()
	b.mu.Lock()
	b.peer = a
	b.mu.Unlock()
}

// CmdPort returns the command port (data port is CmdPort+1).
func (m *Modem) CmdPort() int { return m.cmdPort }

// Host returns the loopback host the modem listens on.
func (m *Modem) Host() string { return "127.0.0.1" }

// Commands returns a copy of every command line received on the command port,
// in order, for test assertions about the handshake.
func (m *Modem) Commands() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.commands...)
}

// Close stops the modem and closes all connections.
func (m *Modem) Close() error {
	m.closeOnce.Do(func() {
		close(m.done)
		m.cmdLn.Close()
		m.dataLn.Close()
		m.mu.Lock()
		if m.cmdConn != nil {
			m.cmdConn.Close()
		}
		if m.dataConn != nil {
			m.dataConn.Close()
		}
		m.mu.Unlock()
	})
	return nil
}

func (m *Modem) acceptLoop() {
	for {
		select {
		case <-m.done:
			return
		default:
		}
		cmdConn, err := m.cmdLn.Accept()
		if err != nil {
			return
		}
		dataConn, err := m.dataLn.Accept()
		if err != nil {
			cmdConn.Close()
			return
		}
		m.serveSession(cmdConn, dataConn)
	}
}

// serveSession runs one client session to completion, then cleans up.
func (m *Modem) serveSession(cmdConn, dataConn net.Conn) {
	sessDone := make(chan struct{})
	m.mu.Lock()
	m.cmdConn = cmdConn
	m.dataConn = dataConn
	m.connected = false
	m.queue = nil
	m.mu.Unlock()

	go m.readData(dataConn)
	if m.opts.RateBytesPerSec > 0 {
		go m.drainLoop(sessDone)
	}
	go m.bufferLoop(sessDone)

	m.readCommands(cmdConn)

	close(sessDone)
	cmdConn.Close()
	dataConn.Close()
	m.mu.Lock()
	m.cmdConn = nil
	m.dataConn = nil
	m.connected = false
	m.mu.Unlock()
}

func (m *Modem) readCommands(conn net.Conn) {
	buf := make([]byte, 4096)
	var line []byte
	for {
		n, err := conn.Read(buf)
		for i := 0; i < n; i++ {
			b := buf[i]
			if b == '\r' || b == '\n' {
				if len(line) > 0 {
					m.handleCommand(strings.TrimSpace(string(line)))
					line = line[:0]
				}
				continue
			}
			line = append(line, b)
		}
		if err != nil {
			return
		}
	}
}

func (m *Modem) handleCommand(cmd string) {
	m.opts.Logger.Debug("fakevara <<", "cmd", cmd)
	m.mu.Lock()
	m.commands = append(m.commands, cmd)
	m.mu.Unlock()
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return
	}
	switch strings.ToUpper(fields[0]) {
	case "VERSION":
		m.sendLine(m.opts.Version)
	case "MYCALL":
		if len(fields) >= 2 {
			m.mu.Lock()
			m.myCall = fields[1]
			m.mu.Unlock()
		}
		m.sendLine("OK")
	case "LISTEN":
		m.sendLine("OK")
		if len(fields) >= 2 && strings.EqualFold(fields[1], "ON") && m.opts.AutoIncomingCall != "" {
			go m.simulateIncoming()
		}
	case "CONNECT":
		m.sendLine("OK")
		if len(fields) >= 3 {
			go m.doConnect(fields[1], fields[2])
		}
	case "DISCONNECT", "ABORT":
		m.doDisconnect()
	default:
		// BWxxxx, COMPRESSION, etc.
		m.sendLine("OK")
	}
}

func (m *Modem) simulateIncoming() {
	m.delay()
	m.mu.Lock()
	myCall := m.myCall
	m.mu.Unlock()
	m.markConnected()
	m.sendLine(fmt.Sprintf("CONNECTED %s %s %d", m.opts.AutoIncomingCall, myCall, m.opts.BW))
}

func (m *Modem) doConnect(src, dst string) {
	m.delay()
	m.markConnected()
	m.sendLine(fmt.Sprintf("CONNECTED %s %s %d", src, dst, m.opts.BW))
}

func (m *Modem) doDisconnect() {
	m.mu.Lock()
	was := m.connected
	m.connected = false
	m.queue = nil
	m.mu.Unlock()
	if was {
		m.sendLine("DISCONNECTED")
	}
}

func (m *Modem) markConnected() {
	m.mu.Lock()
	m.connected = true
	m.mu.Unlock()
}

func (m *Modem) delay() {
	if m.opts.ConnectDelay <= 0 {
		return
	}
	select {
	case <-time.After(m.opts.ConnectDelay):
	case <-m.done:
	}
}

func (m *Modem) sendLine(s string) {
	m.mu.Lock()
	conn := m.cmdConn
	m.mu.Unlock()
	if conn != nil {
		m.opts.Logger.Debug("fakevara >>", "line", s)
		_, _ = conn.Write([]byte(s + "\r"))
	}
}

// readData consumes the data port. With a rate limit it enqueues bytes for the
// drain loop; otherwise it forwards immediately.
func (m *Modem) readData(conn net.Conn) {
	buf := make([]byte, 8192)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			if m.opts.RateBytesPerSec > 0 {
				m.mu.Lock()
				m.queue = append(m.queue, buf[:n]...)
				m.mu.Unlock()
			} else {
				m.forward(append([]byte(nil), buf[:n]...))
			}
		}
		if err != nil {
			return
		}
	}
}

// drainLoop empties the transmit queue at the configured rate, forwarding
// drained bytes to the sink.
func (m *Modem) drainLoop(sessDone <-chan struct{}) {
	const tick = 50 * time.Millisecond
	perTick := m.opts.RateBytesPerSec * int(tick) / int(time.Second)
	if perTick < 1 {
		perTick = 1
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-sessDone:
			return
		case <-t.C:
			m.mu.Lock()
			take := perTick
			if take > len(m.queue) {
				take = len(m.queue)
			}
			var chunk []byte
			if take > 0 {
				chunk = append([]byte(nil), m.queue[:take]...)
				m.queue = m.queue[take:]
			}
			m.mu.Unlock()
			if len(chunk) > 0 {
				m.forward(chunk)
			}
		}
	}
}

// bufferLoop periodically reports the transmit queue depth via BUFFER.
func (m *Modem) bufferLoop(sessDone <-chan struct{}) {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-sessDone:
			return
		case <-t.C:
			m.mu.Lock()
			connected := m.connected
			n := len(m.queue)
			m.mu.Unlock()
			if connected {
				m.sendLine(fmt.Sprintf("BUFFER %d", n))
			}
		}
	}
}

// forward delivers data-port bytes to the peer modem, or back to this modem's
// own client when unlinked (loopback).
func (m *Modem) forward(b []byte) {
	m.mu.Lock()
	peer := m.peer
	m.mu.Unlock()
	if peer != nil {
		peer.deliver(b)
	} else {
		m.deliver(b)
	}
}

func (m *Modem) deliver(b []byte) {
	m.mu.Lock()
	conn := m.dataConn
	m.mu.Unlock()
	if conn != nil {
		_, _ = conn.Write(b)
	}
}

// listenPair finds two consecutive TCP ports (p, p+1) on loopback.
func listenPair() (cmd, data net.Listener, port int, err error) {
	for i := 0; i < 32; i++ {
		c, e := net.Listen("tcp", "127.0.0.1:0")
		if e != nil {
			err = e
			continue
		}
		p := c.Addr().(*net.TCPAddr).Port
		d, e := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p+1))
		if e != nil {
			c.Close()
			err = e
			continue
		}
		return c, d, p, nil
	}
	if err == nil {
		err = errors.New("could not find a consecutive port pair")
	}
	return nil, nil, 0, err
}
