// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package guestnet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/tailscale/netlink"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

func TestCompleteChecksum(t *testing.T) {
	for _, payloadLen := range []int{0, 1, 2, 3, 1000, 1461} {
		src := tcpip.AddrFrom4([4]byte{192, 168, 64, 2})
		dst := tcpip.AddrFrom4([4]byte{1, 2, 3, 4})
		seg := make([]byte, header.TCPMinimumSize+payloadLen)
		for i := header.TCPMinimumSize; i < len(seg); i++ {
			seg[i] = byte(i * 7)
		}
		tcp := header.TCP(seg)
		tcp.Encode(&header.TCPFields{
			SrcPort:    1234,
			DstPort:    443,
			SeqNum:     1,
			DataOffset: header.TCPMinimumSize,
			Flags:      header.TCPFlagAck,
			WindowSize: 65535,
		})
		pseudo := header.PseudoHeaderChecksum(header.TCPProtocolNumber, src, dst, uint16(len(seg)))

		// What a NIC doing checksum offload is handed: the folded
		// pseudo-header sum, not complemented.
		tcp.SetChecksum(pseudo)
		completeChecksum(seg, header.TCPChecksumOffset)
		got := tcp.Checksum()

		tcp.SetChecksum(0)
		want := ^checksum.Checksum(seg, pseudo)
		if got != want {
			t.Errorf("payload %d: checksum = %#04x; want %#04x", payloadLen, got, want)
		}
	}
}

// openTAP creates a TAP named name the way a VMM does, returning the VMM's
// end of it. The TAP goes away when the returned file is closed.
func openTAP(t *testing.T, name string) *os.File {
	t.Helper()
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		t.Fatal(err)
	}
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		unix.Close(fd)
		t.Fatalf("TUNSETIFF: %v", err)
	}
	f := os.NewFile(uintptr(fd), "vmm:"+name)
	t.Cleanup(func() { f.Close() })
	return f
}

// skipWithoutTAPPrivileges skips the test if the process can not create a
// TAP (CAP_NET_ADMIN) or open an AF_PACKET socket (CAP_NET_RAW). It tries the
// two operations, instead of examining the user ID or the capability sets.
// Thus the tests run as root, as a user with only those capabilities, and as
// root of a user namespace. They skip when /dev/net/tun is missing, or when
// root does not have CAP_NET_ADMIN (the default in a Docker container).
func skipWithoutTAPPrivileges(t *testing.T) {
	t.Helper()
	noAccess := func(err error) bool {
		return errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENODEV)
	}
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if noAccess(err) {
		t.Skipf("can not open /dev/net/tun: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	// The TAP is not persistent, so it goes away when fd is closed.
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("gnprobe%d")
	if err != nil {
		t.Fatal(err)
	}
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); noAccess(err) {
		t.Skipf("can not create a TAP (needs CAP_NET_ADMIN): %v", err)
	} else if err != nil {
		t.Fatalf("TUNSETIFF: %v", err)
	}
	s, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
	if noAccess(err) {
		t.Skipf("can not open an AF_PACKET socket (needs CAP_NET_RAW): %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	unix.Close(s)
}

// TestTAPLink runs a TAPLink on a real TAP, playing the VMM with its own file
// descriptor for the TAP. It needs CAP_NET_ADMIN and CAP_NET_RAW; without
// them, it is skipped.
func TestTAPLink(t *testing.T) {
	skipWithoutTAPPrivileges(t)
	name := fmt.Sprintf("gntest%d", os.Getpid()%100000)
	vmm := openTAP(t, name)
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	tl, err := NewTAPLink(name)
	if err != nil {
		t.Fatal(err)
	}
	defer tl.Close()

	// The host's stack is kept off the TAP by an ingress drop-all filter.
	filters, err := netlink.FilterList(link, netlink.HANDLE_MIN_INGRESS)
	if err != nil {
		t.Fatal(err)
	}
	if len(filters) != 1 {
		t.Fatalf("got %d ingress filters, want 1: %+v", len(filters), filters)
	}
	if ma, ok := filters[0].(*netlink.MatchAll); !ok || len(ma.Actions) != 1 || ma.Actions[0].Attrs().Action != netlink.TC_ACT_SHOT {
		t.Fatalf("ingress filter = %+v, want a match-all drop", filters[0])
	}

	// frame returns an Ethernet frame with an experimental EtherType, which
	// nothing else on the TAP sends.
	frame := func(payload string) []byte {
		f := append([]byte{
			0x02, 0x76, 0x7a, 0x00, 0x00, 0x01, // dst: gateway
			0x02, 0x76, 0x7a, 0x00, 0x00, 0x02, // src: guest
			0x88, 0xb5, // local experimental EtherType
		}, payload...)
		return f
	}

	// Guest to host: the VMM writes a frame (with its virtio header), and
	// ReadFrame returns just the frame.
	fromGuest := frame("from the guest")
	if _, err := vmm.Write(append(make([]byte, virtioNetHdrLen), fromGuest...)); err != nil {
		t.Fatal(err)
	}
	tl.f.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 65536+14)
	for {
		n, err := tl.ReadFrame(buf)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if bytes.Equal(buf[:n], fromGuest) {
			break
		}
	}

	// Host to guest: WriteFrame's frame reaches the VMM after a virtio
	// header. Skip anything else the host sends before it.
	toGuest := frame("to the guest")
	if err := tl.WriteFrame(toGuest); err != nil {
		t.Fatal(err)
	}
	vmm.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		n, err := vmm.Read(buf)
		if err != nil {
			t.Fatalf("VMM read: %v", err)
		}
		if n > virtioNetHdrLen && bytes.Equal(buf[virtioNetHdrLen:n], toGuest) {
			break
		}
	}
}

func TestVnetHdrForGSO(t *testing.T) {
	// tcpFrame returns an Ethernet/IPv4/TCP frame with a 32-byte TCP header
	// (12 bytes of options, as gVisor sends with timestamps) and payload
	// bytes of payload.
	tcpFrame := func(payload int) []byte {
		const tcpHdrLen = header.TCPMinimumSize + 12
		f := make([]byte, header.EthernetMinimumSize+header.IPv4MinimumSize+tcpHdrLen+payload)
		header.TCP(f[header.EthernetMinimumSize+header.IPv4MinimumSize:]).Encode(&header.TCPFields{
			DataOffset: tcpHdrLen,
		})
		return f
	}
	gso := func(mss uint16) stack.GSO {
		return stack.GSO{
			Type:       stack.GSOTCPv4,
			NeedsCsum:  true,
			CsumOffset: header.TCPChecksumOffset,
			MSS:        mss,
			L3HdrLen:   header.IPv4MinimumSize,
		}
	}
	// want holds the virtio_net_hdr fields.
	type want struct {
		flags, gsoType                      uint8
		hdrLen, gsoSize, csumStart, csumOff uint16
	}
	partial := want{flags: virtioNetHdrFNeedsCsum, csumStart: 34, csumOff: 16}
	segmented := want{
		flags:     virtioNetHdrFNeedsCsum,
		gsoType:   virtioNetHdrGSOTCPv4,
		hdrLen:    66,
		gsoSize:   1448,
		csumStart: 34,
		csumOff:   16,
	}
	tests := []struct {
		name    string
		frame   []byte
		gso     stack.GSO
		want    want
		wantErr bool
	}{
		{name: "none", frame: tcpFrame(100), gso: stack.GSO{}, want: want{}},
		{name: "ack", frame: tcpFrame(0), gso: gso(1448), want: partial},
		{name: "one-segment", frame: tcpFrame(1448), gso: gso(1448), want: partial},
		{name: "two-segments", frame: tcpFrame(1449), gso: gso(1448), want: segmented},
		{name: "large", frame: tcpFrame(65000), gso: gso(1448), want: segmented},
		// gVisor can send a GSO type with MSS 0 before the handshake
		// completes.
		{name: "mss-0", frame: tcpFrame(0), gso: gso(0), want: partial},
		{name: "short", frame: make([]byte, 40), gso: gso(1448), wantErr: true},
		{name: "ipv6", frame: tcpFrame(100), gso: stack.GSO{Type: stack.GSOTCPv6}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hdr, err := vnetHdrForGSO(tt.frame, tt.gso)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("err = nil; want error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := want{
				flags:     hdr[0],
				gsoType:   hdr[1],
				hdrLen:    binary.LittleEndian.Uint16(hdr[2:4]),
				gsoSize:   binary.LittleEndian.Uint16(hdr[4:6]),
				csumStart: binary.LittleEndian.Uint16(hdr[6:8]),
				csumOff:   binary.LittleEndian.Uint16(hdr[8:10]),
			}
			if got != tt.want {
				t.Errorf("header = %+v; want %+v", got, tt.want)
			}
		})
	}
}
