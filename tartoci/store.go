// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package tartoci

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// A Store is where DownloadTo writes an image: its raw disk, which may be
// over a hundred gigabytes and is written through a DiskWriter, and a few
// small files of metadata. DirStore is a Store of files in a directory.
//
// The small files are named by NVRAMFile, ManifestFile and ConfigFile,
// plus a record of which disk chunks are done, so that an interrupted
// download can resume. ConfigFile is written last, after all the disk is
// synced, so a Store holding it holds a complete image.
type Store interface {
	// Disk opens the image's raw disk, of size bytes, for writing.
	//
	// Regions of the disk never written must read back as zeros, as
	// DownloadTo skips writing all-zero pages. If resume is false, the disk
	// must start out all zeros, discarding any earlier contents. If resume
	// is true, the Store holds an interrupted download of the same image,
	// and the disk's existing contents must be kept.
	Disk(size int64, resume bool) (DiskWriter, error)

	// ReadSmallFile returns the contents of the named small file, or an
	// error wrapping fs.ErrNotExist if there's none.
	ReadSmallFile(name string) ([]byte, error)

	// WriteSmallFile replaces the named small file with data, atomically:
	// a later ReadSmallFile must return either the old or the new contents,
	// even after a crash. The files written this way are an image's
	// metadata, never its disk; the largest is the NVRAM, tens of MB.
	WriteSmallFile(name string, data []byte) error

	// RemoveSmallFile removes the named small file. It's not an error if
	// there's no such file.
	RemoveSmallFile(name string) error
}

// A DiskWriter writes the raw disk of an image being downloaded. An
// *os.File is one.
//
// DownloadTo calls WriteAt concurrently, for disjoint ranges of the disk,
// and may write a range again if a chunk is retried.
type DiskWriter interface {
	io.WriterAt

	// Sync flushes the writes so far to stable storage, so they survive a
	// crash. DownloadTo calls it after writing each disk chunk, before
	// recording the chunk as done, possibly concurrently with WriteAt
	// calls for other chunks.
	Sync() error

	// Close releases the disk. It needn't sync it: DownloadTo calls Sync
	// for all the data it needs kept, and also calls Close when giving up
	// on an interrupted download, which should be quick.
	Close() error
}

// DirStore returns a Store that writes an image to the directory dir,
// creating it if needed, as files with the names given by DiskFile,
// NVRAMFile, ManifestFile and ConfigFile. The disk is a sparse file.
func DirStore(dir string) Store { return dirStore(dir) }

type dirStore string

func (d dirStore) path(name string) string { return filepath.Join(string(d), name) }

func (d dirStore) Disk(size int64, resume bool) (DiskWriter, error) {
	if err := os.MkdirAll(string(d), 0o755); err != nil {
		return nil, err
	}
	flags := os.O_RDWR | os.O_CREATE
	if !resume {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(d.path(DiskFile), flags, 0o644)
	if err != nil {
		return nil, err
	}
	// Extending the file leaves a hole, which reads as zeros.
	if err := f.Truncate(size); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (d dirStore) ReadSmallFile(name string) ([]byte, error) {
	return os.ReadFile(d.path(name))
}

func (d dirStore) WriteSmallFile(name string, data []byte) error {
	if err := os.MkdirAll(string(d), 0o755); err != nil {
		return err
	}
	return writeFileSync(d.path(name), data)
}

func (d dirStore) RemoveSmallFile(name string) error {
	err := os.Remove(d.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// writeFileSync writes b to path via a temporary file, syncing it before
// renaming it into place, so path never holds partial contents.
func writeFileSync(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// writeNonZero writes b at off, skipping all-zero 4 KiB pages, which are
// left as holes in a sparse file. off must be page aligned.
func writeNonZero(w io.WriterAt, b []byte, off int64) error {
	var zeros [pageSize]byte
	start := -1 // start of the current run of non-zero pages
	flush := func(end int) error {
		if start < 0 {
			return nil
		}
		_, err := w.WriteAt(b[start:end], off+int64(start))
		start = -1
		return err
	}
	for i := 0; i < len(b); i += pageSize {
		p := b[i:min(i+pageSize, len(b))]
		if bytes.Equal(p, zeros[:len(p)]) {
			if err := flush(i); err != nil {
				return err
			}
			continue
		}
		if start < 0 {
			start = i
		}
	}
	return flush(len(b))
}

// progressFile is the small file recording which disk chunks are done.
//
// Its first line is the digest of the manifest the chunks belong to, and
// each following line the index of a chunk that's done.
const progressFile = ".tartoci-progress"

// parseProgress returns the chunks that the progress file b records as
// done for the manifest with the given digest. It returns ok false if b
// is for a different manifest.
func parseProgress(b []byte, manifestDigest string) (done map[int]bool, ok bool) {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 0 || lines[0] != manifestDigest {
		return nil, false
	}
	done = map[int]bool{}
	for _, l := range lines[1:] {
		if i, err := strconv.Atoi(l); err == nil {
			done[i] = true
		}
	}
	return done, true
}

// formatProgress returns a progress file recording the chunks in done as
// done for the manifest with the given digest.
func formatProgress(manifestDigest string, done map[int]bool) []byte {
	var idx []int
	for i := range done {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	var b bytes.Buffer
	b.WriteString(manifestDigest + "\n")
	for _, i := range idx {
		b.WriteString(strconv.Itoa(i) + "\n")
	}
	return b.Bytes()
}
