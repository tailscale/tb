// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build unix

package mantsana_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tailscale/tb/mantsana"
	"github.com/tailscale/tb/mantsana/mantsanatest"
	"github.com/tailscale/tb/tartoci"
)

const testMAC = "02:00:00:12:34:56"

// newTartDir returns a fake Tart VM directory with the given config, a
// 1 MiB disk and a small NVRAM file.
func newTartDir(t *testing.T, tc tartoci.Config) string {
	t.Helper()
	dir := t.TempDir()
	b, err := json.Marshal(tc)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		tartoci.ConfigFile: b,
		tartoci.DiskFile:   make([]byte, 1<<20),
		tartoci.NVRAMFile:  []byte("nvram"),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func testTartConfig() tartoci.Config {
	return tartoci.Config{
		Version:    1,
		OS:         "darwin",
		Arch:       "arm64",
		CPUCount:   4,
		MemorySize: 8 << 30,
		MACAddress: testMAC,
	}
}

func testConfig(t *testing.T, b mantsana.Backend, tartDir string) mantsana.Config {
	// A short directory, since it holds a unix socket.
	dir, err := os.MkdirTemp("", "mg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return mantsana.Config{
		Name:    "test-1",
		TartDir: tartDir,
		Dir:     filepath.Join(dir, "s1"),
		Backend: b,
		Logf:    t.Logf,
	}
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestColdBoot(t *testing.T) {
	b := &mantsanatest.Backend{T: t}
	tartDir := newTartDir(t, testTartConfig())
	cfg := testConfig(t, b, tartDir)
	cfg.CPUs = 2 // overrides the Tart config's 4
	ctx := testContext(t)
	v, err := mantsana.Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.WaitReady(ctx, 22); err != nil {
		t.Fatal(err)
	}
	c, err := v.Net().DialGuest(ctx, 22)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(c).ReadString('\n')
	c.Close()
	if line != mantsanatest.SSHBanner {
		t.Errorf("banner = %q", line)
	}

	specs := b.Specs()
	if len(specs) != 1 {
		t.Fatalf("got %d Boot calls; want 1", len(specs))
	}
	spec := specs[0]
	if spec.CPUs != 2 || spec.MemoryBytes != 8<<30 || spec.MAC.String() != testMAC {
		t.Errorf("CPUs, MemoryBytes, MAC = %v, %v, %v; want 2, 8 GiB, %v", spec.CPUs, spec.MemoryBytes, spec.MAC, testMAC)
	}

	// The disk is served over NBD on a unix socket in the VM dir.
	sock, ok := strings.CutPrefix(spec.NBDURL, "nbd+unix:///?socket=")
	if !ok || filepath.Dir(sock) != cfg.Dir {
		t.Fatalf("NBDURL = %q", spec.NBDURL)
	}
	nc, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	magic := make([]byte, 8)
	nc.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(nc, magic); err != nil || string(magic) != "NBDMAGIC" {
		t.Errorf("NBD handshake = %q, %v", magic, err)
	}
	nc.Close()

	// The NVRAM is a private copy in the VM dir.
	if filepath.Dir(spec.NVRAMPath) != cfg.Dir {
		t.Errorf("NVRAMPath = %q; want it in %q", spec.NVRAMPath, cfg.Dir)
	}
	if got, err := os.ReadFile(spec.NVRAMPath); err != nil || string(got) != "nvram" {
		t.Errorf("NVRAM copy = %q, %v", got, err)
	}
	if !strings.Contains(string(v.Console()), "fake console") {
		t.Errorf("console = %q", v.Console())
	}

	v.Stop(ctx)
	select {
	case <-v.Done():
	default:
		t.Fatal("not done after Stop")
	}
	if err := v.Err(); err != nil {
		t.Errorf("Err = %v", err)
	}
	if _, err := os.Stat(cfg.Dir); !os.IsNotExist(err) {
		t.Errorf("VM dir survived: %v", err)
	}

	// The Tart VM directory is untouched.
	disk, err := os.ReadFile(filepath.Join(tartDir, tartoci.DiskFile))
	if err != nil || !bytes.Equal(disk, make([]byte, 1<<20)) {
		t.Errorf("Tart disk changed (err %v)", err)
	}
}

func TestUnsupportedDiskFormat(t *testing.T) {
	tc := testTartConfig()
	tc.DiskFormat = "asif"
	b := &mantsanatest.Backend{T: t}
	_, err := mantsana.Start(testContext(t), testConfig(t, b, newTartDir(t, tc)))
	if err == nil || !strings.Contains(err.Error(), `unsupported disk format "asif"`) {
		t.Fatalf("Start = %v; want unsupported disk format error", err)
	}
	if len(b.Specs()) != 0 {
		t.Error("Boot was called")
	}
}
