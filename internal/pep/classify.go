package pep

import "encoding/binary"

// isTCPv4 reports whether pkt is a non-fragmented IPv4 TCP segment, which the
// PEP terminates locally. Everything else — UDP, ICMP, IPv6, and IPv4 fragments
// (which lack a complete transport header) — returns false and takes the raw
// passthrough lane so tools like ping keep working unchanged.
func isTCPv4(pkt []byte) bool {
	if len(pkt) < 20 {
		return false
	}
	if pkt[0]>>4 != 4 { // IPv4 only; IPv6 goes raw
		return false
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || len(pkt) < ihl {
		return false
	}
	// Fragmentation: a non-zero fragment offset, or the More-Fragments flag,
	// means this datagram is split across frames and cannot be terminated.
	fragWord := binary.BigEndian.Uint16(pkt[6:8])
	const moreFragments = 0x2000
	const fragOffsetMask = 0x1fff
	if fragWord&fragOffsetMask != 0 || fragWord&moreFragments != 0 {
		return false
	}
	const protoTCP = 6
	return pkt[9] == protoTCP
}

// forwardableRaw reports whether a non-TCP IP packet is worth spending the radio
// link on. The raw passthrough lane carries UDP/ICMP/etc. verbatim, but an
// operating system attached to the TUN emits a constant stream of broadcast and
// multicast housekeeping — NetBIOS, LLMNR, mDNS, SSDP, IGMP, DHCP, and IPv6
// neighbor discovery — that has no destination across a point-to-point RF link
// and would otherwise saturate it. Such noise is dropped; ordinary unicast
// (including ping to the peer) is forwarded unchanged.
func forwardableRaw(pkt []byte) bool {
	if len(pkt) < 20 {
		return false
	}
	switch pkt[0] >> 4 {
	case 4:
		return forwardableV4dst(pkt[16:20])
	case 6:
		// No IPv6 is routed over the IPv4 point-to-point link, so everything
		// the OS emits on it is link-local ND/MLD/RS housekeeping. Drop it.
		return false
	default:
		return false
	}
}

// forwardableV4dst applies the IPv4 destination policy for the raw lane.
func forwardableV4dst(dst []byte) bool {
	switch {
	case dst[0] == 255 && dst[1] == 255 && dst[2] == 255 && dst[3] == 255:
		return false // limited broadcast 255.255.255.255
	case dst[0] >= 224 && dst[0] <= 239:
		return false // multicast 224.0.0.0/4
	case dst[0] == 169 && dst[1] == 254:
		return false // link-local 169.254.0.0/16 (APIPA)
	case dst[3] == 255:
		return false // directed broadcast of a /24 (the NetBIOS/LLMNR target)
	default:
		return true
	}
}
