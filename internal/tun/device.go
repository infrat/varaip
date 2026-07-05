// Package tun provides a small platform-independent abstraction over a virtual
// network interface (Linux TUN, macOS utun, Windows Wintun), built on the
// WireGuard tun package. It exposes simple per-packet Read/Write semantics and
// hides the batched, offset-based API of the underlying library.
package tun

import (
	"fmt"
	"os/exec"
	"strings"

	wgtun "golang.zx2c4.com/wireguard/tun"
)

// readOffset is the headroom left at the front of every buffer. macOS requires
// at least 4 bytes (for the AF_INET/AF_INET6 prefix the WireGuard package
// writes); Linux requires room for a virtio net header when GSO is enabled. 16
// bytes satisfies every platform.
const readOffset = 16

// Device is a virtual network interface that carries bare IP packets.
type Device interface {
	// ReadPacket reads a single IP packet into buf and returns its length.
	ReadPacket(buf []byte) (int, error)
	// WritePacket writes a single IP packet.
	WritePacket(pkt []byte) (int, error)
	// Name returns the OS interface name (e.g. utun4, vara0).
	Name() string
	// MTU returns the configured MTU.
	MTU() int
	// Close tears down the interface.
	Close() error
}

// device wraps a WireGuard tun.Device, adapting its batched/offset API to
// per-packet Read/Write. It is not safe for concurrent ReadPacket calls, nor
// for concurrent WritePacket calls, but ReadPacket and WritePacket may run
// concurrently (they touch disjoint state).
type device struct {
	dev   wgtun.Device
	name  string
	mtu   int
	batch int

	rbufs  [][]byte
	rsizes []int
	queue  [][]byte
}

// Create opens a new TUN/utun/Wintun interface with the requested name and MTU.
// On macOS name must be "utun" or "utunN". On Windows, wintun.dll must be
// present next to the binary.
func Create(name string, mtu int) (Device, error) {
	wd, err := wgtun.CreateTUN(name, mtu)
	if err != nil {
		return nil, err
	}
	realName, err := wd.Name()
	if err != nil {
		_ = wd.Close()
		return nil, err
	}
	batch := wd.BatchSize()
	if batch < 1 {
		batch = 1
	}
	d := &device{
		dev:    wd,
		name:   realName,
		mtu:    mtu,
		batch:  batch,
		rbufs:  make([][]byte, batch),
		rsizes: make([]int, batch),
	}
	bufSize := readOffset + mtu + 128
	if bufSize < readOffset+1500 {
		bufSize = readOffset + 1500
	}
	for i := range d.rbufs {
		d.rbufs[i] = make([]byte, bufSize)
	}
	return d, nil
}

func (d *device) ReadPacket(buf []byte) (int, error) {
	for len(d.queue) == 0 {
		n, err := d.dev.Read(d.rbufs, d.rsizes, readOffset)
		for i := 0; i < n; i++ {
			sz := d.rsizes[i]
			pkt := make([]byte, sz)
			copy(pkt, d.rbufs[i][readOffset:readOffset+sz])
			d.queue = append(d.queue, pkt)
		}
		if err != nil {
			if len(d.queue) == 0 {
				return 0, err
			}
			break
		}
	}
	pkt := d.queue[0]
	d.queue = d.queue[1:]
	return copy(buf, pkt), nil
}

func (d *device) WritePacket(pkt []byte) (int, error) {
	buf := make([]byte, readOffset+len(pkt))
	copy(buf[readOffset:], pkt)
	if _, err := d.dev.Write([][]byte{buf}, readOffset); err != nil {
		return 0, err
	}
	return len(pkt), nil
}

func (d *device) Name() string { return d.name }
func (d *device) MTU() int     { return d.mtu }
func (d *device) Close() error { return d.dev.Close() }

// Configure assigns point-to-point addresses and MTU to the interface and
// brings it up. The implementation is platform-specific.
func Configure(name, localIP, peerIP string, mtu int) error {
	return configureInterface(name, localIP, peerIP, mtu)
}

// runCmd runs an external command, wrapping failures with the combined output.
func runCmd(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s",
			name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
