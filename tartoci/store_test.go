// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package tartoci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// memStore is a Store in memory that records the calls made to it.
type memStore struct {
	mu     sync.Mutex
	disk   []byte
	files  map[string][]byte
	events []string // calls, except syncs and writes of the progress file

	syncs int // DiskWriter.Sync calls
	// unsynced is set if the progress file ever records more chunks done
	// than there have been syncs since the disk was opened.
	unsynced bool
	// doneAtOpen is how many chunks the progress file recorded as done
	// when the disk was opened.
	doneAtOpen int
}

// progressDone returns how many chunks the progress file b records as done.
func progressDone(b []byte) int {
	return max(0, strings.Count(strings.TrimSpace(string(b)), "\n"))
}

func newMemStore() *memStore { return &memStore{files: map[string][]byte{}} }

func (m *memStore) Disk(size int64, resume bool) (DiskWriter, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, fmt.Sprintf("disk %d resume=%v", size, resume))
	m.syncs = 0
	m.doneAtOpen = 0
	if b, ok := m.files[progressFile]; ok && resume {
		m.doneAtOpen = progressDone(b)
	}
	if !resume {
		m.disk = nil
	}
	if int64(len(m.disk)) < size {
		m.disk = append(m.disk, make([]byte, size-int64(len(m.disk)))...)
	}
	m.disk = m.disk[:size]
	return memDisk{m}, nil
}

func (m *memStore) ReadSmallFile(name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[name]
	if !ok {
		return nil, fmt.Errorf("%s: %w", name, fs.ErrNotExist)
	}
	return bytes.Clone(b), nil
}

func (m *memStore) WriteSmallFile(name string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if name != progressFile {
		m.events = append(m.events, "write "+name)
	} else if progressDone(data) > m.doneAtOpen+m.syncs {
		m.unsynced = true
	}
	m.files[name] = bytes.Clone(data)
	return nil
}

func (m *memStore) RemoveSmallFile(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, "remove "+name)
	delete(m.files, name)
	return nil
}

type memDisk struct{ m *memStore }

func (d memDisk) WriteAt(b []byte, off int64) (int, error) {
	d.m.mu.Lock()
	defer d.m.mu.Unlock()
	if off < 0 || off+int64(len(b)) > int64(len(d.m.disk)) {
		return 0, fmt.Errorf("write of %d bytes at %d is outside the %d-byte disk", len(b), off, len(d.m.disk))
	}
	return copy(d.m.disk[off:], b), nil
}

func (d memDisk) Sync() error {
	d.m.mu.Lock()
	defer d.m.mu.Unlock()
	d.m.syncs++
	return nil
}

func (d memDisk) Close() error {
	d.m.mu.Lock()
	defer d.m.mu.Unlock()
	d.m.events = append(d.m.events, "close disk")
	return nil
}

func TestDownloadToStore(t *testing.T) {
	withHTTP(t)
	f, disk := newFakeImage(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	ctx := context.Background()
	f.corruptOne.Store(true) // a chunk is retried, writing its range again

	m := newMemStore()
	if err := DownloadTo(ctx, testRef(t, srv), m, Options{Parallel: 2, Logf: t.Logf}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(m.disk, disk) {
		t.Error("disk differs from the image's disk")
	}
	if string(m.files[NVRAMFile]) != "nvram bytes" {
		t.Errorf("%s = %q", NVRAMFile, m.files[NVRAMFile])
	}
	if !bytes.Equal(m.files[ManifestFile], f.manifest) {
		t.Errorf("%s not saved", ManifestFile)
	}
	if !bytes.Equal(m.files[ConfigFile], testConfig) {
		t.Errorf("%s = %s", ConfigFile, m.files[ConfigFile])
	}
	if _, ok := m.files[progressFile]; ok {
		t.Error("progress file left behind")
	}
	// The disk is closed before the manifest and config are written, and
	// the config is written last.
	want := []string{
		fmt.Sprintf("disk %d resume=false", len(disk)),
		"write " + NVRAMFile,
		"close disk",
		"write " + ManifestFile,
		"write " + ConfigFile,
		"remove " + progressFile,
	}
	if !slices.Equal(m.events, want) {
		t.Errorf("store calls:\n%s\nwant:\n%s", strings.Join(m.events, "\n"), strings.Join(want, "\n"))
	}
	// Each chunk's data is synced before it's recorded as done.
	if m.syncs != 3 || m.unsynced {
		t.Errorf("%d syncs for 3 chunks; progress ahead of syncs: %v", m.syncs, m.unsynced)
	}

	// A complete image isn't overwritten.
	if err := DownloadTo(ctx, testRef(t, srv), m, Options{Logf: t.Logf}); !errors.Is(err, ErrComplete) {
		t.Errorf("second download: %v", err)
	}
}

func TestDownloadToStoreResume(t *testing.T) {
	withHTTP(t)
	f, disk := newFakeImage(t)
	srv := httptest.NewServer(f)
	defer srv.Close()

	// Pretend chunk 0 was already done, with its data in place.
	m := newMemStore()
	m.disk = bytes.Clone(disk[:256<<10])
	m.files[progressFile] = []byte(sha(f.manifest) + "\n0\n")

	before := f.blobGets.Load()
	if err := DownloadTo(context.Background(), testRef(t, srv), m, Options{Logf: t.Logf}); err != nil {
		t.Fatal(err)
	}
	// config, nvram, and two of the three chunks.
	if n := f.blobGets.Load() - before; n != 4 {
		t.Errorf("fetched %d blobs on resume, want 4", n)
	}
	if !bytes.Equal(m.disk, disk) {
		t.Error("resumed disk differs")
	}
	if want := fmt.Sprintf("disk %d resume=true", len(disk)); m.events[0] != want {
		t.Errorf("first store call = %q, want %q", m.events[0], want)
	}
}

func TestDownloadToStoreOtherImage(t *testing.T) {
	withHTTP(t)
	f, disk := newFakeImage(t)
	srv := httptest.NewServer(f)
	defer srv.Close()

	// Progress for some other image is ignored, and the disk starts over.
	m := newMemStore()
	m.disk = bytes.Repeat([]byte{0xff}, len(disk))
	m.files[progressFile] = []byte("sha256:0000\n0\n1\n2\n")
	if err := DownloadTo(context.Background(), testRef(t, srv), m, Options{Logf: t.Logf}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(m.disk, disk) {
		t.Error("disk differs from the image's disk")
	}
	if want := fmt.Sprintf("disk %d resume=false", len(disk)); m.events[0] != want {
		t.Errorf("first store call = %q, want %q", m.events[0], want)
	}
}

func TestProgressRoundTrip(t *testing.T) {
	done := map[int]bool{5: true, 0: true, 12: true}
	b := formatProgress("sha256:abc", done)
	if string(b) != "sha256:abc\n0\n5\n12\n" {
		t.Errorf("formatProgress = %q", b)
	}
	got, ok := parseProgress(b, "sha256:abc")
	if !ok || len(got) != 3 || !got[0] || !got[5] || !got[12] {
		t.Errorf("parseProgress = %v, %v", got, ok)
	}
	if _, ok := parseProgress(b, "sha256:def"); ok {
		t.Error("parseProgress accepted another image's progress")
	}
}
