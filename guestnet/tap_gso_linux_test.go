// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package guestnet

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tailscale/tb/guestnet/guestnettest"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// vmmLink is the VMM's side of a TAP, as Firecracker opens it: a
// /dev/net/tun fd, optionally with a virtio_net_hdr and offloads. It is a
// FrameLink for a fake guest.
type vmmLink struct {
	f    *os.File
	vnet bool

	gsoFrames atomic.Int64 // frames read with gso_type other than NONE
	maxFrame  atomic.Int64 // largest frame read
}

// newVMMTAP creates a TAP named like gntest0, brings it up, and returns its
// VMM side. With offload, the VMM side uses a virtio_net_hdr and accepts
// partial checksums and TSO, as a VMM does for a guest that negotiated
// them. Without offload, the kernel must segment and complete checksums
// before the VMM reads a frame.
func newVMMTAP(t *testing.T, offload bool) (*vmmLink, string) {
	t.Helper()
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	ifr, err := unix.NewIfreq("gntest%d")
	if err != nil {
		t.Fatal(err)
	}
	flags := uint16(unix.IFF_TAP | unix.IFF_NO_PI)
	if offload {
		flags |= unix.IFF_VNET_HDR
	}
	ifr.SetUint16(flags)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		unix.Close(fd)
		t.Fatalf("TUNSETIFF: %v", err)
	}
	name := ifr.Name()
	f := os.NewFile(uintptr(fd), "tun:"+name)
	t.Cleanup(func() { f.Close() }) // a non-persistent TAP goes away with its fd
	if offload {
		if err := unix.IoctlSetInt(fd, unix.TUNSETOFFLOAD, unix.TUN_F_CSUM|unix.TUN_F_TSO4|unix.TUN_F_TSO6); err != nil {
			t.Fatalf("TUNSETOFFLOAD: %v", err)
		}
	}

	s, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(s)
	up, _ := unix.NewIfreq(name)
	if err := unix.IoctlIfreq(s, unix.SIOCGIFFLAGS, up); err != nil {
		t.Fatal(err)
	}
	up.SetUint16(up.Uint16() | unix.IFF_UP)
	if err := unix.IoctlIfreq(s, unix.SIOCSIFFLAGS, up); err != nil {
		t.Fatal(err)
	}
	return &vmmLink{f: f, vnet: offload}, name
}

func (l *vmmLink) ReadFrame(buf []byte) (int, error) {
	for {
		n, err := l.f.Read(buf)
		if err != nil {
			return 0, err
		}
		if !l.vnet {
			l.noteFrame(n)
			return n, nil
		}
		if n < virtioNetHdrLen {
			continue
		}
		hdr := buf[:virtioNetHdrLen]
		frame := buf[virtioNetHdrLen:n]
		if hdr[1] != 0 {
			l.gsoFrames.Add(1)
		}
		// A guest that accepts offloads takes partial checksums and large
		// segments as they are; the fake guest's gVisor stack takes large
		// segments but checks checksums, so complete them here.
		if hdr[0]&virtioNetHdrFNeedsCsum != 0 {
			start := int(binary.LittleEndian.Uint16(hdr[6:8]))
			off := int(binary.LittleEndian.Uint16(hdr[8:10]))
			if start+off+2 > len(frame) {
				continue
			}
			completeChecksum(frame[start:], off)
		}
		l.noteFrame(len(frame))
		return copy(buf, frame), nil
	}
}

func (l *vmmLink) noteFrame(n int) {
	for {
		m := l.maxFrame.Load()
		if int64(n) <= m || l.maxFrame.CompareAndSwap(m, int64(n)) {
			return
		}
	}
}

func (l *vmmLink) WriteFrame(frame []byte) error {
	if l.vnet {
		frame = append(make([]byte, virtioNetHdrLen), frame...)
	}
	_, err := l.f.Write(frame)
	return err
}

// redirectDialer dials every TCP address to one target.
type redirectDialer struct{ to string }

func (d redirectDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	var nd net.Dialer
	return nd.DialContext(ctx, network, d.to)
}

// TestTAPLinkGSO sends data from the host to a fake guest behind a real TAP
// and checks that every byte arrives, with TSO in the guest, without
// offloads (the kernel segments), and with packet loss (gVisor retransmits
// large segments).
func TestTAPLinkGSO(t *testing.T) {
	skipWithoutTAPPrivileges(t)
	const size = 64 << 20
	for _, tt := range []struct {
		name    string
		ipv6    bool
		offload bool
		netem   string // tc netem arguments, if any
		wantGSO bool
		// wantLarge is whether a frame must be larger than the 32 KiB
		// GSO limit of channel.Endpoint, which shows that gsoEndpoint
		// raises the limit. It is not set with packet loss, because
		// then the largest frame depends on timing.
		wantLarge bool
	}{
		{name: "tso", offload: true, wantGSO: true, wantLarge: true},
		{name: "no-offload", offload: false},
		{name: "tso-loss", offload: true, netem: "loss 1%", wantGSO: true},
		{name: "tso-v6", ipv6: true, offload: true, wantGSO: true, wantLarge: true},
		{name: "no-offload-v6", ipv6: true, offload: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vmm, tap := newVMMTAP(t, tt.offload)
			if tt.netem != "" {
				// netem on the TAP's root qdisc drops frames on their way to
				// the VMM, which includes whole GSO frames.
				args := append([]string{"qdisc", "add", "dev", tap, "root", "netem"}, splitFields(tt.netem)...)
				if out, err := exec.Command("tc", args...).CombinedOutput(); err != nil {
					t.Skipf("tc netem not available: %v: %s", err, out)
				}
			}
			link, err := NewTAPLink(tap)
			if err != nil {
				t.Fatal(err)
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				io.Copy(c, io.LimitReader(rand.NewChaCha8([32]byte{1}), size))
			}()

			n, err := New(Config{
				Link:   link,
				Dialer: redirectDialer{to: ln.Addr().String()},
				Logf:   t.Logf,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer n.Close()
			g := guestnettest.New(t, vmm, guestnettest.Config{
				IP:       n.GuestIP(),
				Subnet:   DefaultSubnet,
				Gateway:  n.GatewayIP(),
				IP6:      n.GuestIP6(),
				Subnet6:  n.Subnet6(),
				Gateway6: n.GatewayLinkLocal(),
				MAC:      DefaultGuestMAC,
			})
			dst := netip.MustParseAddrPort("198.51.100.1:80")
			if tt.ipv6 {
				dst = netip.MustParseAddrPort("[2001:db8::1]:80")
			}
			c, err := g.DialTCP(testContext(t), dst)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			// A bad offload header makes the guest drop frames, so the
			// transfer stalls; fail instead of waiting for the test timeout.
			c.SetReadDeadline(time.Now().Add(30 * time.Second))

			want := rand.NewChaCha8([32]byte{1})
			got, wantBuf := make([]byte, 128<<10), make([]byte, 128<<10)
			var total int
			for total < size {
				k, err := c.Read(got)
				if k > 0 {
					io.ReadFull(want, wantBuf[:k])
					if !bytes.Equal(got[:k], wantBuf[:k]) {
						t.Fatalf("data differs at offset %d..%d", total, total+k)
					}
					total += k
				}
				if err != nil {
					t.Fatalf("after %d of %d bytes: %v", total, size, err)
				}
			}

			if tt.netem != "" {
				out, _ := exec.Command("tc", "-s", "qdisc", "show", "dev", tap).CombinedOutput()
				if bytes.Contains(out, []byte("dropped 0,")) {
					t.Errorf("netem dropped nothing:\n%s", out)
				}
				t.Logf("%s", bytes.TrimSpace(out))
			}
			gso, maxFrame := vmm.gsoFrames.Load(), vmm.maxFrame.Load()
			t.Logf("VMM side read %d GSO frames; largest frame %d bytes", gso, maxFrame)
			if tt.wantGSO && gso == 0 {
				t.Errorf("no GSO frames reached the VMM side")
			}
			if tt.wantLarge && maxFrame <= header.EthernetMinimumSize+32<<10 {
				t.Errorf("largest frame is %d bytes; want a frame larger than the 32 KiB GSO limit of channel.Endpoint", maxFrame)
			}
			if !tt.wantGSO && maxFrame > header.EthernetMinimumSize+1500 {
				t.Errorf("largest frame is %d bytes; want the kernel to segment to the MTU", maxFrame)
			}
		})
	}
}

func splitFields(s string) []string {
	var out []string
	for _, f := range bytes.Fields([]byte(s)) {
		out = append(out, string(f))
	}
	return out
}
