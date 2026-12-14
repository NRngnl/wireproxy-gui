package socksconn

import (
	"context"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	socks5 "github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/statute"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/loopback"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const benchChunk = 32 * 1024

type nopConn struct{}

func (nopConn) Read(b []byte) (int, error)         { return len(b), nil }
func (nopConn) Write(b []byte) (int, error)        { return len(b), nil }
func (nopConn) Close() error                       { return nil }
func (nopConn) LocalAddr() net.Addr                { return nil }
func (nopConn) RemoteAddr() net.Addr               { return nil }
func (nopConn) SetDeadline(_ time.Time) error      { return nil }
func (nopConn) SetReadDeadline(_ time.Time) error  { return nil }
func (nopConn) SetWriteDeadline(_ time.Time) error { return nil }

type nopListener struct{}

func (nopListener) Accept() (net.Conn, error) { return nopConn{}, nil }
func (nopListener) Close() error              { return nil }
func (nopListener) Addr() net.Addr            { return &net.TCPAddr{} }

type benchPairer struct {
	ln   net.Listener
	dial func() (net.Conn, error)
}

func (p benchPairer) pair(tb testing.TB) (net.Conn, net.Conn) {
	tb.Helper()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := p.ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- c
	}()
	client, err := p.dial()
	if err != nil {
		tb.Fatal(err)
	}
	server, ok := <-accepted
	if !ok {
		tb.Fatal("accept failed")
	}
	return client, server
}

func newOSPairer(tb testing.TB) benchPairer {
	tb.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = ln.Close() })
	addr := ln.Addr().String()
	return benchPairer{ln: ln, dial: func() (net.Conn, error) {
		return (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
	}}
}

func newGvisorStack(tb testing.TB) (*stack.Stack, tcpip.Address) {
	tb.Helper()
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	tb.Cleanup(func() {
		s.Close()
		s.Wait()
	})
	err := s.CreateNIC(1, loopback.New())
	if err != nil {
		tb.Fatal(err)
	}
	addr := tcpip.AddrFrom4([4]byte{10, 0, 0, 1})
	err = s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          header.IPv4ProtocolNumber,
		AddressWithPrefix: addr.WithPrefix(),
	}, stack.AddressProperties{})
	if err != nil {
		tb.Fatal(err)
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})
	return s, addr
}

func newGvisorPairer(tb testing.TB, s *stack.Stack, addr tcpip.Address, port uint16) benchPairer {
	tb.Helper()
	full := tcpip.FullAddress{NIC: 1, Addr: addr, Port: port}
	ln, err := gonet.ListenTCP(s, full, header.IPv4ProtocolNumber)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = ln.Close() })
	return benchPairer{ln: ln, dial: func() (net.Conn, error) {
		return gonet.DialTCP(s, full, header.IPv4ProtocolNumber)
	}}
}

func benchmarkRelayThroughput(b *testing.B, p benchPairer) {
	b.Helper()
	clientApp, clientRelay := p.pair(b)
	targetRelay, targetApp := p.pair(b)

	ctx, cancel := context.WithCancel(context.Background())
	relayDone := make(chan struct{})
	go func() {
		RelayTCP(ctx, clientRelay, targetRelay, Timeouts{})
		close(relayDone)
	}()

	received := make(chan int64, 1)
	go func() {
		n, _ := io.Copy(io.Discard, targetApp)
		received <- n
	}()

	chunk := make([]byte, benchChunk)
	b.SetBytes(benchChunk)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, err := clientApp.Write(chunk)
		if err != nil {
			b.Fatal(err)
		}
	}
	_ = clientApp.(interface{ CloseWrite() error }).CloseWrite()
	got := <-received
	b.StopTimer()
	if got != int64(b.N)*benchChunk {
		b.Fatalf("received %d bytes, want %d", got, int64(b.N)*benchChunk)
	}
	cancel()
	<-relayDone
	_ = clientApp.Close()
	_ = targetApp.Close()
}

func BenchmarkRelayTCPThroughputOS(b *testing.B) {
	benchmarkRelayThroughput(b, newOSPairer(b))
}

func BenchmarkRelayTCPThroughputGvisor(b *testing.B) {
	s, addr := newGvisorStack(b)
	benchmarkRelayThroughput(b, newGvisorPairer(b, s, addr, 8080))
}

func BenchmarkRelayTCPSetupPipe(b *testing.B) {
	msg := []byte("x")
	buf := make([]byte, 1)
	b.ReportAllocs()
	for range b.N {
		clientApp, clientRelay := net.Pipe()
		targetRelay, targetApp := net.Pipe()
		done := make(chan struct{})
		go func() {
			RelayTCP(context.Background(), clientRelay, targetRelay, Timeouts{})
			close(done)
		}()
		_, err := clientApp.Write(msg)
		if err != nil {
			b.Fatal(err)
		}
		_, err = io.ReadFull(targetApp, buf)
		if err != nil {
			b.Fatal(err)
		}
		_ = clientApp.Close()
		_ = targetApp.Close()
		<-done
	}
}

func BenchmarkConnReadWrite(b *testing.B) {
	conn := WrapTCP(nopConn{}, IdleTimeout, DrainTimeout)
	buf := make([]byte, 512)
	b.ReportAllocs()
	for range b.N {
		_, _ = conn.Read(buf)
		_, _ = conn.Write(buf)
	}
}

func BenchmarkConnReadWriteParallel(b *testing.B) {
	conn := WrapTCP(nopConn{}, IdleTimeout, DrainTimeout)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		buf := make([]byte, 512)
		for pb.Next() {
			_, _ = conn.Read(buf)
			_, _ = conn.Write(buf)
		}
	})
}

func BenchmarkUDPConnReadWrite(b *testing.B) {
	conn := WrapUDP(nopConn{}, UDPIdleTimeout)
	buf := make([]byte, 512)
	b.ReportAllocs()
	for range b.N {
		_, _ = conn.Read(buf)
		_, _ = conn.Write(buf)
	}
}

func BenchmarkWrapListenerAcceptClose(b *testing.B) {
	ln := WrapListener(nopListener{}, IdleTimeout, DrainTimeout)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			c, err := ln.Accept()
			if err != nil {
				b.Error(err)
				return
			}
			_ = c.Close()
		}
	})
}

func BenchmarkDialContext(b *testing.B) {
	parent := b.Context()
	b.Run("same", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_, cancel := DialContext(parent, parent, DialTimeout)
			cancel()
		}
	})
	b.Run("distinct", func(b *testing.B) {
		req := b.Context()
		b.ReportAllocs()
		for range b.N {
			_, cancel := DialContext(parent, req, DialTimeout)
			cancel()
		}
	})
}

type chanWriter chan []byte

func (w chanWriter) Write(p []byte) (int, error) {
	w <- append([]byte(nil), p...)
	return len(p), nil
}

func BenchmarkAssociateUDPEcho(b *testing.B) {
	ctx := b.Context()

	echo, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	defer echo.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, readErr := echo.ReadFromUDPAddrPort(buf)
			if readErr != nil {
				return
			}
			_, _ = echo.WriteToUDPAddrPort(buf[:n], addr)
		}
	}()

	var dialer net.Dialer
	handle := AssociateHandler(ctx, dialer.DialContext, nil)
	ctrlReader, ctrlWriter := io.Pipe()
	replies := make(chanWriter, 4)
	handlerDone := make(chan struct{})
	go func() {
		_ = handle(ctx, replies, &socks5.Request{
			LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)},
			DestAddr:  &statute.AddrSpec{IP: net.IPv4zero, AddrType: statute.ATYPIPv4},
			Reader:    ctrlReader,
		})
		close(handlerDone)
	}()
	reply := <-replies
	if len(reply) < 10 || reply[1] != statute.RepSuccess {
		b.Fatalf("associate reply = %v", reply)
	}
	bindPort := int(reply[8])<<8 | int(reply[9])
	client, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: bindPort})
	if err != nil {
		b.Fatal(err)
	}
	defer client.Close()

	echoPort := echo.LocalAddr().(*net.UDPAddr).Port
	pkt := make([]byte, 10+512)
	copy(pkt, []byte{0, 0, 0, statute.ATYPIPv4, 127, 0, 0, 1, byte(echoPort >> 8), byte(echoPort)})
	in := make([]byte, 2048)
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))

	_, err = client.Write(pkt)
	if err != nil {
		b.Fatal(err)
	}
	n, readErr := client.Read(in)
	if readErr != nil || n != len(pkt) {
		b.Fatalf("warmup reply = (%d, %v), want (%d, nil)", n, readErr, len(pkt))
	}

	b.SetBytes(512)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, err = client.Write(pkt)
		if err != nil {
			b.Fatal(err)
		}
		n, readErr := client.Read(in)
		if readErr != nil {
			b.Fatal(readErr)
		}
		if n != len(pkt) {
			b.Fatalf("reply len = %d, want %d", n, len(pkt))
		}
	}
	b.StopTimer()
	_ = ctrlWriter.Close()
	<-handlerDone
}

func resetLinger(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
}

func benchmarkIdleRelayMemory(b *testing.B, makePairer func(testing.TB) benchPairer, relays int) {
	b.Helper()
	var heapPerRelay, stackPerRelay float64
	for range b.N {
		heap, stk := measureIdleRelays(b, makePairer, relays)
		heapPerRelay += heap
		stackPerRelay += stk
	}
	b.ReportMetric(heapPerRelay/float64(b.N), "heapB/relay")
	b.ReportMetric(stackPerRelay/float64(b.N), "stackB/relay")
}

func measureIdleRelays(b *testing.B, makePairer func(testing.TB) benchPairer, relays int) (float64, float64) {
	b.Helper()
	b.StopTimer()
	p := makePairer(b)
	apps := make([]net.Conn, 0, 2*relays)
	relayConns := make([][2]net.Conn, 0, relays)
	for range relays {
		clientApp, clientRelay := p.pair(b)
		targetRelay, targetApp := p.pair(b)
		apps = append(apps, clientApp, targetApp)
		relayConns = append(relayConns, [2]net.Conn{clientRelay, targetRelay})
	}

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	b.StartTimer()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, rc := range relayConns {
		wg.Go(func() {
			RelayTCP(ctx, rc[0], rc[1], Timeouts{})
		})
	}
	msg := []byte("ping")
	buf := make([]byte, len(msg))
	for i := 0; i < len(apps); i += 2 {
		_, err := apps[i].Write(msg)
		if err != nil {
			b.Fatal(err)
		}
		_, err = io.ReadFull(apps[i+1], buf)
		if err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	time.Sleep(30 * time.Millisecond)
	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	for _, c := range apps {
		resetLinger(c)
	}
	for _, rc := range relayConns {
		resetLinger(rc[0])
		resetLinger(rc[1])
	}
	cancel()
	wg.Wait()
	for _, c := range apps {
		_ = c.Close()
	}
	b.StartTimer()

	heap := float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / float64(relays)
	stk := float64(int64(after.StackInuse)-int64(before.StackInuse)) / float64(relays)
	return heap, stk
}

func BenchmarkIdleRelayMemoryOS(b *testing.B) {
	p := newOSPairer(b)
	benchmarkIdleRelayMemory(b, func(testing.TB) benchPairer { return p }, 250)
}

func BenchmarkIdleRelayMemoryGvisor(b *testing.B) {
	s, addr := newGvisorStack(b)
	p := newGvisorPairer(b, s, addr, 8081)
	benchmarkIdleRelayMemory(b, func(testing.TB) benchPairer { return p }, 500)
}

func BenchmarkIdleAssociateMemoryGvisor(b *testing.B) {
	const targets = 200
	var heapPerTarget float64
	for range b.N {
		b.StopTimer()
		s, addr := newGvisorStack(b)
		ctx, cancel := context.WithCancel(context.Background())

		dialFn := func(_ context.Context, _, dst string) (net.Conn, error) {
			_, portStr, err := net.SplitHostPort(dst)
			if err != nil {
				return nil, err
			}
			var port uint16
			for i := range len(portStr) {
				port = port*10 + uint16(portStr[i]-'0')
			}
			return gonet.DialUDP(s, nil, &tcpip.FullAddress{NIC: 1, Addr: addr, Port: port}, header.IPv4ProtocolNumber)
		}

		handle := AssociateHandler(ctx, dialFn, nil)
		ctrlReader, ctrlWriter := io.Pipe()
		replies := make(chanWriter, 4)
		handlerDone := make(chan struct{})
		go func() {
			_ = handle(ctx, replies, &socks5.Request{
				LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)},
				DestAddr:  &statute.AddrSpec{IP: net.IPv4zero, AddrType: statute.ATYPIPv4},
				Reader:    ctrlReader,
			})
			close(handlerDone)
		}()
		reply := <-replies
		bindPort := int(reply[8])<<8 | int(reply[9])
		client, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: bindPort})
		if err != nil {
			b.Fatal(err)
		}

		listeners := make([]*gonet.UDPConn, 0, targets)
		for i := range targets {
			port := uint16(20000 + i)
			ln, lErr := gonet.DialUDP(s, &tcpip.FullAddress{NIC: 1, Addr: addr, Port: port}, nil, header.IPv4ProtocolNumber)
			if lErr != nil {
				b.Fatal(lErr)
			}
			listeners = append(listeners, ln)
		}

		runtime.GC()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		b.StartTimer()
		pkt := []byte{0, 0, 0, statute.ATYPIPv4, 10, 0, 0, 1, 0, 0, 'x'}
		recv := make([]byte, 16)
		for i := range targets {
			port := uint16(20000 + i)
			pkt[8] = byte(port >> 8)
			pkt[9] = byte(port)
			_, wErr := client.Write(pkt)
			if wErr != nil {
				b.Fatal(wErr)
			}
			_ = listeners[i].SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _, rErr := listeners[i].ReadFrom(recv)
			if rErr != nil {
				b.Fatal(rErr)
			}
		}
		b.StopTimer()
		time.Sleep(30 * time.Millisecond)
		runtime.GC()
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)

		heapPerTarget += float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / float64(targets)

		_ = client.Close()
		_ = ctrlWriter.Close()
		<-handlerDone
		cancel()
		for _, ln := range listeners {
			_ = ln.Close()
		}
		b.StartTimer()
	}
	b.ReportMetric(heapPerTarget/float64(b.N), "heapB/target")
}
