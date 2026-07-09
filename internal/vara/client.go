package vara

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"varaip/internal/framing"
	"varaip/internal/hdrcomp"
)

// ErrNotConnected is returned by SendFrame when no ARQ session is active, so
// PEP mode can tear down the affected stream instead of silently dropping data.
var ErrNotConnected = errors.New("vara: no active session")

// Client manages a connection to a local VARA FM modem: the command-port
// finite state machine, the data-port packet pumps, and flow control. A single
// Client instance drives one radio link for the lifetime of the daemon,
// reconnecting to the modem forever.
type Client struct {
	cfg   Config
	log   *slog.Logger
	out   PacketWriter
	codec *hdrcomp.Codec // nil unless header compression is enabled

	mu        sync.Mutex
	dataConn  net.Conn
	connected bool
	fc        *flowControl

	// Counters (cumulative for the life of the Client).
	pktsIn           atomic.Uint64
	bytesIn          atomic.Uint64
	pktsOut          atomic.Uint64
	bytesOut         atomic.Uint64
	dropNotConnected atomic.Uint64
	dropCRC          atomic.Uint64
	dropOversize     atomic.Uint64
	lastBuffer       atomic.Int64
}

// New validates the configuration and returns a ready Client. out receives IP
// packets decoded from the radio link (typically the TUN device).
func New(cfg Config, out PacketWriter) (*Client, error) {
	cfg.withDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	c := &Client{cfg: cfg, log: cfg.Logger, out: out}
	if cfg.HeaderComp {
		c.codec = hdrcomp.New()
	}
	return c, nil
}

// Stats is a point-in-time snapshot of the client counters.
type Stats struct {
	PacketsIn        uint64
	BytesIn          uint64
	PacketsOut       uint64
	BytesOut         uint64
	DropNotConnected uint64
	DropCRC          uint64
	DropOversize     uint64
	Buffer           int64
	Connected        bool
}

// Stats returns a snapshot of the current counters.
func (c *Client) Stats() Stats {
	c.mu.Lock()
	connected := c.connected
	c.mu.Unlock()
	return Stats{
		PacketsIn:        c.pktsIn.Load(),
		BytesIn:          c.bytesIn.Load(),
		PacketsOut:       c.pktsOut.Load(),
		BytesOut:         c.bytesOut.Load(),
		DropNotConnected: c.dropNotConnected.Load(),
		DropCRC:          c.dropCRC.Load(),
		DropOversize:     c.dropOversize.Load(),
		Buffer:           c.lastBuffer.Load(),
		Connected:        connected,
	}
}

// Run drives the client until ctx is cancelled. It reconnects to the modem
// with a fixed backoff on any failure (this is a daemon).
func (c *Client) Run(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := c.runModem(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.log.Warn("modem connection lost; reconnecting",
			"err", err, "backoff", c.cfg.ModemBackoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.cfg.ModemBackoff):
		}
	}
}

// runModem handles a single modem connection: dial both ports, handshake, then
// run the ARQ session loop until the connection fails or ctx is cancelled.
func (c *Client) runModem(ctx context.Context) error {
	cmdAddr := net.JoinHostPort(c.cfg.Host, strconv.Itoa(c.cfg.CmdPort))
	dataAddr := net.JoinHostPort(c.cfg.Host, strconv.Itoa(c.cfg.CmdPort+1))

	d := net.Dialer{Timeout: 5 * time.Second}
	cmdConn, err := d.DialContext(ctx, "tcp", cmdAddr)
	if err != nil {
		return fmt.Errorf("connect command port %s: %w (Is VARA FM running?)", cmdAddr, err)
	}
	defer cmdConn.Close()
	dataConn, err := d.DialContext(ctx, "tcp", dataAddr)
	if err != nil {
		return fmt.Errorf("connect data port %s: %w", dataAddr, err)
	}

	c.log.Info("connected to VARA FM modem", "cmd", cmdAddr, "data", dataAddr)

	c.mu.Lock()
	c.dataConn = dataConn
	c.connected = false
	c.fc = nil
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.dataConn = nil
		c.connected = false
		c.fc = nil
		c.mu.Unlock()
	}()

	lines := make(chan message, 64)
	errc := make(chan error, 1)
	go c.readCommandLines(cmdConn, lines, errc)

	inboundDone := make(chan struct{})
	go func() {
		defer close(inboundDone)
		c.pumpInbound(dataConn)
	}()
	// Close the data connection to unblock the inbound pump, then wait for it
	// to exit. This must run before the deferred state cleanup above; because
	// defers are LIFO, registering it here executes it first.
	defer func() {
		dataConn.Close()
		<-inboundDone
	}()

	if err := c.handshake(cmdConn); err != nil {
		return err
	}

	return c.runSessions(ctx, cmdConn, lines, errc)
}

// runSessions loops over ARQ sessions on an established modem connection,
// re-listening or re-dialing after each clean disconnect.
func (c *Client) runSessions(ctx context.Context, cmdConn net.Conn, lines <-chan message, errc <-chan error) error {
	for {
		conn, err := c.establish(ctx, cmdConn, lines, errc)
		if err != nil {
			return c.sessionExit(ctx, cmdConn, lines, errc, err)
		}
		c.log.Info("ARQ session connected", "src", conn.src, "dst", conn.dst, "bw", conn.bw)

		if c.codec != nil {
			c.codec.Reset()
		}
		fc := newFlowControl(c.cfg.HighWM, c.cfg.LowWM)
		c.mu.Lock()
		c.connected = true
		c.fc = fc
		c.mu.Unlock()
		if c.cfg.OnSessionUp != nil {
			c.cfg.OnSessionUp()
		}
		start := time.Now()

		err = c.serveConnected(ctx, cmdConn, lines, errc, fc)

		c.mu.Lock()
		c.connected = false
		c.fc = nil
		c.mu.Unlock()
		if c.cfg.OnSessionDown != nil {
			c.cfg.OnSessionDown()
		}
		c.log.Info("ARQ session ended",
			"duration", time.Since(start).Round(time.Second),
			"pkts_in", c.pktsIn.Load(), "pkts_out", c.pktsOut.Load())

		if err != nil {
			return c.sessionExit(ctx, cmdConn, lines, errc, err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// sessionExit handles a terminal error from establish/serveConnected: on ctx
// cancellation it disconnects gracefully and returns ctx.Err(); otherwise it
// propagates the modem error to trigger a reconnect.
func (c *Client) sessionExit(ctx context.Context, cmdConn net.Conn, lines <-chan message, errc <-chan error, err error) error {
	if ctx.Err() != nil {
		c.gracefulDisconnect(cmdConn, lines, errc)
		return ctx.Err()
	}
	return err
}

// handshake performs the startup command sequence.
//
// VARA FM has no BW command (that is VARA HF); its narrow/wide mode is selected
// in the VARA FM application, so Bandwidth is left empty there. For VARA HF set
// Bandwidth to a command such as "BW2300" and it is sent verbatim.
func (c *Client) handshake(conn net.Conn) error {
	cmds := []string{
		"VERSION",
		"MYCALL " + c.cfg.MyCall,
	}
	if c.cfg.Bandwidth != "" {
		cmds = append(cmds, c.cfg.Bandwidth)
	}
	if c.cfg.P2P {
		cmds = append(cmds, "P2P SESSION")
	}
	cmds = append(cmds, "COMPRESSION "+onOff(c.cfg.Compression))
	for _, cmd := range cmds {
		if err := c.sendCmd(conn, cmd); err != nil {
			return fmt.Errorf("handshake: %w", err)
		}
	}
	return nil
}

// establish brings up an ARQ session per the configured mode.
func (c *Client) establish(ctx context.Context, conn net.Conn, lines <-chan message, errc <-chan error) (message, error) {
	if c.cfg.Listen {
		return c.establishListen(ctx, conn, lines, errc)
	}
	return c.establishConnect(ctx, conn, lines, errc)
}

func (c *Client) establishListen(ctx context.Context, conn net.Conn, lines <-chan message, errc <-chan error) (message, error) {
	if err := c.sendCmd(conn, "LISTEN ON"); err != nil {
		return message{}, err
	}
	c.log.Info("listening for incoming connections", "mycall", c.cfg.MyCall)
	for {
		select {
		case <-ctx.Done():
			return message{}, ctx.Err()
		case err := <-errc:
			return message{}, err
		case m := <-lines:
			if m.kind == msgConnected {
				return m, nil
			}
			c.handleAsync(m)
		}
	}
}

func (c *Client) establishConnect(ctx context.Context, conn net.Conn, lines <-chan message, errc <-chan error) (message, error) {
	for attempt := 1; attempt <= c.cfg.ConnectRetries; attempt++ {
		if err := c.sendCmd(conn, fmt.Sprintf("CONNECT %s %s", c.cfg.MyCall, c.cfg.ConnectTo)); err != nil {
			return message{}, err
		}
		c.log.Info("dialing remote station",
			"remote", c.cfg.ConnectTo, "attempt", attempt, "of", c.cfg.ConnectRetries)

		timeout := time.NewTimer(c.cfg.ConnectTimeout)
		connected, m, err := c.waitConnect(ctx, lines, errc, timeout.C)
		timeout.Stop()
		if err != nil {
			return message{}, err
		}
		if connected {
			return m, nil
		}
		// Timed out: abort this attempt and back off before retrying.
		c.log.Warn("connect attempt timed out", "attempt", attempt)
		_ = c.sendCmd(conn, "ABORT")
		if attempt < c.cfg.ConnectRetries {
			select {
			case <-ctx.Done():
				return message{}, ctx.Err()
			case <-time.After(c.cfg.ConnectBackoff):
			}
		}
	}
	return message{}, fmt.Errorf("no answer from %s after %d attempts", c.cfg.ConnectTo, c.cfg.ConnectRetries)
}

// waitConnect waits for a CONNECTED message, a timeout, ctx cancel, or a modem
// error. It returns (connected, message, error).
func (c *Client) waitConnect(ctx context.Context, lines <-chan message, errc <-chan error, timeout <-chan time.Time) (bool, message, error) {
	for {
		select {
		case <-ctx.Done():
			return false, message{}, ctx.Err()
		case err := <-errc:
			return false, message{}, err
		case <-timeout:
			return false, message{}, nil
		case m := <-lines:
			if m.kind == msgConnected {
				return true, m, nil
			}
			c.handleAsync(m)
		}
	}
}

// serveConnected consumes command-port messages during an active ARQ session,
// feeding flow control, until DISCONNECTED (returns nil), ctx cancel, or a
// modem error.
func (c *Client) serveConnected(ctx context.Context, conn net.Conn, lines <-chan message, errc <-chan error, fc *flowControl) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errc:
			return err
		case m := <-lines:
			switch m.kind {
			case msgDisconnected:
				return nil
			case msgBuffer:
				c.lastBuffer.Store(int64(m.buffer))
				fc.set(m.buffer)
			default:
				c.handleAsync(m)
			}
		}
	}
}

// gracefulDisconnect attempts a clean teardown: DISCONNECT, wait up to 5s for
// DISCONNECTED, then ABORT.
func (c *Client) gracefulDisconnect(conn net.Conn, lines <-chan message, errc <-chan error) {
	c.log.Info("shutting down; disconnecting ARQ session")
	_ = c.sendCmd(conn, "DISCONNECT")
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case <-timeout.C:
			_ = c.sendCmd(conn, "ABORT")
			return
		case <-errc:
			return
		case m := <-lines:
			if m.kind == msgDisconnected {
				return
			}
		}
	}
}

// handleAsync logs informational async messages and tracks BUFFER outside of an
// active session.
func (c *Client) handleAsync(m message) {
	switch m.kind {
	case msgBuffer:
		c.lastBuffer.Store(int64(m.buffer))
	case msgPTTOn:
		c.log.Debug("PTT ON")
	case msgPTTOff:
		c.log.Debug("PTT OFF")
	case msgBusyOn:
		c.log.Debug("channel busy")
	case msgBusyOff:
		c.log.Debug("channel clear")
	case msgPending:
		c.log.Info("incoming connection pending")
	case msgCancelPending:
		c.log.Info("pending connection cancelled")
	case msgRegistered:
		c.log.Info("modem registration", "msg", m.raw)
	case msgWrong:
		c.log.Warn("modem rejected a command (WRONG)")
	case msgIAmAlive, msgOK:
		// routine; already logged verbatim at debug level by the reader.
	default:
		// unknown lines are logged verbatim by readCommandLines; ignore.
	}
}

// SendPacket frames and writes an IP packet to the data port if a session is
// active; otherwise it drops the packet (stale IP packets are worse than lost
// ones — TCP will retransmit).
func (c *Client) SendPacket(pkt []byte) {
	payload := pkt
	if c.codec != nil {
		payload = c.codec.Compress(pkt)
	}
	if _, ok := c.writeFrame(payload); ok {
		c.bytesOut.Add(uint64(len(pkt)))
	}
}

// SendFrame writes an already-final on-air payload (typically a mux message) to
// the data port if a session is active; otherwise it drops it and returns
// ErrNotConnected so the caller can tear down the affected stream. Unlike
// SendPacket it applies no header compression: PEP mode carries mux messages,
// not raw IP. Callers gate with WaitSendable first for flow control.
func (c *Client) SendFrame(payload []byte) error {
	if _, ok := c.writeFrame(payload); !ok {
		return ErrNotConnected
	}
	c.bytesOut.Add(uint64(len(payload)))
	return nil
}

// writeFrame frames payload and writes it to the data port, returning the
// number of on-air bytes written and whether it was sent (false = dropped
// because no session is active or the write failed).
func (c *Client) writeFrame(payload []byte) (int, bool) {
	c.mu.Lock()
	conn := c.dataConn
	connected := c.connected
	fc := c.fc
	c.mu.Unlock()

	if !connected || conn == nil {
		c.dropNotConnected.Add(1)
		return 0, false
	}
	frame := framing.Encode(payload)
	n, err := conn.Write(frame)
	if err != nil {
		c.log.Warn("data write failed", "err", err)
		return 0, false
	}
	if fc != nil {
		fc.add(n)
	}
	c.pktsOut.Add(1)
	return n, true
}

// WaitSendable blocks while flow control is gating transmission. It returns
// immediately when no session is active (the caller should then read and drop).
func (c *Client) WaitSendable(ctx context.Context) error {
	c.mu.Lock()
	fc := c.fc
	connected := c.connected
	c.mu.Unlock()
	if !connected || fc == nil {
		return nil
	}
	return fc.waitSendable(ctx)
}

// pumpInbound reads the data port, decodes frames, and writes packets to the
// sink. It runs for the lifetime of a modem connection and returns when the
// data connection is closed.
func (c *Client) pumpInbound(dataConn net.Conn) {
	dec := framing.NewDecoder(c.cfg.MaxPayload)
	buf := make([]byte, 8192)
	var prevCRC, prevOver uint64
	for {
		n, err := dataConn.Read(buf)
		if n > 0 {
			for _, payload := range dec.Feed(buf[:n]) {
				c.deliverPayload(payload)
			}
			prevCRC = c.foldDrop(&c.dropCRC, dec.Stats.DroppedCRC, prevCRC)
			prevOver = c.foldDrop(&c.dropOversize, dec.Stats.DroppedOversize, prevOver)
		}
		if err != nil {
			return
		}
	}
}

// deliverPayload decompresses a decoded frame payload if header compression is
// enabled, then delivers the resulting IP packet to the sink. In PEP mode
// (OnFrame set) the payload is a mux message routed by the datapath instead.
func (c *Client) deliverPayload(payload []byte) {
	if c.cfg.OnFrame != nil {
		c.pktsIn.Add(1)
		c.bytesIn.Add(uint64(len(payload)))
		c.cfg.OnFrame(payload)
		return
	}
	pkt := payload
	if c.codec != nil {
		p, err := c.codec.Decompress(payload)
		if err != nil {
			c.log.Warn("header decompression failed; dropping packet", "err", err)
			return
		}
		pkt = p
	}
	c.deliver(pkt)
}

// deliver writes a decoded packet to the sink and updates inbound counters.
func (c *Client) deliver(pkt []byte) {
	if _, err := c.out.WritePacket(pkt); err != nil {
		c.log.Warn("tun write failed", "err", err)
		return
	}
	c.pktsIn.Add(1)
	c.bytesIn.Add(uint64(len(pkt)))
}

// foldDrop adds the delta between a decoder's cumulative drop count and the
// previously recorded value into a client counter, returning the new previous.
func (c *Client) foldDrop(counter *atomic.Uint64, cur, prev uint64) uint64 {
	if d := cur - prev; d > 0 {
		counter.Add(d)
	}
	return cur
}

// readCommandLines reads the command socket as a stream, splitting on \r
// (tolerating \r\n), and forwards parsed messages. On read error it reports via
// errc and returns.
func (c *Client) readCommandLines(conn net.Conn, out chan<- message, errc chan<- error) {
	r := bufio.NewReader(conn)
	var line []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			errc <- err
			return
		}
		switch b {
		case '\r':
			s := string(line)
			line = line[:0]
			if s == "" {
				continue
			}
			c.log.Debug("<< " + s)
			out <- parseLine(s)
		case '\n':
			// tolerate \r\n and bare \n as line terminators
		default:
			line = append(line, b)
		}
	}
}

func (c *Client) sendCmd(conn net.Conn, cmd string) error {
	c.log.Debug(">> " + cmd)
	_, err := conn.Write([]byte(cmd + "\r"))
	return err
}

func onOff(b bool) string {
	if b {
		return "ON"
	}
	return "OFF"
}
