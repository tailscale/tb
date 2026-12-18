// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package guestnettest provides a fake guest for testing code built on
// guestnet: a gVisor stack with a static address attached to the far end of
// a frame link, standing in for a VM (as one restored from a snapshot would
// look, already holding its lease).
//
// It deliberately does not import guestnet, so guestnet's own tests can use
// it.
package guestnettest

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// FrameLink is the subset of guestnet.FrameLink the fake guest needs.
type FrameLink interface {
	ReadFrame(buf []byte) (int, error)
	WriteFrame(frame []byte) error
}

// Guest is a fake guest VM's network stack.
type Guest struct {
	s     *stack.Stack
	ep    *channel.Endpoint
	hasV4 bool
	hasV6 bool
}

// Config configures a Guest. At least one of IP or IP6 must be valid.
type Config struct {
	IP       netip.Addr
	Subnet   netip.Prefix
	Gateway  netip.Addr
	IP6      netip.Addr
	Subnet6  netip.Prefix
	Gateway6 netip.Addr
	MAC      net.HardwareAddr
	MTU      uint32 // defaults to 1500
}

// New starts a fake guest on link. It is torn down by t.Cleanup; closing the
// link is the caller's job.
func New(t testing.TB, link FrameLink, cfg Config) *Guest {
	t.Helper()
	if cfg.MTU == 0 {
		cfg.MTU = 1500
	}
	hasV4 := cfg.IP.IsValid()
	hasV6 := cfg.IP6.IsValid()
	if !hasV4 && !hasV6 {
		t.Fatal("guestnettest.Config requires IP or IP6")
	}

	var netProtos []stack.NetworkProtocolFactory
	transportProtos := []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol}
	if hasV4 {
		netProtos = append(netProtos, ipv4.NewProtocol, arp.NewProtocol)
		transportProtos = append(transportProtos, icmp.NewProtocol4)
	}
	if hasV6 {
		netProtos = append(netProtos, ipv6.NewProtocol)
		transportProtos = append(transportProtos, icmp.NewProtocol6)
	}
	s := stack.New(stack.Options{
		NetworkProtocols:   netProtos,
		TransportProtocols: transportProtos,
	})
	ep := channel.New(1024, cfg.MTU, tcpip.LinkAddress(cfg.MAC))
	if err := s.CreateNIC(1, ethernet.New(ep)); err != nil {
		t.Fatalf("guest CreateNIC: %v", err)
	}
	var routes []tcpip.Route
	if hasV4 {
		if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
			Protocol:          ipv4.ProtocolNumber,
			AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4(cfg.IP.As4()), PrefixLen: cfg.Subnet.Bits()},
		}, stack.AddressProperties{}); err != nil {
			t.Fatalf("guest AddProtocolAddress(v4): %v", err)
		}
		routes = append(routes, tcpip.Route{
			Destination: header.IPv4EmptySubnet,
			Gateway:     tcpip.AddrFrom4(cfg.Gateway.As4()),
			NIC:         1,
		})
	}
	if hasV6 {
		if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
			Protocol:          ipv6.ProtocolNumber,
			AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom16(cfg.IP6.As16()), PrefixLen: cfg.Subnet6.Bits()},
		}, stack.AddressProperties{}); err != nil {
			t.Fatalf("guest AddProtocolAddress(v6): %v", err)
		}
		gw6 := cfg.Gateway6
		if !gw6.IsValid() {
			gw6 = netip.MustParseAddr("fe80::1")
		}
		routes = append(routes, tcpip.Route{
			Destination: header.IPv6EmptySubnet,
			Gateway:     tcpip.AddrFrom16(gw6.As16()),
			NIC:         1,
		})
	}
	s.SetRouteTable(routes)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		buf := make([]byte, 65536+header.EthernetMinimumSize)
		for {
			n, err := link.ReadFrame(buf)
			if err != nil {
				return
			}
			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(buf[:n])})
			ep.InjectInbound(header.Ethernet(buf).Type(), pkt)
			pkt.DecRef()
		}
	}()
	go func() {
		for {
			pkt := ep.ReadContext(ctx)
			if pkt == nil {
				return
			}
			v := pkt.ToView()
			link.WriteFrame(v.AsSlice())
			v.Release()
			pkt.DecRef()
		}
	}()
	t.Cleanup(func() {
		cancel()
		ep.Close()
		s.Destroy()
	})
	return &Guest{s: s, ep: ep, hasV4: hasV4, hasV6: hasV6}
}

func fullAddr(ap netip.AddrPort) tcpip.FullAddress {
	if ap.Addr().Is6() {
		return tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom16(ap.Addr().As16()), Port: ap.Port()}
	}
	return tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(ap.Addr().As4()), Port: ap.Port()}
}

func protoFor(a netip.Addr) tcpip.NetworkProtocolNumber {
	if a.Is6() {
		return ipv6.ProtocolNumber
	}
	return ipv4.ProtocolNumber
}

// DialTCP dials dst from the guest over IPv4 or IPv6 according to dst.
func (g *Guest) DialTCP(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
	return gonet.DialContextTCP(ctx, g.s, fullAddr(dst), protoFor(dst.Addr()))
}

// DialUDP opens a UDP socket from the guest connected to dst over IPv4 or IPv6
// according to dst.
func (g *Guest) DialUDP(dst netip.AddrPort) (net.Conn, error) {
	fa := fullAddr(dst)
	return gonet.DialUDP(g.s, nil, &fa, protoFor(dst.Addr()))
}

// ListenUDP opens an unconnected IPv4 UDP socket on the guest at port, for
// sending to several destinations from one source address.
func (g *Guest) ListenUDP(port uint16) (*gonet.UDPConn, error) {
	fa := tcpip.FullAddress{NIC: 1, Port: port}
	return gonet.DialUDP(g.s, &fa, nil, ipv4.ProtocolNumber)
}

// ListenUDP6 opens an unconnected IPv6 UDP socket on the guest at port, for
// sending to several destinations from one source address.
func (g *Guest) ListenUDP6(port uint16) (*gonet.UDPConn, error) {
	fa := tcpip.FullAddress{NIC: 1, Port: port}
	return gonet.DialUDP(g.s, &fa, nil, ipv6.ProtocolNumber)
}

// ListenTCP listens on port on the guest over IPv4.
func (g *Guest) ListenTCP(port uint16) (net.Listener, error) {
	return gonet.ListenTCP(g.s, tcpip.FullAddress{NIC: 1, Port: port}, ipv4.ProtocolNumber)
}

// ListenTCP6 listens on port on the guest over IPv6.
func (g *Guest) ListenTCP6(port uint16) (net.Listener, error) {
	return gonet.ListenTCP(g.s, tcpip.FullAddress{NIC: 1, Port: port}, ipv6.ProtocolNumber)
}
