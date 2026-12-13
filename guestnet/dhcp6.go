// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package guestnet

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/insomniacslk/dhcp/iana"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// handleDHCP6 answers DHCPv6 requests found in frame. It reports whether the
// frame was a DHCPv6 packet (and so must not be injected into gVisor).
//
// Like DHCPv4, DHCPv6 is answered directly from the frame loop so we control
// link-local addressing and reply framing without extra socket setup, and hand
// out a fixed address (Config.GuestIP6) so restored snapshots keep their lease.
func (n *Net) handleDHCP6(frame []byte) bool {
	ipBytes := frame[header.EthernetMinimumSize:]
	if len(ipBytes) < header.IPv6MinimumSize {
		return false
	}
	ip := header.IPv6(ipBytes)
	if tcpip.TransportProtocolNumber(ip.NextHeader()) != header.UDPProtocolNumber {
		return false
	}
	plen := int(ip.PayloadLength())
	if header.IPv6MinimumSize+plen > len(ipBytes) || plen < header.UDPMinimumSize {
		return false
	}
	udpPkt := header.UDP(ipBytes[header.IPv6MinimumSize : header.IPv6MinimumSize+plen])
	if udpPkt.DestinationPort() != dhcpv6.DefaultServerPort {
		return false
	}
	udpLen := int(udpPkt.Length())
	if udpLen < header.UDPMinimumSize || udpLen > len(udpPkt) {
		return false
	}
	req, err := dhcpv6.MessageFromBytes(udpPkt[header.UDPMinimumSize:udpLen])
	if err != nil {
		n.cfg.Logf("guestnet: dhcp6: bad request: %v", err)
		return true
	}

	serverID := &dhcpv6.DUIDLL{
		HWType:        iana.HWTypeEthernet,
		LinkLayerAddr: n.cfg.GatewayMAC,
	}
	if sid := req.Options.ServerID(); sid != nil && !sid.Equal(serverID) {
		return true
	}

	eth := header.Ethernet(frame)
	clientMAC := net.HardwareAddr(eth.SourceAddress())
	srcIP := addrFromTCPIP(ip.SourceAddress())
	if !srcIP.IsValid() || srcIP.IsUnspecified() || srcIP.IsMulticast() {
		return true
	}

	var resp *dhcpv6.Message
	var leased bool

	switch req.MessageType {
	case dhcpv6.MessageTypeSolicit:
		if req.Options.ClientID() == nil {
			return true
		}
		n.Events.Add(Event{Time: n.cfg.Now(), Kind: "dhcp6-solicit", Msg: clientMAC.String()})
		if req.GetOneOption(dhcpv6.OptionRapidCommit) != nil {
			resp = n.buildDHCP6Reply(req, dhcpv6.MessageTypeReply, serverID, false)
			dhcpv6.WithRapidCommit(resp)
			leased = true
		} else {
			resp = n.buildDHCP6Reply(req, dhcpv6.MessageTypeAdvertise, serverID, false)
		}

	case dhcpv6.MessageTypeRequest, dhcpv6.MessageTypeRenew, dhcpv6.MessageTypeRebind:
		if req.Options.ClientID() == nil {
			return true
		}
		deprecateForeign := req.MessageType == dhcpv6.MessageTypeRenew || req.MessageType == dhcpv6.MessageTypeRebind
		resp = n.buildDHCP6Reply(req, dhcpv6.MessageTypeReply, serverID, deprecateForeign)
		leased = true

	case dhcpv6.MessageTypeConfirm:
		if req.Options.ClientID() == nil {
			return true
		}
		hasAddrs, ok := n.dhcp6ConfirmOK(req)
		if !hasAddrs {
			// Per RFC 8415 section 18.3.3, ignore a Confirm containing no addresses.
			return true
		}
		status := iana.StatusNotOnLink
		if ok {
			status = iana.StatusSuccess
		}
		resp = newDHCP6Response(req, dhcpv6.MessageTypeReply, serverID)
		resp.AddOption(&dhcpv6.OptStatusCode{StatusCode: status})

	case dhcpv6.MessageTypeInformationRequest:
		resp = newDHCP6Response(req, dhcpv6.MessageTypeReply, serverID)
		dhcpv6.WithDNS(net.IP(DNSAddr6.AsSlice()))(resp)
		dhcpv6.WithInformationRefreshTime(n.cfg.LeaseTime)(resp)

	case dhcpv6.MessageTypeRelease:
		if req.Options.ClientID() == nil {
			return true
		}
		resp = newDHCP6Response(req, dhcpv6.MessageTypeReply, serverID)
		resp.AddOption(&dhcpv6.OptStatusCode{StatusCode: iana.StatusSuccess})

	case dhcpv6.MessageTypeDecline:
		if req.Options.ClientID() == nil {
			return true
		}
		n.cfg.Logf("guestnet: dhcp6: guest declined %v", n.cfg.GuestIP6)
		resp = newDHCP6Response(req, dhcpv6.MessageTypeReply, serverID)
		resp.AddOption(&dhcpv6.OptStatusCode{StatusCode: iana.StatusSuccess})

	default:
		return true
	}

	if leased {
		if n.cfg.DisableIPv4 {
			n.dhcpLeasedOnce.Do(func() { close(n.dhcpLeased) })
		}
		n.Events.Add(Event{Time: n.cfg.Now(), Kind: "dhcp6-lease", Msg: fmt.Sprintf("%v -> %v", clientMAC, n.cfg.GuestIP6)})
	}
	n.writeFrame(buildUDP6Frame(
		n.cfg.GatewayMAC, clientMAC,
		n.cfg.GatewayLinkLocal.As16(), srcIP.As16(),
		dhcpv6.DefaultServerPort, dhcpv6.DefaultClientPort,
		resp.ToBytes(),
	))
	return true
}

func newDHCP6Response(req *dhcpv6.Message, mt dhcpv6.MessageType, serverID dhcpv6.DUID) *dhcpv6.Message {
	resp := &dhcpv6.Message{
		MessageType:   mt,
		TransactionID: req.TransactionID,
	}
	if cid := req.GetOneOption(dhcpv6.OptionClientID); cid != nil {
		resp.AddOption(cid)
	}
	dhcpv6.WithServerID(serverID)(resp)
	return resp
}

func (n *Net) buildDHCP6Reply(req *dhcpv6.Message, mt dhcpv6.MessageType, serverID dhcpv6.DUID, deprecateForeign bool) *dhcpv6.Message {
	resp := newDHCP6Response(req, mt, serverID)
	for _, ia := range req.Options.IANA() {
		outIA := &dhcpv6.OptIANA{
			IaId: ia.IaId,
			T1:   n.cfg.LeaseTime / 2,
			T2:   n.cfg.LeaseTime * 7 / 8,
		}
		outIA.Options.Add(&dhcpv6.OptIAAddress{
			IPv6Addr:          net.IP(n.cfg.GuestIP6.AsSlice()),
			PreferredLifetime: n.cfg.LeaseTime,
			ValidLifetime:     n.cfg.LeaseTime,
		})
		if deprecateForeign {
			for _, addr := range ia.Options.Addresses() {
				if a, ok := netip.AddrFromSlice(addr.IPv6Addr); ok && a != n.cfg.GuestIP6 {
					outIA.Options.Add(&dhcpv6.OptIAAddress{
						IPv6Addr:          addr.IPv6Addr,
						PreferredLifetime: 0,
						ValidLifetime:     0,
					})
				}
			}
		}
		resp.AddOption(outIA)
	}
	dhcpv6.WithDNS(net.IP(DNSAddr6.AsSlice()))(resp)
	return resp
}

// dhcp6ConfirmOK reports whether req contains any IA_NA addresses and whether
// all of them match the guest's configured IPv6 address.
func (n *Net) dhcp6ConfirmOK(req *dhcpv6.Message) (hasAddrs, ok bool) {
	ok = true
	for _, ia := range req.Options.IANA() {
		for _, addr := range ia.Options.Addresses() {
			hasAddrs = true
			a, valid := netip.AddrFromSlice(addr.IPv6Addr)
			if !valid || a != n.cfg.GuestIP6 {
				ok = false
			}
		}
	}
	return hasAddrs, ok
}

// buildUDP6Frame assembles an Ethernet/IPv6/UDP frame with a mandatory UDP
// checksum (RFC 8200 section 8.1).
func buildUDP6Frame(srcMAC, dstMAC net.HardwareAddr, srcIP, dstIP [16]byte, srcPort, dstPort uint16, payload []byte) []byte {
	udpLen := header.UDPMinimumSize + len(payload)
	frame := make([]byte, header.EthernetMinimumSize+header.IPv6MinimumSize+udpLen)

	header.Ethernet(frame).Encode(&header.EthernetFields{
		SrcAddr: tcpip.LinkAddress(srcMAC),
		DstAddr: tcpip.LinkAddress(dstMAC),
		Type:    header.IPv6ProtocolNumber,
	})

	srcAddr := tcpip.AddrFrom16(srcIP)
	dstAddr := tcpip.AddrFrom16(dstIP)
	ip := header.IPv6(frame[header.EthernetMinimumSize:])
	ip.Encode(&header.IPv6Fields{
		PayloadLength:     uint16(udpLen),
		TransportProtocol: header.UDPProtocolNumber,
		HopLimit:          64,
		SrcAddr:           srcAddr,
		DstAddr:           dstAddr,
	})

	u := header.UDP(frame[header.EthernetMinimumSize+header.IPv6MinimumSize:])
	u.Encode(&header.UDPFields{
		SrcPort: srcPort,
		DstPort: dstPort,
		Length:  uint16(udpLen),
	})
	copy(u.Payload(), payload)
	xsum := header.PseudoHeaderChecksum(header.UDPProtocolNumber, srcAddr, dstAddr, uint16(udpLen))
	xsum = checksum.Checksum(payload, xsum)
	csum := ^u.CalculateChecksum(xsum)
	if csum == 0 {
		csum = 0xffff
	}
	u.SetChecksum(csum)
	return frame
}
