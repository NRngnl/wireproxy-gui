package socksconn

import (
	"net"
	"reflect"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/waiter"
)

const maxUnwrapDepth = 8

var (
	tcpipEndpointType = reflect.TypeFor[tcpip.Endpoint]()
	waiterQueueType   = reflect.TypeFor[*waiter.Queue]()

	udpSocketBufferLadder = [...]int{
		7 << 20,
		4 << 20,
		2 << 20,
		1 << 20,
	}
)

func unwrapConn(conn net.Conn) net.Conn {
	for range maxUnwrapDepth {
		u, ok := conn.(interface{ Unwrap() net.Conn })
		if !ok {
			break
		}
		inner := u.Unwrap()
		if inner == nil || inner == conn {
			break
		}
		conn = inner
	}
	return conn
}

// GvisorEndpoint returns the gVisor endpoint and waiter queue behind a
// *gonet.TCPConn or *gonet.UDPConn, unwrapping any net.Conn wrappers that
// implement Unwrap() net.Conn.
func GvisorEndpoint(conn net.Conn) (tcpip.Endpoint, *waiter.Queue, bool) {
	if conn == nil {
		return nil, nil, false
	}
	conn = unwrapConn(conn)
	switch conn.(type) {
	case *gonet.TCPConn, *gonet.UDPConn:
	default:
		return nil, nil, false
	}
	v := reflect.ValueOf(conn)
	if v.IsNil() {
		return nil, nil, false
	}
	v = v.Elem()
	epField := v.FieldByName("ep")
	wqField := v.FieldByName("wq")
	if !epField.IsValid() || !wqField.IsValid() || !epField.CanAddr() || !wqField.CanAddr() {
		return nil, nil, false
	}
	if epField.Type() != tcpipEndpointType || wqField.Type() != waiterQueueType {
		return nil, nil, false
	}
	epVal := reflect.NewAt(tcpipEndpointType, epField.Addr().UnsafePointer()).Elem()
	wqVal := reflect.NewAt(waiterQueueType, wqField.Addr().UnsafePointer()).Elem()
	ep, ok := reflect.TypeAssert[tcpip.Endpoint](epVal)
	if !ok || ep == nil {
		return nil, nil, false
	}
	wq, ok := reflect.TypeAssert[*waiter.Queue](wqVal)
	if !ok || wq == nil {
		return nil, nil, false
	}
	return ep, wq, true
}

// TuneTCPConn enables low-latency TCP options (TCP_NODELAY, gVisor QuickAck)
// and TCP keepalive on conn, unwrapping any net.Conn wrappers that implement
// Unwrap() net.Conn.
func TuneTCPConn(conn net.Conn) {
	if conn == nil {
		return
	}
	if ep, _, ok := GvisorEndpoint(conn); ok {
		_ = ep.SetSockOpt(new(tcpip.KeepaliveIdleOption(keepAlivePeriod)))
		_ = ep.SetSockOpt(new(tcpip.KeepaliveIntervalOption(keepAlivePeriod)))
		opts := ep.SocketOptions()
		opts.SetKeepAlive(true)
		opts.SetDelayOption(false)
		opts.SetQuickAck(true)
		return
	}

	var noDelayDone, keepAliveDone, keepAlivePeriodDone bool
	cur := conn
	for range maxUnwrapDepth + 1 {
		if !noDelayDone {
			if nd, ok := cur.(interface{ SetNoDelay(bool) error }); ok {
				_ = nd.SetNoDelay(true)
				noDelayDone = true
			}
		}
		if !keepAliveDone {
			if ka, ok := cur.(interface{ SetKeepAlive(bool) error }); ok {
				_ = ka.SetKeepAlive(true)
				keepAliveDone = true
			}
		}
		if !keepAlivePeriodDone {
			if kp, ok := cur.(interface{ SetKeepAlivePeriod(time.Duration) error }); ok {
				_ = kp.SetKeepAlivePeriod(keepAlivePeriod)
				keepAlivePeriodDone = true
			}
		}
		if noDelayDone && keepAliveDone && keepAlivePeriodDone {
			return
		}
		u, ok := cur.(interface{ Unwrap() net.Conn })
		if !ok {
			return
		}
		next := u.Unwrap()
		if next == nil || next == cur {
			return
		}
		cur = next
	}
}

// TuneUDPConn applies best-effort socket buffer sizing to conn for
// high-throughput UDP relays, stepping down from 7 MiB to 1 MiB independently
// for read and write buffers.
func TuneUDPConn(conn net.PacketConn) {
	if conn == nil {
		return
	}
	if rb, ok := conn.(interface{ SetReadBuffer(int) error }); ok {
		for _, size := range udpSocketBufferLadder {
			if rb.SetReadBuffer(size) == nil {
				break
			}
		}
	}
	if wb, ok := conn.(interface{ SetWriteBuffer(int) error }); ok {
		for _, size := range udpSocketBufferLadder {
			if wb.SetWriteBuffer(size) == nil {
				break
			}
		}
	}
}
