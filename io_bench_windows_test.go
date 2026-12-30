//go:build windows

package pinnerlockfree

import (
	"io"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"testing"
	"time"
)

type tcpWorker struct {
	conn    net.Conn
	sendBuf []byte
	recvBuf []byte
}

func tcpEchoBench(b *testing.B, bufSize int, sharedBufSpan bool) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}

	var srvWG sync.WaitGroup
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			srvWG.Add(1)
			go func(conn net.Conn) {
				defer srvWG.Done()
				defer conn.Close()
				buf := make([]byte, bufSize)
				for {
					n, err := conn.Read(buf)
					if err != nil {
						return
					}
					if _, err := conn.Write(buf[:n]); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	// Pre-create one TCP connection and buffer pair per P outside the timed
	// region so dial/handshake/teardown latency is not included in ns/op.
	procs := runtime.GOMAXPROCS(0)
	var preBufs [][]byte
	if sharedBufSpan {
		preBufs = make([][]byte, procs*2)
		for i := range preBufs {
			preBufs[i] = make([]byte, bufSize)
		}
	}

	workers := make(chan *tcpWorker, procs)
	allWorkers := make([]*tcpWorker, 0, procs)
	var extraMu sync.Mutex

	makeWorker := func(sendBuf, recvBuf []byte) (*tcpWorker, error) {
		c, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			return nil, err
		}
		for i := range sendBuf {
			sendBuf[i] = 'a'
		}
		return &tcpWorker{conn: c, sendBuf: sendBuf, recvBuf: recvBuf}, nil
	}

	for i := range procs {
		var sbuf, rbuf []byte
		if sharedBufSpan {
			sbuf, rbuf = preBufs[i*2], preBufs[i*2+1]
		} else {
			sbuf, rbuf = make([]byte, bufSize), make([]byte, bufSize)
		}
		w, err := makeWorker(sbuf, rbuf)
		if err != nil {
			for _, prev := range allWorkers {
				_ = prev.conn.Close()
			}
			_ = ln.Close()
			srvWG.Wait()
			b.Fatalf("pre-dial %d: %v", i, err)
		}
		allWorkers = append(allWorkers, w)
		workers <- w
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var w *tcpWorker
		var owned bool
		select {
		case w = <-workers:
		default:
			var err error
			w, err = makeWorker(make([]byte, bufSize), make([]byte, bufSize))
			if err != nil {
				b.Errorf("dial: %v", err)
				return
			}
			owned = true
			extraMu.Lock()
			allWorkers = append(allWorkers, w)
			extraMu.Unlock()
		}
		defer func() {
			if !owned {
				workers <- w
			}
		}()

		for pb.Next() {
			if _, err := w.conn.Write(w.sendBuf); err != nil {
				b.Errorf("write: %v", err)
				return
			}
			if _, err := io.ReadFull(w.conn, w.recvBuf); err != nil {
				b.Errorf("read: %v", err)
				return
			}
		}
	})
	b.StopTimer()

	for _, w := range allWorkers {
		if tc, ok := w.conn.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = w.conn.Close()
	}
	_ = ln.Close()
	srvWG.Wait()
}

func BenchmarkTCPEcho64B(b *testing.B)       { tcpEchoBench(b, 64, false) }
func BenchmarkTCPEcho64BShared(b *testing.B) { tcpEchoBench(b, 64, true) }
func BenchmarkTCPEcho4KB(b *testing.B)       { tcpEchoBench(b, 4096, false) }

type udpWorker struct {
	a, c    *net.UDPConn
	aAddr   netip.AddrPort
	cAddr   netip.AddrPort
	sendBuf []byte
	recvBuf []byte
}

func newUDPWorker() (*udpWorker, error) {
	a, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		_ = a.Close()
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Minute)
	_ = a.SetDeadline(deadline)
	_ = c.SetDeadline(deadline)
	aAddr := a.LocalAddr().(*net.UDPAddr).AddrPort()
	cAddr := c.LocalAddr().(*net.UDPAddr).AddrPort()
	return &udpWorker{
		a:       a,
		c:       c,
		aAddr:   aAddr,
		cAddr:   cAddr,
		sendBuf: make([]byte, 64),
		recvBuf: make([]byte, 64),
	}, nil
}

// BenchmarkUDPEcho64B uses a pre-opened loopback UDP socket pair per parallel
// worker (via ReadFromUDPAddrPort / WriteToUDPAddrPort to avoid per-datagram
// net.Addr allocations) so concurrent overlapped WSASendTo/WSARecvFrom calls
// exercise internal/poll pinning without single-socket fdmu serialization.
func BenchmarkUDPEcho64B(b *testing.B) {
	procs := runtime.GOMAXPROCS(0)
	workers := make(chan *udpWorker, procs)
	allWorkers := make([]*udpWorker, 0, procs)
	var extraMu sync.Mutex

	for i := range procs {
		w, err := newUDPWorker()
		if err != nil {
			for _, prev := range allWorkers {
				_ = prev.a.Close()
				_ = prev.c.Close()
			}
			b.Fatalf("pre-listen udp %d: %v", i, err)
		}
		allWorkers = append(allWorkers, w)
		workers <- w
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var w *udpWorker
		var owned bool
		select {
		case w = <-workers:
		default:
			var err error
			w, err = newUDPWorker()
			if err != nil {
				b.Errorf("listen udp: %v", err)
				return
			}
			owned = true
			extraMu.Lock()
			allWorkers = append(allWorkers, w)
			extraMu.Unlock()
		}
		defer func() {
			if !owned {
				workers <- w
			}
		}()

		for pb.Next() {
			if _, err := w.a.WriteToUDPAddrPort(w.sendBuf, w.cAddr); err != nil {
				b.Errorf("writeTo: %v", err)
				return
			}
			if _, _, err := w.c.ReadFromUDPAddrPort(w.recvBuf); err != nil {
				b.Errorf("readFrom: %v", err)
				return
			}
			if _, err := w.c.WriteToUDPAddrPort(w.sendBuf, w.aAddr); err != nil {
				b.Errorf("writeTo back: %v", err)
				return
			}
			if _, _, err := w.a.ReadFromUDPAddrPort(w.recvBuf); err != nil {
				b.Errorf("readFrom back: %v", err)
				return
			}
		}
	})
	b.StopTimer()

	for _, w := range allWorkers {
		_ = w.a.Close()
		_ = w.c.Close()
	}
}
