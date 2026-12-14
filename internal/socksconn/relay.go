package socksconn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/waiter"
)

const tcpRelayBufferSize = 64 * 1024

var errGvisorTCPWrite = errors.New("gvisor tcp write")

var tcpBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, tcpRelayBufferSize)
		return &buf
	},
}

// RelayTCP copies bytes both ways between client and target with idle and drain bounds,
// half-closing where supported, and closes both connections when it returns.
func RelayTCP(ctx context.Context, client, target net.Conn, timeouts Timeouts) {
	relayTCP(ctx, client, target, timeouts, nil)
}

func relayTCP(ctx context.Context, client, target net.Conn, timeouts Timeouts, initialClientData []byte) {
	timeouts = timeouts.WithDefaults()

	wrappedClient := ensureTCPConn(client, timeouts.TCPIdle, timeouts.Drain)
	wrappedTarget := ensureTCPConn(target, timeouts.TCPIdle, timeouts.Drain)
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
		closeWriteOrClose(wrappedClient)
	})

	writeOK := true
	if len(initialClientData) > 0 {
		rw := newRelayWriter(wrappedTarget)
		err := rw.write(initialClientData)
		rw.close()
		writeOK = err == nil
	}
	if writeOK {
		copyTCP(wrappedTarget, wrappedClient)
	}
	closeWriteOrClose(wrappedTarget)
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
	dst        *Conn
	ep         tcpip.Endpoint
	wq         *waiter.Queue
	r          bytes.Reader
	registered bool
	waitEntry  waiter.Entry
	notifyCh   <-chan struct{}
	timer      *time.Timer
}

func newRelayWriter(dst *Conn) relayWriter {
	ep, wq, ok := gvisorTCPConn(dst.Conn)
	if !ok {
		return relayWriter{dst: dst}
	}
	return relayWriter{dst: dst, ep: ep, wq: wq}
}

func (rw *relayWriter) close() {
	if rw.registered {
		rw.wq.EventUnregister(&rw.waitEntry)
		rw.registered = false
	}
	if rw.timer != nil {
		rw.timer.Stop()
		rw.timer = nil
	}
}

func (rw *relayWriter) write(p []byte) error {
	if rw.ep == nil {
		_, err := rw.dst.Write(p)
		return err
	}
	if len(p) == 0 {
		return nil
	}
	if rw.dst.idle.readStopped() {
		return os.ErrDeadlineExceeded
	}

	rw.r.Reset(p)
	n, terr := rw.ep.Write(&rw.r, tcpip.WriteOptions{})
	if terr == nil && int(n) == len(p) {
		rw.dst.idle.recordActivity(rw.dst.idle.elapsedNs())
		return nil
	}

	written := int(n)
	startNs := rw.dst.idle.elapsedNs()
	if written > 0 {
		rw.dst.idle.recordActivity(startNs)
	}
	for {
		if terr != nil {
			if _, ok := terr.(*tcpip.ErrWouldBlock); !ok {
				return fmt.Errorf("%w: %s", errGvisorTCPWrite, terr.String())
			}
			if !rw.registered {
				const events = waiter.WritableEvents | waiter.EventErr | waiter.EventHUp
				rw.waitEntry, rw.notifyCh = waiter.NewChannelEntry(events)
				rw.wq.EventRegister(&rw.waitEntry)
				rw.registered = true
			} else {
				remaining, hasDeadline := rw.dst.idle.nextWriteWait(startNs)
				var timeoutCh <-chan time.Time
				var expired bool
				rw.timer, timeoutCh, expired = armIdleTimer(rw.timer, remaining, hasDeadline)
				if expired {
					return os.ErrDeadlineExceeded
				}

				select {
				case <-rw.notifyCh:
				case <-timeoutCh:
				}
			}
		} else if n == 0 {
			return io.ErrShortWrite
		}

		if written >= len(p) {
			return nil
		}
		rw.r.Reset(p[written:])
		n, terr = rw.ep.Write(&rw.r, tcpip.WriteOptions{})
		if n > 0 {
			written += int(n)
			startNs = rw.dst.idle.elapsedNs()
			rw.dst.idle.recordActivity(startNs)
		}
	}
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
	defer rw.close()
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
		var expired bool
		timer, timeoutCh, expired = armIdleTimer(timer, remaining, hasDeadline)
		if expired {
			return
		}

		select {
		case <-notifyCh:
		case <-timeoutCh:
		}
	}
}

func armIdleTimer(timer *time.Timer, remaining time.Duration, hasDeadline bool) (*time.Timer, <-chan time.Time, bool) {
	if !hasDeadline {
		if timer != nil {
			timer.Stop()
		}
		return timer, nil, false
	}
	if remaining <= 0 {
		return timer, nil, true
	}
	if timer == nil {
		timer = time.NewTimer(remaining)
	} else {
		timer.Reset(remaining)
	}
	return timer, timer.C, false
}

func closeWriteOrClose(wrapped *Conn) {
	if _, ok := unwrapConn(wrapped.Conn).(interface{ CloseWrite() error }); ok {
		_ = wrapped.CloseWrite()
		return
	}
	_ = wrapped.Close()
}
