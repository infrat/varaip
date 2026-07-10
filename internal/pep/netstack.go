// Package pep implements the transparent Performance Enhancing Proxy: it
// terminates TCP locally in a userspace gVisor netstack so no TCP ACKs cross
// the half-duplex VARA link, and re-originates each connection on the far side.
//
// A single station owns exactly one address on its netstack — the *peer* IP.
// In its terminator role it answers TCP connections addressed to that peer IP
// entirely locally (the handshake and all ACKs stay on this side) and hands the
// accepted byte stream to a mux stream. In its re-originator role it dials the
// real destination named in an incoming OPEN, sourcing packets from the peer IP
// so the local server observes an ordinary inbound connection.
//
// The netstack is driven by a channel endpoint: inbound IP packets are fed with
// Inject (from the TUN/classifier) and outbound packets are drained to the TUN
// writer. This keeps the PEP independent of the platform TUN driver.
package pep

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

const (
	nicID    tcpip.NICID = 1
	queueLen             = 512 // channel endpoint depth (packets)
)

// PacketWriter is where the netstack's outbound IP packets go — normally the
// TUN device, toward the local host.
type PacketWriter interface {
	WritePacket(pkt []byte) (int, error)
}

// netStack wraps a gVisor stack that owns a single address (the peer IP) on a
// channel-backed NIC.
type netStack struct {
	stack *stack.Stack
	ep    *channel.Endpoint
	addr  tcpip.Address // the peer IP this stack owns and sources from
	log   *slog.Logger
}

// newNetStack builds the userspace stack for the given role.
//
// In RolePeer/RoleGateway the stack owns the peer IP as a single /32: it
// terminates TCP addressed to that address and sources re-originated
// connections from it. In RoleClient it instead runs promiscuous with spoofing
// enabled, so the terminator answers SYNs to *any* destination (the whole
// internet, reached via the tunnel) and can source reply packets from the real
// destination address the local app connected to.
func newNetStack(role Role, peerIP netip.Addr, mtu int, log *slog.Logger) (*netStack, error) {
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	ep := channel.New(queueLen, uint32(mtu), "")
	if err := s.CreateNIC(nicID, ep); err != nil {
		return nil, fmt.Errorf("pep: create NIC: %s", err)
	}
	addr := tcpip.AddrFrom4(peerIP.As4())
	if role == RoleClient {
		// Terminate connections to any destination and let replies be sourced
		// from arbitrary (spoofed) addresses — the client owns no single IP on
		// this stack, it owns the whole address space reachable over the link.
		if err := s.SetPromiscuousMode(nicID, true); err != nil {
			return nil, fmt.Errorf("pep: set promiscuous mode: %s", err)
		}
		if err := s.SetSpoofing(nicID, true); err != nil {
			return nil, fmt.Errorf("pep: set spoofing: %s", err)
		}
	} else {
		protoAddr := tcpip.ProtocolAddress{
			Protocol:          ipv4.ProtocolNumber,
			AddressWithPrefix: tcpip.AddressWithPrefix{Address: addr, PrefixLen: 32},
		}
		if err := s.AddProtocolAddress(nicID, protoAddr, stack.AddressProperties{}); err != nil {
			return nil, fmt.Errorf("pep: add address: %s", err)
		}
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: nicID}})
	return &netStack{stack: s, ep: ep, addr: addr, log: log}, nil
}

// setReceiveWindow pins the TCP receive buffer size so the netstack advertises a
// receive window on the order of the per-stream credit to the local app, so the
// kernel does not dump far more into netstack than the radio can drain. This
// keeps the three backpressure signals — app→netstack (TCP window),
// netstack→peer (mux credit), and PEP→modem (BUFFER gate) — consistent. window
// is clamped up to the stack minimum (tcp.MinBufferSize). The send buffer is
// left at its default: the mux credit window already bounds how much a peer may
// send us, so the re-originated conn never needs to buffer more than that.
func (n *netStack) setReceiveWindow(window int) error {
	if window < tcp.MinBufferSize {
		window = tcp.MinBufferSize
	}
	rcv := tcpip.TCPReceiveBufferSizeRangeOption{Min: tcp.MinBufferSize, Default: window, Max: window}
	if err := n.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &rcv); err != nil {
		return fmt.Errorf("pep: set receive buffer: %s", err)
	}
	return nil
}

// inject feeds one inbound IPv4 packet (from the TUN/classifier) into the stack.
func (n *netStack) inject(pkt []byte) {
	pb := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload: buffer.MakeWithData(pkt),
	})
	n.ep.InjectInbound(ipv4.ProtocolNumber, pb)
	pb.DecRef()
}

// drainOutbound copies packets the stack emits to the TUN writer until ctx is
// cancelled.
func (n *netStack) drainOutbound(ctx context.Context, w PacketWriter) {
	for {
		pkt := n.ep.ReadContext(ctx)
		if pkt == nil {
			return // context cancelled
		}
		data := pkt.ToView().AsSlice()
		_, err := w.WritePacket(data)
		pkt.DecRef()
		if err != nil {
			n.log.Debug("pep: tun write failed", "err", err)
		}
	}
}
