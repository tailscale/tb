// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package lanlord lets a process that may not dial the LAN get LAN TCP
// connections from a root process that may.
//
// On macOS, local network privacy blocks a non-root launchd daemon (one with
// a UserName) from connecting to LAN addresses: connect fails with "no route
// to host", and there is no user session to prompt. Root launchd daemons are
// exempt, and inbound connections are not restricted. So a small root daemon,
// cmd/lanlord, runs a [Server]: it accepts requests on a unix socket, checks
// the caller's uid and the destination against its policy, dials, and passes
// the connected socket back with SCM_RIGHTS. The caller then owns an ordinary
// TCP connection; no bytes go through the root process.
//
// A [Client] is the caller's side. Its [Client.DialContext] has the signature
// of a net.Dialer's, so it can be the LAN dialer of a lansport.Server.
//
// Only IPv4 TCP is supported, since lansport advertises only IPv4 LAN
// addresses. On non-Unix platforms, this package compiles as a no-op stub
// whose operations return [errors.ErrUnsupported].
package lanlord

import (
	"context"
	"net"
	"net/netip"

	"tailscale.com/net/netx"
	"tailscale.com/types/logger"
	"tailscale.com/util/set"
)

// DefaultSocket is the unix socket path that cmd/lanlord listens on and that
// a zero [Client] uses.
const DefaultSocket = "/var/run/lanlord.sock"

// Server dials TCP connections for local processes and hands them the
// connected sockets. Use [Listen] for its listener and [Server.Serve] to run
// it.
type Server struct {
	// AllowUsers are the usernames or decimal uids whose processes may
	// request connections. If empty, any local process may. Root is always
	// allowed.
	//
	// Each request is checked against it when it arrives, so it may name
	// users that don't exist on this host, and one list can serve hosts
	// whose CI user differs (such as "runner" and "ec2-user").
	AllowUsers set.Set[string]

	// Allow decides which destinations may be dialed. It is required.
	Allow func(netip.AddrPort) bool

	// Dial, if non-nil, replaces how destinations are dialed. It must
	// return a *net.TCPConn.
	Dial netx.DialFunc

	// Logf, if non-nil, logs each request: the connection dialed for it, or
	// why it was refused. A nil value means to not log.
	Logf logger.Logf
}

// Listen removes any stale socket at path and listens on it. Any local user
// may connect; [Server.AllowUsers] decides who is served.
func Listen(path string) (*net.UnixListener, error) {
	return listen(path)
}

// Serve accepts and serves requests on ln until ln is closed. Then it waits
// for the requests in progress to finish, and returns the error from ln.
// Serve fails at once if s.Allow is nil.
func (s *Server) Serve(ln *net.UnixListener) error {
	return s.serve(ln)
}

// Client asks a [Server] for connections. The zero value uses
// [DefaultSocket].
type Client struct {
	// Socket is the server's unix socket path. If empty, DefaultSocket is
	// used.
	Socket string
}

// DialContext asks the server to dial addr, an IPv4 address and port, and
// returns the connection it passes back. network must be "tcp" or "tcp4".
func (c *Client) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return c.dialContext(ctx, network, addr)
}
