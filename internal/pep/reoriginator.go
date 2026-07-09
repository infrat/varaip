package pep

import (
	"errors"
	"net"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"

	"varaip/internal/mux"
)

// acceptOpen registers a re-originated stream synchronously (so DATA/CLOSE that
// follow the OPEN on the ordered receive path are buffered, not dropped) and
// then dials the destination off the receive path.
func (p *PEP) acceptOpen(m mux.Message) {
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

// dialAndAttach dials the destination named in an OPEN, sourcing from the peer
// IP so the local server sees an ordinary inbound connection, then attaches the
// conn and starts pumping bytes.
func (p *PEP) dialAndAttach(m mux.Message, sc *streamConn) {
	local := tcpip.FullAddress{NIC: nicID, Addr: p.ns.addr, Port: m.SrcPort}
	remote := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom4(m.DstIP), Port: m.DstPort}
	conn, err := gonet.DialTCPWithBind(p.ctx, p.ns.stack, local, remote, ipv4.ProtocolNumber)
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

// dialReason maps a failed dial to a RESET reason code.
func dialReason(err error) mux.Reason {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return mux.ReasonDialTimeout
	}
	return mux.ReasonRefused
}
