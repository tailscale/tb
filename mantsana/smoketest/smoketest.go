// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin && arm64

// The smoketest command boots a Tart VM directory with package mantsana, as a
// smoke test of the mantsana VM backend on an Apple Silicon Mac: it cold
// boots the VM, waits for its sshd, prints the SSH banner and timings, and
// stops the VM. With --hold, it keeps the VM running until interrupted.
//
// Build it on the Mac and ad hoc sign it with the virtualization
// entitlement:
//
//	go build ./mantsana/smoketest && codesign --entitlements mantsana/smoketest/smoketest.entitlements -s - ./smoketest
//
// Then run it on a Tart VM, such as one made by "tart clone":
//
//	./smoketest ~/.tart/vms/<name>
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tailscale/tb/mantsana"
	"github.com/tailscale/tb/mantsana/vzvm"
)

var (
	cpus         = flag.Int("cpus", 0, "CPUs; 0 means the Tart VM's")
	memoryMiB    = flag.Uint64("memory-mib", 0, "memory in MiB; 0 means the Tart VM's")
	readyTimeout = flag.Duration("ready-timeout", 5*time.Minute, "how long to wait for sshd in the guest")
	hold         = flag.Bool("hold", false, "keep the VM running until interrupted")
)

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: smoketest [flags] <tart-vm-dir>\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(flag.Arg(0)); err != nil {
		log.Fatal(err)
	}
}

func run(tartDir string) error {
	// On a signal (including SIGHUP when the ssh session running us goes
	// away), stop waiting so the VM is stopped and cleaned up.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	t0 := time.Now()
	v, err := mantsana.Start(ctx, mantsana.Config{
		Name:        "smoketest",
		TartDir:     tartDir,
		CPUs:        *cpus,
		MemoryBytes: *memoryMiB << 20,
		Dir:         fmt.Sprintf("/tmp/mantsana-smoketest-%d", os.Getpid()),
		Backend:     &vzvm.Backend{},
		Logf:        log.Printf,
	})
	if err != nil {
		return err
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		t := time.Now()
		v.Stop(sctx)
		log.Printf("stopped in %v", time.Since(t).Round(time.Millisecond))
	}()

	rctx, cancel := context.WithTimeout(ctx, *readyTimeout)
	defer cancel()
	if err := v.WaitReady(rctx, 22); err != nil {
		return fmt.Errorf("waiting for sshd: %w (console: %q)", err, v.Console())
	}
	tReady := time.Since(t0)
	c, err := v.Net().DialGuest(rctx, 22)
	if err != nil {
		return err
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	banner, err := bufio.NewReader(c).ReadString('\n')
	c.Close()
	if err != nil {
		return fmt.Errorf("reading ssh banner: %w", err)
	}
	log.Printf("sshd ready after %v; banner %q", tReady.Round(time.Millisecond), banner)

	if *hold {
		log.Printf("holding the VM; interrupt to stop")
		select {
		case <-ctx.Done():
		case <-v.Done():
			return fmt.Errorf("VM exited: %v", v.Err())
		}
	}
	return nil
}
