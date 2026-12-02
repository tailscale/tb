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
	const pageSize = 4096
	data := make([]byte, 1<<20)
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
	b.ReportAllocs()
	b.SetBytes(64 << 10)
	for i := 0; b.Loop(); i++ {
		c.read(uint64(i%16)*(64<<10), 64<<10)
	}
}

type bytesReaderAt []byte

func (r bytesReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return copy(p, r[off:]), nil
}
