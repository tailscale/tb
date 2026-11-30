// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package guestnet

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tailscale/tb/guestnet/guestnettest"
)

// nicDownLink is a FrameLink that drops frames in both directions until up
// is set, like a guest whose NIC isn't up yet.
type nicDownLink struct {
	FrameLink
	up atomic.Bool
}

func (l *nicDownLink) ReadFrame(buf []byte) (int, error) {
	for {
		n, err := l.FrameLink.ReadFrame(buf)
		if err != nil || l.up.Load() {
			return n, err
		}
	}
}

func (l *nicDownLink) WriteFrame(frame []byte) error {
	if !l.up.Load() {
		return nil
	}
	return l.FrameLink.WriteFrame(frame)
}

// TestDialGuestWhileBooting verifies that DialGuest connects promptly once a
// booting guest's NIC comes up, even though our earlier dials went
// unanswered. Without a static neighbor entry for the guest, the ARP request
// for the first dial is lost and the next isn't sent for a second.
func TestDialGuestWhileBooting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host, peer := NewMemLinkPair()
		defer host.Close()
		n, err := New(Config{Link: host, Logf: t.Logf})
		if err != nil {
			t.Fatal(err)
		}
		defer n.Close()

		link := &nicDownLink{FrameLink: peer}
		g := guestnettest.New(t, link, guestnettest.Config{
			IP:      DefaultGuestIP,
			Subnet:  DefaultSubnet,
			Gateway: DefaultGatewayIP,
			MAC:     DefaultGuestMAC,
		})
		ln, err := g.ListenTCP(22)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		const upAfter = 100 * time.Millisecond
		start := time.Now()
		go func() {
			time.Sleep(upAfter)
			link.up.Store(true)
		}()

		// Poll the way ciguestlet waits for sshd: short dials, retried.
		for {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			c, err := n.DialGuest(ctx, 22)
			cancel()
			if err == nil {
				c.Close()
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if d := time.Since(start); d > upAfter+200*time.Millisecond {
			t.Errorf("connected %v after starting to dial; want soon after the guest NIC is up at %v", d, upAfter)
		}
	})
}
