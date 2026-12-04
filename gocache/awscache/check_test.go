// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package awscache

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

func TestHoldBack(t *testing.T) {
	data := []byte("hello, world")
	errBad := errors.New("bad")
	for _, size := range []int{0, 1, len(data)} {
		for _, oneByte := range []bool{false, true} {
			for _, checkErr := range []error{nil, errBad} {
				var r io.Reader = bytes.NewReader(data[:size])
				if oneByte {
					r = iotest.OneByteReader(r)
				}
				hb := &holdBack{r: r, size: int64(size), check: func() error { return checkErr }}
				got, err := io.ReadAll(hb)
				want := data[:size]
				if checkErr != nil {
					want = want[:max(size-1, 0)]
				}
				if !bytes.Equal(got, want) || err != checkErr {
					t.Errorf("size %d, one byte %v, check %v: got %q, %v; want %q, %v", size, oneByte, checkErr, got, err, want, checkErr)
				}
			}
		}
	}

	// A short r is an error, and holdBack doesn't check it.
	hb := &holdBack{r: bytes.NewReader(data), size: int64(len(data)) + 1, check: func() error {
		t.Error("check called for a short r")
		return nil
	}}
	if got, err := io.ReadAll(hb); err != io.ErrUnexpectedEOF || !bytes.Equal(got, data) {
		t.Errorf("short r: got %q, %v; want %q, %v", got, err, data, io.ErrUnexpectedEOF)
	}
}
