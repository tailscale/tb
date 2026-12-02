package guestbd

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// slowBaseImage is a BaseImage whose every read takes delay, like one on a
// high-latency network file system.
type slowBaseImage struct {
	data  []byte
	delay time.Duration
	reads atomic.Int32 // reads in progress
	most  atomic.Int32 // most reads ever in progress at once
}

func (b *slowBaseImage) ReadAt(p []byte, off int64) (int, error) {
	n := b.reads.Add(1)
	defer b.reads.Add(-1)
	for {
		m := b.most.Load()
		if n <= m || b.most.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(b.delay)
	if off >= int64(len(b.data)) {
		return 0, io.EOF
	}
	return copy(p, b.data[off:]), nil
}

func (b *slowBaseImage) Size() int64       { return int64(len(b.data)) }
func (b *slowBaseImage) Close() error      { return nil }
func (b *slowBaseImage) BaseImageKey() any { return nil }

// TestPipelinedReads checks that reads pipelined on one connection are
// served concurrently, that each reply carries its own request's data, and
// that a write sent after them is answered only after all of them, and is
// seen by a later read.
func TestPipelinedReads(t *testing.T) {
	const (
		pageSize = 4096
		numReads = 16
		delay    = 100 * time.Millisecond
	)
	data := make([]byte, pageSize*64)
	rand.Read(data)
	base := &slowBaseImage{data: data, delay: delay}
	srv := NewServer(func() (BaseImage, error) { return base, nil }, WithPageSize(pageSize), WithMaxMem(0))
	defer srv.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go srv.Serve(ln)

	c := newTestClient(t, ln.Addr().String())
	defer c.conn.Close()

	sendReq := func(typ uint16, handle, offset uint64, length uint32) {
		var req [28]byte
		binary.BigEndian.PutUint32(req[0:4], nbdRequestMagic)
		binary.BigEndian.PutUint16(req[6:8], typ)
		binary.BigEndian.PutUint64(req[8:16], handle)
		binary.BigEndian.PutUint64(req[16:24], offset)
		binary.BigEndian.PutUint32(req[24:28], length)
		if _, err := c.conn.Write(req[:]); err != nil {
			t.Fatal(err)
		}
	}
	readReply := func() (handle uint64, errCode uint32) {
		var reply [16]byte
		if _, err := io.ReadFull(c.conn, reply[:]); err != nil {
			t.Fatal(err)
		}
		if m := binary.BigEndian.Uint32(reply[0:4]); m != nbdReplyMagic {
			t.Fatalf("bad reply magic %#x", m)
		}
		return binary.BigEndian.Uint64(reply[8:16]), binary.BigEndian.Uint32(reply[4:8])
	}

	// Read pages in reverse order, so replies are likely to go out of order.
	pageOf := func(handle uint64) int64 { return int64(numReads - 1 - handle) }
	const writeHandle = numReads
	newData := bytes.Repeat([]byte{0xAB}, pageSize)

	t0 := time.Now()
	for h := uint64(0); h < numReads; h++ {
		sendReq(nbdCmdRead, h, uint64(pageOf(h)*pageSize), pageSize)
	}
	sendReq(nbdCmdWrite, writeHandle, 0, pageSize)
	if _, err := c.conn.Write(newData); err != nil {
		t.Fatal(err)
	}

	got := map[uint64]bool{}
	for range numReads + 1 {
		h, errCode := readReply()
		if errCode != 0 {
			t.Fatalf("handle %d: error %d", h, errCode)
		}
		if h == writeHandle {
			if len(got) != numReads {
				t.Fatalf("write answered after %d of %d reads", len(got), numReads)
			}
			continue
		}
		if h >= numReads || got[h] {
			t.Fatalf("unexpected or repeated handle %d", h)
		}
		got[h] = true
		buf := make([]byte, pageSize)
		if _, err := io.ReadFull(c.conn, buf); err != nil {
			t.Fatal(err)
		}
		off := pageOf(h) * pageSize
		if !bytes.Equal(buf, data[off:off+pageSize]) {
			t.Fatalf("handle %d: wrong data for page %d", h, pageOf(h))
		}
	}
	elapsed := time.Since(t0)
	if elapsed > numReads*delay/2 {
		t.Errorf("%d reads of %v each took %v; want them served concurrently", numReads, delay, elapsed)
	}
	if m := base.most.Load(); m < numReads/2 {
		t.Errorf("at most %d base image reads at once; want at least %d", m, numReads/2)
	}
	t.Logf("%d pipelined reads of %v each took %v, at most %d at once", numReads, delay, elapsed.Round(time.Millisecond), base.most.Load())

	// Page 0 now has the written data.
	if b := c.read(0, pageSize); !bytes.Equal(b, newData) {
		t.Fatal("read after write didn't see the write")
	}
}
