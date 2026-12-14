//go:build windows

package socksconn

import (
	"net"
	"syscall"
)

type readWaiter struct {
	ready bool
}

func (w *readWaiter) wait(uintptr) bool {
	if w.ready {
		return true
	}
	w.ready = true
	return false
}

func copyFromOS(dst, src *Conn, rawConn syscall.RawConn) {
	rw := newRelayWriter(dst)
	defer rw.close()

	var waiter readWaiter
	waitFn := waiter.wait

	for {
		err := src.idle.beforeRead(src.Conn)
		if err != nil {
			return
		}
		waiter.ready = false

		rawErr := rawConn.Read(waitFn)
		if rawErr != nil {
			retry, retryErr := src.idle.shouldRetryRead(src.Conn, rawErr)
			if retryErr == nil && retry {
				continue
			}
			return
		}

		bufPtr := tcpBufferPool.Get().(*[]byte)
		n, readErr := src.Read(*bufPtr)
		if n > 0 {
			writeErr := rw.write((*bufPtr)[:n])
			tcpBufferPool.Put(bufPtr)
			if writeErr != nil {
				return
			}
		} else {
			tcpBufferPool.Put(bufPtr)
		}
		if readErr != nil {
			return
		}
	}
}

func readOSUDPReplies(
	rawConn syscall.RawConn,
	conn net.Conn,
	udpConn *UDPConn,
	headerCopy []byte,
	writeReply func([]byte) bool,
	onReadErr func(error),
) {
	hdrLen := len(headerCopy)
	var waiter readWaiter
	waitFn := waiter.wait

	for {
		var deadlineNs int64
		if udpConn != nil {
			err := udpConn.idle.beforeRead(udpConn.Conn)
			if err != nil {
				onReadErr(err)
				return
			}
			deadlineNs = udpConn.idle.readDeadlineNs.Load()
		}
		waiter.ready = false

		rawErr := rawConn.Read(waitFn)
		if rawErr != nil {
			if udpConn != nil {
				retry, err := udpConn.handleReadTimeout(deadlineNs, rawErr)
				if retry {
					continue
				}
				rawErr = err
			}
			onReadErr(rawErr)
			return
		}

		bufPtr := udpBufferPool.Get().(*[]byte)
		replyBuf := *bufPtr
		rn, readErr := conn.Read(replyBuf[hdrLen:])
		if rn > 0 || readErr == nil {
			copy(replyBuf[:hdrLen], headerCopy)
			ok := writeReply(replyBuf[:hdrLen+rn])
			udpBufferPool.Put(bufPtr)
			if !ok {
				return
			}
		} else {
			udpBufferPool.Put(bufPtr)
		}
		if readErr != nil {
			onReadErr(readErr)
			return
		}
	}
}
