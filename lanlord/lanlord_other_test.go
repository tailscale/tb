// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !unix

package lanlord

import (
	"context"
	"errors"
	"testing"
)

func TestUnsupported(t *testing.T) {
	if _, err := Listen(DefaultSocket); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Listen = %v, want errors.ErrUnsupported", err)
	}
	if err := (&Server{}).Serve(nil); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Serve = %v, want errors.ErrUnsupported", err)
	}
	if _, err := (&Client{}).DialContext(context.Background(), "tcp4", "127.0.0.1:80"); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("DialContext = %v, want errors.ErrUnsupported", err)
	}
}
