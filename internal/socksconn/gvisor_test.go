package socksconn

import (
	"net"
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/loopback"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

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
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	defer func() {
		s.Close()
		s.Wait()
	}()
	if err := s.CreateNIC(1, loopback.New()); err != nil {
		t.Fatal(err)
	}
	addr := tcpip.AddrFrom4([4]byte{10, 0, 0, 1})
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          header.IPv4ProtocolNumber,
		AddressWithPrefix: addr.WithPrefix(),
	}, stack.AddressProperties{}); err != nil {
		t.Fatal(err)
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})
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
	if err := ep.GetSockOpt(&idle); err != nil {
		t.Fatal(err)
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
