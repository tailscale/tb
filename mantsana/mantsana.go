// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build unix

// Package mantsana is a VM backend for ephemeral CI guests. Each VM boots
// from a Tart VM directory and comes with the host side of its private
// network (guestnet) and its disk, which guestbd serves over NBD with the
// guest's writes discarded.
//
// The Tart VM directory is only read: its disk.img is the read-only base of
// the NBD disk, and its nvram.img is copied. So a VM can boot from the
// images Tart already pulls, without cloning them, while Tart keeps
// managing them and the rest of the Mac's VMs still run under Tart.
//
// Booting the machine itself is delegated to a [Backend], so this package
// is portable and tested with a fake; the real backend is package vzvm on
// macOS. VMs always cold boot.
package mantsana

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/tailscale/tb/guestbd"
	"github.com/tailscale/tb/guestnet"
	"github.com/tailscale/tb/tartoci"
	"tailscale.com/types/logger"
)

// Config configures a VM.
type Config struct {
	// Name names the VM in logs and to the backend.
	Name string

	// TartDir is a Tart VM directory, holding tartoci.ConfigFile,
	// tartoci.DiskFile (a raw disk) and tartoci.NVRAMFile. It is not
	// modified.
	TartDir string

	// CPUs and MemoryBytes default to the Tart VM's.
	CPUs        int
	MemoryBytes uint64

	// Dir is a private directory for the VM's NBD socket and its copy of
	// the NVRAM. Keep it short: it holds a unix socket, and sun_path is
	// limited to 104 bytes on macOS. It is created if needed and removed
	// when the VM is done.
	Dir string

	Backend Backend

	// Net configures the guest's network: its services, egress policy and
	// DNS. Its Link and GuestMAC are set by Start, and its Logf defaults to
	// the Logf below.
	Net guestnet.Config

	// Console, if non-nil, receives the guest's serial console output, in
	// addition to the tail that VM.Console keeps.
	Console io.Writer

	Logf logger.Logf
}

// VM is a running guest.
type VM struct {
	cfg  Config
	cons *ringBuffer

	// Set during Start, then read-only.
	net     *guestnet.Net
	nbd     *guestbd.Server
	nbdLn   net.Listener
	machine Machine

	mu       sync.Mutex
	stopping bool
	err      error

	done     chan struct{} // closed when torn down
	downOnce sync.Once
}

// Start creates and cold boots a VM. It returns once the machine is
// running.
func Start(ctx context.Context, cfg Config) (_ *VM, retErr error) {
	if cfg.Logf == nil {
		cfg.Logf = logger.Discard
	}
	tc, err := readTartConfig(cfg.TartDir)
	if err != nil {
		return nil, err
	}
	if cfg.CPUs == 0 {
		cfg.CPUs = tc.CPUCount
	}
	if cfg.MemoryBytes == 0 {
		cfg.MemoryBytes = tc.MemorySize
	}
	mac := guestnet.DefaultGuestMAC
	if tc.MACAddress != "" {
		if mac, err = net.ParseMAC(tc.MACAddress); err != nil {
			return nil, fmt.Errorf("%s: MAC address: %w", cfg.TartDir, err)
		}
	}

	v := &VM{
		cfg:  cfg,
		cons: &ringBuffer{max: 64 << 10},
		done: make(chan struct{}),
	}
	defer func() {
		if retErr != nil {
			v.teardown(retErr)
		}
	}()
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	nvram := filepath.Join(cfg.Dir, tartoci.NVRAMFile)
	if err := copyFile(filepath.Join(cfg.TartDir, tartoci.NVRAMFile), nvram); err != nil {
		return nil, err
	}

	vmSide, link, err := guestnet.NewSocketPairLink()
	if err != nil {
		return nil, err
	}
	defer vmSide.Close() // the framework dups it
	ncfg := cfg.Net
	ncfg.Link = link
	ncfg.GuestMAC = mac
	if ncfg.Logf == nil {
		ncfg.Logf = cfg.Logf
	}
	if v.net, err = guestnet.New(ncfg); err != nil {
		link.Close()
		return nil, err
	}

	// The framework's NBD client reconnects when a request times out, so
	// all connections share one snapshot of the disk; otherwise the guest
	// would lose its writes on a reconnect.
	sock := filepath.Join(cfg.Dir, "nbd.sock")
	if v.nbdLn, err = net.Listen("unix", sock); err != nil {
		return nil, err
	}
	v.nbd = guestbd.NewServer(guestbd.FileSource(filepath.Join(cfg.TartDir, tartoci.DiskFile)), guestbd.WithSharedSnapshot())
	go v.nbd.Serve(v.nbdLn)

	t0 := time.Now()
	v.machine, err = cfg.Backend.Boot(ctx, &BootSpec{
		Name:        cfg.Name,
		Tart:        tc,
		CPUs:        cfg.CPUs,
		MemoryBytes: cfg.MemoryBytes,
		MAC:         mac,
		NBDURL:      "nbd+unix:///?socket=" + sock,
		NVRAMPath:   nvram,
		Net:         vmSide,
		Console:     v.consoleWriter(),
	})
	if err != nil {
		return nil, err
	}
	v.logf("booted in %v", time.Since(t0).Round(time.Millisecond))
	go v.watch()
	return v, nil
}

// readTartConfig reads the configuration of the Tart VM in dir and checks
// that it can be booted here.
func readTartConfig(dir string) (*tartoci.Config, error) {
	b, err := os.ReadFile(filepath.Join(dir, tartoci.ConfigFile))
	if err != nil {
		return nil, err
	}
	tc, err := tartoci.ParseConfig(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	if tc.DiskFormat != "" && tc.DiskFormat != "raw" {
		return nil, fmt.Errorf("%s: unsupported disk format %q", dir, tc.DiskFormat)
	}
	return tc, nil
}

func (v *VM) logf(format string, args ...any) {
	v.cfg.Logf("guest %s: "+format, append([]any{v.cfg.Name}, args...)...)
}

// watch waits for the machine to exit and tears down.
func (v *VM) watch() {
	<-v.machine.Done()
	v.teardown(v.machine.Err())
}

// teardown releases everything. It is idempotent.
func (v *VM) teardown(err error) {
	v.downOnce.Do(func() {
		if v.net != nil {
			v.net.Close()
		}
		if v.nbdLn != nil {
			v.nbdLn.Close()
			v.nbd.Close()
		}
		os.RemoveAll(v.cfg.Dir)
		v.mu.Lock()
		if !v.stopping {
			v.err = err
		}
		v.mu.Unlock()
		close(v.done)
	})
}

// Stop stops the VM and waits until it is torn down or ctx is done.
//
// It doesn't ask the guest to shut down first: the guest's disk writes are
// discarded anyway, and macOS guests ignore the framework's stop request.
func (v *VM) Stop(ctx context.Context) {
	v.mu.Lock()
	v.stopping = true
	v.mu.Unlock()
	if err := v.machine.Stop(); err != nil {
		v.logf("Stop: %v", err)
	}
	select {
	case <-v.done:
	case <-ctx.Done():
		v.logf("not stopped: %v", ctx.Err())
	}
}

// Done returns a channel closed once the VM has stopped and its resources
// are released.
func (v *VM) Done() <-chan struct{} { return v.done }

// Err returns why the VM stopped: nil after a clean guest shutdown or a
// Stop. It is valid after Done is closed.
func (v *VM) Err() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.err
}

// Net returns the guest's network.
func (v *VM) Net() *guestnet.Net { return v.net }

// Console returns the most recent serial console output.
func (v *VM) Console() []byte { return v.cons.Bytes() }

// consoleWriter returns where the backend writes serial console output.
func (v *VM) consoleWriter() io.Writer {
	if v.cfg.Console == nil {
		return v.cons
	}
	return io.MultiWriter(v.cons, v.cfg.Console)
}

// WaitReady waits until a TCP connection to port on the guest succeeds.
func (v *VM) WaitReady(ctx context.Context, port uint16) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		c, err := v.net.DialGuest(dctx, port)
		cancel()
		if err == nil {
			c.Close()
			return nil
		}
		select {
		case <-v.done:
			return fmt.Errorf("guest exited before it was ready: %v", v.Err())
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// copyFile copies src to dst, replacing dst.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ringBuffer keeps the last max bytes written to it.
type ringBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.b = append(r.b, p...)
	if over := len(r.b) - r.max; over > 0 {
		r.b = append(r.b[:0], r.b[over:]...)
	}
	return len(p), nil
}

func (r *ringBuffer) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.b...)
}
