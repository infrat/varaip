package pep

import (
	"errors"
	"net"
	"net/netip"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"

	"varaip/internal/mux"
)

// acceptOpen registers a re-originated stream synchronously (so DATA/CLOSE that
// follow the OPEN on the ordered receive path are buffered, not dropped) and
// then dials the destination off the receive path.
func (p *PEP) acceptOpen(m mux.Message) {
	p.logTLSFlow(m)
	st := mux.NewStream(m.SID)
	_ = st.Fire(mux.EventOpen)
	_ = st.Fire(mux.EventDialOK) // establish optimistically; RESET on dial failure
	sc := p.register(m.SID, st, nil)
	if sc == nil {
		_ = p.link.WriteMux(mux.Reset(m.SID, mux.ReasonLocalAbort))
		return
	}
	go p.dialAndAttach(m, sc)
}

// dialAndAttach dials the destination named in an OPEN, then attaches the conn
// and starts pumping bytes. How it dials depends on the role (see dial).
func (p *PEP) dialAndAttach(m mux.Message, sc *streamConn) {
	conn, err := p.dial(m)
	if err != nil {
		if fired, _ := sc.fire(mux.EventReset); fired {
			_ = p.link.WriteMux(mux.Reset(sc.id, dialReason(err)))
		}
		p.hardTeardown(sc)
		return
	}
	sc.attach(conn)
	go p.pump(sc)
}

// dial opens the re-originated connection to the destination in an OPEN.
//
// In RoleGateway it dials out the host OS network stack (a real socket), so the
// connection egresses to the real internet destination and the OS performs
// ordinary source NAT — this is what turns the endpoint into an internet
// gateway. In RolePeer (and RoleClient, which normally does not receive OPENs)
// it dials through the userspace netstack sourced from the peer IP, so the
// local server sees an ordinary inbound connection from the peer's address.
func (p *PEP) dial(m mux.Message) (net.Conn, error) {
	dst := netip.AddrPortFrom(netip.AddrFrom4(m.DstIP), m.DstPort)
	if p.role == RoleGateway {
		var d net.Dialer
		return d.DialContext(p.ctx, "tcp", dst.String())
	}
	local := tcpip.FullAddress{NIC: nicID, Addr: p.ns.addr, Port: m.SrcPort}
	remote := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom4(m.DstIP), Port: m.DstPort}
	return gonet.DialTCPWithBind(p.ctx, p.ns.stack, local, remote, ipv4.ProtocolNumber)
}

// httpsPort is the well-known TLS/HTTPS port whose traffic almost certainly
// carries encrypted content.
const httpsPort = 443

// logTLSFlow records, on the gateway, each re-originated stream that is almost
// certainly encrypted (destined for the HTTPS port). It never blocks the flow:
// amateur-radio rules prohibit transmitting encrypted content to obscure
// meaning, and this leaves an audit trail so the operator can see what crossed
// the air. See docs/gateway-mode.md.
func (p *PEP) logTLSFlow(m mux.Message) {
	if p.role != RoleGateway || m.DstPort != httpsPort {
		return
	}
	dst := netip.AddrPortFrom(netip.AddrFrom4(m.DstIP), m.DstPort)
	p.log.Warn("gateway forwarding likely-encrypted TLS flow (operator responsibility)",
		"sid", m.SID, "dst", dst.String())
}

// dialReason maps a failed dial to a RESET reason code.
func dialReason(err error) mux.Reason {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return mux.ReasonDialTimeout
	}
	return mux.ReasonRefused
}
