package guestbd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/bradfitz/qcow2"
)

// FileSource returns a BaseImageSource that opens the image file at path.
// Files starting with the qcow2 magic number are opened as qcow2 images;
// all others are treated as raw disk images.
//
// A qcow2 image's backing file, and so on down its chain, is opened as
// the image's header records: qcow2 or raw, found relative to the
// directory of the image naming it unless its name is absolute. A backing
// file whose format isn't recorded is detected like the image at path.
//
// See [FSSource] for images not in the operating system's file system.
func FileSource(path string) BaseImageSource {
	return chainSource(osImageFiles{}, path)
}

// FSSource returns a BaseImageSource that opens the image file name in
// fsys, like [FileSource] does for the operating system's file system.
//
// fsys need only implement [fs.FS]; FSSource calls only its Open method,
// once for the image and once for each backing file. The [fs.File]s that
// Open returns need only implement [io.ReaderAt], Stat (only for its
// [fs.FileInfo]'s Size), and Close.
//
// Backing file names are found relative to the directory of the image
// naming them, with [path.Join]. Absolute backing file names, and names
// that leave fsys's root, are errors.
//
// A file may also implement BaseImageKey() any, returning a comparable
// value identifying its contents, such as an object's version or ETag. If
// every file in an image's chain has an identity, the BaseImage has a
// [BaseImage.BaseImageKey], which lets a [Server] reuse the page state of
// a previous connection's open of the same chain instead of starting
// over. An [*os.File], such as from [os.DirFS], is identified by its
// device and inode.
func FSSource(fsys fs.FS, name string) BaseImageSource {
	return chainSource(fsImageFiles{fsys}, name)
}

// imageFiles opens the files of a chain of images, for [FileSource] and
// [FSSource].
type imageFiles interface {
	// open opens the image file named name.
	open(name string) (imageFile, error)

	// backingName returns the name of the backing file that the image
	// named image names backing.
	backingName(image, backing string) (string, error)
}

// imageFile is an open image file, from imageFiles.open.
type imageFile struct {
	r     io.ReaderAt
	size  int64
	close func() error
	key   any // its identity, or nil if unknown
}

func (f imageFile) ReadAt(p []byte, off int64) (int, error) { return f.r.ReadAt(p, off) }
func (f imageFile) Size() int64                             { return f.size }

// osImageFiles is the imageFiles of the operating system's file system.
type osImageFiles struct{}

func (osImageFiles) open(name string) (imageFile, error) {
	f, err := os.Open(name)
	if err != nil {
		return imageFile{}, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return imageFile{}, err
	}
	return imageFile{
		r:     f,
		size:  st.Size(),
		close: f.Close,
		key:   fileIdentity(f, st),
	}, nil
}

func (osImageFiles) backingName(image, backing string) (string, error) {
	if filepath.IsAbs(backing) {
		return backing, nil
	}
	return filepath.Join(filepath.Dir(image), backing), nil
}

// fsImageFiles is the imageFiles of an fs.FS.
type fsImageFiles struct {
	fsys fs.FS
}

func (fi fsImageFiles) open(name string) (imageFile, error) {
	f, err := fi.fsys.Open(name)
	if err != nil {
		return imageFile{}, err
	}
	ra, ok := f.(io.ReaderAt)
	if !ok {
		f.Close()
		return imageFile{}, fmt.Errorf("%s: %T doesn't implement io.ReaderAt", name, f)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return imageFile{}, err
	}
	var key any
	switch f := f.(type) {
	case interface{ BaseImageKey() any }:
		key = f.BaseImageKey()
	case *os.File:
		key = fileIdentity(f, st)
	}
	return imageFile{
		r:     ra,
		size:  st.Size(),
		close: f.Close,
		key:   key,
	}, nil
}

func (fsImageFiles) backingName(image, backing string) (string, error) {
	if path.IsAbs(backing) {
		return "", fmt.Errorf("%s names absolute backing file %q", image, backing)
	}
	name := path.Join(path.Dir(image), backing)
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("%s names backing file %q, outside the file system", image, backing)
	}
	return name, nil
}

// chainImage is a BaseImage from chainSource: an image file, and any chain
// of backing files under it.
type chainImage struct {
	qcow2.SizeReaderAt                // the image, an imageFile or *qcow2.Image
	closers            []func() error // closes the image's files, outermost first
	key                any            // see chainImageKey
}

func (r *chainImage) BaseImageKey() any { return r.key }

func (r *chainImage) Close() error {
	var errs []error
	for _, c := range r.closers {
		if err := c(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// chainImageKey is the BaseImageKey of a chainImage with backing files:
// the identities of its file and of its backing file's chain.
type chainImageKey struct {
	file, backing any
}

// maxBackingDepth is the maximum length of a chain of backing files.
const maxBackingDepth = 16

// chainSource returns a BaseImageSource that opens the image named name
// in files, and its chain of backing files.
func chainSource(files imageFiles, name string) BaseImageSource {
	return func() (BaseImage, error) {
		ci := &chainImage{}
		img, key, err := ci.open(files, name, "", 0)
		if err != nil {
			ci.Close()
			return nil, err
		}
		ci.SizeReaderAt, ci.key = img, key
		return ci, nil
	}
}

// qcow2Magic is the start of every qcow2 image.
var qcow2Magic = []byte("QFI\xfb")

// isQcow2 reports whether r starts with the qcow2 magic number.
func isQcow2(r io.ReaderAt) (bool, error) {
	var buf [4]byte
	n, err := r.ReadAt(buf[:], 0)
	if n == len(buf) {
		return bytes.Equal(buf[:], qcow2Magic), nil
	}
	if err == io.EOF {
		return false, nil // too short to be qcow2
	}
	return false, err
}

// open opens the image file named name in files, in format, one of
// "qcow2", "raw", or "" to detect it from the file's contents, and returns
// it and its BaseImageKey. depth is the number of images above it in the
// chain of backing files. The files it opens are added to ci.closers.
func (ci *chainImage) open(files imageFiles, name, format string, depth int) (qcow2.SizeReaderAt, any, error) {
	if depth > maxBackingDepth {
		return nil, nil, fmt.Errorf("chain of backing files is over %d long", maxBackingDepth)
	}
	f, err := files.open(name)
	if err != nil {
		return nil, nil, err
	}
	ci.closers = append(ci.closers, f.close)
	if format == "" {
		q, err := isQcow2(f)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: detecting image format: %w", name, err)
		}
		format = "raw"
		if q {
			format = "qcow2"
		}
	}
	switch format {
	case "raw":
		return f, f.key, nil
	case "qcow2":
	default:
		return nil, nil, fmt.Errorf("%s: unsupported image format %q", name, format)
	}

	var backingKey any
	hasBacking := false
	img, err := qcow2.OpenOptions(f.r, qcow2.Options{
		OpenBacking: func(backing, format string) (qcow2.SizeReaderAt, error) {
			hasBacking = true
			bname, err := files.backingName(name, backing)
			if err != nil {
				return nil, err
			}
			b, k, err := ci.open(files, bname, format, depth+1)
			backingKey = k
			return b, err
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("opening qcow2 image %s: %w", name, err)
	}
	key := f.key
	if hasBacking {
		if key == nil || backingKey == nil {
			key = nil // can't identify the chain
		} else {
			key = chainImageKey{key, backingKey}
		}
	}
	return img, key, nil
}
