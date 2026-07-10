package pep

import (
	"context"
	"log/slog"
	"net/netip"
	"sync"

	"varaip/internal/mux"
)

// MuxWriter is where the PEP sends mux messages toward the peer — normally the
// VARA data port via internal/framing. One call carries one complete mux
// message; the caller is responsible for framing it.
type MuxWriter interface {
	WriteMux(msg []byte) error
}

// Role selects the endpoint's gateway behaviour. In the default point-to-point
// deployment both ends are RolePeer. An internet-gateway deployment pairs one
// RoleClient (routes all its traffic over the link) with one RoleGateway
// (dials the real destination out its own OS network stack).
type Role int

const (
	// RolePeer is the symmetric point-to-point role: the netstack owns the peer
	// IP, terminates connections to it, and re-originates from it back to the
	// local host. This is today's behaviour.
	RolePeer Role = iota
	// RoleClient terminates TCP to any destination (promiscuous netstack) so a
	// default route can send all traffic into the tunnel toward the gateway.
	RoleClient
	// RoleGateway re-originates each stream by dialing the real destination out
	// the host OS network stack (ordinary source NAT), sharing its internet
	// connection with the client.
	RoleGateway
)

// Options configures a PEP endpoint.
type Options struct {
	// Role selects point-to-point (default), client, or gateway behaviour.
	Role Role
	// PeerIP is the far station's address. In RolePeer/RoleGateway the netstack
	// owns this address: it terminates connections to it and sources
	// re-originated connections from it. In RoleClient the netstack is
	// promiscuous and this address is used only for point-to-point addressing.
	PeerIP netip.Addr
	// Odd selects the stream-id parity: true on the caller (--connect) side,
	// false on the listener (--listen) side.
	Odd bool
	// MTU bounds the netstack link MTU and the per-DATA read size.
	MTU int
	// InitialCredit is the per-stream send window in bytes implied by each
	// OPEN (derived from --high-wm by the caller). If <= 0 it defaults to
	// 2*MTU. The CREDIT refill threshold is half this value.
	InitialCredit int
	// TUN receives the netstack's outbound IP packets (toward the local host).
	TUN PacketWriter
	// Link receives mux messages (toward the radio).
	Link MuxWriter
	// Logger is used for debug diagnostics; if nil a discard logger is used.
	Logger *slog.Logger
}

// PEP is one endpoint of the transparent proxy: a userspace TCP terminator plus
// re-originator, multiplexing all connections onto the mux Link.
type PEP struct {
	ns    *netStack
	tun   PacketWriter
	link  MuxWriter
	alloc *mux.Allocator
	mtu   int
	role  Role
	log   *slog.Logger

	initCredit      int64 // per-stream send window seeded at OPEN
	creditThreshold int64 // drained bytes that trigger a CREDIT grant

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	streams map[uint16]*streamConn
}

// New builds a PEP endpoint. It does not start pumping packets until Run.
func New(opts Options) (*PEP, error) {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	ns, err := newNetStack(opts.Role, opts.PeerIP, opts.MTU, log)
	if err != nil {
		return nil, err
	}
	initCredit := int64(opts.InitialCredit)
	if initCredit <= 0 {
		initCredit = int64(2 * opts.MTU)
	}
	threshold := initCredit / 2
	if threshold < 1 {
		threshold = 1
	}
	if err := ns.setReceiveWindow(int(initCredit)); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &PEP{
		ns:              ns,
		tun:             opts.TUN,
		link:            opts.Link,
		alloc:           mux.NewAllocator(opts.Odd),
		mtu:             opts.MTU,
		role:            opts.Role,
		log:             log,
		initCredit:      initCredit,
		creditThreshold: threshold,
		ctx:             ctx,
		cancel:          cancel,
		streams:         make(map[uint16]*streamConn),
	}
	p.startTerminator() // accept SYNs to the peer IP from now on
	return p, nil
}

// Run drains the netstack's outbound packets to the TUN until ctx is cancelled.
// It blocks for the lifetime of the endpoint. Cancelling ctx also aborts any
// in-flight re-originator dials.
func (p *PEP) Run(ctx context.Context) error {
	stop := context.AfterFunc(ctx, p.cancel)
	defer stop()
	p.ns.drainOutbound(ctx, p.tun)
	return ctx.Err()
}

// Close aborts in-flight dials and releases the PEP's dial context. It does not
// stop Run, which ends when its context is cancelled.
func (p *PEP) Close() { p.cancel() }

// ResetSession tears down every live stream and restarts the id allocator at a
// VARA session boundary (session establish or loss). Each local net.Conn is
// aborted with an RST toward the local app, so no sender is left believing that
// undelivered data crossed the air — the property that makes the split safe
// where in-tunnel ACK spoofing is not. It is safe to call with no live streams.
func (p *PEP) ResetSession() {
	p.mu.Lock()
	streams := make([]*streamConn, 0, len(p.streams))
	for _, sc := range p.streams {
		streams = append(streams, sc)
	}
	p.streams = make(map[uint16]*streamConn)
	p.alloc.Reset()
	p.mu.Unlock()

	for _, sc := range streams {
		p.teardownLocal(sc)
	}
}

// teardownLocal aborts a stream's local conn without touching the peer (the air
// is gone on session loss, so a RESET could not be delivered). It is
// idempotent and does not touch the stream registry, which ResetSession has
// already cleared.
func (p *PEP) teardownLocal(sc *streamConn) {
	sc.fire(mux.EventReset)
	sc.shutdown()
}

// Inject feeds one inbound IP packet (a TCP segment addressed to the peer IP,
// or a reply to a re-originated connection) into the netstack.
func (p *PEP) Inject(pkt []byte) {
	p.ns.inject(pkt)
}

// HandleMux consumes one decoded mux message received from the peer over the
// framing layer, routing it to the terminator/re-originator machinery. RAW and
// PING/PONG control messages are handled by Inbound, not here.
func (p *PEP) HandleMux(msg []byte) {
	m, err := mux.Decode(msg)
	if err != nil {
		p.log.Debug("pep: bad mux message", "err", err)
		return
	}
	p.handleDecoded(m)
}

// handleDecoded dispatches an already-decoded stream-level mux message.
func (p *PEP) handleDecoded(m mux.Message) {
	switch m.Type {
	case mux.TypeOpen:
		p.acceptOpen(m)
	case mux.TypeData:
		p.onData(m)
	case mux.TypeCredit:
		p.onCredit(m)
	case mux.TypeClose:
		p.onClose(m)
	case mux.TypeReset:
		p.onReset(m)
	default:
		// RAW passthrough and PING/PONG keepalive are handled by Inbound;
		// ignore them here.
	}
}

// Inbound routes one decoded framing-frame payload received from the peer: a
// RAW message is unwrapped straight to the TUN (the non-TCP passthrough lane),
// PING is answered with PONG, and everything else drives the stream machinery.
// It is the sink for the VARA client's OnFrame hook in PEP mode.
func (p *PEP) Inbound(payload []byte) {
	m, err := mux.Decode(payload)
	if err != nil {
		p.log.Debug("pep: bad mux message", "err", err)
		return
	}
	switch m.Type {
	case mux.TypeRaw:
		if _, err := p.tun.WritePacket(m.Payload); err != nil {
			p.log.Debug("pep: raw tun write failed", "err", err)
		}
	case mux.TypePing:
		if err := p.link.WriteMux(mux.Pong(m.Nonce)); err != nil {
			p.log.Debug("pep: pong write failed", "err", err)
		}
	case mux.TypePong:
		// keepalive reply; nothing to do.
	default:
		p.handleDecoded(m)
	}
}

// Outbound classifies one IP packet read from the TUN and routes it: an IPv4
// TCP segment is fed to the netstack terminator (which absorbs its ACKs and
// re-originates the stream), while UDP/ICMP/IPv6/fragments take the raw
// passthrough lane wrapped in a RAW mux message — unless forwardableRaw rejects
// them as broadcast/multicast/link-local noise that would only waste the radio.
// This is the classifier the implementation plan wires in Phase 4.
func (p *PEP) Outbound(pkt []byte) {
	if isTCPv4(pkt) {
		p.Inject(pkt)
		return
	}
	if !forwardableRaw(pkt) {
		p.log.Debug("pep: dropping non-forwardable raw packet", "len", len(pkt))
		return
	}
	if err := p.link.WriteMux(mux.Raw(pkt)); err != nil {
		p.log.Debug("pep: raw lane write failed", "err", err)
	}
}

// discard is an io.Writer sink for the fallback logger.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
