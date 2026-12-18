// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin && arm64

// Package vzvm is the Virtualization.framework backend for package mantsana:
// it turns a mantsana.BootSpec into a running macOS VM using
// github.com/Code-Hex/vz/v3.
package vzvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/Code-Hex/vz/v3"
	"github.com/tailscale/tb/mantsana"
)

// Backend is a mantsana.Backend using Virtualization.framework.
type Backend struct {
	// NBDTimeout is how long the framework's NBD client waits for a reply
	// before reconnecting. Default 5s.
	NBDTimeout time.Duration
}

var _ mantsana.Backend = (*Backend)(nil)

// defaultDisplay is the display used when the Tart VM doesn't specify one.
var defaultDisplay = struct{ width, height int }{1280, 800}

// config is a built VM configuration and the host files it references.
type config struct {
	vc      *vz.VirtualMachineConfiguration
	consR   *os.File // our end of the serial console output pipe
	consW   *os.File // the framework's end
	devNull *os.File // the serial console's input
}

func (c *config) close() {
	for _, f := range []*os.File{c.consR, c.consW, c.devNull} {
		if f != nil {
			f.Close()
		}
	}
}

func (b *Backend) buildConfig(spec *mantsana.BootSpec) (_ *config, retErr error) {
	tc := spec.Tart
	if tc.OS != "darwin" {
		return nil, fmt.Errorf("vzvm: unsupported guest OS %q", tc.OS)
	}
	c := new(config)
	defer func() {
		if retErr != nil {
			c.close()
		}
	}()

	bl, err := vz.NewMacOSBootLoader()
	if err != nil {
		return nil, fmt.Errorf("boot loader: %w", err)
	}
	hw, err := vz.NewMacHardwareModelWithData(tc.HardwareModel)
	if err != nil {
		return nil, fmt.Errorf("hardware model: %w", err)
	}
	if !hw.Supported() {
		return nil, errors.New("VM's hardware model is not supported on this host")
	}
	id, err := vz.NewMacMachineIdentifierWithData(tc.ECID)
	if err != nil {
		return nil, fmt.Errorf("machine identifier: %w", err)
	}
	aux, err := vz.NewMacAuxiliaryStorage(spec.NVRAMPath)
	if err != nil {
		return nil, fmt.Errorf("auxiliary storage %s: %w", spec.NVRAMPath, err)
	}
	platform, err := vz.NewMacPlatformConfiguration(
		vz.WithMacHardwareModel(hw),
		vz.WithMacMachineIdentifier(id),
		vz.WithMacAuxiliaryStorage(aux),
	)
	if err != nil {
		return nil, fmt.Errorf("platform: %w", err)
	}

	vc, err := vz.NewVirtualMachineConfiguration(bl, uint(spec.CPUs), spec.MemoryBytes)
	if err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	vc.SetPlatformVirtualMachineConfiguration(platform)

	// Disk.
	timeout := b.NBDTimeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	att, err := vz.NewNetworkBlockDeviceStorageDeviceAttachment(spec.NBDURL, timeout, false, vz.DiskSynchronizationModeNone)
	if err != nil {
		return nil, fmt.Errorf("disk attachment: %w", err)
	}
	blk, err := vz.NewVirtioBlockDeviceConfiguration(att)
	if err != nil {
		return nil, fmt.Errorf("block device: %w", err)
	}
	vc.SetStorageDevicesVirtualMachineConfiguration([]vz.StorageDeviceConfiguration{blk})

	// Network.
	natt, err := vz.NewFileHandleNetworkDeviceAttachment(spec.Net)
	if err != nil {
		return nil, fmt.Errorf("network attachment: %w", err)
	}
	nic, err := vz.NewVirtioNetworkDeviceConfiguration(natt)
	if err != nil {
		return nil, fmt.Errorf("network device: %w", err)
	}
	mac, err := vz.NewMACAddress(spec.MAC)
	if err != nil {
		return nil, fmt.Errorf("MAC: %w", err)
	}
	nic.SetMACAddress(mac)
	vc.SetNetworkDevicesVirtualMachineConfiguration([]*vz.VirtioNetworkDeviceConfiguration{nic})

	// Display, though there is no window.
	gfx, err := vz.NewMacGraphicsDeviceConfiguration()
	if err != nil {
		return nil, fmt.Errorf("graphics: %w", err)
	}
	w, h := tc.Display.Width, tc.Display.Height
	if w == 0 || h == 0 {
		w, h = defaultDisplay.width, defaultDisplay.height
	}
	disp, err := vz.NewMacGraphicsDisplayConfiguration(int64(w), int64(h), 72)
	if err != nil {
		return nil, fmt.Errorf("display: %w", err)
	}
	gfx.SetDisplays(disp)
	vc.SetGraphicsDevicesVirtualMachineConfiguration([]vz.GraphicsDeviceConfiguration{gfx})

	// Mac keyboard and trackpad, which macOS 13+ guests use.
	kbd, err := vz.NewMacKeyboardConfiguration()
	if err != nil {
		return nil, fmt.Errorf("keyboard: %w", err)
	}
	vc.SetKeyboardsVirtualMachineConfiguration([]vz.KeyboardConfiguration{kbd})
	pad, err := vz.NewMacTrackpadConfiguration()
	if err != nil {
		return nil, fmt.Errorf("trackpad: %w", err)
	}
	vc.SetPointingDevicesVirtualMachineConfiguration([]vz.PointingDeviceConfiguration{pad})

	// Serial console.
	if c.devNull, err = os.Open(os.DevNull); err != nil {
		return nil, err
	}
	if c.consR, c.consW, err = os.Pipe(); err != nil {
		return nil, err
	}
	satt, err := vz.NewFileHandleSerialPortAttachment(c.devNull, c.consW)
	if err != nil {
		return nil, fmt.Errorf("serial attachment: %w", err)
	}
	serial, err := vz.NewVirtioConsoleDeviceSerialPortConfiguration(satt)
	if err != nil {
		return nil, fmt.Errorf("serial port: %w", err)
	}
	vc.SetSerialPortsVirtualMachineConfiguration([]*vz.VirtioConsoleDeviceSerialPortConfiguration{serial})

	c.vc = vc
	return c, nil
}

// Boot implements mantsana.Backend.
func (b *Backend) Boot(ctx context.Context, spec *mantsana.BootSpec) (_ mantsana.Machine, retErr error) {
	c, err := b.buildConfig(spec)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			c.close()
		}
	}()
	if ok, err := c.vc.Validate(); !ok || err != nil {
		if err == nil {
			err = errors.New("invalid")
		}
		return nil, fmt.Errorf("invalid VM configuration: %w", err)
	}
	vm, err := vz.NewVirtualMachine(c.vc)
	if err != nil {
		return nil, fmt.Errorf("NewVirtualMachine: %w", err)
	}
	m := &machine{vm: vm, cfg: c, done: make(chan struct{})}
	if spec.Console != nil {
		go io.Copy(spec.Console, c.consR)
	}
	if err := vm.Start(); err != nil {
		var nse *vz.NSError
		if errors.As(err, &nse) && nse.Code == int(vz.ErrorVirtualMachineLimitExceeded) {
			return nil, fmt.Errorf("%w: %v", mantsana.ErrVMLimit, err)
		}
		return nil, fmt.Errorf("start: %w", err)
	}
	go m.watch()
	return m, nil
}

// machine is a running VM. It implements mantsana.Machine.
type machine struct {
	vm  *vz.VirtualMachine // kept reachable; vz finalizers release the ObjC object
	cfg *config

	mu   sync.Mutex
	err  error
	done chan struct{}
}

// watch drains the VM's state notifications (a single-consumer channel)
// until the VM stops.
func (m *machine) watch() {
	for st := range m.vm.StateChangedNotify() {
		switch st {
		case vz.VirtualMachineStateStopped:
			m.finish(nil)
			return
		case vz.VirtualMachineStateError:
			m.finish(errors.New("virtual machine entered the error state"))
			return
		}
	}
	m.finish(errors.New("state notifications ended"))
}

func (m *machine) finish(err error) {
	m.mu.Lock()
	m.err = err
	m.mu.Unlock()
	m.cfg.close()
	close(m.done)
}

func (m *machine) Done() <-chan struct{} { return m.done }

func (m *machine) Err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.err
}

func (m *machine) Stop() error {
	if !m.vm.CanStop() {
		return nil
	}
	return m.vm.Stop()
}
