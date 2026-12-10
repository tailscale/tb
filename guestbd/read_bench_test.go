package guestbd

import (
	"crypto/rand"
	"net"
	"testing"
)

// BenchmarkSerialRead measures one-at-a-time 64 KiB reads over a
// connection, including their allocations, most of which are the test
// client's.
func BenchmarkSerialRead(b *testing.B) {
	benchmarkSerialReadSize(b, 64<<10)
}

// BenchmarkSerialRead1M measures one-at-a-time 1 MiB reads over a connection.
func BenchmarkSerialRead1M(b *testing.B) {
	benchmarkSerialReadSize(b, 1<<20)
}

// BenchmarkSerialRead4M measures one-at-a-time 4 MiB reads over a connection.
func BenchmarkSerialRead4M(b *testing.B) {
	benchmarkSerialReadSize(b, 4<<20)
}

func benchmarkSerialReadSize(b *testing.B, readSize int) {
	const pageSize = 4096
	imageSize := max(16<<20, readSize*4)
	data := make([]byte, imageSize)
	rand.Read(data)
	srv := NewServer(func() (BaseImage, error) { return NewBaseImage(bytesReaderAt(data), int64(len(data))), nil },
		WithPageSize(pageSize), WithMaxMem(0))
	defer srv.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()
	go srv.Serve(ln)

	c := newTestClient(b, ln.Addr().String())
	defer c.conn.Close()
	slots := imageSize / readSize
	b.ReportAllocs()
	b.SetBytes(int64(readSize))
	for i := 0; b.Loop(); i++ {
		c.read(uint64(i%slots)*uint64(readSize), uint32(readSize))
	}
}

type bytesReaderAt []byte

func (r bytesReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return copy(p, r[off:]), nil
}

// BenchmarkSnapshotWrite measures full-page and sub-page writes directly on a
// Snapshot with page caching disabled.
func BenchmarkSnapshotWrite(b *testing.B) {
	const pageSize = 4096
	data := make([]byte, 1<<20)
	srv := NewServer(func() (BaseImage, error) { return NewBaseImage(bytesReaderAt(data), int64(len(data))), nil },
		WithPageSize(pageSize), WithMaxMem(0))
	defer srv.Close()
	snap, err := srv.NewSnapshot()
	if err != nil {
		b.Fatal(err)
	}
	defer snap.Close()

	// Pre-populate dirty map entries so steady-state writes reuse slots.
	page := make([]byte, pageSize)
	for i := range 16 {
		if _, err := snap.WriteAt(page, int64(i)*pageSize); err != nil {
			b.Fatal(err)
		}
	}

	b.Run("full_page", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(pageSize)
		for i := 0; b.Loop(); i++ {
			if _, err := snap.WriteAt(page, int64(i%16)*pageSize); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("sub_page", func(b *testing.B) {
		sub := make([]byte, 512)
		b.ReportAllocs()
		b.SetBytes(512)
		for i := 0; b.Loop(); i++ {
			if _, err := snap.WriteAt(sub, int64(i%16)*pageSize+100); err != nil {
				b.Fatal(err)
			}
		}
	})
}
