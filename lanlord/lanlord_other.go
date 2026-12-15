// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !unix

package lanlord

import (
	"context"
	"errors"
	"fmt"
	"net"
)

var errUnsupported = fmt.Errorf("lanlord: %w", errors.ErrUnsupported)

func listen(path string) (*net.UnixListener, error) {
	return nil, errUnsupported
}

func (s *Server) serve(ln *net.UnixListener) error {
	return errUnsupported
}

func (c *Client) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return nil, errUnsupported
}
