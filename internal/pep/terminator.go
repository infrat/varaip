package pep

import (
	"net"

	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"

	"varaip/internal/mux"
)

// maxInFlight bounds the number of simultaneous half-open connections the
// terminator forwarder will track.
const maxInFlight = 512

// startTerminator installs the TCP forwarder so every SYN addressed to the
// peer IP is answered locally and surfaced as an accepted connection.
func (p *PEP) startTerminator() {
	fwd := tcp.NewForwarder(p.ns.stack, 0, maxInFlight, p.onForward)
	p.ns.stack.SetTransportProtocolHandler(tcp.ProtocolNumber, fwd.HandlePacket)
}

// onForward completes the local handshake for one incoming connection and hands
// it to originate.
func (p *PEP) onForward(r *tcp.ForwarderRequest) {
	id := r.ID() // capture before Complete, which releases the request
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		p.log.Debug("pep: create endpoint failed", "err", terr)
		r.Complete(true) // send RST to the local app
		return
	}
	r.Complete(false)
	p.originate(gonet.NewTCPConn(&wq, ep), id)
}

// originate allocates a stream id, announces the connection to the peer with an
// OPEN, and starts pumping local bytes onto the link.
func (p *PEP) originate(conn net.Conn, id stack.TransportEndpointID) {
	sid := p.nextID()
	st := mux.NewStream(sid)
	_ = st.Fire(mux.EventOpen)
	_ = st.Fire(mux.EventDialOK) // originator establishes optimistically
	sc := p.register(sid, st, conn)
	if sc == nil {
		_ = conn.Close()
		return
	}
	dstIP := id.LocalAddress.As4()
	if err := p.link.WriteMux(mux.Open(sid, dstIP, id.LocalPort, id.RemotePort)); err != nil {
		p.abort(sc)
		return
	}
	go p.pump(sc)
}
