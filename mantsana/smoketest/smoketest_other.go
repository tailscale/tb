// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !(darwin && arm64)

// The smoketest command boots a Tart VM directory as a smoke test of the
// mantsana VM backend. It only runs on Apple Silicon Macs.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "smoketest only runs on Apple Silicon Macs")
	os.Exit(1)
}
