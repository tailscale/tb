// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package guestnet

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/insomniacslk/dhcp/iana"
	"github.com/tailscale/tb/guestnet/guestnettest"
	"golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

func newEnv6(t testing.TB, cfg Config) *env {
	t.Helper()
	host, peer := NewMemLinkPair()
	cfg.Link = host
	cfg.Logf = t.Logf
	n, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { n.Close() })
	g := guestnettest.New(t, peer, guestnettest.Config{
		IP:       n.cfg.GuestIP,
		Subnet:   n.cfg.Subnet,
		Gateway:  n.cfg.GatewayIP,
		IP6:      n.cfg.GuestIP6,
		Subnet6:  n.cfg.Subnet6,
		Gateway6: n.cfg.GatewayLinkLocal,
		MAC:      n.cfg.GuestMAC,
	})
	return &env{n: n, guest: g, peer: peer}
}

// buildNSFrame returns an Ethernet/IPv6/ICMPv6 Neighbor Solicitation frame.
func buildNSFrame(mac net.HardwareAddr, srcIP, dstIP, target netip.Addr, hopLimit uint8) []byte {
	icmpLen := header.ICMPv6NeighborSolicitMinimumSize
	includeSLLA := !srcIP.IsUnspecified()
	if includeSLLA {
		icmpLen += 8
	}
	frame := make([]byte, header.EthernetMinimumSize+header.IPv6MinimumSize+icmpLen)
	dstMAC := allNodesMAC6
	if dstIP.IsMulticast() {
		a := dstIP.As16()
		dstMAC = net.HardwareAddr{0x33, 0x33, a[12], a[13], a[14], a[15]}
	} else {
		dstMAC = DefaultGatewayMAC
	}
	header.Ethernet(frame).Encode(&header.EthernetFields{
		SrcAddr: tcpip.LinkAddress(mac),
		DstAddr: tcpip.LinkAddress(dstMAC),
		Type:    header.IPv6ProtocolNumber,
	})
	srcAddr := tcpip.AddrFrom16(srcIP.As16())
	dstAddr := tcpip.AddrFrom16(dstIP.As16())
	header.IPv6(frame[header.EthernetMinimumSize:]).Encode(&header.IPv6Fields{
		PayloadLength:     uint16(icmpLen),
		TransportProtocol: header.ICMPv6ProtocolNumber,
		HopLimit:          hopLimit,
		SrcAddr:           srcAddr,
		DstAddr:           dstAddr,
	})
	icmp := header.ICMPv6(frame[header.EthernetMinimumSize+header.IPv6MinimumSize:])
	icmp.SetType(header.ICMPv6NeighborSolicit)
	ns := header.NDPNeighborSolicit(icmp.MessageBody())
	ns.SetTargetAddress(tcpip.AddrFrom16(target.As16()))
	if includeSLLA {
		ns.Options().Serialize(header.NDPOptionsSerializer{
			header.NDPSourceLinkLayerAddressOption(mac),
		})
	}
	icmp.SetChecksum(header.ICMPv6Checksum(header.ICMPv6ChecksumParams{
		Header: icmp,
		Src:    srcAddr,
		Dst:    dstAddr,
	}))
	return frame
}

// buildRSFrame returns an Ethernet/IPv6/ICMPv6 Router Solicitation frame.
func buildRSFrame(mac net.HardwareAddr, srcIP netip.Addr) []byte {
	icmpLen := header.ICMPv6HeaderSize + header.NDPRSMinimumSize
	if !srcIP.IsUnspecified() {
		icmpLen += 8
	}
	frame := make([]byte, header.EthernetMinimumSize+header.IPv6MinimumSize+icmpLen)
	header.Ethernet(frame).Encode(&header.EthernetFields{
		SrcAddr: tcpip.LinkAddress(mac),
		DstAddr: tcpip.LinkAddress([]byte{0x33, 0x33, 0x00, 0x00, 0x00, 0x02}),
		Type:    header.IPv6ProtocolNumber,
	})
	srcAddr := tcpip.AddrFrom16(srcIP.As16())
	dstAddr := tcpip.AddrFrom16(netip.MustParseAddr("ff02::2").As16())
	header.IPv6(frame[header.EthernetMinimumSize:]).Encode(&header.IPv6Fields{
		PayloadLength:     uint16(icmpLen),
		TransportProtocol: header.ICMPv6ProtocolNumber,
		HopLimit:          header.NDPHopLimit,
		SrcAddr:           srcAddr,
		DstAddr:           dstAddr,
	})
	icmp := header.ICMPv6(frame[header.EthernetMinimumSize+header.IPv6MinimumSize:])
	icmp.SetType(header.ICMPv6RouterSolicit)
	if !srcIP.IsUnspecified() {
		opts := header.NDPOptions(icmp.MessageBody()[header.NDPRSMinimumSize:])
		opts.Serialize(header.NDPOptionsSerializer{
			header.NDPSourceLinkLayerAddressOption(mac),
		})
	}
	icmp.SetChecksum(header.ICMPv6Checksum(header.ICMPv6ChecksumParams{
		Header: icmp,
		Src:    srcAddr,
		Dst:    dstAddr,
	}))
	return frame
}

func solicitedNodeMulticast(a netip.Addr) netip.Addr {
	b := a.As16()
	return netip.AddrFrom16([16]byte{
		0xff, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0xff, b[13], b[14], b[15],
	})
}

// TestNDPOnlyForOurAddresses checks that we answer NDP Neighbor Solicitations
// only for our own IPv6 addresses (so guest DAD probes are never answered),
// and that our Neighbor Advertisements carry the Router (R) flag.
func TestNDPOnlyForOurAddresses(t *testing.T) {
	host, peer := NewMemLinkPair()
	n, err := New(Config{Link: host, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	type naReply struct {
		dstMAC    net.HardwareAddr
		dstIP     netip.Addr
		target    netip.Addr
		router    bool
		solicited bool
		override  bool
	}
	replies := make(chan naReply, 16)
	go func() {
		buf := make([]byte, 65536)
		for {
			m, err := peer.ReadFrame(buf)
			if err != nil {
				return
			}
			frame := buf[:m]
			if len(frame) < header.EthernetMinimumSize+header.IPv6MinimumSize+header.ICMPv6NeighborAdvertMinimumSize {
				continue
			}
			eth := header.Ethernet(frame)
			if eth.Type() != header.IPv6ProtocolNumber {
				continue
			}
			ip := header.IPv6(frame[header.EthernetMinimumSize:])
			if tcpip.TransportProtocolNumber(ip.NextHeader()) != header.ICMPv6ProtocolNumber {
				continue
			}
			icmp := header.ICMPv6(ip.Payload()[:ip.PayloadLength()])
			if icmp.Type() != header.ICMPv6NeighborAdvert {
				continue
			}
			na := header.NDPNeighborAdvert(icmp.MessageBody())
			replies <- naReply{
				dstMAC:    bytes.Clone([]byte(eth.DestinationAddress())),
				dstIP:     addrFromTCPIP(ip.DestinationAddress()),
				target:    addrFromTCPIP(na.TargetAddress()),
				router:    na.RouterFlag(),
				solicited: na.SolicitedFlag(),
				override:  na.OverrideFlag(),
			}
		}
	}()

	guestLL := netip.MustParseAddr("fe80::2")
	unspec := netip.IPv6Unspecified()
	for _, tt := range []struct {
		name      string
		src, dst  netip.Addr
		hopLimit  uint8
		want      bool
		wantSolic bool
		wantDstIP netip.Addr
	}{
		{"dad-guest-ula", unspec, DefaultGuestIP6, 255, false, false, netip.Addr{}},
		{"dad-guest-ll", unspec, guestLL, 255, false, false, netip.Addr{}},
		{"unknown-addr", guestLL, netip.MustParseAddr("fd76:7a00:1::77"), 255, false, false, netip.Addr{}},
		{"bad-hoplimit", guestLL, DefaultGatewayLinkLocal, 64, false, false, netip.Addr{}},
		{"gw-ll", guestLL, DefaultGatewayLinkLocal, 255, true, true, guestLL},
		{"gw-ula", guestLL, DefaultGatewayIP6, 255, true, true, guestLL},
		{"imds6", guestLL, IMDSAddr6, 255, true, true, guestLL},
		{"dns6", guestLL, DNSAddr6, 255, true, true, guestLL},
		{"gw-ll-unspec", unspec, DefaultGatewayLinkLocal, 255, true, false, allNodesMulticast6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			nsDst := solicitedNodeMulticast(tt.dst)
			if err := peer.WriteFrame(buildNSFrame(DefaultGuestMAC, tt.src, nsDst, tt.dst, tt.hopLimit)); err != nil {
				t.Fatal(err)
			}
			select {
			case r := <-replies:
				if !tt.want {
					t.Fatalf("unexpected NA reply: %+v", r)
				}
				if r.target != tt.dst || !r.router || !r.override || r.solicited != tt.wantSolic || r.dstIP != tt.wantDstIP {
					t.Errorf("NA = %+v; want target=%v R=true O=true S=%v dstIP=%v", r, tt.dst, tt.wantSolic, tt.wantDstIP)
				}
			case <-time.After(150 * time.Millisecond):
				if tt.want {
					t.Fatalf("no NA reply for %v", tt.dst)
				}
			}
		})
	}
}

// TestRouterAdvertisement verifies that Router Solicitations receive a valid
// Router Advertisement containing the custom ULA prefix, MTU, RDNSS, and M/O
// flags.
func TestRouterAdvertisement(t *testing.T) {
	// Encode a host IPv4 (10.1.2.3) and VM slot (4) in a custom ULA /64.
	customPrefix := netip.MustParsePrefix("fd00:0a01:0203:0004::/64")
	host, peer := NewMemLinkPair()
	n, err := New(Config{
		Link:      host,
		Subnet6:   customPrefix,
		MTU:       9000,
		LeaseTime: 12 * time.Hour,
		Logf:      t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	if n.GatewayIP6() != netip.MustParseAddr("fd00:0a01:0203:0004::1") {
		t.Fatalf("GatewayIP6 = %v", n.GatewayIP6())
	}
	if n.GuestIP6() != netip.MustParseAddr("fd00:0a01:0203:0004::2") {
		t.Fatalf("GuestIP6 = %v", n.GuestIP6())
	}

	readRA := func(srcIP netip.Addr) (header.IPv6, header.NDPRouterAdvert) {
		t.Helper()
		if err := peer.WriteFrame(buildRSFrame(DefaultGuestMAC, srcIP)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 65536)
		deadline := time.After(5 * time.Second)
		for {
			select {
			case <-deadline:
				t.Fatal("timed out waiting for RA")
			default:
			}
			m, err := peer.ReadFrame(buf)
			if err != nil {
				t.Fatal(err)
			}
			frame := buf[:m]
			if header.Ethernet(frame).Type() != header.IPv6ProtocolNumber {
				continue
			}
			ip := header.IPv6(bytes.Clone(frame[header.EthernetMinimumSize:]))
			if tcpip.TransportProtocolNumber(ip.NextHeader()) != header.ICMPv6ProtocolNumber {
				continue
			}
			icmp := header.ICMPv6(ip.Payload()[:ip.PayloadLength()])
			if icmp.Type() != header.ICMPv6RouterAdvert {
				continue
			}
			// Verify ICMPv6 checksum.
			gotSum := icmp.Checksum()
			icmp.SetChecksum(0)
			wantSum := header.ICMPv6Checksum(header.ICMPv6ChecksumParams{
				Header: icmp,
				Src:    ip.SourceAddress(),
				Dst:    ip.DestinationAddress(),
			})
			if gotSum != wantSum {
				t.Fatalf("RA ICMPv6 checksum = %#04x, want %#04x", gotSum, wantSum)
			}
			return ip, header.NDPRouterAdvert(icmp.MessageBody())
		}
	}

	guestLL := netip.MustParseAddr("fe80::2")
	ip, ra := readRA(guestLL)
	if got := addrFromTCPIP(ip.SourceAddress()); got != DefaultGatewayLinkLocal {
		t.Errorf("RA src = %v, want %v", got, DefaultGatewayLinkLocal)
	}
	if got := addrFromTCPIP(ip.DestinationAddress()); got != guestLL {
		t.Errorf("RA dst = %v, want %v", got, guestLL)
	}
	if ip.HopLimit() != header.NDPHopLimit {
		t.Errorf("RA hop limit = %d, want 255", ip.HopLimit())
	}
	if !ra.ManagedAddrConfFlag() || !ra.OtherConfFlag() {
		t.Errorf("RA M=%v O=%v, want both true", ra.ManagedAddrConfFlag(), ra.OtherConfFlag())
	}
	if ra.RouterLifetime() != raRouterLifetime*time.Second {
		t.Errorf("RA router lifetime = %v, want %ds", ra.RouterLifetime(), raRouterLifetime)
	}

	it, err := ra.Options().Iter(true)
	if err != nil {
		t.Fatalf("RA options invalid: %v", err)
	}
	var sawSLLA, sawMTU, sawPIO, sawRDNSS bool
	for {
		opt, done, err := it.Next()
		if err != nil {
			t.Fatalf("RA option iter: %v", err)
		}
		if done {
			break
		}
		switch o := opt.(type) {
		case header.NDPSourceLinkLayerAddressOption:
			sawSLLA = true
			if !bytes.Equal([]byte(o), DefaultGatewayMAC) {
				t.Errorf("SLLA = %x, want %x", o, DefaultGatewayMAC)
			}
		case header.NDPPrefixInformation:
			sawPIO = true
			if o.PrefixLength() != 64 || !o.OnLinkFlag() || !o.AutonomousAddressConfigurationFlag() {
				t.Errorf("PIO len=%d L=%v A=%v", o.PrefixLength(), o.OnLinkFlag(), o.AutonomousAddressConfigurationFlag())
			}
			if got := addrFromTCPIP(o.Prefix()); got != customPrefix.Addr() {
				t.Errorf("PIO prefix = %v, want %v", got, customPrefix.Addr())
			}
			if o.ValidLifetime() != 12*time.Hour || o.PreferredLifetime() != 12*time.Hour {
				t.Errorf("PIO lifetimes = %v/%v, want 12h", o.ValidLifetime(), o.PreferredLifetime())
			}
		case header.NDPRecursiveDNSServer:
			sawRDNSS = true
			addrs, err := o.Addresses()
			if err != nil || len(addrs) != 1 || addrFromTCPIP(addrs[0]) != DNSAddr6 {
				t.Errorf("RDNSS = %v, %v; want %v", addrs, err, DNSAddr6)
			}
		}
	}
	// gVisor's NDPOptionIterator skips MTU options (type 5), so inspect raw
	// TLV options directly to verify the advertised MTU.
	rawOpts := []byte(ra.Options())
	for len(rawOpts) >= 8 {
		optType, optLen := rawOpts[0], int(rawOpts[1])*8
		if optLen == 0 || optLen > len(rawOpts) {
			t.Fatalf("malformed RA option length %d", optLen)
		}
		if optType == ndpOptMTU && optLen == 8 {
			sawMTU = true
			if got := binary.BigEndian.Uint32(rawOpts[4:8]); got != 9000 {
				t.Errorf("MTU = %d, want 9000", got)
			}
		}
		rawOpts = rawOpts[optLen:]
	}
	if !sawSLLA || !sawMTU || !sawPIO || !sawRDNSS {
		t.Errorf("missing RA options: slla=%v mtu=%v pio=%v rdnss=%v", sawSLLA, sawMTU, sawPIO, sawRDNSS)
	}

	// An RS from the unspecified address gets a multicast RA to ff02::1.
	ip2, _ := readRA(netip.IPv6Unspecified())
	if got := addrFromTCPIP(ip2.DestinationAddress()); got != allNodesMulticast6 {
		t.Errorf("unspec RS reply dst = %v, want %v", got, allNodesMulticast6)
	}
}

func dhcp6Exchange(t testing.TB, peer *MemLink, mac net.HardwareAddr, srcIP netip.Addr, msg *dhcpv6.Message) *dhcpv6.Message {
	t.Helper()
	dstIP := netip.MustParseAddr("ff02::1:2")
	dstMAC := net.HardwareAddr{0x33, 0x33, 0x00, 0x01, 0x00, 0x02}
	frame := buildUDP6Frame(mac, dstMAC, srcIP.As16(), dstIP.As16(), dhcpv6.DefaultClientPort, dhcpv6.DefaultServerPort, msg.ToBytes())
	if err := peer.WriteFrame(frame); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65536)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for DHCPv6 reply")
		default:
		}
		m, err := peer.ReadFrame(buf)
		if err != nil {
			t.Fatal(err)
		}
		frame := buf[:m]
		if len(frame) < header.EthernetMinimumSize+header.IPv6MinimumSize+header.UDPMinimumSize {
			continue
		}
		if header.Ethernet(frame).Type() != header.IPv6ProtocolNumber {
			continue
		}
		ip := header.IPv6(frame[header.EthernetMinimumSize:])
		if tcpip.TransportProtocolNumber(ip.NextHeader()) != header.UDPProtocolNumber {
			continue
		}
		u := header.UDP(ip.Payload()[:ip.PayloadLength()])
		if u.SourcePort() != dhcpv6.DefaultServerPort || u.DestinationPort() != dhcpv6.DefaultClientPort {
			continue
		}
		reply, err := dhcpv6.MessageFromBytes(u.Payload())
		if err != nil {
			t.Fatalf("bad DHCPv6 reply: %v", err)
		}
		return reply
	}
}

func TestDHCP6(t *testing.T) {
	host, peer := NewMemLinkPair()
	n, err := New(Config{Link: host, DisableIPv4: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	mac := DefaultGuestMAC
	clientLL := netip.MustParseAddr("fe80::2")
	iaid := [4]byte{1, 2, 3, 4}

	// Test the standard 4-message Solicit, Advertise, Request, Reply exchange.
	sol, err := dhcpv6.NewSolicit(mac, dhcpv6.WithIAID(iaid))
	if err != nil {
		t.Fatal(err)
	}
	adv := dhcp6Exchange(t, peer, mac, clientLL, sol)
	if adv.MessageType != dhcpv6.MessageTypeAdvertise {
		t.Fatalf("got %v, want Advertise", adv.MessageType)
	}
	ia := adv.Options.OneIANA()
	if ia == nil || ia.IaId != iaid {
		t.Fatalf("Advertise IA_NA = %+v", ia)
	}
	if addr := ia.Options.OneAddress(); addr == nil || addr.IPv6Addr.String() != DefaultGuestIP6.String() {
		t.Fatalf("Advertise addr = %+v, want %v", addr, DefaultGuestIP6)
	}
	if dns := adv.Options.DNS(); len(dns) != 1 || dns[0].String() != DNSAddr6.String() {
		t.Errorf("Advertise DNS = %v, want %v", dns, DNSAddr6)
	}
	select {
	case <-n.Leased():
		t.Fatal("Leased closed after Advertise; should wait for Reply")
	default:
	}

	req, err := dhcpv6.NewRequestFromAdvertise(adv)
	if err != nil {
		t.Fatal(err)
	}
	rep := dhcp6Exchange(t, peer, mac, clientLL, req)
	if rep.MessageType != dhcpv6.MessageTypeReply {
		t.Fatalf("got %v, want Reply", rep.MessageType)
	}
	if addr := rep.Options.OneIANA().Options.OneAddress(); addr == nil || addr.IPv6Addr.String() != DefaultGuestIP6.String() {
		t.Fatalf("Reply addr = %+v, want %v", addr, DefaultGuestIP6)
	}
	select {
	case <-n.Leased():
	case <-time.After(time.Second):
		t.Fatal("Leased not closed after DHCPv6 Reply in IPv6-only mode")
	}

	// Test the 2-message Rapid Commit Solicit and Reply exchange.
	rapidSol, err := dhcpv6.NewSolicit(mac, dhcpv6.WithIAID(iaid), dhcpv6.WithRapidCommit)
	if err != nil {
		t.Fatal(err)
	}
	rapidRep := dhcp6Exchange(t, peer, mac, clientLL, rapidSol)
	if rapidRep.MessageType != dhcpv6.MessageTypeReply || rapidRep.GetOneOption(dhcpv6.OptionRapidCommit) == nil {
		t.Fatalf("Rapid Commit reply = %v (rapid=%v)", rapidRep.MessageType, rapidRep.GetOneOption(dhcpv6.OptionRapidCommit) != nil)
	}

	// Confirm succeeds for our address and returns NotOnLink for a foreign
	// address.
	confirm := func(ip netip.Addr) iana.StatusCode {
		m, err := dhcpv6.NewMessage(
			dhcpv6.WithClientID(&dhcpv6.DUIDLL{HWType: iana.HWTypeEthernet, LinkLayerAddr: mac}),
			dhcpv6.WithIANA(dhcpv6.OptIAAddress{IPv6Addr: net.IP(ip.AsSlice())}),
		)
		if err != nil {
			t.Fatal(err)
		}
		m.MessageType = dhcpv6.MessageTypeConfirm
		r := dhcp6Exchange(t, peer, mac, clientLL, m)
		if r.Options.Status() == nil {
			t.Fatalf("Confirm reply missing status option")
		}
		return r.Options.Status().StatusCode
	}
	if got := confirm(DefaultGuestIP6); got != iana.StatusSuccess {
		t.Errorf("Confirm(GuestIP6) = %v, want Success", got)
	}
	if got := confirm(netip.MustParseAddr("fd99::99")); got != iana.StatusNotOnLink {
		t.Errorf("Confirm(foreign) = %v, want NotOnLink", got)
	}

	// Renew with a stale foreign address deprecates it (ValidLifetime=0) and
	// hands out GuestIP6.
	renew, err := dhcpv6.NewMessage(
		dhcpv6.WithClientID(&dhcpv6.DUIDLL{HWType: iana.HWTypeEthernet, LinkLayerAddr: mac}),
		dhcpv6.WithServerID(adv.Options.ServerID()),
		dhcpv6.WithIANA(dhcpv6.OptIAAddress{IPv6Addr: net.IP(netip.MustParseAddr("fd99::99").AsSlice())}),
	)
	if err != nil {
		t.Fatal(err)
	}
	renew.MessageType = dhcpv6.MessageTypeRenew
	renewRep := dhcp6Exchange(t, peer, mac, clientLL, renew)
	var sawGood, sawDeprecated bool
	for _, a := range renewRep.Options.OneIANA().Options.Addresses() {
		ip, _ := netip.AddrFromSlice(a.IPv6Addr)
		if ip == DefaultGuestIP6 && a.ValidLifetime > 0 {
			sawGood = true
		}
		if ip == netip.MustParseAddr("fd99::99") && a.ValidLifetime == 0 {
			sawDeprecated = true
		}
	}
	if !sawGood || !sawDeprecated {
		t.Errorf("Renew reply addresses: sawGood=%v sawDeprecated=%v", sawGood, sawDeprecated)
	}

	// Stateless Information-Request works without a ClientID.
	info, err := dhcpv6.NewMessage()
	if err != nil {
		t.Fatal(err)
	}
	info.MessageType = dhcpv6.MessageTypeInformationRequest
	infoRep := dhcp6Exchange(t, peer, mac, clientLL, info)
	if dns := infoRep.Options.DNS(); len(dns) != 1 || dns[0].String() != DNSAddr6.String() {
		t.Errorf("InfoRequest DNS = %v, want %v", dns, DNSAddr6)
	}
}

func TestTCPEgressIPv6(t *testing.T) {
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello-v6 %s", r.Host)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go srv.Serve(ln)

	e := newEnv6(t, Config{Dialer: anyDialer{tcpTarget: ln.Addr().String()}})
	ctx := testContext(t)

	dst := netip.MustParseAddrPort("[2001:db8::1]:80")
	c, err := e.guest.DialTCP(ctx, dst)
	if err != nil {
		t.Fatalf("guest dial v6: %v", err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: canhazip.com\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello-v6 canhazip.com" {
		t.Fatalf("body = %q", body)
	}
	c.Close()

	f := waitForClosedFlow(t, e.n, dst)
	if f.Kind != "egress" || f.Src.Addr() != DefaultGuestIP6 || f.BytesIn == 0 || f.BytesOut == 0 {
		t.Errorf("flow = %+v", f)
	}
}

// TestSLAACGuestEgressAndDial verifies that a guest using a SLAAC address
// different from Config.GuestIP6 (no static neighbor entry) can both initiate
// IPv6 egress and be reached via DialGuestAddr.
func TestSLAACGuestEgressAndDial(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()

	host, peer := NewMemLinkPair()
	n, err := New(Config{Link: host, Dialer: anyDialer{tcpTarget: echo.Addr().String()}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	slaacIP := netip.MustParseAddr("fd76:7a00:1::dead:beef:1234:5678")
	g := guestnettest.New(t, peer, guestnettest.Config{
		IP6:      slaacIP,
		Subnet6:  n.Subnet6(),
		Gateway6: n.GatewayLinkLocal(),
		MAC:      DefaultGuestMAC,
	})
	ctx := testContext(t)

	// Verify outbound TCP from the SLAAC address.
	c, err := g.DialTCP(ctx, netip.MustParseAddrPort("[2001:db8::42]:80"))
	if err != nil {
		t.Fatalf("SLAAC dial: %v", err)
	}
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("echo = %q, %v", buf, err)
	}
	c.Close()

	// Verify inbound TCP to the SLAAC address via DialGuestAddr.
	ln, err := g.ListenTCP6(2222)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		fmt.Fprint(c, "ok\n")
		c.Close()
	}()
	c2, err := n.DialGuestAddr(ctx, netip.AddrPortFrom(slaacIP, 2222))
	if err != nil {
		t.Fatalf("DialGuestAddr(SLAAC): %v", err)
	}
	defer c2.Close()
	line, err := bufio.NewReader(c2).ReadString('\n')
	if err != nil || line != "ok\n" {
		t.Fatalf("line = %q, %v", line, err)
	}
}

func TestTCPBlockedIPv6(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	e := newEnv6(t, Config{Dialer: anyDialer{tcpTarget: echo.Addr().String()}})
	ctx := testContext(t)
	// Test destinations whose SYN actually reaches our TCP forwarder and is
	// rejected with a RST and a "blocked" flow record.
	for _, dst := range []netip.AddrPort{
		netip.MustParseAddrPort("[fd7a:115c:a1e0::1]:80"), // tailnet IPv6
		netip.MustParseAddrPort("[fd00:ec2::254]:80"),     // EC2 IPv6 IMDS without service
		netip.MustParseAddrPort("[fd76:7a00:1::1]:80"),    // gateway with no service
	} {
		c, err := e.guest.DialTCP(ctx, dst)
		if err == nil {
			c.Close()
			t.Errorf("dial %v succeeded, want refusal", dst)
			continue
		}
		f := waitForClosedFlow(t, e.n, dst)
		if f.Kind != "blocked" {
			t.Errorf("%v: kind = %q, want blocked", dst, f.Kind)
		}
	}

	// Verify egressAllowed directly for addresses that a guest's stack won't
	// even send over the wire to the gateway (loopback, link-local,
	// IPv4-mapped IPv6, multicast, unspecified, on-link subnet).
	for _, addr := range []string{
		"::1",
		"fe80::2",
		"::ffff:127.0.0.1",
		"::ffff:93.184.216.34",
		"ff02::1",
		"::",
		"fd7a:115c:a1e0::1",
		"fd00:ec2::254",
		"fd76:7a00:1::7",
	} {
		if e.n.egressAllowed(netip.MustParseAddr(addr)) {
			t.Errorf("egressAllowed(%s) = true, want false", addr)
		}
	}

	// A different ULA /64 (for example, a sibling VM on another subnet) is not
	// blocked by DefaultDeny so callers can route inter-VM ULA traffic.
	sibling := netip.MustParseAddrPort("[fd76:7a00:2::2]:80")
	c, err := e.guest.DialTCP(ctx, sibling)
	if err != nil {
		t.Fatalf("dial sibling ULA %v failed: %v", sibling, err)
	}
	c.Close()
	if f := waitForClosedFlow(t, e.n, sibling); f.Kind != "egress" {
		t.Errorf("sibling flow kind = %q, want egress", f.Kind)
	}

	// IPv4-mapped IPv6 is rejected even if Deny is explicitly empty.
	host2, _ := NewMemLinkPair()
	nEmpty, err := New(Config{Link: host2, Deny: []netip.Prefix{}})
	if err != nil {
		t.Fatal(err)
	}
	defer nEmpty.Close()
	if nEmpty.egressAllowed(netip.MustParseAddr("::ffff:93.184.216.34")) {
		t.Error("egressAllowed(::ffff:93.184.216.34) with empty Deny = true, want false")
	}
}

func TestServiceIPv6(t *testing.T) {
	imds := NewListenerService("imds6")
	go http.Serve(imds, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "meta6 for %s", r.RemoteAddr)
	}))
	defer imds.Close()

	dst := netip.AddrPortFrom(IMDSAddr6, 80)
	e := newEnv6(t, Config{
		Dialer:   anyDialer{},
		Services: map[netip.AddrPort]Service{dst: imds},
	})
	ctx := testContext(t)
	c, err := e.guest.DialTCP(ctx, dst)
	if err != nil {
		t.Fatalf("guest dial IMDS6: %v", err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET /latest/meta-data HTTP/1.1\r\nHost: [fd00:ec2::254]\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.HasPrefix(string(body), "meta6 for ["+DefaultGuestIP6.String()+"]:") {
		t.Fatalf("body = %q", body)
	}
	c.Close()
	if f := waitForClosedFlow(t, e.n, dst); f.Kind != "service" || f.Service != "imds6" {
		t.Errorf("flow = %+v", f)
	}
}

func TestDNSIPv6(t *testing.T) {
	wantIP6 := netip.MustParseAddr("2606:4700:4700::1111")
	e := newEnv6(t, Config{
		Dialer:   anyDialer{},
		Resolver: StaticResolver{Addr: netip.MustParseAddr("1.1.1.1"), Addr6: wantIP6},
	})

	q := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 0xCAFE, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName("canhazip.com."), Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET}},
	}
	qb, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}

	// Query over IPv6 UDP to a public resolver, which is intercepted
	// regardless of address.
	c, err := e.guest.DialUDP(netip.MustParseAddrPort("[2606:4700:4700::1111]:53"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write(qb); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4096)
	m, err := c.Read(buf)
	if err != nil {
		t.Fatalf("read DNS6 UDP: %v", err)
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(buf[:m]); err != nil || len(msg.Answers) != 1 {
		t.Fatalf("UDP response = %+v, %v", msg, err)
	}
	if aaaa, ok := msg.Answers[0].Body.(*dnsmessage.AAAAResource); !ok || aaaa.AAAA != wantIP6.As16() {
		t.Fatalf("answer = %+v", msg.Answers[0].Body)
	}

	// Query over IPv6 TCP to DNSAddr6.
	tc, err := e.guest.DialTCP(testContext(t), netip.AddrPortFrom(DNSAddr6, 53))
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	if err := writeDNSTCP(tc, qb); err != nil {
		t.Fatal(err)
	}
	tc.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := readDNSTCP(tc)
	if err != nil {
		t.Fatalf("TCP DNS6: %v", err)
	}
	if err := msg.Unpack(resp); err != nil || len(msg.Answers) != 1 {
		t.Fatalf("TCP response = %+v, %v", msg, err)
	}
}

func TestNTPIPv6(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	e := newEnv6(t, Config{Dialer: anyDialer{}, Now: func() time.Time { return now }})
	c, err := e.guest.DialUDP(netip.MustParseAddrPort("[2620:149:a44::10]:123"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	req := make([]byte, 48)
	req[0] = 4<<3 | 3 // v4, client
	binary.BigEndian.PutUint64(req[40:], 0x0102030405060708)
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp := make([]byte, 64)
	n, err := c.Read(resp)
	if err != nil || n != 48 || binary.BigEndian.Uint64(resp[24:]) != 0x0102030405060708 {
		t.Fatalf("resp n=%d err=%v", n, err)
	}
}

func TestUDPEasyNATIPv6(t *testing.T) {
	echoA, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer echoA.Close()
	echoB, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoB.Close()
	stranger, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()

	for _, pc := range []net.PacketConn{echoA, echoB} {
		go func(pc net.PacketConn) {
			buf := make([]byte, 1500)
			for {
				n, addr, err := pc.ReadFrom(buf)
				if err != nil {
					return
				}
				pc.WriteTo(fmt.Appendf(nil, "echo6:%s from %v", buf[:n], addr), addr)
			}
		}(pc)
	}

	dstA := netip.MustParseAddrPort("[2001:db8::a]:4000")
	dstB := netip.MustParseAddrPort("[2001:db8::b]:5000")
	dstStranger := netip.MustParseAddrPort("[2001:db8::c]:6000")
	to := map[netip.AddrPort]netip.AddrPort{
		dstA:        echoA.LocalAddr().(*net.UDPAddr).AddrPort(),
		dstB:        echoB.LocalAddr().(*net.UDPAddr).AddrPort(),
		dstStranger: stranger.LocalAddr().(*net.UDPAddr).AddrPort(),
	}

	var mu sync.Mutex
	var networks []string
	listen := func(ctx context.Context, network, address string) (net.PacketConn, error) {
		mu.Lock()
		networks = append(networks, network)
		mu.Unlock()
		pc, err := net.ListenPacket("udp6", "[::1]:0")
		if err != nil {
			return nil, err
		}
		return &remapPacketConn{PacketConn: pc, to: to}, nil
	}

	e := newEnv6(t, Config{Dialer: anyDialer{}, ListenPacket: listen})
	c, err := e.guest.ListenUDP6(41000)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	readFrom := func(d time.Duration) (string, net.Addr) {
		c.SetReadDeadline(time.Now().Add(d))
		buf := make([]byte, 200)
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			return "", nil
		}
		return string(buf[:n]), from
	}

	sawFrom := map[string]string{}
	for _, dst := range []netip.AddrPort{dstA, dstB} {
		if _, err := c.WriteTo([]byte("hi"), net.UDPAddrFromAddrPort(dst)); err != nil {
			t.Fatal(err)
		}
		got, from := readFrom(5 * time.Second)
		hostAddr, ok := strings.CutPrefix(got, "echo6:hi from ")
		if !ok {
			t.Fatalf("reply via %v = %q", dst, got)
		}
		if from.String() != dst.String() {
			t.Errorf("reply via %v came from %v", dst, from)
		}
		sawFrom[dst.String()] = hostAddr
	}
	if sawFrom[dstA.String()] != sawFrom[dstB.String()] {
		t.Errorf("different host mappings: %v vs %v", sawFrom[dstA.String()], sawFrom[dstB.String()])
	}
	mu.Lock()
	if len(networks) != 1 || networks[0] != "udp6" {
		t.Errorf("ListenPacket networks = %v, want [udp6]", networks)
	}
	mu.Unlock()

	mapped, err := net.ResolveUDPAddr("udp6", sawFrom[dstA.String()])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stranger.WriteTo([]byte("unsolicited"), mapped); err != nil {
		t.Fatal(err)
	}
	if got, _ := readFrom(200 * time.Millisecond); got != "" {
		t.Errorf("guest received %q from unknown remote", got)
	}
}

func TestDialGuest6AndDisableModes(t *testing.T) {
	// Dual-stack: DialGuest6 connects from GatewayIP6 to GuestIP6.
	t.Run("dual-stack", func(t *testing.T) {
		e := newEnv6(t, Config{Dialer: anyDialer{}})
		ln, err := e.guest.ListenTCP6(22)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			fmt.Fprint(c, "SSH-v6\n")
			c.Close()
		}()
		c, err := e.n.DialGuest6(testContext(t), 22)
		if err != nil {
			t.Fatalf("DialGuest6: %v", err)
		}
		defer c.Close()
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil || line != "SSH-v6\n" {
			t.Fatalf("banner = %q, %v", line, err)
		}
		if !strings.HasPrefix(c.LocalAddr().String(), "["+DefaultGatewayIP6.String()+"]:") {
			t.Errorf("local addr = %v, want gateway v6", c.LocalAddr())
		}
	})

	// IPv6-only mode: DialGuest automatically uses IPv6.
	t.Run("ipv6-only", func(t *testing.T) {
		e := newEnv6(t, Config{DisableIPv4: true, Dialer: anyDialer{}})
		if e.n.GuestIP().IsValid() || e.n.GatewayIP().IsValid() {
			t.Errorf("IPv4 addrs should be zero when DisableIPv4: guest=%v gw=%v", e.n.GuestIP(), e.n.GatewayIP())
		}
		ln, err := e.guest.ListenTCP6(22)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			fmt.Fprint(c, "v6-only\n")
			c.Close()
		}()
		c, err := e.n.DialGuest(testContext(t), 22)
		if err != nil {
			t.Fatalf("DialGuest in IPv6-only mode: %v", err)
		}
		defer c.Close()
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil || line != "v6-only\n" {
			t.Fatalf("banner = %q, %v", line, err)
		}
		if _, err := e.n.DialGuestAddr(testContext(t), netip.MustParseAddrPort("192.168.64.2:22")); err == nil {
			t.Error("DialGuestAddr(v4) succeeded when DisableIPv4 is true")
		}
	})

	// IPv4-only mode: DialGuest6 fails and IPv6 frames are dropped.
	t.Run("ipv4-only", func(t *testing.T) {
		e := newEnv6(t, Config{DisableIPv6: true, Dialer: anyDialer{}})
		if e.n.GuestIP6().IsValid() || e.n.GatewayIP6().IsValid() || e.n.Subnet6().IsValid() {
			t.Errorf("IPv6 addrs should be zero when DisableIPv6")
		}
		if _, err := e.n.DialGuest6(testContext(t), 22); err == nil {
			t.Error("DialGuest6 succeeded when DisableIPv6 is true")
		}
	})

	// Verify invalid IPv6 configurations are rejected.
	t.Run("validation", func(t *testing.T) {
		host, _ := NewMemLinkPair()
		defer host.Close()
		for _, tt := range []struct {
			name string
			cfg  Config
		}{
			{"both-disabled", Config{Link: host, DisableIPv4: true, DisableIPv6: true}},
			{"mtu-too-small", Config{Link: host, MTU: 1000}},
			{"bad-ll", Config{Link: host, GatewayLinkLocal: netip.MustParseAddr("fd00::1")}},
			{"gw-outside-subnet6", Config{Link: host, Subnet6: netip.MustParsePrefix("fd00:1::/64"), GatewayIP6: netip.MustParseAddr("fd00:2::1")}},
			{"same-gw-guest6", Config{Link: host, Subnet6: netip.MustParsePrefix("fd00:1::/64"), GatewayIP6: netip.MustParseAddr("fd00:1::1"), GuestIP6: netip.MustParseAddr("fd00:1::1")}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				if n, err := New(tt.cfg); err == nil {
					n.Close()
					t.Fatal("New succeeded, want error")
				}
			})
		}
	})
}
