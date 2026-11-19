// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package guestnet

import (
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// gsoLink is a [FrameLink] that can also send a TCP segment larger than the
// MTU, with the offload metadata that the VMM needs to segment it and to
// complete its checksum.
//
// If the link implements gsoLink, gVisor uses host GSO: every TCP segment, of
// any size, has only the pseudo-header sum in its checksum field. A link that
// drops the metadata will send bad checksums to the guest, so a link must
// implement gsoLink only if it can carry the metadata (a TAP with a
// virtio_net_hdr).
type gsoLink interface {
	FrameLink
	// writeGSOFrame writes one frame. If gso.Type is GSONone, it is the
	// same as WriteFrame.
	writeGSOFrame(frame []byte, gso stack.GSO) error
}

// gsoMaxSize is the largest TCP segment that gVisor sends to a gsoLink. gVisor
// limits the payload to this minus the maximum TCP and IP header size, so the
// IP packet stays below 64 KiB.
const gsoMaxSize = 1<<16 - 1

// gsoEndpoint is a channel.Endpoint with a larger GSO limit than the 32 KiB
// that channel.Endpoint returns. tailscale's netstack does the same.
type gsoEndpoint struct {
	*channel.Endpoint
}

// GSOMaxSize implements stack.GSOEndpoint.
func (gsoEndpoint) GSOMaxSize() uint32 { return gsoMaxSize }
