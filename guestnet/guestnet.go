// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package guestnet is a private userspace network for one guest VM.
//
// The guest's virtual NIC hands us raw Ethernet frames (on macOS via a
// VZFileHandleNetworkDeviceAttachment over a SOCK_DGRAM socketpair; in tests
// via an in-memory link). Every frame terminates in a gVisor netstack owned by
// this package, so a guest can only ever reach what this package chooses to
// connect it to:
//
//   - The gateway, IMDS and DNS addresses (IPv4 and IPv6) live on our NIC, so
//     ARP and ICMP/ICMPv6 echo for them are answered by gVisor itself.
//   - DHCPv4, DHCPv6, and NDP (Router Advertisements with SLAAC/RDNSS and
//     Neighbor Advertisements) are answered directly from the frame loop with
//     fixed addresses, so a memory snapshot restored in another slot sees the
//     same addresses.
//   - Every TCP SYN and UDP flow is dispatched by destination: a registered
//     [Service] (IMDS, the caller's NFS or proxies), an intercepted protocol
//     (DNS on any port 53, NTP on any port 123), or egress dialed from the
//     host (which also provides IPv6 egress from a guest ULA address without
//     giving the guest a global IPv6 address). Each flow is logged.
//   - The host reaches the guest only by dialing into this stack with
//     [Net.DialGuest], [Net.DialGuest6], or [Net.DialGuestAddr]; there is no
//     host interface routed to the guest.
//
// One [Net] per VM. Nothing here is process-global, so many guests can share
// a process without seeing each other.
package guestnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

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
	"tailscale.com/types/logger"
)

// Well-known addresses. They are the same for every guest because each guest
// has its own L2 domain; that is what makes memory snapshots slot-independent.
var (
	// DefaultSubnet is the guest-visible subnet.
	DefaultSubnet = netip.MustParsePrefix("192.168.64.0/24")
	// DefaultGatewayIP is our address on the guest subnet and the guest's
	// default router.
	DefaultGatewayIP = netip.MustParseAddr("192.168.64.1")
	// DefaultGuestIP is the one address the DHCP server hands out.
	DefaultGuestIP = netip.MustParseAddr("192.168.64.2")
	// IMDSAddr is the metadata service address, matching cloud convention and
	// the address corp CI already uses.
	IMDSAddr = netip.MustParseAddr("169.254.169.254")
	// DNSAddr is the resolver address handed out by DHCP, matching corp CI.
	DNSAddr = netip.MustParseAddr("169.254.169.253")

	// DefaultSubnet6 is the default guest-visible IPv6 ULA subnet. Callers
	// may override [Config.Subnet6] with a custom ULA prefix (for example, one
	// encoding the host's IPv4 address and VM slot for inter-host forwarding).
	DefaultSubnet6 = netip.MustParsePrefix("fd76:7a00:1::/64")
	// DefaultGatewayIP6 is our ULA address on the default IPv6 guest subnet.
	DefaultGatewayIP6 = netip.MustParseAddr("fd76:7a00:1::1")
	// DefaultGuestIP6 is the address handed out by DHCPv6 on the default
	// IPv6 guest subnet.
	DefaultGuestIP6 = netip.MustParseAddr("fd76:7a00:1::2")
	// DefaultGatewayLinkLocal is our link-local IPv6 address and the guest's
	// default IPv6 router advertised in Router Advertisements. It is constant
	// so a restored guest's neighbor cache and default route stay valid.
	DefaultGatewayLinkLocal = netip.MustParseAddr("fe80::1")
	// IMDSAddr6 is the IPv6 metadata service address, matching AWS EC2
	// convention.
	IMDSAddr6 = netip.MustParseAddr("fd00:ec2::254")
	// DNSAddr6 is the IPv6 resolver address advertised via RDNSS and DHCPv6,
	// matching AWS EC2 convention.
	DNSAddr6 = netip.MustParseAddr("fd00:ec2::253")

	// DefaultGatewayMAC is our MAC. It is constant so a restored guest's ARP
	// cache stays valid.
	DefaultGatewayMAC = net.HardwareAddr{0x02, 0x76, 0x7a, 0x00, 0x00, 0x01}
	// DefaultGuestMAC is the guest MAC used when an image doesn't specify one.
	DefaultGuestMAC = net.HardwareAddr{0x02, 0x76, 0x7a, 0x00, 0x00, 0x02}
)

// DefaultDeny is the egress deny list applied when [Config.Deny] is nil: the
// tailnet CGNAT range and its IPv6 counterpart (so a guest can't reach the
// host's tailnet), loopback, link-local ranges, IPv4-mapped IPv6 addresses,
// and the EC2 IPv6 metadata/DNS prefix (IMDS and DNS are reached through the
// service table and port 53 interception before policy applies).
var DefaultDeny = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("fd00:ec2::/32"),
}

const nicID tcpip.NICID = 1

// Dialer dials egress connections on behalf of the guest. *net.Dialer
// satisfies it.
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// Config configures a guest network. The zero value is usable with a link.
type Config struct {
	// Link carries raw Ethernet frames to and from the guest. Required.
	Link FrameLink

	// GuestMAC is the guest's expected MAC address. It is informational for
	// now: DHCP answers any client and replies to the requesting client's
	// hardware address, so a guest restored from a snapshot with some other
	// MAC still gets its lease. Defaults to [DefaultGuestMAC].
	GuestMAC net.HardwareAddr
	// GatewayMAC is our MAC. Defaults to [DefaultGatewayMAC].
	GatewayMAC net.HardwareAddr

	// DisableIPv4 disables IPv4 (ARP, DHCPv4, and IPv4 routing and forwarding).
	// DisableIPv4 and DisableIPv6 cannot both be true.
	DisableIPv4 bool
	// DisableIPv6 disables IPv6 (NDP, Router Advertisements, DHCPv6, and IPv6
	// routing and forwarding). DisableIPv4 and DisableIPv6 cannot both be true.
	DisableIPv6 bool

	// Subnet, GatewayIP and GuestIP configure IPv4 when DisableIPv4 is false.
	// They default to the Default* values.
	Subnet    netip.Prefix
	GatewayIP netip.Addr
	GuestIP   netip.Addr

	// Subnet6, GatewayIP6, GuestIP6 and GatewayLinkLocal configure IPv6 when
	// DisableIPv6 is false.
	//
	// If Subnet6 is zero, Subnet6, GatewayIP6 and GuestIP6 default to the
	// Default*6 values. If Subnet6 is set and GatewayIP6 or GuestIP6 are zero,
	// they default to the ::1 and ::2 addresses within Subnet6.
	// GatewayLinkLocal defaults to [DefaultGatewayLinkLocal].
	Subnet6          netip.Prefix
	GatewayIP6       netip.Addr
	GuestIP6         netip.Addr
	GatewayLinkLocal netip.Addr

	// MTU is the link MTU advertised to the guest via DHCPv4 and IPv6 Router
	// Advertisements. Defaults to 1500.
	MTU uint32

	// LeaseTime is the DHCPv4, DHCPv6, and RA prefix lease duration. Defaults
	// to 24h. Restored snapshots renew against this server, so long leases are
	// fine.
	LeaseTime time.Duration

	// Dialer dials egress TCP. Defaults to a net.Dialer.
	Dialer Dialer

	// ListenPacket opens the host sockets for egress UDP, one per guest
	// source address, so a guest's UDP flows see an endpoint-independent
	// mapping (an "easy NAT"). It is called with network "udp4" for IPv4
	// flows or "udp6" for IPv6 flows, and address ":0". Defaults to
	// net.ListenConfig.ListenPacket.
	ListenPacket func(ctx context.Context, network, address string) (net.PacketConn, error)

	// Resolver answers the guest's DNS queries. Defaults to
	// [NewUpstreamResolver] with [DefaultUpstreams].
	Resolver Resolver

	// Deny lists destinations the guest may not reach via egress. nil means
	// [DefaultDeny]; an empty non-nil slice denies nothing.
	Deny []netip.Prefix

	// Services maps guest-visible destinations to handlers. The destination
	// address must be one of ours (gateway, IMDS, DNS) or the lookup happens
	// before egress policy and would let a guest hijack a public address.
	Services map[netip.AddrPort]Service

	// Now returns the current time, for NTP and logs. Defaults to time.Now.
	Now func() time.Time

	// Logf logs. Defaults to logger.Discard.
	Logf logger.Logf
}

func (c *Config) withDefaults() {
	if c.GuestMAC == nil {
		c.GuestMAC = DefaultGuestMAC
	}
	if c.GatewayMAC == nil {
		c.GatewayMAC = DefaultGatewayMAC
	}
	if !c.DisableIPv4 {
		if !c.Subnet.IsValid() {
			c.Subnet = DefaultSubnet
		}
		if !c.GatewayIP.IsValid() {
			c.GatewayIP = DefaultGatewayIP
		}
		if !c.GuestIP.IsValid() {
			c.GuestIP = DefaultGuestIP
		}
	}
	if !c.DisableIPv6 {
		if !c.Subnet6.IsValid() {
			c.Subnet6 = DefaultSubnet6
		}
		if !c.GatewayIP6.IsValid() {
			c.GatewayIP6 = offsetAddr6(c.Subnet6, 1)
		}
		if !c.GuestIP6.IsValid() {
			c.GuestIP6 = offsetAddr6(c.Subnet6, 2)
		}
		if !c.GatewayLinkLocal.IsValid() {
			c.GatewayLinkLocal = DefaultGatewayLinkLocal
		}
	}
	if c.MTU == 0 {
		c.MTU = 1500
	}
	if c.LeaseTime == 0 {
		c.LeaseTime = 24 * time.Hour
	}
	if c.Dialer == nil {
		c.Dialer = &net.Dialer{Timeout: 10 * time.Second}
	}
	if c.ListenPacket == nil {
		c.ListenPacket = new(net.ListenConfig).ListenPacket
	}
	if c.Resolver == nil {
		c.Resolver = NewUpstreamResolver(DefaultUpstreams...)
	}
	if c.Deny == nil {
		c.Deny = DefaultDeny
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logf == nil {
		c.Logf = logger.Discard
	}
}

// Net is one guest's network. Create it with [New] and shut it down with
// [Net.Close].
type Net struct {
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// goMu guards closing, so that no goroutine starts on wg once Close is
	// waiting for them.
	goMu    sync.Mutex
	closing bool

	stack  *stack.Stack
	linkEP *channel.Endpoint

	// Flows is the TCP/UDP flow log.
	Flows *Log[Flow]
	// DNS is the DNS query log.
	DNS *Log[DNSEvent]
	// Events records notable network events (DHCP lease, blocked flows).
	Events *Log[Event]

	// dhcpLeased is closed the first time the guest acknowledges a lease.
	dhcpLeased     chan struct{}
	dhcpLeasedOnce sync.Once

	mu       sync.Mutex
	services map[netip.AddrPort]Service

	udpMu   sync.Mutex
	udpMaps map[netip.AddrPort]*udpMapping // by guest source address
}

// New starts a guest network on cfg.Link. It returns once the stack is up;
// frames are pumped on background goroutines until [Net.Close].
func New(cfg Config) (*Net, error) {
	if cfg.Link == nil {
		return nil, errors.New("guestnet: Config.Link is required")
	}
	if cfg.DisableIPv4 && cfg.DisableIPv6 {
		return nil, errors.New("guestnet: cannot disable both IPv4 and IPv6")
	}
	cfg.withDefaults()
	if !cfg.DisableIPv4 {
		if !cfg.Subnet.Addr().Is4() || !cfg.GatewayIP.Is4() || !cfg.GuestIP.Is4() {
			return nil, fmt.Errorf("guestnet: IPv4 config requires IPv4 addresses (subnet %v, gateway %v, guest %v)", cfg.Subnet, cfg.GatewayIP, cfg.GuestIP)
		}
		if !cfg.Subnet.Contains(cfg.GatewayIP) || !cfg.Subnet.Contains(cfg.GuestIP) {
			return nil, fmt.Errorf("guestnet: gateway %v and guest %v must be within %v", cfg.GatewayIP, cfg.GuestIP, cfg.Subnet)
		}
		if cfg.GatewayIP == cfg.GuestIP {
			return nil, fmt.Errorf("guestnet: gateway and guest IPv4 addresses must differ (%v)", cfg.GatewayIP)
		}
	}
	if !cfg.DisableIPv6 {
		if cfg.MTU < header.IPv6MinimumMTU {
			return nil, fmt.Errorf("guestnet: MTU %d is below IPv6 minimum %d", cfg.MTU, header.IPv6MinimumMTU)
		}
		if !cfg.Subnet6.Addr().Is6() || !cfg.GatewayIP6.Is6() || !cfg.GuestIP6.Is6() {
			return nil, fmt.Errorf("guestnet: IPv6 config requires IPv6 addresses (subnet %v, gateway %v, guest %v)", cfg.Subnet6, cfg.GatewayIP6, cfg.GuestIP6)
		}
		if !cfg.Subnet6.Contains(cfg.GatewayIP6) || !cfg.Subnet6.Contains(cfg.GuestIP6) {
			return nil, fmt.Errorf("guestnet: IPv6 gateway %v and guest %v must be within %v", cfg.GatewayIP6, cfg.GuestIP6, cfg.Subnet6)
		}
		if cfg.GatewayIP6 == cfg.GuestIP6 {
			return nil, fmt.Errorf("guestnet: gateway and guest IPv6 addresses must differ (%v)", cfg.GatewayIP6)
		}
		if !cfg.GatewayLinkLocal.Is6() || !cfg.GatewayLinkLocal.IsLinkLocalUnicast() {
			return nil, fmt.Errorf("guestnet: GatewayLinkLocal %v must be an IPv6 link-local unicast address", cfg.GatewayLinkLocal)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	n := &Net{
		cfg:        cfg,
		ctx:        ctx,
		cancel:     cancel,
		Flows:      NewLog[Flow](1024),
		DNS:        NewLog[DNSEvent](1024),
		Events:     NewLog[Event](256),
		dhcpLeased: make(chan struct{}),
		services:   make(map[netip.AddrPort]Service),
	}
	for ap, svc := range cfg.Services {
		n.services[ap] = svc
	}

	var netProtos []stack.NetworkProtocolFactory
	transportProtos := []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol}
	if !cfg.DisableIPv4 {
		netProtos = append(netProtos, ipv4.NewProtocol, arp.NewProtocol)
		transportProtos = append(transportProtos, icmp.NewProtocol4)
	}
	if !cfg.DisableIPv6 {
		netProtos = append(netProtos, ipv6.NewProtocol)
		transportProtos = append(transportProtos, icmp.NewProtocol6)
	}
	s := stack.New(stack.Options{
		NetworkProtocols:   netProtos,
		TransportProtocols: transportProtos,
	})
	sack := tcpip.TCPSACKEnabled(true)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &sack); err != nil {
		cancel()
		return nil, fmt.Errorf("guestnet: enable SACK: %v", err)
	}

	// The channel endpoint carries whole Ethernet frames; the ethernet wrapper
	// adds and strips link headers so gVisor handles ARP and NDP for us.
	n.linkEP = channel.New(4096, cfg.MTU, tcpip.LinkAddress(cfg.GatewayMAC))
	nicEP := stack.LinkEndpoint(n.linkEP)

	// Enable GSO if the link supports it.
	if _, ok := cfg.Link.(gsoLink); ok {
		n.linkEP.SupportedGSOKind = stack.HostGSOSupported
		nicEP = gsoEndpoint{n.linkEP} // raise gVisor's GSO limit from 32 KiB to 64 KiB
	}

	if err := s.CreateNIC(nicID, ethernet.New(nicEP)); err != nil {
		cancel()
		return nil, fmt.Errorf("guestnet: CreateNIC: %v", err)
	}
	// We know the guest's fixed addresses and MAC, so never ARP or NDP for
	// them. Otherwise the first DialGuest or DialGuest6, sent before the
	// guest's NIC is up, loses its probe and gVisor doesn't retry for a second.
	if !cfg.DisableIPv4 {
		if err := s.AddStaticNeighbor(nicID, ipv4.ProtocolNumber, tcpip.AddrFrom4(cfg.GuestIP.As4()), tcpip.LinkAddress(cfg.GuestMAC)); err != nil {
			cancel()
			return nil, fmt.Errorf("guestnet: AddStaticNeighbor(v4): %v", err)
		}
	}
	if !cfg.DisableIPv6 {
		if err := s.AddStaticNeighbor(nicID, ipv6.ProtocolNumber, tcpip.AddrFrom16(cfg.GuestIP6.As16()), tcpip.LinkAddress(cfg.GuestMAC)); err != nil {
			cancel()
			return nil, fmt.Errorf("guestnet: AddStaticNeighbor(v6): %v", err)
		}
	}
	// Accept packets for any destination so the forwarders see every flow,
	// and allow replies from any source address.
	if err := s.SetPromiscuousMode(nicID, true); err != nil {
		cancel()
		return nil, fmt.Errorf("guestnet: SetPromiscuousMode: %v", err)
	}
	if err := s.SetSpoofing(nicID, true); err != nil {
		cancel()
		return nil, fmt.Errorf("guestnet: SetSpoofing: %v", err)
	}

	// Our addresses. gVisor answers ARP and ICMP/ICMPv6 echo for these. The
	// IPv4 link-local ones are on the NIC precisely so the guest's on-link ARP
	// for them (169.254/16 is APIPA and never routed) gets an answer.
	type nicAddr struct {
		proto tcpip.NetworkProtocolNumber
		addr  netip.Addr
		bits  int
	}
	var addrs []nicAddr
	if !cfg.DisableIPv4 {
		addrs = append(addrs,
			nicAddr{ipv4.ProtocolNumber, cfg.GatewayIP, cfg.Subnet.Bits()},
			nicAddr{ipv4.ProtocolNumber, IMDSAddr, 32},
			nicAddr{ipv4.ProtocolNumber, DNSAddr, 32},
		)
	}
	if !cfg.DisableIPv6 {
		addrs = append(addrs,
			nicAddr{ipv6.ProtocolNumber, cfg.GatewayLinkLocal, 64},
			nicAddr{ipv6.ProtocolNumber, cfg.GatewayIP6, cfg.Subnet6.Bits()},
			nicAddr{ipv6.ProtocolNumber, IMDSAddr6, 128},
			nicAddr{ipv6.ProtocolNumber, DNSAddr6, 128},
		)
	}
	for _, a := range addrs {
		var taddr tcpip.Address
		if a.addr.Is4() {
			taddr = tcpip.AddrFrom4(a.addr.As4())
		} else {
			taddr = tcpip.AddrFrom16(a.addr.As16())
		}
		pa := tcpip.ProtocolAddress{
			Protocol: a.proto,
			AddressWithPrefix: tcpip.AddressWithPrefix{
				Address:   taddr,
				PrefixLen: a.bits,
			},
		}
		if err := s.AddProtocolAddress(nicID, pa, stack.AddressProperties{}); err != nil {
			cancel()
			return nil, fmt.Errorf("guestnet: AddProtocolAddress(%v): %v", a.addr, err)
		}
	}
	var routes []tcpip.Route
	if !cfg.DisableIPv4 {
		routes = append(routes, tcpip.Route{
			Destination: header.IPv4EmptySubnet,
			NIC:         nicID,
		})
	}
	if !cfg.DisableIPv6 {
		routes = append(routes, tcpip.Route{
			Destination: header.IPv6EmptySubnet,
			NIC:         nicID,
		})
	}
	s.SetRouteTable(routes)

	tcpFwd := tcp.NewForwarder(s, 0, 4096, n.handleTCP)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpFwd.HandlePacket)
	udpFwd := udp.NewForwarder(s, n.handleUDP)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpFwd.HandlePacket)

	n.stack = s
	n.wg.Go(n.pumpFromGuest)
	n.wg.Go(n.pumpToGuest)
	if !cfg.DisableIPv6 {
		n.wg.Go(n.pumpRA)
	}
	return n, nil
}

// Close stops the network and closes the link. Open flows are torn down.
func (n *Net) Close() error {
	n.goMu.Lock()
	n.closing = true
	n.goMu.Unlock()
	n.cancel()
	err := n.cfg.Link.Close()
	n.linkEP.Close()
	// Close every endpoint before waiting for the flow goroutines: one may be
	// in a TCP handshake with a guest that will never finish it (the VM
	// stopped just after its SYN), which only aborts when its endpoint is
	// closed, or after gVisor's handshake timeout of 30s or more.
	n.stack.Close()
	n.wg.Wait()
	n.stack.Destroy()
	return err
}

// goTracked runs f on a goroutine that Close waits for, and reports whether
// it did. Once Close has begun it runs nothing and reports false, so the
// caller must clean up whatever f would have.
func (n *Net) goTracked(f func()) bool {
	n.goMu.Lock()
	defer n.goMu.Unlock()
	if n.closing {
		return false
	}
	n.wg.Go(f)
	return true
}

// GuestIP returns the IPv4 address the guest is leased, or the zero Addr if
// IPv4 is disabled.
func (n *Net) GuestIP() netip.Addr { return n.cfg.GuestIP }

// GatewayIP returns our IPv4 address on the guest subnet, or the zero Addr if
// IPv4 is disabled.
func (n *Net) GatewayIP() netip.Addr { return n.cfg.GatewayIP }

// Subnet6 returns the guest IPv6 subnet, or the zero Prefix if IPv6 is
// disabled.
func (n *Net) Subnet6() netip.Prefix { return n.cfg.Subnet6 }

// GuestIP6 returns the IPv6 address handed out to the guest by DHCPv6, or the
// zero Addr if IPv6 is disabled.
func (n *Net) GuestIP6() netip.Addr { return n.cfg.GuestIP6 }

// GatewayIP6 returns our IPv6 ULA address on the guest subnet, or the zero
// Addr if IPv6 is disabled.
func (n *Net) GatewayIP6() netip.Addr { return n.cfg.GatewayIP6 }

// GatewayLinkLocal returns our link-local IPv6 address, or the zero Addr if
// IPv6 is disabled.
func (n *Net) GatewayLinkLocal() netip.Addr { return n.cfg.GatewayLinkLocal }

// Leased returns a channel that is closed once the guest has acknowledged a
// DHCPv4 lease (or a DHCPv6 lease when IPv4 is disabled). For a restored
// snapshot this may not fire until the guest renews, so callers should also
// consider the guest reachable if [Net.DialGuest] succeeds.
func (n *Net) Leased() <-chan struct{} { return n.dhcpLeased }

// SetService registers or replaces the handler for a guest-visible
// destination. Passing a nil svc removes it.
func (n *Net) SetService(dst netip.AddrPort, svc Service) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if svc == nil {
		delete(n.services, dst)
	} else {
		n.services[dst] = svc
	}
}

func (n *Net) service(dst netip.AddrPort) (Service, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	svc, ok := n.services[dst]
	return svc, ok
}

// DialGuest opens a TCP connection from the gateway address to port on the
// guest. It uses IPv4 unless IPv4 is disabled, in which case it uses IPv6. It
// is how the host reaches sshd in the guest.
func (n *Net) DialGuest(ctx context.Context, port uint16) (net.Conn, error) {
	if !n.cfg.DisableIPv4 {
		return n.DialGuestAddr(ctx, netip.AddrPortFrom(n.cfg.GuestIP, port))
	}
	return n.DialGuest6(ctx, port)
}

// DialGuest6 opens an IPv6 TCP connection from our gateway ULA address to port
// on [Net.GuestIP6].
func (n *Net) DialGuest6(ctx context.Context, port uint16) (net.Conn, error) {
	if n.cfg.DisableIPv6 {
		return nil, errors.New("guestnet: IPv6 is disabled")
	}
	return n.DialGuestAddr(ctx, netip.AddrPortFrom(n.cfg.GuestIP6, port))
}

// DialGuestAddr opens a TCP connection from our gateway address to dst on the
// guest. It supports both IPv4 and IPv6, including SLAAC or link-local guest
// addresses.
func (n *Net) DialGuestAddr(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
	if !dst.IsValid() {
		return nil, errors.New("guestnet: invalid guest address")
	}
	if dst.Addr().Is4() {
		if n.cfg.DisableIPv4 {
			return nil, errors.New("guestnet: IPv4 is disabled")
		}
		local := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom4(n.cfg.GatewayIP.As4())}
		remote := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom4(dst.Addr().As4()), Port: dst.Port()}
		return gonet.DialTCPWithBind(ctx, n.stack, local, remote, ipv4.ProtocolNumber)
	}
	if n.cfg.DisableIPv6 {
		return nil, errors.New("guestnet: IPv6 is disabled")
	}
	src := n.cfg.GatewayIP6
	if dst.Addr().IsLinkLocalUnicast() {
		src = n.cfg.GatewayLinkLocal
	}
	local := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom16(src.As16())}
	remote := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom16(dst.Addr().As16()), Port: dst.Port()}
	return gonet.DialTCPWithBind(ctx, n.stack, local, remote, ipv6.ProtocolNumber)
}

// pumpFromGuest reads frames from the link, answers DHCP and NDP directly, and
// injects everything else into gVisor.
func (n *Net) pumpFromGuest() {
	buf := make([]byte, 65536+header.EthernetMinimumSize)
	for {
		m, err := n.cfg.Link.ReadFrame(buf)
		if err != nil {
			if n.ctx.Err() == nil {
				n.cfg.Logf("guestnet: link read: %v", err)
				n.cancel()
			}
			return
		}
		frame := buf[:m]
		if len(frame) < header.EthernetMinimumSize {
			continue
		}
		eth := header.Ethernet(frame)
		switch eth.Type() {
		case header.IPv4ProtocolNumber:
			if n.cfg.DisableIPv4 || n.handleDHCP(frame) {
				continue
			}
		case header.ARPProtocolNumber:
			if n.cfg.DisableIPv4 || !n.arpForUs(frame[header.EthernetMinimumSize:]) {
				continue
			}
		case header.IPv6ProtocolNumber:
			if n.cfg.DisableIPv6 || n.handleNDP(frame) || n.handleDHCP6(frame) {
				continue
			}
		default:
			continue
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithData(frame),
		})
		// The ethernet wrapper parses the real EtherType from the frame; the
		// protocol argument is ignored.
		n.linkEP.InjectInbound(eth.Type(), pkt)
		pkt.DecRef()
	}
}

// arpForUs reports whether an ARP packet from the guest should reach gVisor:
// replies (to our requests for the guest's address), and requests for one of
// our own addresses. Our NIC is promiscuous, so gVisor would otherwise answer
// requests for every address, including the guest's own; the guest's DHCP
// client then sees its duplicate address probe answered and declines the
// lease.
func (n *Net) arpForUs(b []byte) bool {
	arp := header.ARP(b)
	if !arp.IsValid() {
		return false
	}
	if arp.Op() != header.ARPRequest {
		return true
	}
	target := netip.AddrFrom4([4]byte(arp.ProtocolAddressTarget()))
	return target == n.cfg.GatewayIP || target == IMDSAddr || target == DNSAddr
}

// pumpToGuest writes frames produced by gVisor to the link.
func (n *Net) pumpToGuest() {
	for {
		pkt := n.linkEP.ReadContext(n.ctx)
		if pkt == nil {
			return
		}
		v := pkt.ToView()
		var err error
		switch link := n.cfg.Link.(type) {
		case gsoLink:
			err = link.writeGSOFrame(v.AsSlice(), pkt.GSOOptions)
		default:
			err = link.WriteFrame(v.AsSlice())
		}
		v.Release()
		pkt.DecRef()
		if err != nil && n.ctx.Err() == nil {
			n.cfg.Logf("guestnet: link write: %v", err)
		}
	}
}

// writeFrame sends a frame we built ourselves (DHCP replies) to the guest.
func (n *Net) writeFrame(frame []byte) {
	if err := n.cfg.Link.WriteFrame(frame); err != nil && n.ctx.Err() == nil {
		n.cfg.Logf("guestnet: link write: %v", err)
	}
}

// egressAllowed reports whether policy lets the guest reach dst.
func (n *Net) egressAllowed(dst netip.Addr) bool {
	if dst.IsMulticast() || dst.IsUnspecified() || dst.Is4In6() || dst == netipBroadcast {
		return false
	}
	if !n.cfg.DisableIPv4 && n.cfg.Subnet.Contains(dst) {
		// Only the gateway (via services) and the guest itself exist here.
		return false
	}
	if !n.cfg.DisableIPv6 && n.cfg.Subnet6.Contains(dst) {
		// Only the gateway (via services) and the guest itself exist here.
		return false
	}
	for _, p := range n.cfg.Deny {
		if p.Contains(dst) {
			return false
		}
	}
	return true
}

func addrFromTCPIP(a tcpip.Address) netip.Addr {
	switch a.Len() {
	case 4:
		return netip.AddrFrom4(a.As4())
	case 16:
		return netip.AddrFrom16(a.As16())
	}
	return netip.Addr{}
}
