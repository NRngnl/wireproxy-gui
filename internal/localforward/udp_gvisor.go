package localforward

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/waiter"
)

var (
	errGvisorRead = errors.New("gvisor udp read")
)

const gvisorReadBatch = 64

type udpSessionConn interface {
	Write([]byte) (int, error)
	Close() error
	readLoop(func([]byte)) error
}

type fallbackUDPConn struct {
	net.Conn
}

func (c fallbackUDPConn) readLoop(handle func([]byte)) error {
	bufPtr := replyBuffers.Get().(*[]byte)
	defer replyBuffers.Put(bufPtr)
	buf := *bufPtr
	for {
		n, err := c.Read(buf)
		if err != nil {
			return err
		}
		handle(buf[:n])
	}
}

func wrapUDPSession(raw net.Conn, idleTimeout time.Duration) udpSessionConn {
	if gc, ok := newGvisorUDPConn(raw, idleTimeout); ok {
		return gc
	}
	return fallbackUDPConn{Conn: socksconn.WrapUDP(raw, idleTimeout)}
}

type gvisorUDPConn struct {
	raw         *gonet.UDPConn
	ep          tcpip.Endpoint
	wq          *waiter.Queue
	idleTimeout time.Duration
	created     time.Time
	lastActive  atomic.Int64
	closed      atomic.Bool
	src         bytes.Reader
	dst         tcpip.SliceWriter
}

func newGvisorUDPConn(raw net.Conn, idleTimeout time.Duration) (*gvisorUDPConn, bool) {
	gc, ok := raw.(*gonet.UDPConn)
	if !ok {
		return nil, false
	}
	ep, wq, ok := socksconn.GvisorEndpoint(gc)
	if !ok {
		return nil, false
	}
	return &gvisorUDPConn{
		raw:         gc,
		ep:          ep,
		wq:          wq,
		idleTimeout: idleTimeout,
		created:     time.Now(),
	}, true
}

func (c *gvisorUDPConn) recordActivity() {
	c.lastActive.Store(int64(time.Since(c.created)))
}

func (c *gvisorUDPConn) idleRemaining(now time.Time) time.Duration {
	return time.Duration(c.lastActive.Load()) + c.idleTimeout - now.Sub(c.created)
}

// NOTE: Write is not safe for concurrent use; serveUDP hands the single writer role from the dialing goroutine
// to the read loop under the session mutex.
func (c *gvisorUDPConn) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	c.src.Reset(p)
	sent, terr := c.ep.Write(&c.src, tcpip.WriteOptions{})
	c.src.Reset(nil)
	if terr == nil {
		c.recordActivity()
		return int(sent), nil
	}
	n, err := c.raw.Write(p)
	if err != nil {
		if c.closed.Load() {
			return n, net.ErrClosed
		}
		return n, err
	}
	c.recordActivity()
	return n, nil
}

func (c *gvisorUDPConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return c.raw.Close()
}

func (c *gvisorUDPConn) readLoop(handle func([]byte)) error {
	const events = waiter.ReadableEvents | waiter.EventErr | waiter.EventHUp
	waitEntry, notifyCh := waiter.NewChannelEntry(events)
	c.wq.EventRegister(&waitEntry)
	defer c.wq.EventUnregister(&waitEntry)

	var timer *time.Timer
	var timeoutCh <-chan time.Time
	if c.idleTimeout > 0 {
		timer = time.NewTimer(c.idleTimeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	for {
		if c.ep.Readiness(events) == 0 {
			select {
			case <-notifyCh:
				continue
			case <-timeoutCh:
				if remaining := c.idleRemaining(time.Now()); remaining > 0 {
					timer.Reset(remaining)
					continue
				}
				return os.ErrDeadlineExceeded
			}
		}
		err := c.drain(handle)
		if err != nil {
			return err
		}
	}
}

func (c *gvisorUDPConn) drain(handle func([]byte)) error {
	bufPtr := replyBuffers.Get().(*[]byte)
	read, err := c.readBatch(*bufPtr, handle)
	c.dst = nil
	replyBuffers.Put(bufPtr)
	if read > 0 {
		c.recordActivity()
	}
	return err
}

func (c *gvisorUDPConn) readBatch(buf []byte, handle func([]byte)) (int, error) {
	for read := range gvisorReadBatch {
		c.dst = buf
		res, terr := c.ep.Read(&c.dst, tcpip.ReadOptions{})
		if terr != nil {
			switch terr.(type) {
			case *tcpip.ErrWouldBlock:
				return read, nil
			case *tcpip.ErrClosedForReceive:
				return read, io.EOF
			}
			return read, fmt.Errorf("%w: %s", errGvisorRead, terr.String())
		}
		handle(buf[:res.Count])
	}
	return gvisorReadBatch, nil
}
