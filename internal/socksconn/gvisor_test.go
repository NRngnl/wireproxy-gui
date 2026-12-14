package socksconn

import (
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

var errTestBufTooLarge = errors.New("buffer size not permitted")

type unwrapWrapper struct {
	net.Conn
}

func (w unwrapWrapper) Unwrap() net.Conn {
	return w.Conn
}

type cycleWrapper struct {
	net.Conn
}

func (w *cycleWrapper) Unwrap() net.Conn {
	return w
}

type tcpTuneRecorderConn struct {
	net.Conn
	mu        sync.Mutex
	noDelay   bool
	keepAlive bool
	period    time.Duration
}

func (c *tcpTuneRecorderConn) SetNoDelay(on bool) error {
	c.mu.Lock()
	c.noDelay = on
	c.mu.Unlock()
	return nil
}

func (c *tcpTuneRecorderConn) SetKeepAlive(on bool) error {
	c.mu.Lock()
	c.keepAlive = on
	c.mu.Unlock()
	return nil
}

func (c *tcpTuneRecorderConn) SetKeepAlivePeriod(d time.Duration) error {
	c.mu.Lock()
	c.period = d
	c.mu.Unlock()
	return nil
}

func TestWrapTCPEnablesKeepAliveAndNoDelayOnGvisorConn(t *testing.T) {
	s, addr := newGvisorStack(t)
	full := tcpip.FullAddress{NIC: 1, Addr: addr, Port: 8080}
	ln, err := gonet.ListenTCP(s, full, header.IPv4ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	raw, err := gonet.DialTCP(s, full, header.IPv4ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	epRaw, _, ok := GvisorEndpoint(raw)
	if !ok {
		t.Fatal("gonet endpoint not extractable")
	}
	epRaw.SocketOptions().SetDelayOption(true)
	epRaw.SocketOptions().SetQuickAck(false)

	wrapped := unwrapWrapper{unwrapWrapper{raw}}
	conn := WrapTCP(wrapped, IdleTimeout, DrainTimeout)
	defer conn.Close()

	ep, wq, ok := GvisorEndpoint(conn)
	if !ok || ep == nil || wq == nil {
		t.Fatal("gonet endpoint not extractable through wrappers")
	}
	if !ep.SocketOptions().GetKeepAlive() {
		t.Fatal("keepalive not enabled on wrapped gonet conn")
	}
	if ep.SocketOptions().GetDelayOption() {
		t.Fatal("TCP_NODELAY not enabled on wrapped gonet conn")
	}
	if !ep.SocketOptions().GetQuickAck() {
		t.Fatal("TCP_QUICKACK not enabled on wrapped gonet conn")
	}
	var idle tcpip.KeepaliveIdleOption
	terr := ep.GetSockOpt(&idle)
	if terr != nil {
		t.Fatal(terr)
	}
	if got := idle; got != tcpip.KeepaliveIdleOption(keepAlivePeriod) {
		t.Fatalf("idle = %v, want %v", got, keepAlivePeriod)
	}
}

func TestGvisorEndpointEdgeCasesAndTuneHelpers(t *testing.T) {
	if _, _, ok := GvisorEndpoint(nil); ok {
		t.Fatal("nil conn unexpectedly matched GvisorEndpoint")
	}
	if _, _, ok := GvisorEndpoint(&cycleWrapper{}); ok {
		t.Fatal("cycle wrapper unexpectedly matched GvisorEndpoint")
	}
	if _, _, ok := GvisorEndpoint(unwrapWrapper{Conn: nil}); ok {
		t.Fatal("nil inner wrapper unexpectedly matched GvisorEndpoint")
	}

	TuneTCPConn(nil)
	TuneUDPConn(nil)

	rec := &tcpTuneRecorderConn{}
	TuneTCPConn(unwrapWrapper{unwrapWrapper{rec}})
	if !rec.noDelay || !rec.keepAlive || rec.period != keepAlivePeriod {
		t.Fatalf("tuned = (noDelay=%v, keepAlive=%v, period=%v), want (true, true, %v)",
			rec.noDelay, rec.keepAlive, rec.period, keepAlivePeriod)
	}

	udpLn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udpLn.Close()
	TuneUDPConn(udpLn)
}

type udpBufferRecorderConn struct {
	net.PacketConn
	maxRead  int
	maxWrite int
	readTry  []int
	writeTry []int
	readSet  int
	writeSet int
}

func (c *udpBufferRecorderConn) SetReadBuffer(n int) error {
	c.readTry = append(c.readTry, n)
	if n > c.maxRead {
		return errTestBufTooLarge
	}
	c.readSet = n
	return nil
}

func (c *udpBufferRecorderConn) SetWriteBuffer(n int) error {
	c.writeTry = append(c.writeTry, n)
	if n > c.maxWrite {
		return errTestBufTooLarge
	}
	c.writeSet = n
	return nil
}

func TestTuneUDPConnBufferLadder(t *testing.T) {
	rec := &udpBufferRecorderConn{
		maxRead:  4 << 20,
		maxWrite: 2 << 20,
	}
	TuneUDPConn(rec)

	wantReadTry := []int{7 << 20, 4 << 20}
	wantWriteTry := []int{7 << 20, 4 << 20, 2 << 20}
	if !slices.Equal(rec.readTry, wantReadTry) || rec.readSet != 4<<20 {
		t.Fatalf("read ladder = (%v, set=%d), want (%v, %d)", rec.readTry, rec.readSet, wantReadTry, 4<<20)
	}
	if !slices.Equal(rec.writeTry, wantWriteTry) || rec.writeSet != 2<<20 {
		t.Fatalf("write ladder = (%v, set=%d), want (%v, %d)", rec.writeTry, rec.writeSet, wantWriteTry, 2<<20)
	}

	allFail := &udpBufferRecorderConn{}
	TuneUDPConn(allFail)
	if !slices.Equal(allFail.readTry, udpSocketBufferLadder[:]) {
		t.Fatalf("all-fail read tries = %v, want %v", allFail.readTry, udpSocketBufferLadder)
	}
	if !slices.Equal(allFail.writeTry, udpSocketBufferLadder[:]) {
		t.Fatalf("all-fail write tries = %v, want %v", allFail.writeTry, udpSocketBufferLadder)
	}
}
