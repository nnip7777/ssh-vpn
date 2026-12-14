package channel

import (
	"bytes"
	"io"
	"testing"

	"github.com/nnip7777/ssh-vpn/internal/protocol"
	"go.uber.org/zap"
)

type fakePipe struct {
	rd *bytes.Reader
	wr *bytes.Buffer
}

func (f *fakePipe) Read(p []byte) (int, error)  { return f.rd.Read(p) }
func (f *fakePipe) Write(p []byte) (int, error) { return f.wr.Write(p) }
func (f *fakePipe) Close() error                { return nil }

type nopReader struct{ io.Reader }

func (nopReader) Close() error { return nil }

type nopWriter struct{ io.Writer }

func (nopWriter) Close() error { return nil }

// chunkReader feeds data in awkward-sized chunks — simulates the SSH stream
// splitting frame bytes.
type chunkReader struct {
	data []byte
	pos  int
	ch   int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := c.ch
	if n > len(p) {
		n = len(p)
	}
	if c.pos+n > len(c.data) {
		n = len(c.data) - c.pos
	}
	copy(p, c.data[c.pos:c.pos+n])
	c.pos += n
	return n, nil
}

func TestWriteFramesAndReadRestores(t *testing.T) {
	pipe := &fakePipe{rd: bytes.NewReader(nil), wr: &bytes.Buffer{}}
	ch := NewChannel(7, ChannelWrite, pipe, pipe, zap.NewNop())

	payload := []byte("hello-ip-packet")
	n, err := ch.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("write: n=%d err=%v", n, err)
	}

	pkt, err := protocol.ReadPacket(bytes.NewReader(pipe.wr.Bytes()))
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if pkt.MsgType != protocol.MsgData {
		t.Fatalf("msg type %d", pkt.MsgType)
	}
	if !bytes.Equal(pkt.Data, payload) {
		t.Fatalf("payload mismatch: %q", pkt.Data)
	}
	if pkt.Length != uint32(len(payload)) {
		t.Fatalf("length %d", pkt.Length)
	}
}

func TestReadReassemblesChunkedStream(t *testing.T) {
	// Two back-to-back frames delivered in3-byte chunks: Read must return
	// EXACTLY one payload per call (no coalescing, no truncation).
	var wire bytes.Buffer
	for _, pl := range [][]byte{[]byte("packet-one"), []byte("pk2")} {
		tmp := &fakePipe{rd: bytes.NewReader(nil), wr: &wire}
		c := NewChannel(1, ChannelRead, nopReader{bytes.NewReader(nil)}, tmp, zap.NewNop())
		if _, err := c.Write(pl); err != nil {
			t.Fatal(err)
		}
	}
	ch := NewChannel(1, ChannelRead, nopReader{&chunkReader{data: wire.Bytes(), ch: 3}}, nopWriter{io.Discard}, zap.NewNop())

	buf := make([]byte, 64)
	n1, err := ch.Read(buf)
	if err != nil || string(buf[:n1]) != "packet-one" {
		t.Fatalf("first read: %q err=%v", buf[:n1], err)
	}
	n2, err := ch.Read(buf)
	if err != nil || string(buf[:n2]) != "pk2" {
		t.Fatalf("second read: %q err=%v", buf[:n2], err)
	}
}

func TestWriteShortFails(t *testing.T) {
	w := &shortWriter{limit: 4}
	ch := NewChannel(1, ChannelWrite, nopReader{bytes.NewReader(nil)}, nopWriter{w}, zap.NewNop())
	n, err := ch.Write(make([]byte, 100)) // framed =112 bytes, only4 fit
	if err == nil || n != 0 {
		t.Fatalf("want error and n=0, got n=%d err=%v", n, err)
	}
}

type shortWriter struct{ limit int }

func (s *shortWriter) Write(p []byte) (int, error) {
	if len(p) <= s.limit {
		return len(p), nil
	}
	return s.limit, io.ErrShortWrite
}

func TestHashPacketFlow(t *testing.T) {
	mk := func(proto byte, src, dst [4]byte, ports ...uint16) []byte {
		p := make([]byte, 20)
		p[0] = 0x45
		p[9] = proto
		copy(p[12:16], src[:])
		copy(p[16:20], dst[:])
		if len(ports) == 2 {
			p = append(p, byte(ports[0]>>8), byte(ports[0]), byte(ports[1]>>8), byte(ports[1]))
		}
		return p
	}
	a1 := mk(6, [4]byte{1, 2, 3, 4}, [4]byte{5, 6, 7, 8}, 1000, 443)
	a2 := mk(6, [4]byte{1, 2, 3, 4}, [4]byte{5, 6, 7, 8}, 1000, 443)
	b := mk(6, [4]byte{9, 9, 9, 9}, [4]byte{5, 6, 7, 8}, 1000, 443)
	// Same IPs, different source port → different flow (parallel speedtest conns).
	c := mk(6, [4]byte{1, 2, 3, 4}, [4]byte{5, 6, 7, 8}, 2000, 443)
	h1, ok := HashPacketFlow(a1)
	h2, _ := HashPacketFlow(a2)
	hb, _ := HashPacketFlow(b)
	hc, _ := HashPacketFlow(c)
	if !ok || h1 != h2 {
		t.Fatalf("same flow must hash equal: %d %d ok=%v", h1, h2, ok)
	}
	if h1 == hb {
		t.Fatalf("different flows must differ")
	}
	if h1 == hc {
		t.Fatalf("same IPs different ports must differ (5-tuple)")
	}
	if _, ok := HashPacketFlow([]byte("not ip")); ok {
		t.Fatal("non-IP must return false")
	}
}

func TestPickWritePinsFlow(t *testing.T) {
	m := NewManager(2, 4, 1, 2, 0.8, 0.2, 0, 0, zap.NewNop())
	for i := 0; i < 3; i++ {
		m.AddChannel(NewChannel(uint16(i), ChannelWrite, nopReader{bytes.NewReader(nil)}, nopWriter{io.Discard}, zap.NewNop()))
	}
	flow := uint32(42)
	first := m.PickWrite(flow)
	if first == nil {
		t.Fatal("no channel picked")
	}
	for i := 0; i < 10; i++ {
		if got := m.PickWrite(flow); got != first {
			t.Fatalf("flow pinned to different channel: %p != %p", got, first)
		}
	}
}
