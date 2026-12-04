// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// The oci-img-dl command downloads a VM image published to an OCI registry
// in Tart's format (for example ghcr.io/cirruslabs/macos-tahoe-xcode:26.5)
// into a directory. See package tartoci.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/tailscale/tb/tartoci"
)

var parallel = flag.Int("j", 8, "number of chunks to download at once")

func main() {
	log.SetFlags(log.Ltime)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: oci-img-dl [-j N] <[registry/]repo[:tag|@digest]> <dir>\n\n")
		fmt.Fprintf(os.Stderr, "example: oci-img-dl ghcr.io/cirruslabs/macos-tahoe-xcode:26.5 tahoe-xcode-26.5\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 2 {
		flag.Usage()
		os.Exit(2)
	}
	r, err := tartoci.ParseRef(flag.Arg(0))
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := tartoci.Download(ctx, r, flag.Arg(1), tartoci.Options{Parallel: *parallel, Logf: log.Printf}); err != nil {
		log.Fatal(err)
	}
}
