package socksconn

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	socks5 "github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/statute"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

var (
	errTestConnRefused  = errors.New("dial tcp 127.0.0.1:1: connect: connection refused")
	errTestNetUnreach   = errors.New("dial tcp 198.51.100.1:80: connect: network is unreachable")
	errTestHostUnreach  = errors.New("dial tcp 198.51.100.1:80: i/o timeout")
	errTestUnknownLocal = errors.New("custom local addr")
)

type customAddr string

func (a customAddr) Network() string { return "custom" }
func (a customAddr) String() string  { return string(a) }

type customLocalAddrConn struct {
	net.Conn
	local net.Addr
}

func (c customLocalAddrConn) LocalAddr() net.Addr { return c.local }
func (c customLocalAddrConn) Unwrap() net.Conn    { return c.Conn }

func startTestSocks5Server(
	ctx context.Context,
	t *testing.T,
	timeouts Timeouts,
	dial func(context.Context, string, *socks5.Request) (net.Conn, error),
) (string, func()) {
	t.Helper()
	var lc net.ListenConfig
	rawLn, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	timeouts = timeouts.WithDefaults()
	wrappedLn := WrapListener(rawLn, timeouts.TCPIdle, timeouts.Drain)
	stop := context.AfterFunc(ctx, func() {
		_ = wrappedLn.Close()
	})
	srv := socks5.NewServer(
		socks5.WithConnectHandle(ConnectHandler(ctx, dial, timeouts)),
	)
	done := make(chan struct{})
	go func() {
		_ = srv.Serve(wrappedLn)
		close(done)
	}()
	cleanup := func() {
		stop()
		_ = wrappedLn.Close()
		<-done
	}
	t.Cleanup(cleanup)
	return rawLn.Addr().String(), cleanup
}

func socks5ConnectRequestIPv4(ip4 []byte, port int) []byte {
	return []byte{
		statute.VersionSocks5, statute.CommandConnect, 0x00, statute.ATYPIPv4,
		ip4[0], ip4[1], ip4[2], ip4[3],
		byte(port >> 8), byte(port),
	}
}

func TestConnectHandlerPipelinedClientDataAndBidirectionalRelay(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var lc net.ListenConfig
	echoLn, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()

	go func() {
		for {
			c, acceptErr := echoLn.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()

	var dialer net.Dialer
	timeouts := Timeouts{Dial: 2 * time.Second, TCPIdle: 2 * time.Second, Drain: time.Second}
	proxyAddr, _ := startTestSocks5Server(ctx, t, timeouts, func(reqCtx context.Context, addr string, _ *socks5.Request) (net.Conn, error) {
		c, dialErr := dialer.DialContext(reqCtx, "tcp", addr)
		if dialErr != nil {
			return nil, dialErr
		}
		return WrapTCP(c, timeouts.TCPIdle, timeouts.Drain), nil
	})

	client, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))

	echoAddr := echoLn.Addr().(*net.TCPAddr)
	pipelined := []byte("GET /pipelined HTTP/1.1\r\nHost: example.com\r\n\r\n")

	var wire bytes.Buffer
	wire.Write([]byte{statute.VersionSocks5, 0x01, statute.MethodNoAuth})
	wire.Write(socks5ConnectRequestIPv4(echoAddr.IP.To4(), echoAddr.Port))
	wire.Write(pipelined)

	_, err = client.Write(wire.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	greeting := make([]byte, 2)
	_, err = io.ReadFull(client, greeting)
	if err != nil {
		t.Fatal(err)
	}
	if greeting[0] != statute.VersionSocks5 || greeting[1] != statute.MethodNoAuth {
		t.Fatalf("greeting = %x, want 0500", greeting)
	}

	reply := make([]byte, 10)
	_, err = io.ReadFull(client, reply)
	if err != nil {
		t.Fatal(err)
	}
	if reply[0] != statute.VersionSocks5 || reply[1] != statute.RepSuccess {
		t.Fatalf("reply = %x, want success", reply)
	}

	gotPipelined := make([]byte, len(pipelined))
	_, err = io.ReadFull(client, gotPipelined)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotPipelined, pipelined) {
		t.Fatalf("pipelined echo = %q, want %q", gotPipelined, pipelined)
	}

	followUp := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	writeDone := make(chan error, 1)
	go func() {
		_, wErr := client.Write(followUp)
		if wErr == nil {
			wErr = client.(*net.TCPConn).CloseWrite()
		}
		writeDone <- wErr
	}()

	gotFollowUp, err := io.ReadAll(client)
	if err != nil {
		t.Fatal(err)
	}
	wErr := <-writeDone
	if wErr != nil {
		t.Fatal(wErr)
	}
	if !bytes.Equal(gotFollowUp, followUp) {
		t.Fatalf("follow-up len = %d, want %d", len(gotFollowUp), len(followUp))
	}
}

func TestConnectHandlerReplyMappingAndLocalAddrFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cases := []struct {
		name     string
		dialErr  error
		nilConn  bool
		local    net.Addr
		wantCode uint8
	}{
		{
			name:     "connection refused",
			dialErr:  errTestConnRefused,
			wantCode: statute.RepConnectionRefused,
		},
		{
			name:     "network unreachable",
			dialErr:  errTestNetUnreach,
			wantCode: statute.RepNetworkUnreachable,
		},
		{
			name:     "host unreachable default",
			dialErr:  errTestHostUnreach,
			wantCode: statute.RepHostUnreachable,
		},
		{
			name:     "nil target conn",
			nilConn:  true,
			wantCode: statute.RepServerFailure,
		},
		{
			name:     "non-tcp local addr falls back to 0.0.0.0:0",
			local:    customAddr(errTestUnknownLocal.Error()),
			wantCode: statute.RepSuccess,
		},
		{
			name:     "nil local addr falls back to 0.0.0.0:0",
			local:    nil,
			wantCode: statute.RepSuccess,
		},
		{
			name:     "tcp addr with nil ip falls back to 0.0.0.0:0",
			local:    &net.TCPAddr{IP: nil, Port: 1234},
			wantCode: statute.RepSuccess,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var peer net.Conn
			timeouts := Timeouts{Dial: time.Second, TCPIdle: time.Second, Drain: time.Second}
			proxyAddr, _ := startTestSocks5Server(ctx, t, timeouts, func(_ context.Context, _ string, _ *socks5.Request) (net.Conn, error) {
				if tc.dialErr != nil {
					return nil, tc.dialErr
				}
				if tc.nilConn {
					return nil, nil
				}
				a, b := net.Pipe()
				peer = b
				return customLocalAddrConn{Conn: a, local: tc.local}, nil
			})
			defer func() {
				if peer != nil {
					_ = peer.Close()
				}
			}()

			var dialer net.Dialer
			client, err := dialer.DialContext(ctx, "tcp", proxyAddr)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			_ = client.SetDeadline(time.Now().Add(2 * time.Second))

			req := append([]byte{statute.VersionSocks5, 0x01, statute.MethodNoAuth},
				socks5ConnectRequestIPv4([]byte{127, 0, 0, 1}, 80)...)
			_, err = client.Write(req)
			if err != nil {
				t.Fatal(err)
			}

			buf := make([]byte, 12)
			_, err = io.ReadFull(client, buf)
			if err != nil {
				t.Fatal(err)
			}
			if buf[3] != tc.wantCode {
				t.Fatalf("reply code = %d, want %d (full=%x)", buf[3], tc.wantCode, buf)
			}
			if tc.wantCode == statute.RepSuccess {
				if buf[5] != statute.ATYPIPv4 || !bytes.Equal(buf[6:12], []byte{0, 0, 0, 0, 0, 0}) {
					t.Fatalf("fallback bind addr = %x, want 0.0.0.0:0", buf[5:12])
				}
			}
		})
	}
}

func TestConnectHandlerSurvivesRequestContextCancelAfterDial(t *testing.T) {
	parentCtx, parentCancel := context.WithCancel(t.Context())
	defer parentCancel()

	cApp, cRel := newLoopbackTCPPair(t)
	tRel, tApp := newLoopbackTCPPair(t)
	defer cApp.Close()
	defer tApp.Close()

	reqCtx, reqCancel := context.WithCancel(parentCtx)
	timeouts := Timeouts{Dial: time.Second, TCPIdle: time.Second, Drain: time.Second}
	handler := ConnectHandler(parentCtx, func(dialCtx context.Context, _ string, _ *socks5.Request) (net.Conn, error) {
		defer reqCancel()
		if dialCtx.Err() != nil {
			return nil, dialCtx.Err()
		}
		return WrapTCP(tRel, timeouts.TCPIdle, timeouts.Drain), nil
	}, timeouts)

	wrappedClient := WrapTCP(cRel, timeouts.TCPIdle, timeouts.Drain)
	done := make(chan error, 1)
	go func() {
		done <- handler(reqCtx, wrappedClient, &socks5.Request{
			DestAddr:    &statute.AddrSpec{IP: net.IPv4(127, 0, 0, 1), Port: 80},
			RawDestAddr: &statute.AddrSpec{IP: net.IPv4(127, 0, 0, 1), Port: 80},
			Reader:      bufio.NewReader(wrappedClient),
		})
	}()

	reply := make([]byte, 10)
	_, err := io.ReadFull(cApp, reply)
	if err != nil {
		t.Fatal(err)
	}
	if reply[1] != statute.RepSuccess {
		t.Fatalf("reply = %x, want success", reply)
	}

	_, err = cApp.Write([]byte("alive"))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	_, err = io.ReadFull(tApp, got)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "alive" {
		t.Fatalf("target got %q, want alive", got)
	}

	parentCancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("handler err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ConnectHandler did not exit after parentCtx cancel")
	}
}

func TestConnectHandlerIdleTimeoutAndParentCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	p := newOSPairer(t)
	timeouts := Timeouts{Dial: time.Second, TCPIdle: 70 * time.Millisecond, Drain: 70 * time.Millisecond}
	var targetPeer net.Conn
	proxyAddr, _ := startTestSocks5Server(ctx, t, timeouts, func(_ context.Context, _ string, _ *socks5.Request) (net.Conn, error) {
		rel, app := p.pair(t)
		targetPeer = app
		return WrapTCP(rel, timeouts.TCPIdle, timeouts.Drain), nil
	})
	defer func() {
		if targetPeer != nil {
			_ = targetPeer.Close()
		}
	}()

	var dialer net.Dialer
	client, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))

	req := append([]byte{statute.VersionSocks5, 0x01, statute.MethodNoAuth},
		socks5ConnectRequestIPv4([]byte{127, 0, 0, 1}, 80)...)
	_, err = client.Write(req)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadFull(client, make([]byte, 12))
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.Read(make([]byte, 1))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("idle client read = %v, want io.EOF", err)
	}
}

func TestEnsureTCPConnAvoidsDoubleWrap(t *testing.T) {
	a, b := newLoopbackTCPPair(t)
	defer b.Close()

	wrapped := WrapTCP(a, 5*time.Minute, time.Minute).(*Conn)
	reused := ensureTCPConn(wrapped, 5*time.Minute, time.Minute)
	if reused != wrapped {
		t.Fatal("ensureTCPConn double-wrapped a *Conn with matching timeouts")
	}

	rewrapped := ensureTCPConn(wrapped, time.Second, time.Minute)
	if rewrapped == wrapped {
		t.Fatal("ensureTCPConn reused a *Conn with mismatched timeouts")
	}

	err := wrapped.CloseWrite()
	if err != nil {
		t.Fatal(err)
	}
	afterHalfClose := ensureTCPConn(wrapped, 5*time.Minute, time.Minute)
	if afterHalfClose == wrapped {
		t.Fatal("ensureTCPConn reused a half-closed *Conn")
	}
}

func TestRelayTCPWrappedPipeClosesPeerImmediately(t *testing.T) {
	cApp, cRel := net.Pipe()
	tRel, tApp := net.Pipe()
	defer cApp.Close()
	defer tApp.Close()

	timeouts := Timeouts{TCPIdle: 5 * time.Second, Drain: 5 * time.Second}
	wrappedClient := WrapTCP(cRel, timeouts.TCPIdle, timeouts.Drain)
	wrappedTarget := WrapTCP(tRel, timeouts.TCPIdle, timeouts.Drain)

	done := make(chan struct{})
	go func() {
		RelayTCP(t.Context(), wrappedClient, wrappedTarget, timeouts)
		close(done)
	}()

	_ = cApp.Close()
	_ = tApp.SetReadDeadline(time.Now().Add(time.Second))
	_, err := tApp.Read(make([]byte, 1))
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("tApp read = %v, want EOF or ErrClosedPipe", err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RelayTCP with wrapped net.Pipe did not exit promptly")
	}
}

func TestRelayWriterGvisorBackpressureAndCancel(t *testing.T) {
	t.Run("delivers full payload across ErrWouldBlock", func(t *testing.T) {
		s, addr := newGvisorStack(t)
		p := newGvisorPairer(t, s, addr, 9191)
		cApp, cRel := p.pair(t)
		tRel, tApp := p.pair(t)
		defer cApp.Close()
		defer tApp.Close()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			RelayTCP(ctx, cRel, tRel, Timeouts{TCPIdle: 3 * time.Second, Drain: time.Second})
			close(done)
		}()

		const total = 4 * 1024 * 1024
		payload := bytes.Repeat([]byte("gvisor-backpressure-test-data!"), total/30+1)[:total]

		writeErr := make(chan error, 1)
		go func() {
			_, err := cApp.Write(payload)
			if err == nil {
				err = cApp.(*gonet.TCPConn).CloseWrite()
			}
			writeErr <- err
		}()

		time.Sleep(40 * time.Millisecond)

		got, err := io.ReadAll(tApp)
		if err != nil {
			t.Fatal(err)
		}
		wErr := <-writeErr
		if wErr != nil {
			t.Fatal(wErr)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("received %d bytes, want %d", len(got), len(payload))
		}
		_ = tApp.(*gonet.TCPConn).CloseWrite()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("RelayTCP did not exit after backpressure drain")
		}
	})

	t.Run("unblocks stalled gVisor write on cancel", func(t *testing.T) {
		s, addr := newGvisorStack(t)
		p := newGvisorPairer(t, s, addr, 9192)
		osP := newOSPairer(t)
		cApp, cRel := osP.pair(t)
		tRel, tApp := p.pair(t)
		defer cApp.Close()
		defer tApp.Close()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			RelayTCP(ctx, cRel, tRel, Timeouts{TCPIdle: 5 * time.Second, Drain: time.Second})
			close(done)
		}()

		chunk := make([]byte, 64*1024)
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 128 {
				_, wErr := cApp.Write(chunk)
				if wErr != nil {
					return
				}
			}
		})

		time.Sleep(50 * time.Millisecond)
		cancel()
		_ = cApp.Close()
		wg.Wait()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("RelayTCP did not exit promptly when canceled during gVisor backpressure")
		}
	})

	t.Run("times out stalled gVisor write after idle timeout", func(t *testing.T) {
		s, addr := newGvisorStack(t)
		p := newGvisorPairer(t, s, addr, 9193)
		tRel, tApp := p.pair(t)
		defer tApp.Close()

		wrapped := WrapTCP(tRel, 80*time.Millisecond, 80*time.Millisecond).(*Conn)
		defer wrapped.Close()
		rw := newRelayWriter(wrapped)
		defer rw.close()

		chunk := make([]byte, 64*1024)
		var writeErr error
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			writeErr = rw.write(chunk)
			if writeErr != nil {
				break
			}
		}
		if writeErr == nil {
			t.Fatal("expected stalled gVisor write to time out")
		}
		if !IsTimeoutError(writeErr) {
			t.Fatalf("stalled gVisor write err = %v, want timeout", writeErr)
		}
	})
}

func TestConnectHandlerStreamFallbackAndNilRequest(t *testing.T) {
	ctx := t.Context()

	t.Run("nil request sends server failure", func(t *testing.T) {
		var out bytes.Buffer
		h := ConnectHandler(ctx, nil, Timeouts{})
		err := h(ctx, &out, nil)
		if !errors.Is(err, errConnectMissingRequest) {
			t.Fatalf("err = %v, want %v", err, errConnectMissingRequest)
		}
		if got := out.Bytes(); len(got) < 2 || got[1] != statute.RepServerFailure {
			t.Fatalf("reply = %x, want RepServerFailure", got)
		}
	})

	t.Run("non-conn writer uses stream fallback", func(t *testing.T) {
		tRel, tApp := newLoopbackTCPPair(t)
		defer tApp.Close()

		go func() {
			buf := make([]byte, 4)
			_, _ = io.ReadFull(tApp, buf)
			_, _ = tApp.Write([]byte("pong"))
			_ = tApp.Close()
		}()

		var out bytes.Buffer
		h := ConnectHandler(ctx, func(_ context.Context, _ string, _ *socks5.Request) (net.Conn, error) {
			return tRel, nil
		}, Timeouts{TCPIdle: time.Second, Drain: time.Second})

		err := h(ctx, &out, &socks5.Request{
			DestAddr: &statute.AddrSpec{IP: net.IPv4(127, 0, 0, 1), Port: 80},
			Reader:   bytes.NewReader([]byte("ping")),
		})
		if err != nil {
			t.Fatalf("handler err = %v", err)
		}
		got := out.Bytes()
		if len(got) != 14 || got[1] != statute.RepSuccess || string(got[10:]) != "pong" {
			t.Fatalf("output = %x (%q), want 10-byte success reply + pong", got, got)
		}
	})

	t.Run("gvisor target through socks5 connect", func(t *testing.T) {
		s, addr := newGvisorStack(t)
		full := tcpip.FullAddress{NIC: 1, Addr: addr, Port: 9195}

		targetLn, err := gonet.ListenTCP(s, full, header.IPv4ProtocolNumber)
		if err != nil {
			t.Fatal(err)
		}
		defer targetLn.Close()
		go func() {
			c, acceptErr := targetLn.Accept()
			if acceptErr != nil {
				return
			}
			defer c.Close()
			_, _ = io.Copy(c, c)
		}()

		timeouts := Timeouts{Dial: 2 * time.Second, TCPIdle: 2 * time.Second, Drain: time.Second}
		proxyAddr, _ := startTestSocks5Server(ctx, t, timeouts, func(dialCtx context.Context, _ string, _ *socks5.Request) (net.Conn, error) {
			c, dialErr := gonet.DialContextTCP(dialCtx, s, full, header.IPv4ProtocolNumber)
			if dialErr != nil {
				return nil, dialErr
			}
			return WrapTCP(c, timeouts.TCPIdle, timeouts.Drain), nil
		})

		var dialer net.Dialer
		client, err := dialer.DialContext(ctx, "tcp", proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		_ = client.SetDeadline(time.Now().Add(2 * time.Second))

		payload := []byte("hello-gvisor-socks5")
		req := append([]byte{statute.VersionSocks5, 0x01, statute.MethodNoAuth},
			socks5ConnectRequestIPv4([]byte{10, 0, 0, 1}, 9195)...)
		req = append(req, payload...)
		_, err = client.Write(req)
		if err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, 12)
		_, err = io.ReadFull(client, reply)
		if err != nil {
			t.Fatal(err)
		}
		if reply[3] != statute.RepSuccess {
			t.Fatalf("reply = %x, want success", reply)
		}
		got := make([]byte, len(payload))
		_, err = io.ReadFull(client, got)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("echo = %q, want %q", got, payload)
		}
	})
}
