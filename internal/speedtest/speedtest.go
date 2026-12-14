package speedtest

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Protocol on a plain TCP connection (framed like the VPN data path):
//   client → server: "SPD1" | uint8 dir | uint64 size
//   dir=1 (download): server → client  size bytes, then uint64 ack
//   dir=2 (upload):   client → server  size bytes, then uint64 ack
// Magic distinguishes us from random scanners.

const (
	magic     = "SPD1"
	DirDown   = uint8(1)
	DirUp     = uint8(2)
	headerLen = 4 + 1 + 8
)

// Server accepts test connections. Shared by raw (public) and tunnel listeners.
func Serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleServer(conn)
	}
}

func handleServer(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(120 * time.Second))
	hdr := make([]byte, headerLen)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return
	}
	if string(hdr[0:4]) != magic {
		return
	}
	dir := hdr[4]
	size := binary.BigEndian.Uint64(hdr[5:13])
	buf := make([]byte, 32*1024)
	var moved uint64
	switch dir {
	case DirDown:
		// server sends `size` bytes
		remain := size
		for remain > 0 {
			n := uint64(len(buf))
			if n > remain {
				n = remain
			}
			if _, err := c.Write(buf[:n]); err != nil {
				return
			}
			remain -= n
			moved += n
		}
	case DirUp:
		// server reads `size` bytes
		remain := size
		for remain > 0 {
			n := int64(len(buf))
			if uint64(n) > remain {
				n = int64(remain)
			}
			r, err := c.Read(buf[:n])
			if err != nil {
				return
			}
			remain -= uint64(r)
			moved += uint64(r)
		}
	default:
		return
	}
	ack := make([]byte, 8)
	binary.BigEndian.PutUint64(ack, moved)
	_, _ = c.Write(ack)
}

// Result of one direction.
type Result struct {
	Dir     string  `json:"dir"` // "down" | "up"
	Bytes   uint64  `json:"bytes"`
	Seconds float64 `json:"seconds"`
	Mbps    float64 `json:"mbps"`
	Conns   int     `json:"conns"`
	Target  string  `json:"target"`
	Err     string  `json:"error,omitempty"`
}

func runOne(target string, dir uint8, size uint64) Result {
	name := "down"
	if dir == DirUp {
		name = "up"
	}
	res := Result{Dir: name, Bytes: size, Target: target, Conns: 1}
	c, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		res.Err = err.Error()
		return res
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(60 * time.Second))

	hdr := make([]byte, headerLen)
	copy(hdr[0:4], magic)
	hdr[4] = dir
	binary.BigEndian.PutUint64(hdr[5:13], size)
	if _, err := c.Write(hdr); err != nil {
		res.Err = err.Error()
		return res
	}

	start := time.Now()
	var moved uint64
	buf := make([]byte, 64*1024)
	remain := size
	for remain > 0 {
		n := int64(len(buf))
		if uint64(n) > remain {
			n = int64(remain)
		}
		if dir == DirDown {
			r, err := c.Read(buf[:n])
			if err != nil && moved == 0 {
				res.Err = err.Error()
				return res
			}
			if r == 0 {
				break
			}
			remain -= uint64(r)
			moved += uint64(r)
		} else {
			w, err := c.Write(buf[:n])
			if err != nil {
				if moved == 0 {
					res.Err = err.Error()
					return res
				}
				break
			}
			remain -= uint64(w)
			moved += uint64(w)
		}
	}
	// ack (server reports what it moved; for up we already know)
	ack := make([]byte, 8)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if dir == DirDown {
		if _, err := io.ReadFull(c, ack); err == nil {
			if a := binary.BigEndian.Uint64(ack); a > 0 {
				moved = a
			}
		}
	}
	elapsed := time.Since(start).Seconds()
	if elapsed <= 0 {
		elapsed = 0.001
	}
	res.Bytes = moved
	res.Seconds = elapsed
	res.Mbps = float64(moved) * 8 / elapsed / 1e6
	return res
}

// Run parallel test: `conns` connections, each transferring `perConn` bytes
// per direction. Returns aggregate down and up results.
func Run(target string, conns int, perConn uint64) (down, up Result) {
	if conns < 1 {
		conns = 1
	}
	if perConn == 0 {
		perConn = 16 << 20 //16 MiB per connection
	}
	var (
		mu     sync.Mutex
		totalD uint64
		totalU uint64
		errD   string
		errU   string
	)
	// Phase1: download
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < conns; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := runOne(target, DirDown, perConn)
			mu.Lock()
			totalD += r.Bytes
			if r.Err != "" && errD == "" {
				errD = r.Err
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	downSecs := time.Since(start).Seconds()
	if downSecs <= 0 {
		downSecs = 0.001
	}
	// Phase2: upload
	upStart := time.Now()
	var wu sync.WaitGroup
	for i := 0; i < conns; i++ {
		wu.Add(1)
		go func() {
			defer wu.Done()
			r := runOne(target, DirUp, perConn)
			mu.Lock()
			totalU += r.Bytes
			if r.Err != "" && errU == "" {
				errU = r.Err
			}
			mu.Unlock()
		}()
	}
	wu.Wait()
	upSecs := time.Since(upStart).Seconds()
	if upSecs <= 0 {
		upSecs = 0.001
	}
	down = Result{
		Dir: "down", Bytes: totalD, Conns: conns, Target: target,
		Seconds: downSecs, Mbps: float64(totalD) * 8 / downSecs / 1e6, Err: errD,
	}
	up = Result{
		Dir: "up", Bytes: totalU, Conns: conns, Target: target,
		Seconds: upSecs, Mbps: float64(totalU) * 8 / upSecs / 1e6, Err: errU,
	}
	return down, up
}

// Format for human-readable line.
func (r Result) String() string {
	if r.Err != "" {
		return fmt.Sprintf("%s ERROR %s", r.Dir, r.Err)
	}
	return fmt.Sprintf("%s %.2f Mbps (%.1f MB in %.2fs, %d conns → %s)",
		r.Dir, r.Mbps, float64(r.Bytes)/1e6, r.Seconds, r.Conns, r.Target)
}
