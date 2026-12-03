package guestbd

import (
	"bytes"
	"crypto/rand"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// makeChain writes a raw image, base.qcow2 converted from it, and
// overlay.qcow2, backed by "base.qcow2" (relative), with some writes of its
// own, to a new directory. It returns the directory and the overlay's
// contents as qemu-img reads them.
func makeChain(t *testing.T) (dir string, want []byte) {
	t.Helper()
	qemuImg, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip("qemu-img not found")
	}
	qemuIO, err := exec.LookPath("qemu-io")
	if err != nil {
		t.Skip("qemu-io not found")
	}
	run := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %q: %v\n%s", name, args, err, out)
		}
	}

	dir = t.TempDir()
	rawPath := filepath.Join(dir, "base.raw")
	base := make([]byte, 1<<20)
	rand.Read(base)
	if err := os.WriteFile(rawPath, base, 0644); err != nil {
		t.Fatal(err)
	}
	run(qemuImg, "convert", "-f", "raw", "-O", "qcow2", rawPath, filepath.Join(dir, "base.qcow2"))
	overlay := filepath.Join(dir, "overlay.qcow2")
	run(qemuImg, "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", "base.qcow2", overlay, "2M")
	run(qemuIO, "-f", "qcow2",
		"-c", "write -P 0xab 64k 64k", // over the base's data
		"-c", "write -z 256k 64k", // zeros over the base's data
		"-c", "write -P 0xcd 1536k 4k", // past the base's end
		overlay)
	wantPath := filepath.Join(dir, "want.raw")
	run(qemuImg, "convert", "-f", "qcow2", "-O", "raw", overlay, wantPath)
	want, err = os.ReadFile(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	return dir, want
}

// readImage returns all of img's contents.
func readImage(t *testing.T, img BaseImage) []byte {
	t.Helper()
	got := make([]byte, img.Size())
	if n, err := img.ReadAt(got, 0); n != len(got) {
		t.Fatalf("ReadAt = %d, %v; want %d bytes", n, err, len(got))
	}
	return got
}

// TestQcow2BackingChain serves a qcow2 overlay with a relative backing file
// name from FileSource, checking it against qemu-img's reading of the same
// chain.
func TestQcow2BackingChain(t *testing.T) {
	const pageSize = 4096
	dir, want := makeChain(t)
	overlay := filepath.Join(dir, "overlay.qcow2")
	basePath := filepath.Join(dir, "base.qcow2")

	addr, _, cleanup := startTestServerFile(t, overlay, pageSize)
	defer cleanup()
	c := newTestClient(t, addr)
	defer c.disconnect()
	if c.exportSize != uint64(len(want)) {
		t.Fatalf("export size: got %d, want %d", c.exportSize, len(want))
	}
	const chunk = 64 << 10
	for off := 0; off < len(want); off += chunk {
		if got := c.read(uint64(off), chunk); !bytes.Equal(got, want[off:off+chunk]) {
			t.Fatalf("mismatch in the %d bytes at %d", chunk, off)
		}
	}

	// The chain's identity is stable across opens, and differs from its
	// base image's alone.
	key := func(path string) any {
		t.Helper()
		img, err := FileSource(path)()
		if err != nil {
			t.Fatal(err)
		}
		defer img.Close()
		return img.BaseImageKey()
	}
	k1, k2 := key(overlay), key(overlay)
	if k1 != k2 {
		t.Errorf("keys differ across opens: %v, %v", k1, k2)
	}
	if kb := key(basePath); k1 != nil && k1 == kb {
		t.Errorf("overlay and base have the same key %v", k1)
	}

	// A missing backing file fails the open.
	if err := os.Remove(basePath); err != nil {
		t.Fatal(err)
	}
	if img, err := FileSource(overlay)(); err == nil {
		img.Close()
		t.Error("opening an overlay with a missing backing file succeeded")
	}
}

// strictFS is an fs.FS that implements only Open, whose files implement only
// the parts of fs.File and io.ReaderAt that FSSource documents using. It
// counts its open files.
type strictFS struct {
	fsys fs.FS
	open *int
	keys bool // whether files implement BaseImageKey, as "key:" + name
}

func (s strictFS) Open(name string) (fs.File, error) {
	f, err := s.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	*s.open++
	sf := &strictFile{f: f, open: s.open}
	if s.keys {
		return &keyedFile{sf, "key:" + name}, nil
	}
	return sf, nil
}

type strictFile struct {
	f    fs.File
	open *int
}

func (f *strictFile) Stat() (fs.FileInfo, error) { return f.f.Stat() }
func (f *strictFile) Read([]byte) (int, error)   { panic("Read called") }
func (f *strictFile) ReadAt(p []byte, off int64) (int, error) {
	return f.f.(io.ReaderAt).ReadAt(p, off)
}
func (f *strictFile) Close() error {
	*f.open--
	return f.f.Close()
}

type keyedFile struct {
	*strictFile
	key string
}

func (f *keyedFile) BaseImageKey() any { return f.key }

// noReaderAtFile is an fs.File without ReadAt.
type noReaderAtFile struct{ fs.File }

type noReaderAtFS struct{ fs.FS }

func (s noReaderAtFS) Open(name string) (fs.File, error) {
	f, err := s.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return noReaderAtFile{f}, nil
}

// TestFSSource reads a qcow2 chain from an in-memory fs.FS, using only the
// parts of it that FSSource documents.
func TestFSSource(t *testing.T) {
	dir, want := makeChain(t)
	mapFS := fstest.MapFS{}
	for _, name := range []string{"base.qcow2", "overlay.qcow2"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		mapFS["images/v1/"+name] = &fstest.MapFile{Data: data}
	}

	t.Run("read", func(t *testing.T) {
		var open int
		img, err := FSSource(strictFS{fsys: mapFS, open: &open}, "images/v1/overlay.qcow2")()
		if err != nil {
			t.Fatal(err)
		}
		if open != 2 {
			t.Errorf("%d files open; want 2", open)
		}
		if got := readImage(t, img); !bytes.Equal(got, want) {
			t.Fatal("contents differ from qemu-img's")
		}
		if k := img.BaseImageKey(); k != nil {
			t.Errorf("BaseImageKey = %v; want nil, for files without identities", k)
		}
		if err := img.Close(); err != nil {
			t.Fatal(err)
		}
		if open != 0 {
			t.Errorf("%d files open after Close; want 0", open)
		}
	})

	t.Run("keys", func(t *testing.T) {
		var open int
		fsys := strictFS{fsys: mapFS, open: &open, keys: true}
		key := func(name string) any {
			t.Helper()
			img, err := FSSource(fsys, name)()
			if err != nil {
				t.Fatal(err)
			}
			defer img.Close()
			return img.BaseImageKey()
		}
		k1, k2 := key("images/v1/overlay.qcow2"), key("images/v1/overlay.qcow2")
		if k1 == nil || k1 != k2 {
			t.Errorf("keys = %v, %v; want equal and non-nil", k1, k2)
		}
		if kb := key("images/v1/base.qcow2"); kb != "key:images/v1/base.qcow2" || kb == k1 {
			t.Errorf("base key = %v; want its file's, unlike the overlay's %v", kb, k1)
		}
	})

	t.Run("os.DirFS", func(t *testing.T) {
		img, err := FSSource(os.DirFS(dir), "overlay.qcow2")()
		if err != nil {
			t.Fatal(err)
		}
		defer img.Close()
		if got := readImage(t, img); !bytes.Equal(got, want) {
			t.Fatal("contents differ from qemu-img's")
		}
		if img.BaseImageKey() == nil {
			t.Error("no BaseImageKey for os.DirFS files")
		}
	})

	t.Run("detect-by-magic", func(t *testing.T) {
		// Formats come from files' contents, not their names.
		fsys := fstest.MapFS{"images/v1/disk": mapFS["images/v1/overlay.qcow2"]}
		for k, v := range mapFS {
			fsys[k] = v
		}
		var open int
		img, err := FSSource(strictFS{fsys: fsys, open: &open}, "images/v1/disk")()
		if err != nil {
			t.Fatal(err)
		}
		defer img.Close()
		if got := readImage(t, img); !bytes.Equal(got, want) {
			t.Fatal("contents differ from qemu-img's")
		}

		// A file too short for the magic number is raw.
		tiny := fstest.MapFS{"tiny": &fstest.MapFile{Data: []byte("QF")}}
		img, err = FSSource(tiny, "tiny")()
		if err != nil {
			t.Fatal(err)
		}
		defer img.Close()
		if got := readImage(t, img); string(got) != "QF" {
			t.Fatalf("tiny image = %q; want %q", got, "QF")
		}
	})

	t.Run("no-ReaderAt", func(t *testing.T) {
		_, err := FSSource(noReaderAtFS{mapFS}, "images/v1/base.qcow2")()
		if err == nil || !strings.Contains(err.Error(), "io.ReaderAt") {
			t.Errorf("err = %v; want one about io.ReaderAt", err)
		}
	})

	// Overlays whose backing file names are absolute or leave the file
	// system's root are errors.
	for _, backing := range []string{"/images/v1/base.qcow2", "../../../base.qcow2"} {
		t.Run("backing="+backing, func(t *testing.T) {
			qemuImg, _ := exec.LookPath("qemu-img")
			bad := filepath.Join(t.TempDir(), "bad.qcow2")
			out, err := exec.Command(qemuImg, "create", "-q", "-f", "qcow2", "-F", "qcow2", "-u", "-b", backing, bad, "1M").CombinedOutput()
			if err != nil {
				t.Fatalf("qemu-img create: %v\n%s", err, out)
			}
			data, err := os.ReadFile(bad)
			if err != nil {
				t.Fatal(err)
			}
			fsys := fstest.MapFS{"images/v1/bad.qcow2": &fstest.MapFile{Data: data}}
			for k, v := range mapFS {
				fsys[k] = v
			}
			var open int
			img, err := FSSource(strictFS{fsys: fsys, open: &open}, "images/v1/bad.qcow2")()
			if err == nil {
				img.Close()
				t.Fatal("unexpected success")
			}
			if !strings.Contains(err.Error(), "backing file") {
				t.Errorf("err = %v; want one about the backing file name", err)
			}
			if open != 0 {
				t.Errorf("%d files left open after the failed open", open)
			}
		})
	}
}
