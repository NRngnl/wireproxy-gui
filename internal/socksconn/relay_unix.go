//go:build unix

package socksconn

import (
	"errors"
	"math"
	"net"
	"syscall"
)

func copyFromOS(dst, src *Conn, rawConn syscall.RawConn) {
	rw := newRelayWriter(dst)
	defer rw.close()
	var (
		bufPtr  *[]byte
		n       int
		readErr error
	)
	defer func() {
		if bufPtr != nil {
			tcpBufferPool.Put(bufPtr)
		}
	}()

	readFn := func(fd uintptr) bool {
		if fd > math.MaxInt {
			n = 0
			readErr = syscall.EBADF
			return true
		}
		if bufPtr == nil {
			bufPtr = tcpBufferPool.Get().(*[]byte)
		}
		for {
			rn, err := syscall.Read(int(fd), *bufPtr)
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				tcpBufferPool.Put(bufPtr)
				bufPtr = nil
				return false
			}
			if err != nil {
				n = 0
				readErr = err
				return true
			}
			n = rn
			readErr = nil
			return true
		}
	}

	for {
		err := src.idle.beforeRead(src.Conn)
		if err != nil {
			return
		}

		rawErr := rawConn.Read(readFn)
		if rawErr != nil {
			if isTimeoutError(rawErr) {
				retry, retryErr := src.idle.retryReadDeadline(src.Conn)
				if retryErr == nil && retry {
					continue
				}
			}
			return
		}
		if n > 0 {
			src.idle.recordActivity(src.idle.elapsedNs())

			writeErr := rw.write((*bufPtr)[:n])
			if writeErr != nil {
				return
			}
		}
		if readErr != nil || n == 0 {
			return
		}
	}
}

func readOSUDPReplies(
	rawConn syscall.RawConn,
	_ net.Conn,
	udpConn *UDPConn,
	headerCopy []byte,
	writeReply func([]byte) bool,
	onReadErr func(error),
) {
	hdrLen := len(headerCopy)
	var (
		bufPtr  *[]byte
		n       int
		readErr error
	)
	defer func() {
		if bufPtr != nil {
			udpBufferPool.Put(bufPtr)
		}
	}()

	readFn := func(fd uintptr) bool {
		if fd > math.MaxInt {
			n = 0
			readErr = syscall.EBADF
			return true
		}
		if bufPtr == nil {
			bufPtr = udpBufferPool.Get().(*[]byte)
			copy((*bufPtr)[:hdrLen], headerCopy)
		}
		for {
			rn, err := syscall.Read(int(fd), (*bufPtr)[hdrLen:])
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				udpBufferPool.Put(bufPtr)
				bufPtr = nil
				return false
			}
			if err != nil {
				n = 0
				readErr = err
				return true
			}
			n = rn
			readErr = nil
			return true
		}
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

		rawErr := rawConn.Read(readFn)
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
		if readErr != nil {
			onReadErr(readErr)
			return
		}
		if udpConn != nil {
			udpConn.idle.recordActivity(udpConn.idle.elapsedNs())
		}
		if !writeReply((*bufPtr)[:hdrLen+n]) {
			return
		}
	}
}
