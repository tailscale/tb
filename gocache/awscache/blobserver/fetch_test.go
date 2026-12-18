// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package blobserver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// fetchFunc returns a FetchFunc of data that counts its calls in n. If gate is
// non-nil, it waits for gate to be closed first.
func fetchFunc(data []byte, n *atomic.Int32, gate chan struct{}) FetchFunc {
	return func(ctx context.Context) (io.ReadCloser, int64, error) {
		n.Add(1)
		if gate != nil {
			<-gate
		}
		return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
	}
}

func readFetch(t *testing.T, s *Server, name string, get FetchFunc) []byte {
	t.Helper()
	f, err := s.Fetch(context.Background(), name, get)
	if err != nil {
		t.Fatalf("Fetch(%q): %v", name, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t, newFakeS3(), 1<<20)
		data := randBytes(1000)
		var n atomic.Int32
		get := fetchFunc(data, &n, nil)
		for range 2 {
			if got := readFetch(t, s, "img/abc/0", get); !bytes.Equal(got, data) {
				t.Fatal("wrong data")
			}
		}
		if n.Load() != 1 {
			t.Errorf("get calls = %d; want 1", n.Load())
		}
		if _, err := os.Stat(filepath.Join(s.dir, "obj", "img", "abc", "0")); err != nil {
			t.Error(err)
		}
		for _, result := range []string{"hit", "fetched"} {
			if got := testutil.ToFloat64(s.m.fetches.WithLabelValues(result)); got != 1 {
				t.Errorf("fetches{result=%q} = %v; want 1", result, got)
			}
		}

		for _, name := range []string{"", ".", "/a", "a/../b", "a//b", "a.tmp"} {
			if _, err := s.Fetch(context.Background(), name, get); err == nil {
				t.Errorf("Fetch(%q) succeeded; want error", name)
			}
		}
	})
}

func TestFetchConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t, newFakeS3(), 1<<20)
		data := randBytes(1000)
		var n atomic.Int32
		gate := make(chan struct{})
		get := fetchFunc(data, &n, gate)
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				if got := readFetch(t, s, "x", get); !bytes.Equal(got, data) {
					t.Error("wrong data")
				}
			})
		}
		synctest.Wait()
		close(gate)
		wg.Wait()
		if n.Load() != 1 {
			t.Errorf("get calls = %d; want 1", n.Load())
		}
	})
}

func TestFetchError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t, newFakeS3(), 1<<20)
		boom := errors.New("boom")
		_, err := s.Fetch(context.Background(), "x", func(ctx context.Context) (io.ReadCloser, int64, error) {
			return nil, 0, boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("Fetch error = %v; want %v", err, boom)
		}
		// Too large for the cache.
		_, err = s.Fetch(context.Background(), "x", func(ctx context.Context) (io.ReadCloser, int64, error) {
			return io.NopCloser(bytes.NewReader(nil)), 2 << 20, nil
		})
		if !errors.Is(err, errBlobTooLarge) {
			t.Fatalf("Fetch error = %v; want %v", err, errBlobTooLarge)
		}
		// A later Fetch tries again.
		var n atomic.Int32
		if got := readFetch(t, s, "x", fetchFunc([]byte("ok"), &n, nil)); string(got) != "ok" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestFetchCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestServer(t, newFakeS3(), 1<<20)
		var n atomic.Int32
		gate := make(chan struct{})
		get := fetchFunc([]byte("data"), &n, gate)
		ctx, cancel := context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() {
			_, err := s.Fetch(ctx, "x", get)
			errc <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-errc; !errors.Is(err, context.Canceled) {
			t.Fatalf("Fetch error = %v; want context.Canceled", err)
		}
		// The fetch goes on for other callers.
		close(gate)
		if got := readFetch(t, s, "x", get); string(got) != "data" {
			t.Fatalf("got %q", got)
		}
		if n.Load() != 1 {
			t.Errorf("get calls = %d; want 1", n.Load())
		}
	})
}

// TestFetchSharesLRU tests that objects and blobs share the size limit and
// are evicted least recently used first, and that a new Server finds both on
// disk.
func TestFetchSharesLRU(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBlob(t, randBytes(1000))
		s3 := newFakeS3(b)
		s := newTestServer(t, s3, 3*b.size())
		fillBlob(t, s, b.sha)

		var n atomic.Int32
		obj := randBytes(int(b.size()))
		readFetch(t, s, "img/a", fetchFunc(obj, &n, nil))
		readFetch(t, s, "img/b", fetchFunc(obj, &n, nil))
		if _, err := os.Stat(s.path(b.sha)); err != nil {
			t.Fatalf("blob evicted too early: %v", err)
		}
		checkUsage(t, s, Usage{Blobs: 1, BlobBytes: b.size(), Objects: map[string]ObjectUsage{
			"img": {2, 2 * b.size()},
		}})
		// The blob is the least recently used, so it goes first.
		readFetch(t, s, "foo/c", fetchFunc(obj, &n, nil))
		if _, err := os.Stat(s.path(b.sha)); !os.IsNotExist(err) {
			t.Errorf("blob not evicted: %v", err)
		}
		checkUsage(t, s, Usage{Objects: map[string]ObjectUsage{
			"img": {2, 2 * b.size()},
			"foo": {1, b.size()},
		}})
		// Then the object "img/a".
		if code, _ := getBlob(s, b.sha); code != 404 {
			t.Fatalf("GET of evicted blob = %d; want 404", code)
		}
		synctest.Wait()
		if _, err := os.Stat(s.path(objDir + "/img/a")); !os.IsNotExist(err) {
			t.Errorf("object a not evicted: %v", err)
		}

		// A new Server finds the objects and the blob.
		s2, err := New(context.Background(), "", s.dir, 3*b.size(), WithLogf(t.Logf), withGetter(s3.Get))
		if err != nil {
			t.Fatal(err)
		}
		checkLoaded(t, s2)
		if got := len(s2.ents); got != 3 {
			t.Errorf("new Server found %d files; want 3", got)
		}
		checkUsage(t, s2, Usage{Blobs: 1, BlobBytes: b.size(), Objects: map[string]ObjectUsage{
			"img": {1, b.size()},
			"foo": {1, b.size()},
		}})
		before := n.Load()
		readFetch(t, s2, "img/b", fetchFunc(obj, &n, nil))
		if n.Load() != before {
			t.Error("new Server fetched an object on disk")
		}
		if code, _ := getBlob(s2, b.sha); code != 200 {
			t.Errorf("GET of blob on disk = %d; want 200", code)
		}
	})
}

func checkUsage(t *testing.T, s *Server, want Usage) {
	t.Helper()
	if got := s.Usage(); !reflect.DeepEqual(got, want) {
		t.Errorf("Usage() = %+v; want %+v", got, want)
	}
}

func TestObjectType(t *testing.T) {
	for name, want := range map[string]string{
		"img/a/b": "img",
		"img/a":   "img",
		"a":       "",
	} {
		if got := ObjectType(name); got != want {
			t.Errorf("ObjectType(%q) = %q; want %q", name, got, want)
		}
	}
}
