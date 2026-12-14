//go:build !unix && !windows

package socksconn

import (
	"net"
	"syscall"
)

func copyFromOS(dst, src *Conn, _ syscall.RawConn) {
	copyPooled(dst, src)
}

func readOSUDPReplies(
	_ syscall.RawConn,
	conn net.Conn,
	_ *UDPConn,
	headerCopy []byte,
	writeReply func([]byte) bool,
	onReadErr func(error),
) {
	readFallbackUDPReplies(conn, headerCopy, writeReply, onReadErr)
}
