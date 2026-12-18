// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build unix

// Package mantsanatest provides a fake mantsana.Backend for testing code
// built on package mantsana. Its machines are guestnettest guests attached
// to the VM end of the network socketpair, with the fixed guest address (as
// if holding a lease) and a fake sshd on port 22.
package mantsanatest

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"testing"

	"github.com/tailscale/tb/guestnet"
	"github.com/tailscale/tb/guestnet/guestnettest"
	"github.com/tailscale/tb/mantsana"
)

// SSHBanner is what the fake sshd sends on each connection.
const SSHBanner = "SSH-2.0-fake\r\n"

// Backend is a fake mantsana.Backend.
type Backend struct {
	T testing.TB

	mu    sync.Mutex
	specs []mantsana.BootSpec
}

var _ mantsana.Backend = (*Backend)(nil)

// Specs returns the specs of every Boot call so far.
func (b *Backend) Specs() []mantsana.BootSpec {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]mantsana.BootSpec(nil), b.specs...)
}

// Boot implements mantsana.Backend.
func (b *Backend) Boot(ctx context.Context, spec *mantsana.BootSpec) (mantsana.Machine, error) {
	b.mu.Lock()
	b.specs = append(b.specs, *spec)
	b.mu.Unlock()
	if _, err := os.Stat(spec.NVRAMPath); err != nil {
		return nil, err
	}
	// The caller closes spec.Net after Boot, as the framework dups it.
	fd, err := dupFile(spec.Net)
	if err != nil {
		return nil, err
	}
	link := guestnet.NewFileLink(fd)
	g := guestnettest.New(b.T, link, guestnettest.Config{
		IP:      guestnet.DefaultGuestIP,
		Subnet:  guestnet.DefaultSubnet,
		Gateway: guestnet.DefaultGatewayIP,
		MAC:     spec.MAC,
	})
	ln, err := g.ListenTCP(22)
	if err != nil {
		link.Close()
		return nil, err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			fmt.Fprint(c, SSHBanner)
			c.Close()
		}
	}()
	if spec.Console != nil {
		fmt.Fprintf(spec.Console, "fake console for %s\n", spec.Name)
	}
	return &machine{link: link, ln: ln, done: make(chan struct{})}, nil
}

// machine is a fake running VM.
type machine struct {
	link *guestnet.FileLink
	ln   net.Listener
	once sync.Once
	done chan struct{}
}

func (m *machine) Done() <-chan struct{} { return m.done }

func (m *machine) Err() error { return nil }

func (m *machine) Stop() error {
	m.once.Do(func() {
		m.ln.Close()
		m.link.Close()
		close(m.done)
	})
	return nil
}

// dupFile dups f as a non-blocking file, as the framework dups the network
// socket it is given. Non-blocking is shared with f, which is fine since
// the caller closes f after Boot.
func dupFile(f *os.File) (*os.File, error) {
	sc, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	var nf *os.File
	var derr error
	sc.Control(func(fd uintptr) {
		nfd, err := syscall.Dup(int(fd))
		if err != nil {
			derr = err
			return
		}
		if err := syscall.SetNonblock(nfd, true); err != nil {
			syscall.Close(nfd)
			derr = err
			return
		}
		nf = os.NewFile(uintptr(nfd), "dup")
	})
	return nf, derr
}
