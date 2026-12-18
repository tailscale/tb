// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build unix

package mantsana

import (
	"context"
	"errors"
	"io"
	"net"
	"os"

	"github.com/tailscale/tb/tartoci"
)

// Backend boots VMs. The real one is package vzvm (macOS only); tests use a
// fake. Everything else about a VM (its network and its NBD disk server) is
// portable and owned by this package, so a backend only has to turn a
// BootSpec into a running machine.
type Backend interface {
	// Boot creates and starts a VM. It returns once the VM is running.
	// Errors wrapping ErrVMLimit mean the host is already running as many
	// VMs as it may.
	Boot(ctx context.Context, spec *BootSpec) (Machine, error)
}

// BootSpec is everything a backend needs to boot one VM.
type BootSpec struct {
	Name string

	// Tart is the VM's configuration, from its Tart VM directory. Its CPU
	// count, memory size and MAC address are overridden by the fields
	// below.
	Tart *tartoci.Config

	CPUs        int
	MemoryBytes uint64
	MAC         net.HardwareAddr

	// NBDURL is an "nbd+unix:///?socket=/path" URL for the VM's disk,
	// served with writes discarded.
	NBDURL string

	// NVRAMPath is the macOS auxiliary storage (NVRAM) file. It is this
	// VM's private copy and may be written.
	NVRAMPath string

	// Net is the VM side of a SOCK_DGRAM socketpair carrying Ethernet
	// frames. The backend must not close it; the caller closes it after
	// Boot returns.
	Net *os.File

	// Console receives the guest's serial console output.
	Console io.Writer
}

// Machine is a running VM.
type Machine interface {
	// Done is closed when the VM has stopped for any reason.
	Done() <-chan struct{}
	// Err returns why the VM stopped, or nil for a clean guest shutdown or
	// a requested Stop. It is only valid after Done is closed.
	Err() error
	// Stop stops the VM immediately, like pulling the power.
	Stop() error
}

// ErrVMLimit is wrapped by Backend.Boot errors when the framework refuses
// to start another VM.
var ErrVMLimit = errors.New("virtualization framework VM limit exceeded")
