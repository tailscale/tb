// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package guestnet

import (
	"encoding/binary"
	"net"
	"net/netip"
)

var (
	netipBroadcast     = netip.AddrFrom4([4]byte{255, 255, 255, 255})
	allNodesMulticast6 = netip.MustParseAddr("ff02::1")
	allNodesMAC6       = net.HardwareAddr{0x33, 0x33, 0x00, 0x00, 0x00, 0x01}
)

func netipFromIP(ip net.IP) (netip.Addr, bool) {
	if ip4 := ip.To4(); ip4 != nil {
		return netip.AddrFrom4([4]byte(ip4)), true
	}
	return netip.AddrFromSlice(ip)
}

// broadcastOf returns the directed broadcast address of an IPv4 prefix.
func broadcastOf(p netip.Prefix) net.IP {
	a := p.Masked().Addr().As4()
	bits := p.Bits()
	for i := bits; i < 32; i++ {
		a[i/8] |= 1 << (7 - uint(i%8))
	}
	return net.IP(a[:])
}

// offsetAddr6 returns the IPv6 address at offset within p, or an invalid Addr
// if p is not an IPv6 prefix large enough for offset.
func offsetAddr6(p netip.Prefix, offset uint64) netip.Addr {
	if !p.IsValid() || !p.Addr().Is6() || p.Bits() > 126 {
		return netip.Addr{}
	}
	a := p.Masked().Addr().As16()
	lo := binary.BigEndian.Uint64(a[8:])
	binary.BigEndian.PutUint64(a[8:], lo+offset)
	out := netip.AddrFrom16(a)
	if !p.Contains(out) {
		return netip.Addr{}
	}
	return out
}
