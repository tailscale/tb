// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package guestnet

import (
	"encoding/binary"
	"math"
	"net"
	"net/netip"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

const (
	// raRouterLifetime is the default router lifetime advertised in Router
	// Advertisements, in seconds (RFC 4861 section 6.2.1).
	raRouterLifetime = 1800

	// raInterval is how often we send an unsolicited Router Advertisement so
	// long-lived or snapshot-restored guests refresh their default router
	// lifetime.
	raInterval = 10 * time.Minute

	// ndpOptSourceLinkLayerAddr is the NDP Source Link-Layer Address option
	// type (RFC 4861 section 4.6.1).
	ndpOptSourceLinkLayerAddr = 1
	// ndpOptMTU is the NDP MTU option type (RFC 4861 section 4.6.4).
	ndpOptMTU = 5
	// ndpOptPrefixInfo is the NDP Prefix Information option type (RFC 4861
	// section 4.6.2).
	ndpOptPrefixInfo = 3
	// ndpOptRDNSS is the NDP Recursive DNS Server option type (RFC 8106).
	ndpOptRDNSS = 25
)

// isOurIPv6 reports whether a is one of the IPv6 addresses assigned to our
// virtual NIC.
func (n *Net) isOurIPv6(a netip.Addr) bool {
	return a == n.cfg.GatewayLinkLocal || a == n.cfg.GatewayIP6 || a == IMDSAddr6 || a == DNSAddr6
}

// handleNDP inspects an inbound IPv6 frame for NDP Router Solicitations and
// Neighbor Solicitations. It returns true if the frame was handled (or must be
// dropped) and should not be injected into gVisor.
//
// We answer Router Solicitations directly to advertise the guest's IPv6 prefix
// (SLAAC), default router, MTU, and RDNSS, and to direct DHCPv6 clients via the
// M and O flags.
//
// We also handle Neighbor Solicitations directly for two reasons. First, our
// gVisor NIC has spoofing enabled, so gVisor would otherwise answer every NS,
// including the guest's Duplicate Address Detection probes, causing the guest
// to reject its own addresses. Second, gVisor clears the Router (R) flag on
// Neighbor Advertisements when IPv6 forwarding is off, which causes guests to
// drop our gateway from their default router list on NUD probes (RFC 4861
// section 7.2.5).
func (n *Net) handleNDP(frame []byte) bool {
	ipBytes := frame[header.EthernetMinimumSize:]
	if len(ipBytes) < header.IPv6MinimumSize {
		return false
	}
	ip := header.IPv6(ipBytes)
	if tcpip.TransportProtocolNumber(ip.NextHeader()) != header.ICMPv6ProtocolNumber {
		return false
	}
	plen := int(ip.PayloadLength())
	if header.IPv6MinimumSize+plen > len(ipBytes) || plen < header.ICMPv6MinimumSize {
		return false
	}
	icmp := header.ICMPv6(ipBytes[header.IPv6MinimumSize : header.IPv6MinimumSize+plen])
	eth := header.Ethernet(frame)

	switch icmp.Type() {
	case header.ICMPv6RouterSolicit:
		if ip.HopLimit() != header.NDPHopLimit || len(icmp) < header.ICMPv6HeaderSize+header.NDPRSMinimumSize {
			return true
		}
		srcIP := addrFromTCPIP(ip.SourceAddress())
		dstIP := srcIP
		dstMAC := net.HardwareAddr(eth.SourceAddress())
		if srcIP.IsUnspecified() {
			dstIP = allNodesMulticast6
			dstMAC = allNodesMAC6
		}
		n.Events.Add(Event{Time: n.cfg.Now(), Kind: "ndp-rs", Msg: eth.SourceAddress().String()})
		n.writeFrame(n.buildRAFrame(dstMAC, dstIP))
		return true

	case header.ICMPv6NeighborSolicit:
		if ip.HopLimit() != header.NDPHopLimit || len(icmp) < header.ICMPv6NeighborSolicitMinimumSize {
			return true
		}
		ns := header.NDPNeighborSolicit(icmp.MessageBody())
		target := addrFromTCPIP(ns.TargetAddress())
		if !n.isOurIPv6(target) {
			return true
		}
		srcIP := addrFromTCPIP(ip.SourceAddress())
		dstIP := srcIP
		dstMAC := net.HardwareAddr(eth.SourceAddress())
		solicited := true
		if srcIP.IsUnspecified() {
			dstIP = allNodesMulticast6
			dstMAC = allNodesMAC6
			solicited = false
		}
		n.writeFrame(n.buildNAFrame(dstMAC, dstIP, target, solicited))
		return true
	}
	return false
}

// pumpRA periodically sends unsolicited Router Advertisements so the guest
// keeps its default router and prefix lifetimes fresh.
func (n *Net) pumpRA() {
	t := time.NewTicker(raInterval)
	defer t.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
			n.writeFrame(n.buildRAFrame(allNodesMAC6, allNodesMulticast6))
		}
	}
}

// buildRAFrame builds an Ethernet/IPv6/ICMPv6 Router Advertisement frame.
func (n *Net) buildRAFrame(dstMAC net.HardwareAddr, dstIP netip.Addr) []byte {
	const (
		sllaLen  = 8  // Source Link-Layer Address option
		mtuLen   = 8  // MTU option
		pioLen   = 32 // Prefix Information option
		rdnssLen = 24 // Recursive DNS Server option (1 address)
	)
	icmpLen := header.ICMPv6HeaderSize + header.NDPRAMinimumSize + sllaLen + mtuLen + pioLen + rdnssLen
	frame := make([]byte, header.EthernetMinimumSize+header.IPv6MinimumSize+icmpLen)

	header.Ethernet(frame).Encode(&header.EthernetFields{
		SrcAddr: tcpip.LinkAddress(n.cfg.GatewayMAC),
		DstAddr: tcpip.LinkAddress(dstMAC),
		Type:    header.IPv6ProtocolNumber,
	})

	srcAddr := tcpip.AddrFrom16(n.cfg.GatewayLinkLocal.As16())
	dstAddr := tcpip.AddrFrom16(dstIP.As16())
	ip := header.IPv6(frame[header.EthernetMinimumSize:])
	ip.Encode(&header.IPv6Fields{
		PayloadLength:     uint16(icmpLen),
		TransportProtocol: header.ICMPv6ProtocolNumber,
		HopLimit:          header.NDPHopLimit,
		SrcAddr:           srcAddr,
		DstAddr:           dstAddr,
	})

	icmp := header.ICMPv6(frame[header.EthernetMinimumSize+header.IPv6MinimumSize:])
	icmp.SetType(header.ICMPv6RouterAdvert)
	icmp.SetCode(0)

	body := icmp.MessageBody()
	body[0] = 64   // Cur Hop Limit
	body[1] = 0xC0 // M=1 (Managed/DHCPv6), O=1 (Other config)
	binary.BigEndian.PutUint16(body[2:4], raRouterLifetime)
	// Reachable Time (body[4:8]) and Retrans Timer (body[8:12]) stay zero (unspecified).

	opts := body[header.NDPRAMinimumSize:]
	off := 0

	// Encode the Source Link-Layer Address option (RFC 4861 section 4.6.1).
	opts[off] = ndpOptSourceLinkLayerAddr
	opts[off+1] = 1
	copy(opts[off+2:off+8], n.cfg.GatewayMAC)
	off += sllaLen

	// Encode the MTU option (RFC 4861 section 4.6.4).
	opts[off] = ndpOptMTU
	opts[off+1] = 1
	binary.BigEndian.PutUint32(opts[off+4:off+8], n.cfg.MTU)
	off += mtuLen

	// Encode the Prefix Information option (RFC 4861 section 4.6.2).
	opts[off] = ndpOptPrefixInfo
	opts[off+1] = 4
	opts[off+2] = uint8(n.cfg.Subnet6.Bits())
	pioFlags := uint8(0x80) // L=1 (on-link)
	if n.cfg.Subnet6.Bits() == 64 {
		pioFlags |= 0x40 // A=1 (autonomous SLAAC requires /64 per RFC 4862)
	}
	opts[off+3] = pioFlags
	lt := clampSeconds(n.cfg.LeaseTime)
	binary.BigEndian.PutUint32(opts[off+4:off+8], lt)  // Valid Lifetime
	binary.BigEndian.PutUint32(opts[off+8:off+12], lt) // Preferred Lifetime
	prefix := n.cfg.Subnet6.Masked().Addr().As16()
	copy(opts[off+16:off+32], prefix[:])
	off += pioLen

	// Encode the Recursive DNS Server option (RFC 8106).
	opts[off] = ndpOptRDNSS
	opts[off+1] = 3
	binary.BigEndian.PutUint32(opts[off+4:off+8], raRouterLifetime)
	dns6 := DNSAddr6.As16()
	copy(opts[off+8:off+24], dns6[:])

	icmp.SetChecksum(header.ICMPv6Checksum(header.ICMPv6ChecksumParams{
		Header: icmp,
		Src:    srcAddr,
		Dst:    dstAddr,
	}))
	return frame
}

// buildNAFrame builds an Ethernet/IPv6/ICMPv6 Neighbor Advertisement frame
// for target with the Router (R) and Override (O) flags set.
func (n *Net) buildNAFrame(dstMAC net.HardwareAddr, dstIP, target netip.Addr, solicited bool) []byte {
	const tllaLen = 8 // Target Link-Layer Address option
	icmpLen := header.ICMPv6NeighborAdvertMinimumSize + tllaLen
	frame := make([]byte, header.EthernetMinimumSize+header.IPv6MinimumSize+icmpLen)

	header.Ethernet(frame).Encode(&header.EthernetFields{
		SrcAddr: tcpip.LinkAddress(n.cfg.GatewayMAC),
		DstAddr: tcpip.LinkAddress(dstMAC),
		Type:    header.IPv6ProtocolNumber,
	})

	srcAddr := tcpip.AddrFrom16(target.As16())
	dstAddr := tcpip.AddrFrom16(dstIP.As16())
	ip := header.IPv6(frame[header.EthernetMinimumSize:])
	ip.Encode(&header.IPv6Fields{
		PayloadLength:     uint16(icmpLen),
		TransportProtocol: header.ICMPv6ProtocolNumber,
		HopLimit:          header.NDPHopLimit,
		SrcAddr:           srcAddr,
		DstAddr:           dstAddr,
	})

	icmp := header.ICMPv6(frame[header.EthernetMinimumSize+header.IPv6MinimumSize:])
	icmp.SetType(header.ICMPv6NeighborAdvert)
	icmp.SetCode(0)

	na := header.NDPNeighborAdvert(icmp.MessageBody())
	na.SetRouterFlag(true)
	na.SetSolicitedFlag(solicited)
	na.SetOverrideFlag(true)
	na.SetTargetAddress(srcAddr)
	na.Options().Serialize(header.NDPOptionsSerializer{
		header.NDPTargetLinkLayerAddressOption(n.cfg.GatewayMAC),
	})

	icmp.SetChecksum(header.ICMPv6Checksum(header.ICMPv6ChecksumParams{
		Header: icmp,
		Src:    srcAddr,
		Dst:    dstAddr,
	}))
	return frame
}

func clampSeconds(d time.Duration) uint32 {
	if d <= 0 {
		return 0
	}
	s := d / time.Second
	if s > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(s)
}
