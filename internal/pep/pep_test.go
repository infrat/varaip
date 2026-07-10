package pep

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"

	"varaip/internal/mux"
)

// writerFunc adapts a function to the PacketWriter interface.
type writerFunc func(pkt []byte) (int, error)

func (f writerFunc) WritePacket(pkt []byte) (int, error) { return f(pkt) }

// injectWriter forwards outbound packets (copied, since the source view is
// recycled after the drain loop advances) into another stack.
func injectWriter(sink func([]byte)) writerFunc {
	return func(pkt []byte) (int, error) {
		sink(append([]byte(nil), pkt...))
		return len(pkt), nil
	}
}

// testLink is an in-memory mux link that delivers messages, in order, to a peer
// PEP and tallies the message types (and DATA/CREDIT byte volumes) it carried
// (the "air").
type testLink struct {
	out chan []byte

	mu          sync.Mutex
	counts      map[mux.Type]int
	dataBytes   int
	creditBytes int
	guard       func() // optional invariant check, run under mu after tallying
}

func newTestLink() *testLink {
	return &testLink{out: make(chan []byte, 4096), counts: make(map[mux.Type]int)}
}

func (l *testLink) WriteMux(msg []byte) error {
	cp := append([]byte(nil), msg...)
	if m, err := mux.Decode(cp); err == nil {
		l.mu.Lock()
		l.counts[m.Type]++
		switch m.Type {
		case mux.TypeData:
			l.dataBytes += len(m.Payload)
		case mux.TypeCredit:
			l.creditBytes += int(m.Credit)
		}
		if l.guard != nil {
			l.guard()
		}
		l.mu.Unlock()
	}
	l.out <- cp
	return nil
}

// deliver drains the link into the peer's HandleMux, preserving order.
func (l *testLink) deliver(ctx context.Context, peer *PEP) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-l.out:
			peer.HandleMux(msg)
		}
	}
}

func (l *testLink) count(t mux.Type) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[t]
}

func (l *testLink) creditBytesTotal() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.creditBytes
}

// tcpipAddr converts a netip.Addr to a gVisor address.
func tcpipAddr(a netip.Addr) tcpip.Address { return tcpip.AddrFrom4(a.As4()) }

// TestPEPEndToEndEcho wires two PEPs through an in-memory air link and two host
// netstacks (the local app and server). It opens a TCP connection through the
// terminator, the peer re-originates it to the server, and asserts byte-for-byte
// integrity — while the air carries only mux messages, never TCP ACKs.
func TestPEPEndToEndEcho(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	h := newHarness(t, ctx, 0)

	// Server on the east host, listening on the east IP.
	serverErr := make(chan error, 1)
	go runEchoServer(t, h.eastHost, h.eastIP, serverErr)

	// App on the west host dials the east IP; the west PEP terminates locally.
	payload := bytes.Repeat([]byte("the quick brown fox 0123456789 "), 40)
	got := dialAndEcho(ctx, t, h.westHost, h.eastIP, payload)

	if !bytes.Equal(got, payload) {
		t.Fatalf("echo mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("echo server: %v", err)
	}

	// The air must have carried an OPEN and DATA, and never anything but mux
	// messages. There is no TCP ACK message type in the mux protocol, so by
	// construction no per-segment ACKs traversed the link.
	if h.westLink.count(mux.TypeOpen) != 1 {
		t.Fatalf("west→east OPEN count = %d, want 1", h.westLink.count(mux.TypeOpen))
	}
	if h.westLink.count(mux.TypeData) == 0 {
		t.Fatal("west→east carried no DATA")
	}
	if h.eastLink.count(mux.TypeData) == 0 {
		t.Fatal("east→west carried no echoed DATA")
	}
}

// TestPEPDialRefused asserts that when the re-originator's dial is refused (no
// server on the far side), the peer emits a RESET which tears down the local,
// already-accepted connection.
func TestPEPDialRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	h := newHarness(t, ctx, 0)
	// No listener on the east host: the re-originator dial must be refused.

	conn, err := gonet.DialContextTCP(ctx, h.westHost.stack, tcpip.FullAddress{
		NIC: nicID, Addr: tcpipAddr(h.eastIP), Port: 9999,
	}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatalf("dial (local terminate should succeed): %v", err)
	}
	defer conn.Close()

	// The local connection is accepted locally, but the far dial fails and a
	// RESET arrives; the local conn must then error out rather than hang.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, rerr := conn.Read(make([]byte, 1)); rerr == nil {
		t.Fatal("expected the local conn to be reset after a refused re-originate")
	}
	if h.eastLink.count(mux.TypeReset) == 0 {
		t.Fatal("east→west carried no RESET for the refused dial")
	}
}

// TestPEPCreditThrottlesSender asserts the per-stream credit window: a bulk
// transfer far larger than the initial credit still completes byte-for-byte, but
// the sender never has more un-credited bytes in flight than the window allows,
// so a slow remote reader cannot make it buffer unboundedly.
func TestPEPCreditThrottlesSender(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const initialCredit = 16 * 1024
	h := newHarness(t, ctx, initialCredit)

	// Track the peak un-credited in-flight volume (DATA sent west→east minus
	// CREDIT granted east→west). Updated under westLink.mu by the guard hook.
	var peakInFlight int
	h.westLink.guard = func() {
		if inflight := h.westLink.dataBytes - h.eastLink.creditBytesTotal(); inflight > peakInFlight {
			peakInFlight = inflight
		}
	}

	// East server drains everything and reports the bytes it received.
	received := make(chan []byte, 1)
	go func() {
		ln, err := gonet.ListenTCP(h.eastHost.stack, tcpip.FullAddress{
			NIC: nicID, Addr: tcpipAddr(h.eastIP), Port: 80,
		}, ipv4.ProtocolNumber)
		if err != nil {
			received <- nil
			return
		}
		defer ln.Close()
		conn, err := ln.Accept()
		if err != nil {
			received <- nil
			return
		}
		defer conn.Close()
		got, _ := io.ReadAll(conn)
		received <- got
	}()

	// A payload many windows in size, with a position-dependent pattern so any
	// reordering or corruption is caught.
	payload := make([]byte, 128*1024)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}

	conn, err := gonet.DialContextTCP(ctx, h.westHost.stack, tcpip.FullAddress{
		NIC: nicID, Addr: tcpipAddr(h.eastIP), Port: 80,
	}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	go func() {
		if _, werr := conn.Write(payload); werr == nil {
			_ = conn.CloseWrite()
		}
	}()

	got := <-received
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(payload))
	}

	// The transfer is far larger than one window, so it can only have completed
	// by the receiver granting CREDIT as it drained.
	if h.eastLink.count(mux.TypeCredit) == 0 {
		t.Fatal("east→west granted no CREDIT for a multi-window transfer")
	}
	h.westLink.mu.Lock()
	peak := peakInFlight
	h.westLink.mu.Unlock()
	if peak > initialCredit {
		t.Fatalf("un-credited in-flight bytes %d exceeded the credit window %d", peak, initialCredit)
	}
	if peak == 0 {
		t.Fatal("no DATA was sent; the credit invariant was never exercised")
	}
}

// harness wires two PEPs through an in-memory air link plus two host netstacks
// (the local app and server sides), and starts all pump goroutines.
type harness struct {
	westHost, eastHost *netStack
	westPEP, eastPEP   *PEP
	westLink, eastLink *testLink
	westIP, eastIP     netip.Addr
}

func newHarness(t *testing.T, ctx context.Context, initialCredit int) *harness {
	t.Helper()
	const mtu = 1500
	westIP := netip.MustParseAddr("10.0.0.1") // west local IP / east peer IP
	eastIP := netip.MustParseAddr("10.0.0.2") // east local IP / west peer IP

	h := &harness{
		westHost: mustNetStack(t, westIP, mtu),
		eastHost: mustNetStack(t, eastIP, mtu),
		westLink: newTestLink(),
		eastLink: newTestLink(),
		westIP:   westIP,
		eastIP:   eastIP,
	}
	// West owns the east IP (terminates conns to it); east owns the west IP.
	h.westPEP = mustPEP(t, Options{PeerIP: eastIP, Odd: true, MTU: mtu, InitialCredit: initialCredit,
		TUN: injectWriter(h.westHost.inject), Link: h.westLink})
	h.eastPEP = mustPEP(t, Options{PeerIP: westIP, Odd: false, MTU: mtu, InitialCredit: initialCredit,
		TUN: injectWriter(h.eastHost.inject), Link: h.eastLink})

	// Wire the TUN sides: each host's outbound packets feed its PEP.
	go h.westHost.drainOutbound(ctx, injectWriter(h.westPEP.Inject))
	go h.eastHost.drainOutbound(ctx, injectWriter(h.eastPEP.Inject))
	// Wire the air: each PEP's link delivers to the other PEP.
	go h.westLink.deliver(ctx, h.eastPEP)
	go h.eastLink.deliver(ctx, h.westPEP)

	go func() { _ = h.westPEP.Run(ctx) }()
	go func() { _ = h.eastPEP.Run(ctx) }()
	return h
}

// runEchoServer accepts one connection on host:80 and echoes it back.
func runEchoServer(t *testing.T, host *netStack, ip netip.Addr, done chan<- error) {
	t.Helper()
	ln, err := gonet.ListenTCP(host.stack, tcpip.FullAddress{
		NIC: nicID, Addr: tcpipAddr(ip), Port: 80,
	}, ipv4.ProtocolNumber)
	if err != nil {
		done <- err
		return
	}
	defer ln.Close()
	conn, err := ln.Accept()
	if err != nil {
		done <- err
		return
	}
	defer conn.Close()
	_, err = io.Copy(conn, conn) // echo until the client half-closes
	done <- err
}

// dialAndEcho dials host:80 through the app host, sends payload, half-closes,
// and reads the echoed bytes back.
func dialAndEcho(ctx context.Context, t *testing.T, host *netStack, dst netip.Addr, payload []byte) []byte {
	t.Helper()
	conn, err := gonet.DialContextTCP(ctx, host.stack, tcpip.FullAddress{
		NIC: nicID, Addr: tcpipAddr(dst), Port: 80,
	}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	writeDone := make(chan error, 1)
	go func() {
		_, werr := conn.Write(payload)
		if werr == nil {
			werr = conn.CloseWrite()
		}
		writeDone <- werr
	}()

	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if werr := <-writeDone; werr != nil {
		t.Fatalf("write payload: %v", werr)
	}
	return got
}

func mustNetStack(t *testing.T, ip netip.Addr, mtu int) *netStack {
	t.Helper()
	ns, err := newNetStack(RolePeer, ip, mtu, discardLogger())
	if err != nil {
		t.Fatalf("newNetStack(%s): %v", ip, err)
	}
	return ns
}

func mustPEP(t *testing.T, opts Options) *PEP {
	t.Helper()
	p, err := New(opts)
	if err != nil {
		t.Fatalf("New PEP: %v", err)
	}
	return p
}

// ensure net.Conn is referenced (keeps imports honest across refactors).
var _ net.Conn = (*gonet.TCPConn)(nil)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(discard{}, nil)) }
