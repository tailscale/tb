// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package awscache

import (
	"errors"
	"io"

	"github.com/pierrec/lz4/v4"
)

// holdBack is a reader of the size bytes of r. It returns the last byte only
// after it reads the end of r and check returns nil. If check returns an
// error, holdBack returns that error and not the last byte.
//
// The GET response has a Content-Length. Thus, if the check fails, the
// client gets a short body and discards it.
type holdBack struct {
	r     io.Reader
	size  int64 // bytes of r not yet returned
	check func() error

	err error // if not nil, the error of each later Read
}

func (h *holdBack) Read(p []byte) (int, error) {
	if h.err != nil {
		return 0, h.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if h.size > 1 {
		n, err := h.r.Read(p[:min(int64(len(p)), h.size-1)])
		h.size -= int64(n)
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		h.err = err
		return n, err
	}
	// Read the last byte (if any) and the end of r, then check.
	n, err := io.ReadFull(h.r, p[:h.size])
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		_, err = io.Copy(io.Discard, h.r)
	}
	if err == nil {
		err = h.check()
	}
	if err != nil {
		h.err = err
		return 0, err
	}
	h.err = io.EOF
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

// lz4Decompressor is an [io.WriteCloser]. The bytes written to it must be an
// lz4 frame. A goroutine decompresses the frame and writes the decompressed
// bytes to the writer given to [newLZ4Decompressor] as they arrive. Close
// returns an error if the lz4 frame is bad.
type lz4Decompressor struct {
	pw   *io.PipeWriter
	done chan struct{} // closed when the goroutine ends
	err  error         // the error of the goroutine; set before done is closed
}

func newLZ4Decompressor(w io.Writer) *lz4Decompressor {
	pr, pw := io.Pipe()
	z := &lz4Decompressor{
		pw:   pw,
		done: make(chan struct{}),
	}
	go func() {
		// The lz4 reader reads to the end of pr, so data after the frame
		// is an error.
		_, z.err = io.Copy(w, lz4.NewReader(pr))
		pr.CloseWithError(z.err)
		close(z.done)
	}()
	return z
}

func (z *lz4Decompressor) Write(p []byte) (int, error) {
	return z.pw.Write(p)
}

// Close waits until the goroutine has decompressed all of the frame, and
// returns its error.
func (z *lz4Decompressor) Close() error {
	z.pw.Close()
	<-z.done
	return z.err
}

// abort stops the goroutine, and doesn't wait for it.
func (z *lz4Decompressor) abort() {
	z.pw.CloseWithError(errClosed)
}

var errClosed = errors.New("awscache: object closed")

// srcReader is a reader of a blob from storage. It wraps the read errors of
// rc, other than io.EOF, in srcError. Thus a failure of the storage (for
// example a dropped connection) isn't taken as damage to the blob.
type srcReader struct {
	rc io.ReadCloser
}

func (s srcReader) Read(p []byte) (int, error) {
	n, err := s.rc.Read(p)
	if err != nil && err != io.EOF {
		err = srcError{
			err: err,
		}
	}
	return n, err
}

func (s srcReader) Close() error {
	return s.rc.Close()
}

// srcError is an error of the storage of a blob.
type srcError struct {
	err error
}

func (e srcError) Error() string { return e.err.Error() }
func (e srcError) Unwrap() error { return e.err }

// readerFunc is an [io.Reader] that calls itself.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
