//go:build unix

package socksconn

import (
	"errors"
	"math"
	"net"
	"syscall"
)

func readNonBlockingFD(fd uintptr, buf []byte) (int, bool, error) {
	if fd > math.MaxInt {
		return 0, false, syscall.EBADF
	}
	for {
		n, err := syscall.Read(int(fd), buf)
		if err == nil {
			return n, false, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
			return 0, true, nil
		}
		return 0, false, err
	}
}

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
		if bufPtr == nil {
			bufPtr = tcpBufferPool.Get().(*[]byte)
		}
		rn, again, err := readNonBlockingFD(fd, *bufPtr)
		if again {
			tcpBufferPool.Put(bufPtr)
			bufPtr = nil
			return false
		}
		n, readErr = rn, err
		return true
	}

	for {
		err := src.idle.beforeRead(src.Conn)
		if err != nil {
			return
		}

		rawErr := rawConn.Read(readFn)
		if rawErr != nil {
			retry, retryErr := src.idle.shouldRetryRead(src.Conn, rawErr)
			if retryErr == nil && retry {
				continue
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
		if bufPtr == nil {
			bufPtr = udpBufferPool.Get().(*[]byte)
			copy((*bufPtr)[:hdrLen], headerCopy)
		}
		rn, again, err := readNonBlockingFD(fd, (*bufPtr)[hdrLen:])
		if again {
			udpBufferPool.Put(bufPtr)
			bufPtr = nil
			return false
		}
		n, readErr = rn, err
		return true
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
				retry, err := udpConn.handleReadTimeout(deadlineNs, rawErr)
				if retry {
					continue
				}
				rawErr = err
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
