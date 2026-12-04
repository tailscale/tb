// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package tartoci reads VM images published to OCI registries in Tart's
// format, such as ghcr.io/cirruslabs/macos-tahoe-xcode:26.5, as used by
// corp CI today.
//
// Such an image has three kinds of layer: a JSON VM configuration (see
// Config), the VM's NVRAM, and the raw disk as a series of chunks. Each
// disk chunk is compressed with Apple's LZ4 stream framing and annotated
// with its uncompressed size and SHA-256, which is verified.
//
// Open fetches an image's manifest, and Image.ReadDisk streams its disk
// without writing it anywhere. Download writes an image to a directory:
//
//	disk.img           raw disk, sparse (all-zero 4 KiB pages are left as holes)
//	nvram.img          the VM's NVRAM
//	oci-manifest.json  the OCI manifest it was downloaded from
//	config.json        the VM configuration layer, written last
//
// Disk chunks download in parallel, and an interrupted download resumes
// where it left off. To write an image somewhere other than a directory,
// implement a Store and use DownloadTo.
//
// To use a particular HTTP client or transport, use a Client's methods
// rather than the package-level functions.
package tartoci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/types/logger"
)

// Layer media types and annotations of these VM images.
const (
	mediaTypeDisk   = "application/vnd.cirruslabs.tart.disk.v2"
	mediaTypeConfig = "application/vnd.cirruslabs.tart.config.v1"
	mediaTypeNVRAM  = "application/vnd.cirruslabs.tart.nvram.v1"

	annotUncompressedSize   = "org.cirruslabs.tart.uncompressed-size"
	annotUncompressedDigest = "org.cirruslabs.tart.uncompressed-content-digest"
)

// Names of the files of a downloaded image. See DirStore and Store.
const (
	DiskFile     = "disk.img"          // raw disk, sparse
	NVRAMFile    = "nvram.img"         // the VM's auxiliary storage
	ManifestFile = "oci-manifest.json" // the OCI manifest
	ConfigFile   = "config.json"       // the VM configuration layer; written last
)

const pageSize = 4096

// Options configures a download.
type Options struct {
	// Parallel is how many disk chunks to download at once. Default 8.
	Parallel int
	// Logf receives progress messages. Default logger.Discard.
	Logf logger.Logf
}

// ErrComplete is returned (wrapped) by Download and DownloadTo when the
// directory or Store already holds a complete image.
var ErrComplete = errors.New("already a complete image")

// Image is a VM image in a registry, opened for reading.
type Image struct {
	Ref            Ref
	ManifestDigest string // "sha256:..." of RawManifest
	RawManifest    []byte // the OCI manifest
	DiskSize       int64  // uncompressed
	CompressedSize int64  // sum of the disk chunks' compressed sizes
	Chunks         []Chunk

	c                     *repoClient
	configDesc, nvramDesc descriptor
}

// Chunk is one disk layer of an Image: a run of the raw disk.
type Chunk struct {
	Index              int    `json:"index"`
	Offset             int64  `json:"offset"`             // in the disk; page aligned
	Size               int64  `json:"size"`               // uncompressed
	CompressedSize     int64  `json:"compressedSize"`     // of the layer blob
	Digest             string `json:"digest"`             // of the layer blob
	UncompressedDigest string `json:"uncompressedDigest"` // of the chunk's disk bytes
}

// Client fetches images from registries. Its zero value is ready to use.
//
// The package-level Open, Download and DownloadTo functions use a zero
// Client.
type Client struct {
	// HTTPClient, if non-nil, is the HTTP client used for all registry
	// requests, including authentication. It can set a custom Transport,
	// proxy, or timeout. Since disk layers are large, a Timeout should be
	// generous. If nil, http.DefaultClient is used.
	HTTPClient *http.Client
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

// Open fetches the manifest of the image r using a zero Client. See
// Client.Open.
func Open(ctx context.Context, r Ref) (*Image, error) {
	return new(Client).Open(ctx, r)
}

// Open fetches the manifest of the image r and checks that it's a VM image
// this package understands. The returned Image fetches its layers with
// the same HTTP client.
func (cl *Client) Open(ctx context.Context, r Ref) (*Image, error) {
	c := newRepoClient(cl.httpClient(), r)
	m, rawManifest, err := c.manifest(ctx, r)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(rawManifest)
	im := &Image{
		Ref:            r,
		ManifestDigest: "sha256:" + hex.EncodeToString(sum[:]),
		RawManifest:    rawManifest,
		c:              c,
	}
	var haveConfig, haveNVRAM bool
	for _, l := range m.Layers {
		switch l.MediaType {
		case mediaTypeDisk:
			n, err := strconv.ParseInt(l.Annotations[annotUncompressedSize], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("disk layer %d: bad %s: %v", len(im.Chunks), annotUncompressedSize, err)
			}
			digest := l.Annotations[annotUncompressedDigest]
			if digest == "" {
				return nil, fmt.Errorf("disk layer %d: no %s", len(im.Chunks), annotUncompressedDigest)
			}
			if im.DiskSize%pageSize != 0 {
				return nil, fmt.Errorf("disk layer %d starts at unaligned offset %d", len(im.Chunks), im.DiskSize)
			}
			im.Chunks = append(im.Chunks, Chunk{
				Index:              len(im.Chunks),
				Offset:             im.DiskSize,
				Size:               n,
				CompressedSize:     l.Size,
				Digest:             l.Digest,
				UncompressedDigest: digest,
			})
			im.DiskSize += n
			im.CompressedSize += l.Size
		case mediaTypeConfig:
			im.configDesc, haveConfig = l, true
		case mediaTypeNVRAM:
			im.nvramDesc, haveNVRAM = l, true
		default:
			return nil, fmt.Errorf("unsupported layer media type %q", l.MediaType)
		}
	}
	if len(im.Chunks) == 0 || !haveConfig || !haveNVRAM {
		return nil, errors.New("manifest lacks a disk, config or NVRAM layer")
	}
	return im, nil
}

// ReadOptions configures Image.ReadDisk.
type ReadOptions struct {
	// Parallel is how many disk chunks to read at once. Default 8.
	Parallel int
	// Logf receives progress messages. Default logger.Discard.
	Logf logger.Logf
	// Skip, if non-nil, reports whether to skip reading a chunk.
	Skip func(index int) bool
	// Done, if non-nil, is called after each chunk has been read and
	// verified. It may be called concurrently.
	Done func(index int) error
}

// ReadDisk downloads, decompresses and verifies the image's disk chunks,
// several at once, calling emit with the decoded data and its offset in
// the disk.
//
// Within a chunk, emit is called sequentially and in order, with page
// aligned offsets and data that's a whole number of pages, except perhaps
// at the end of the disk. Different chunks call emit concurrently. The
// slice passed to emit is only valid during the call.
//
// A chunk's digest is checked only after all its data has been emitted.
// A chunk that fails is retried from its start, so emit may see the same
// offsets again, with different data if the first attempt was corrupt.
// A chunk's data is final only when Done is called for it.
func (im *Image) ReadDisk(ctx context.Context, opts ReadOptions, emit func(off int64, b []byte) error) error {
	logf := opts.Logf
	if logf == nil {
		logf = logger.Discard
	}
	parallel := opts.Parallel
	if parallel <= 0 {
		parallel = 8
	}
	var todo []Chunk
	var todoBytes int64
	for _, ch := range im.Chunks {
		if opts.Skip == nil || !opts.Skip(ch.Index) {
			todo = append(todo, ch)
			todoBytes += ch.CompressedSize
		}
	}

	var (
		next      atomic.Int64
		gotBytes  atomic.Int64
		doneCount atomic.Int64
		wg        sync.WaitGroup
		errOnce   sync.Once
		firstErr  error
	)
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fail := func(err error) {
		errOnce.Do(func() { firstErr = err; cancel() })
	}
	t0 := time.Now()
	go func() {
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				got := gotBytes.Load()
				el := time.Since(t0).Seconds()
				rate := float64(got) / el
				eta := time.Duration(float64(todoBytes-got)/max(rate, 1)) * time.Second
				logf("%d/%d chunks, %.1f/%.1f GB, %.0f MB/s, ETA %v",
					doneCount.Load(), len(todo), float64(got)/1e9, float64(todoBytes)/1e9, rate/1e6, eta.Round(time.Second))
			}
		}
	}()
	for range min(parallel, len(todo)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= len(todo) || ctx.Err() != nil {
					return
				}
				ch := todo[i]
				err := retry(ctx, logf, fmt.Sprintf("chunk %d", ch.Index), func() error {
					return im.readChunk(ctx, ch, &gotBytes, emit)
				})
				if err == nil && opts.Done != nil {
					err = opts.Done(ch.Index)
				}
				if err != nil {
					fail(fmt.Errorf("chunk %d: %w", ch.Index, err))
					return
				}
				doneCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if err := parent.Err(); err != nil {
		return fmt.Errorf("interrupted after %d of %d chunks: %w", doneCount.Load(), len(todo), err)
	}
	return firstErr
}

// Download downloads the image r into the directory dir using a zero
// Client. See Client.Download.
func Download(ctx context.Context, r Ref, dir string, opts Options) error {
	return new(Client).Download(ctx, r, dir, opts)
}

// Download downloads the image r into the directory dir, creating it if
// needed. It's DownloadTo with DirStore(dir).
func (cl *Client) Download(ctx context.Context, r Ref, dir string, opts Options) error {
	err := cl.DownloadTo(ctx, r, DirStore(dir), opts)
	if errors.Is(err, ErrComplete) {
		return fmt.Errorf("%s: %w", dir, err)
	}
	return err
}

// DownloadTo downloads the image r into the Store s using a zero Client.
// See Client.DownloadTo.
func DownloadTo(ctx context.Context, r Ref, s Store, opts Options) error {
	return new(Client).DownloadTo(ctx, r, s, opts)
}

// DownloadTo downloads the image r into the Store s. If s holds an
// interrupted download of the same image, DownloadTo resumes it; if it
// holds a complete image (it has a ConfigFile), DownloadTo returns an
// error wrapping ErrComplete.
//
// It checks that the image's config is usable before writing anything to
// s.
func (cl *Client) DownloadTo(ctx context.Context, r Ref, s Store, opts Options) error {
	logf := opts.Logf
	if logf == nil {
		logf = logger.Discard
	}
	im, err := cl.Open(ctx, r)
	if err != nil {
		return err
	}
	logf("%s (%s): %d disk chunks, %.1f GB disk, %.1f GB to download",
		r, im.ManifestDigest[:19], len(im.Chunks), float64(im.DiskSize)/1e9, float64(im.CompressedSize)/1e9)

	if _, err := s.ReadSmallFile(ConfigFile); err == nil {
		return fmt.Errorf("%w; remove it to download again", ErrComplete)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	// Small layers first, so a config we can't use fails before the big
	// download.
	cfg, configJSON, err := im.config(ctx, logf)
	if err != nil {
		return err
	}
	if cfg.DiskFormat != "" && cfg.DiskFormat != "raw" {
		return fmt.Errorf("disk format %q; only raw is supported", cfg.DiskFormat)
	}
	nvram, err := fetchSmall(ctx, logf, im.c, im.nvramDesc)
	if err != nil {
		return err
	}

	var done map[int]bool
	switch b, err := s.ReadSmallFile(progressFile); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		var ok bool
		if done, ok = parseProgress(b, im.ManifestDigest); !ok {
			logf("existing download is of a different image; starting over")
		}
	}
	resume := len(done) > 0
	if !resume {
		done = map[int]bool{}
		if err := s.WriteSmallFile(progressFile, formatProgress(im.ManifestDigest, done)); err != nil {
			return err
		}
	}
	disk, err := s.Disk(im.DiskSize, resume)
	if err != nil {
		return err
	}
	diskOpen := true
	defer func() {
		if diskOpen {
			disk.Close()
		}
	}()
	if err := s.WriteSmallFile(NVRAMFile, nvram); err != nil {
		return err
	}

	if resume {
		logf("resuming: %d of %d chunks already done", len(done), len(im.Chunks))
	}
	t0 := time.Now()
	skip := maps.Clone(done) // done changes as chunks finish
	var mu sync.Mutex        // guards done and progress file writes
	err = im.ReadDisk(ctx, ReadOptions{
		Parallel: opts.Parallel,
		Logf:     logf,
		Skip:     func(i int) bool { return skip[i] },
		Done: func(i int) error {
			// The chunk's data must be durable before the progress record
			// says it's done, or a crash could lose it for good. Syncing is
			// slow, so it's outside the lock, letting chunks sync at once.
			if err := disk.Sync(); err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			done[i] = true
			return s.WriteSmallFile(progressFile, formatProgress(im.ManifestDigest, done))
		},
	}, func(off int64, b []byte) error {
		return writeNonZero(disk, b, off)
	})
	if err != nil {
		return fmt.Errorf("%w (rerun the same command to resume)", err)
	}
	diskOpen = false
	if err := disk.Close(); err != nil {
		return err
	}
	if err := s.WriteSmallFile(ManifestFile, im.RawManifest); err != nil {
		return err
	}
	// The config goes last: its presence means the download is complete.
	if err := s.WriteSmallFile(ConfigFile, configJSON); err != nil {
		return err
	}
	if err := s.RemoveSmallFile(progressFile); err != nil {
		logf("removing progress record: %v", err)
	}
	logf("done in %v", time.Since(t0).Round(time.Second))
	return nil
}

// Config is the VM configuration layer of an image.
type Config struct {
	Version       int    `json:"version"`
	OS            string `json:"os"`   // "darwin" or "linux"
	Arch          string `json:"arch"` // "arm64" or "amd64"
	CPUCount      int    `json:"cpuCount"`
	CPUCountMin   int    `json:"cpuCountMin,omitempty"`
	MemorySize    uint64 `json:"memorySize"` // bytes
	MemorySizeMin uint64 `json:"memorySizeMin,omitempty"`
	MACAddress    string `json:"macAddress,omitempty"`
	DiskFormat    string `json:"diskFormat,omitempty"` // "raw" if empty
	Display       struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"display"`

	// HardwareModel and ECID are set for macOS VMs. They are the
	// dataRepresentation of a VZMacHardwareModel and a
	// VZMacMachineIdentifier.
	HardwareModel []byte `json:"hardwareModel,omitempty"`
	ECID          []byte `json:"ecid,omitempty"`
}

// ParseConfig parses a VM configuration layer, such as a ConfigFile
// written by Download.
func ParseConfig(b []byte) (*Config, error) {
	c := new(Config)
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("parsing VM config: %w", err)
	}
	return c, nil
}

// Config downloads and parses the image's VM configuration layer,
// returning it both parsed and as downloaded.
func (im *Image) Config(ctx context.Context) (*Config, []byte, error) {
	return im.config(ctx, logger.Discard)
}

func (im *Image) config(ctx context.Context, logf logger.Logf) (*Config, []byte, error) {
	b, err := fetchSmall(ctx, logf, im.c, im.configDesc)
	if err != nil {
		return nil, nil, err
	}
	c, err := ParseConfig(b)
	if err != nil {
		return nil, nil, err
	}
	return c, b, nil
}

// NVRAM downloads the image's NVRAM layer: the VM's auxiliary storage.
func (im *Image) NVRAM(ctx context.Context) ([]byte, error) {
	return fetchSmall(ctx, logger.Discard, im.c, im.nvramDesc)
}

// readChunk downloads and decodes one disk chunk, passing its data to emit
// in whole pages, and verifies its uncompressed digest. got counts
// compressed bytes read.
func (im *Image) readChunk(ctx context.Context, ch Chunk, got *atomic.Int64, emit func(off int64, b []byte) error) error {
	body, err := im.c.blob(ctx, ch.Digest)
	if err != nil {
		return err
	}
	defer body.Close()
	var counted int64
	defer func() { got.Add(-counted) }() // only completed chunks count toward progress
	h := sha256.New()
	off := ch.Offset
	end := ch.Offset + ch.Size
	// Decoded blocks needn't be whole pages, so a partial page is carried
	// over to the next block.
	var carry []byte
	cr := &countingReader{r: body, n: got, local: &counted}
	err = decodeAppleLZ4(cr, func(b []byte) error {
		if off+int64(len(carry)+len(b)) > end {
			return errors.New("chunk decodes to more than its uncompressed size")
		}
		h.Write(b)
		if len(carry) > 0 {
			n := min(pageSize-len(carry), len(b))
			carry = append(carry, b[:n]...)
			b = b[n:]
			if len(carry) < pageSize {
				return nil
			}
			if err := emit(off, carry); err != nil {
				return err
			}
			off += pageSize
			carry = carry[:0]
		}
		whole := len(b) &^ (pageSize - 1)
		if whole > 0 {
			if err := emit(off, b[:whole]); err != nil {
				return err
			}
			off += int64(whole)
		}
		carry = append(carry, b[whole:]...)
		return nil
	})
	if err != nil {
		return err
	}
	if len(carry) > 0 {
		if err := emit(off, carry); err != nil {
			return err
		}
		off += int64(len(carry))
	}
	if off != end {
		return fmt.Errorf("chunk decoded to %d bytes, want %d", off-ch.Offset, ch.Size)
	}
	if gotDigest := "sha256:" + hex.EncodeToString(h.Sum(nil)); gotDigest != ch.UncompressedDigest {
		return fmt.Errorf("uncompressed digest %s, want %s", gotDigest, ch.UncompressedDigest)
	}
	counted = 0 // keep this chunk's bytes in the total
	return nil
}

// countingReader counts bytes read into two counters.
type countingReader struct {
	r     io.Reader
	n     *atomic.Int64
	local *int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	*c.local += int64(n)
	return n, err
}

// retry calls f until it succeeds, up to 5 times with exponential backoff,
// logging failures as what.
func retry(ctx context.Context, logf logger.Logf, what string, f func() error) error {
	var err error
	for attempt := range 5 {
		if err = f(); err == nil || ctx.Err() != nil {
			return err
		}
		logf("%s, attempt %d: %v", what, attempt+1, err)
		select {
		case <-time.After(time.Second << attempt):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

// fetchSmall downloads a small layer, verifying its digest, with retries.
func fetchSmall(ctx context.Context, logf logger.Logf, c *repoClient, d descriptor) (b []byte, err error) {
	err = retry(ctx, logf, d.MediaType+" layer", func() error {
		b, err = fetchSmallOnce(ctx, c, d)
		return err
	})
	return b, err
}

func fetchSmallOnce(ctx context.Context, c *repoClient, d descriptor) ([]byte, error) {
	if d.Size > 1<<30 {
		return nil, fmt.Errorf("%s layer is %d bytes; too big", d.MediaType, d.Size)
	}
	body, err := c.blob(ctx, d.Digest)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	b, err := io.ReadAll(io.LimitReader(body, d.Size+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != d.Digest {
		return nil, fmt.Errorf("%s layer: digest %s, want %s", d.MediaType, got, d.Digest)
	}
	return b, nil
}
