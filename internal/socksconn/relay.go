package socksconn

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/waiter"
)

var tcpBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, BufferSize)
		return &buf
	},
}

// RelayTCP copies bytes both ways between client and target with idle and drain bounds,
// half-closing where supported, and closes both connections when it returns.
func RelayTCP(ctx context.Context, client, target net.Conn, timeouts Timeouts) {
	timeouts = timeouts.WithDefaults()

	wrappedClient := wrapTCPConn(client, timeouts.TCPIdle, timeouts.Drain)
	wrappedTarget := wrapTCPConn(target, timeouts.TCPIdle, timeouts.Drain)
	defer wrappedClient.Close()
	defer wrappedTarget.Close()

	if ctx != nil && ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() {
			_ = wrappedClient.Close()
			_ = wrappedTarget.Close()
		})
		defer stop()
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		copyTCP(wrappedClient, wrappedTarget)
		closeWriteOrClose(wrappedClient, client)
	})
	copyTCP(wrappedTarget, wrappedClient)
	closeWriteOrClose(wrappedTarget, target)
	wg.Wait()
}

func copyTCP(dst, src *Conn) {
	if ep, wq, ok := gvisorTCPConn(src.Conn); ok {
		copyFromGvisor(dst, src, ep, wq)
		return
	}
	if rawConn, ok := osTCPConn(src.Conn); ok {
		copyFromOS(dst, src, rawConn)
		return
	}
	copyPooled(dst, src)
}

func gvisorTCPConn(conn net.Conn) (tcpip.Endpoint, *waiter.Queue, bool) {
	if _, ok := unwrapConn(conn).(*gonet.TCPConn); !ok {
		return nil, nil, false
	}
	return GvisorEndpoint(conn)
}

func osTCPConn(conn net.Conn) (syscall.RawConn, bool) {
	tc, ok := unwrapConn(conn).(*net.TCPConn)
	if !ok {
		return nil, false
	}

	raw, err := tc.SyscallConn()
	if err != nil {
		return nil, false
	}
	return raw, true
}

func copyPooled(dst io.Writer, src io.Reader) {
	bufPtr := tcpBufferPool.Get().(*[]byte)
	defer tcpBufferPool.Put(bufPtr)
	_, _ = io.CopyBuffer(dst, src, *bufPtr)
}

type relayWriter struct {
	dst *Conn
	ep  tcpip.Endpoint
	r   bytes.Reader
}

func newRelayWriter(dst *Conn) relayWriter {
	ep, _, ok := gvisorTCPConn(dst.Conn)
	if !ok {
		return relayWriter{dst: dst}
	}
	return relayWriter{dst: dst, ep: ep}
}

func (rw *relayWriter) write(p []byte) error {
	if rw.ep == nil {
		_, err := rw.dst.Write(p)
		return err
	}
	_, err := rw.dst.idle.beforeWrite(rw.dst.Conn)
	if err != nil {
		return err
	}
	rw.r.Reset(p)
	n, terr := rw.ep.Write(&rw.r, tcpip.WriteOptions{})
	if terr == nil && int(n) == len(p) {
		return rw.dst.idle.afterWrite(rw.dst.Conn)
	}
	if n > 0 {
		rw.dst.idle.recordActivity(rw.dst.idle.elapsedNs())
	}
	_, err = rw.dst.Write(p[n:])
	return err
}

func copyFromGvisor(dst, src *Conn, ep tcpip.Endpoint, wq *waiter.Queue) {
	const events = waiter.ReadableEvents | waiter.EventErr | waiter.EventHUp
	waitEntry, notifyCh := waiter.NewChannelEntry(events)
	wq.EventRegister(&waitEntry)
	defer wq.EventUnregister(&waitEntry)

	src.idle.setWakeCh(notifyCh)
	defer src.idle.setWakeCh(nil)
	src.idle.ensureActivity()

	rw := newRelayWriter(dst)
	var (
		bufPtr    *[]byte
		w         tcpip.SliceWriter
		timer     *time.Timer
		timeoutCh <-chan time.Time
	)
	defer func() {
		if bufPtr != nil {
			tcpBufferPool.Put(bufPtr)
		}
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		if src.idle.readStopped() {
			return
		}
		if bufPtr != nil || ep.Readiness(events) != 0 {
			if bufPtr == nil {
				bufPtr = tcpBufferPool.Get().(*[]byte)
			}
			w = *bufPtr
			res, terr := ep.Read(&w, tcpip.ReadOptions{})
			if terr == nil {
				if res.Count > 0 {
					ep.ModerateRecvBuf(res.Count)
					src.idle.recordActivity(src.idle.elapsedNs())

					writeErr := rw.write((*bufPtr)[:res.Count])
					if writeErr != nil {
						return
					}
				}
				continue
			}
			if _, ok := terr.(*tcpip.ErrWouldBlock); ok {
				tcpBufferPool.Put(bufPtr)
				bufPtr = nil
			} else {
				return
			}
		}

		remaining, hasDeadline := src.idle.nextReadWait()
		if hasDeadline {
			if remaining <= 0 {
				return
			}
			if timer == nil {
				timer = time.NewTimer(remaining)
			} else {
				timer.Reset(remaining)
			}
			timeoutCh = timer.C
		} else {
			if timer != nil {
				timer.Stop()
			}
			timeoutCh = nil
		}

		select {
		case <-notifyCh:
		case <-timeoutCh:
		}
	}
}

func closeWriteOrClose(wrapped *Conn, raw net.Conn) {
	if _, ok := unwrapConn(raw).(interface{ CloseWrite() error }); ok {
		_ = wrapped.CloseWrite()
		return
	}
	if _, ok := raw.(interface{ CloseWrite() error }); ok {
		_ = wrapped.CloseWrite()
		return
	}
	_ = wrapped.Close()
}
