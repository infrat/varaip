package pep

import "testing"

func TestIsTCPv4(t *testing.T) {
	// Minimal IPv4 header helper: version/IHL=0x45, proto at byte 9.
	ipv4 := func(proto byte, fragWord uint16) []byte {
		p := make([]byte, 20)
		p[0] = 0x45
		p[6] = byte(fragWord >> 8)
		p[7] = byte(fragWord)
		p[9] = proto
		return p
	}

	cases := []struct {
		name string
		pkt  []byte
		want bool
	}{
		{"tcp", ipv4(6, 0), true},
		{"udp", ipv4(17, 0), false},
		{"icmp", ipv4(1, 0), false},
		{"tcp fragment offset", ipv4(6, 0x0001), false},
		{"tcp more-fragments", ipv4(6, 0x2000), false},
		{"ipv6", []byte{0x60, 0, 0, 0, 0, 0, 6, 64, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, false},
		{"too short", []byte{0x45, 0, 0}, false},
		{"truncated header", func() []byte { p := make([]byte, 20); p[0] = 0x46; return p }(), false},
		{"empty", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTCPv4(tc.pkt); got != tc.want {
				t.Fatalf("isTCPv4(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestForwardableRaw(t *testing.T) {
	// Minimal IPv4 header with a chosen destination address (bytes 16..20).
	v4 := func(dst [4]byte) []byte {
		p := make([]byte, 20)
		p[0] = 0x45
		p[9] = 17 // UDP
		copy(p[16:20], dst[:])
		return p
	}

	cases := []struct {
		name string
		pkt  []byte
		want bool
	}{
		{"unicast peer", v4([4]byte{10, 44, 0, 2}), true},
		{"unicast host", v4([4]byte{10, 44, 0, 7}), true},
		{"limited broadcast", v4([4]byte{255, 255, 255, 255}), false},
		{"directed broadcast /24", v4([4]byte{10, 44, 0, 255}), false},
		{"multicast low", v4([4]byte{224, 0, 0, 251}), false},
		{"multicast high", v4([4]byte{239, 255, 255, 250}), false},
		{"link-local apipa", v4([4]byte{169, 254, 1, 5}), false},
		{"ipv6", []byte{0x60, 0, 0, 0, 0, 0, 6, 64, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, false},
		{"too short", []byte{0x45, 0, 0}, false},
		{"empty", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := forwardableRaw(tc.pkt); got != tc.want {
				t.Fatalf("forwardableRaw(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
