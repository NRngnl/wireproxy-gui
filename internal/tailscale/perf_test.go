package tailscale

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/link/loopback"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

const benchPeerCount = 200

func benchStatus(active bool) *ipnstate.Status {
	routes := views.SliceOf([]netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")})
	status := &ipnstate.Status{
		Self: &ipnstate.PeerStatus{DNSName: "self.tail.ts.net.", TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.1")}},
		Peer: make(map[key.NodePublic]*ipnstate.PeerStatus, benchPeerCount),
	}
	for i := range benchPeerCount {
		peer := &ipnstate.PeerStatus{
			DNSName:      "peer-" + strconv.Itoa(i) + ".tail.ts.net.",
			TailscaleIPs: []netip.Addr{netip.AddrFrom4([4]byte{100, 64, byte(1 + i/250), byte(2 + i%250)})},
			Online:       true,
			Active:       active,
			CurAddr:      "192.0.2.1:41641",
			LastWrite:    time.Now(),
		}
		if i == benchPeerCount-1 {
			peer.PrimaryRoutes = &routes
		}
		status.Peer[key.NewNode().Public()] = peer
	}
	return status
}

type benchWatchNode struct {
	tsNode
	initial chan func(*ipnstate.Status)
	conn    net.Conn
}

func (n *benchWatchNode) WatchPeers(ctx context.Context, initial func(*ipnstate.Status), _ func()) error {
	n.initial <- initial
	<-ctx.Done()
	return ctx.Err()
}

func (n *benchWatchNode) DialUserspace(context.Context, string, netip.AddrPort) (net.Conn, error) {
	return n.conn, nil
}

type nopConn struct{ net.Conn }

func (nopConn) Write(p []byte) (int, error) { return len(p), nil }
func (nopConn) Close() error                { return nil }

type countingStatusClient struct {
	status *ipnstate.Status
	calls  atomic.Int64
}

func (c *countingStatusClient) GetPrefs(context.Context) (*ipn.Prefs, error) {
	return &ipn.Prefs{}, nil
}

func (c *countingStatusClient) EditPrefs(context.Context, *ipn.MaskedPrefs) (*ipn.Prefs, error) {
	return &ipn.Prefs{}, nil
}

func (c *countingStatusClient) Status(context.Context) (*ipnstate.Status, error) {
	c.calls.Add(1)
	return c.status, nil
}

func newBenchPeerView(b *testing.B, status *ipnstate.Status) (*peerView, *benchWatchNode, *countingStatusClient) {
	b.Helper()
	client := &countingStatusClient{status: status}
	node := &benchWatchNode{initial: make(chan func(*ipnstate.Status), 1), conn: nopConn{}}
	ctx, cancel := context.WithCancel(context.Background())
	view := newPeerView(ctx, node, client, nil)
	(<-node.initial)(status)
	b.Cleanup(func() {
		cancel()
		view.wait()
	})
	return view, node, client
}

func BenchmarkPeerViewResolve(b *testing.B) {
	status := benchStatus(true)
	view, _, _ := newBenchPeerView(b, status)
	ctx := context.Background()
	for _, host := range []string{"peer-150", "peer-150.tail.ts.net", "100.64.1.2", "192.0.2.77"} {
		b.Run(host, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, err := view.resolve(ctx, host)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkTargetPath(b *testing.B) {
	status := benchStatus(true)
	b.ReportAllocs()
	for b.Loop() {
		if targetPath(status, "peer-150:22").Kind != connection.PeerPathDirect {
			b.Fatal("unknown path")
		}
	}
}

func BenchmarkDialTailnetKickBurst(b *testing.B) {
	status := benchStatus(true)
	view, node, client := newBenchPeerView(b, status)
	ctx := context.Background()
	before := client.calls.Load()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			conn, err := dialTailnet(ctx, node, view, "tcp", "peer-150:22")
			if err != nil {
				b.Fatal(err)
			}
			_ = conn.Close()
		}
	})
	b.StopTimer()
	time.Sleep(50 * time.Millisecond)
	b.ReportMetric(float64(client.calls.Load()-before)*10000/float64(b.N), "status-rpcs/10k-dials")
}

func TestDialTailnetSkipsKickForActivePeerAndCoalescesBursts(t *testing.T) {
	status := benchStatus(true)
	client := &countingStatusClient{status: status}
	node := &benchWatchNode{initial: make(chan func(*ipnstate.Status), 1), conn: nopConn{}}
	ctx, cancel := context.WithCancel(t.Context())
	view := newPeerView(ctx, node, client, nil)
	defer view.wait()
	defer cancel()
	(<-node.initial)(status)

	for range 1000 {
		conn, err := dialTailnet(t.Context(), node, view, "tcp", "peer-150:22")
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
	}
	time.Sleep(20 * time.Millisecond)
	if got := client.calls.Load(); got != 0 {
		t.Fatalf("dials to an active peer made %d Status calls, want 0", got)
	}

	for range 10000 {
		view.kick()
	}
	time.Sleep(50 * time.Millisecond)
	if got := client.calls.Load(); got < 1 || got > 2 {
		t.Fatalf("10000 kicks made %d Status calls, want 1 or 2", got)
	}
}

func BenchmarkRelayUDPForward(b *testing.B) {
	fwdConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		b.Fatal(err)
	}
	defer fwdConn.Close()
	targetConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		b.Fatal(err)
	}
	defer targetConn.Close()
	sourceConn, err := net.DialUDP("udp", nil, fwdConn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		b.Fatal(err)
	}
	defer sourceConn.Close()

	runner := NewRunner()
	rule := profile.PortForward{Protocol: profile.PortForwardUDP, TargetAddr: targetConn.LocalAddr().String()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runner.relayUDPForward(ctx, nil, fwdConn, rule, "bench", "bench")
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	payload := make([]byte, 1200)
	buf := make([]byte, 2048)
	exchange := func() {
		_, err := sourceConn.Write(payload)
		if err != nil {
			b.Fatal(err)
		}
		_ = targetConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _, err = targetConn.ReadFromUDPAddrPort(buf)
		if err != nil {
			b.Fatal(err)
		}
	}
	exchange()
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		exchange()
	}
}

func newGvisorLoopback(t testing.TB) (*stack.Stack, tcpip.FullAddress) {
	t.Helper()
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	t.Cleanup(func() {
		s.Close()
		s.Wait()
	})
	if s.CreateNIC(1, loopback.New()) != nil {
		t.Fatal("create NIC")
	}
	addr := tcpip.AddrFromSlice(netip.MustParseAddr("127.0.0.1").AsSlice())
	if s.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: addr.WithPrefix()}, stack.AddressProperties{}) != nil {
		t.Fatal("add address")
	}
	s.SetRouteTable([]tcpip.Route{{Destination: addr.WithPrefix().Subnet(), NIC: 1}})
	return s, tcpip.FullAddress{NIC: 1, Addr: addr, Port: 8080}
}

func TestRunSocks5EnablesGvisorKeepAliveAndNoDelay(t *testing.T) {
	s, remote := newGvisorLoopback(t)
	ln, err := gonet.ListenTCP(s, remote, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var serverWG sync.WaitGroup
	defer serverWG.Wait()
	serverWG.Go(func() {
		c, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		_, _ = io.Copy(io.Discard, c)
		_ = c.Close()
	})

	dialed := make(chan *gonet.TCPConn, 1)
	node := &fakeTSNode{dialFunc: func(ctx context.Context, _, _ string) (net.Conn, error) {
		c, dialErr := gonet.DialContextTCP(ctx, s, remote, ipv4.ProtocolNumber)
		if dialErr != nil {
			return nil, dialErr
		}
		dialed <- c
		return c, nil
	}}
	runner := NewRunner()
	listener := newPipeListener()
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- runner.runSocks5(ctx, profile.Profile{}, node, listener) }()

	conn := listener.Dial()
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = conn.Write([]byte{0x05, 0x01, 0x00, 0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, 0x1f, 0x90})
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadFull(conn, make([]byte, 12))
	if err != nil {
		t.Fatal(err)
	}
	c := <-dialed
	ep, _, ok := socksconn.GvisorEndpoint(c)
	if !ok {
		t.Fatal("no gVisor endpoint")
	}
	if !ep.SocketOptions().GetKeepAlive() {
		t.Error("gVisor TCP keepalive is disabled on the SOCKS5 tailnet connection")
	}
	var idle tcpip.KeepaliveIdleOption
	if ep.GetSockOpt(&idle) != nil || time.Duration(idle) > 45*time.Second {
		t.Errorf("keepalive idle = %v, want at most magicsock's 45s session timeout", time.Duration(idle))
	}
	if ep.SocketOptions().GetDelayOption() {
		t.Error("Nagle is enabled on the SOCKS5 tailnet connection")
	}
	cancel()
	_ = conn.Close()
	_ = listener.Close()
	err = <-errCh
	if err != nil && !errors.Is(err, net.ErrClosed) {
		t.Fatalf("runSocks5 error = %v", err)
	}
}
