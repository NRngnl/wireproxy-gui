//go:build windows

package socksconn

import (
	"net"
	"syscall"
)

func copyFromOS(dst, src *Conn, rawConn syscall.RawConn) {
	rw := newRelayWriter(dst)
	defer rw.close()

	var ready bool
	waitFn := func(uintptr) bool {
		if ready {
			return true
		}
		ready = true
		return false
	}

	for {
		err := src.idle.beforeRead(src.Conn)
		if err != nil {
			return
		}
		ready = false

		rawErr := rawConn.Read(waitFn)
		if rawErr != nil {
			if isTimeoutError(rawErr) {
				retry, retryErr := src.idle.retryReadDeadline(src.Conn)
				if retryErr == nil && retry {
					continue
				}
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
	var ready bool
	waitFn := func(uintptr) bool {
		if ready {
			return true
		}
		ready = true
		return false
	}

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
		ready = false

		rawErr := rawConn.Read(waitFn)
		if rawErr != nil {
			if udpConn != nil {
				nowNs := udpConn.idle.elapsedNs()
				if deadlineNs != 0 && nowNs >= deadlineNs && isTimeoutError(rawErr) {
					retry, retryErr := udpConn.idle.retryReadDeadline(udpConn.Conn)
					if retryErr != nil {
						onReadErr(retryErr)
						return
					}
					if retry {
						continue
					}
					onReadErr(normalizeUDPIdleTimeout(rawErr))
					return
				}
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
