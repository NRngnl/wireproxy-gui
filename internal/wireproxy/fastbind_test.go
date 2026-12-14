package wireproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
	upstream "github.com/windtf/wireproxy"
	"golang.org/x/crypto/curve25519"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

func TestFastUDPBindLifecycleAndRoundTrip(t *testing.T) {
	bindA := newFastUDPBind()
	fnsA, portA, err := bindA.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	defer bindA.Close()
	if portA == 0 || len(fnsA) == 0 {
		t.Fatalf("Open() = (%d fns, port %d)", len(fnsA), portA)
	}

	_, _, err = bindA.Open(0)
	if !errors.Is(err, conn.ErrBindAlreadyOpen) {
		t.Fatalf("second Open() err = %v, want ErrBindAlreadyOpen", err)
	}

	bindB := newFastUDPBind()
	fnsB, portB, err := bindB.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	defer bindB.Close()

	epB, err := bindA.ParseEndpoint("127.0.0.1:" + strconv.Itoa(int(portB)))
	if err != nil {
		t.Fatal(err)
	}
	if epB.DstIP() != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("DstIP = %v", epB.DstIP())
	}
	if epB.SrcIP().IsValid() || epB.SrcToString() != "" {
		t.Fatalf("unexpected Src = %v / %q", epB.SrcIP(), epB.SrcToString())
	}
	if len(epB.DstToBytes()) != 6 {
		t.Fatalf("DstToBytes len = %d, want 6", len(epB.DstToBytes()))
	}
	epB.ClearSrc()

	wrongEP, err := conn.NewStdNetBind().ParseEndpoint("127.0.0.1:" + strconv.Itoa(int(portB)))
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(bindA.Send([][]byte{[]byte("bad")}, wrongEP), conn.ErrWrongEndpointType) {
		t.Fatal("expected ErrWrongEndpointType for foreign endpoint")
	}

	recvCh := make(chan conn.Endpoint, 2)
	payload := []byte("wireguard-fastbind-packet")
	go func() {
		bufs := [][]byte{make([]byte, 2048)}
		sizes := make([]int, 1)
		eps := make([]conn.Endpoint, 1)
		for range 2 {
			n, recvErr := fnsB[0](bufs, sizes, eps)
			if recvErr != nil || n != 1 || !bytes.Equal(bufs[0][:sizes[0]], payload) {
				t.Errorf("receive = (%d, %v, %q)", n, recvErr, bufs[0][:sizes[0]])
				return
			}
			recvCh <- eps[0]
		}
	}()

	err = bindA.Send([][]byte{payload, payload}, epB)
	if err != nil {
		t.Fatal(err)
	}

	ep1 := <-recvCh
	ep2 := <-recvCh
	if ep1 != ep2 {
		t.Fatalf("endpoint cache missed repeated peer: %p != %p", ep1, ep2)
	}
	if ep1.DstToString() != "127.0.0.1:"+strconv.Itoa(int(portA)) {
		t.Fatalf("received peer = %q, want 127.0.0.1:%d", ep1.DstToString(), portA)
	}

	err = bindA.Close()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = bindA.Open(0)
	if err != nil {
		t.Fatalf("reopen after Close failed: %v", err)
	}
}

func TestFastEndpointCacheBounded(t *testing.T) {
	var cache endpointCache
	for i := range fastEndpointCacheEntries + 32 {
		ap := netip.AddrPortFrom(netip.MustParseAddr("192.0.2.1"), uint16(1000+i))
		ep := cache.get(ap)
		if ep.addrPort != ap {
			t.Fatalf("got %v, want %v", ep.addrPort, ap)
		}
	}
	cache.mu.RLock()
	size := len(cache.entries)
	cache.mu.RUnlock()
	if size > fastEndpointCacheEntries {
		t.Fatalf("cache size = %d, want <= %d", size, fastEndpointCacheEntries)
	}
}

func TestDialAddrPortDirectAndFamilyChecks(t *testing.T) {
	clientDev, clientNet, err := netstack.CreateNetTUN([]netip.Addr{testClientAddr}, nil, 1420)
	if err != nil {
		t.Fatal(err)
	}
	defer clientDev.Close()
	serverDev, serverNet, err := netstack.CreateNetTUN([]netip.Addr{testDNSAddr}, nil, 1420)
	if err != nil {
		t.Fatal(err)
	}
	defer serverDev.Close()
	go pumpPackets(clientDev, serverDev)
	go pumpPackets(serverDev, clientDev)

	ln, err := serverNet.ListenTCPAddrPort(netip.AddrPortFrom(testDNSAddr, 9000))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("pong"))
	}()

	c, err := dialTunnelAddr(t.Context(), clientNet, "tcp", netip.AddrPortFrom(testDNSAddr, 9000).String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	buf := make([]byte, 4)
	n, err := c.Read(buf)
	if err != nil || string(buf[:n]) != "pong" {
		t.Fatalf("read = %q, %v", buf[:n], err)
	}

	_, err = dialAddrPort(t.Context(), clientNet, "tcp6", netip.AddrPortFrom(testDNSAddr, 9000))
	if !errors.Is(err, errAddressFamilyMismatch) {
		t.Fatalf("tcp6 with v4 addr err = %v, want errAddressFamilyMismatch", err)
	}

	udpConn, err := dialTunnelAddr(t.Context(), clientNet, "udp4", netip.AddrPortFrom(testDNSAddr, 9001).String())
	if err != nil {
		t.Fatal(err)
	}
	_ = udpConn.Close()

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = dialAddrPort(canceledCtx, clientNet, "udp", netip.AddrPortFrom(testDNSAddr, 9001))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled udp dial err = %v, want context.Canceled", err)
	}
}

func TestStartWireguardTunnelPrewarmsZeroKeepalivePeer(t *testing.T) {
	privA, pubA := generateTestWGKeyPair(t)
	privB, pubB := generateTestWGKeyPair(t)

	tunDevB, _, err := createFastNetTUN([]netip.Addr{netip.MustParseAddr("10.88.0.2")}, nil, 1420)
	if err != nil {
		t.Fatal(err)
	}
	devB := device.NewDevice(tunDevB, newFastBind(), device.NewLogger(device.LogLevelSilent, ""))
	defer devB.Close()
	ipcB := fmt.Sprintf("private_key=%s\npublic_key=%s\nallowed_ip=10.88.0.1/32\n", privB, pubA)
	err = devB.IpcSet(ipcB)
	if err != nil {
		t.Fatal(err)
	}
	err = devB.Up()
	if err != nil {
		t.Fatal(err)
	}
	ipcOut, err := devB.IpcGet()
	if err != nil {
		t.Fatal(err)
	}
	var portB int
	for line := range strings.SplitSeq(ipcOut, "\n") {
		if rawPort, ok := strings.CutPrefix(line, "listen_port="); ok {
			portB, err = strconv.Atoi(rawPort)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if portB == 0 {
		t.Fatalf("failed to read listen_port from peer B: %s", ipcOut)
	}

	endpointB := "127.0.0.1:" + strconv.Itoa(portB)
	confA := &upstream.Configuration{
		Device: &upstream.DeviceConfig{
			SecretKey: privA,
			Endpoint:  []netip.Addr{netip.MustParseAddr("10.88.0.1")},
			MTU:       1420,
			Peers: []upstream.PeerConfig{
				{
					PublicKey:    pubB,
					PreSharedKey: "0000000000000000000000000000000000000000000000000000000000000000",
					Endpoint:     &endpointB,
					KeepAlive:    0,
					AllowedIPs:   []netip.Prefix{netip.MustParsePrefix("10.88.0.2/32")},
				},
			},
		},
		Resolve: &upstream.ResolveConfig{ResolveStrategy: "auto"},
	}

	tunA, err := startWireguardTunnel(confA, device.LogLevelSilent)
	if err != nil {
		t.Fatal(err)
	}
	defer tunA.close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		state, getErr := tunA.dev.IpcGet()
		if getErr == nil && !bytes.Contains([]byte(state), []byte("last_handshake_time_sec=0\n")) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("KeepAlive=0 peer did not complete pre-warmed WireGuard handshake")
}

func generateTestWGKeyPair(t *testing.T) (privHex, pubHex string) {
	t.Helper()
	var priv [32]byte
	_, err := rand.Read(priv[:])
	if err != nil {
		t.Fatal(err)
	}
	priv[0] &= 248
	priv[31] = (priv[31] & 127) | 64
	var pub [32]byte
	curve25519.ScalarBaseMult(&pub, &priv)
	return hex.EncodeToString(priv[:]), hex.EncodeToString(pub[:])
}

func BenchmarkBindSendReceive(b *testing.B) {
	payload := make([]byte, 1280)
	for _, tc := range []struct {
		name    string
		newBind func() conn.Bind
	}{
		{name: "default", newBind: conn.NewDefaultBind},
		{name: "fastUDP", newBind: func() conn.Bind { return newFastUDPBind() }},
		{name: "fastBind", newBind: newFastBind},
	} {
		b.Run(tc.name, func(b *testing.B) {
			tx := tc.newBind()
			_, _, err := tx.Open(0)
			if err != nil {
				b.Fatal(err)
			}
			defer tx.Close()

			rx := tc.newBind()
			rxFns, rxPort, err := rx.Open(0)
			if err != nil {
				b.Fatal(err)
			}
			defer rx.Close()

			ep, err := tx.ParseEndpoint("127.0.0.1:" + strconv.Itoa(int(rxPort)))
			if err != nil {
				b.Fatal(err)
			}

			txBufs := [][]byte{payload}
			rxBatch := rx.BatchSize()
			rxBufs := make([][]byte, rxBatch)
			for i := range rxBufs {
				rxBufs[i] = make([]byte, 2048)
			}
			sizes := make([]int, rxBatch)
			eps := make([]conn.Endpoint, rxBatch)

			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				err = tx.Send(txBufs, ep)
				if err != nil {
					b.Fatal(err)
				}
				n, recvErr := rxFns[0](rxBufs, sizes, eps)
				if recvErr != nil || n == 0 {
					b.Fatal(recvErr)
				}
			}
		})
	}
}

func BenchmarkBindSendBatch16(b *testing.B) {
	const batch = 16
	txBufs := make([][]byte, batch)
	for i := range txBufs {
		txBufs[i] = make([]byte, 1280)
	}
	for _, tc := range []struct {
		name    string
		newBind func() conn.Bind
	}{
		{name: "default", newBind: conn.NewDefaultBind},
		{name: "fastUDP", newBind: func() conn.Bind { return newFastUDPBind() }},
	} {
		b.Run(tc.name, func(b *testing.B) {
			tx := tc.newBind()
			_, _, err := tx.Open(0)
			if err != nil {
				b.Fatal(err)
			}
			defer tx.Close()

			var lc net.ListenConfig
			sink, err := lc.ListenPacket(b.Context(), "udp4", "127.0.0.1:0")
			if err != nil {
				b.Fatal(err)
			}
			defer sink.Close()
			socksconn.TuneUDPConn(sink)

			ep, err := tx.ParseEndpoint(sink.LocalAddr().String())
			if err != nil {
				b.Fatal(err)
			}

			b.SetBytes(int64(batch * 1280))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				err = tx.Send(txBufs, ep)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkDialTunnelAddr(b *testing.B) {
	clientDev, clientNet, err := netstack.CreateNetTUN([]netip.Addr{testClientAddr}, nil, 1420)
	if err != nil {
		b.Fatal(err)
	}
	defer clientDev.Close()
	serverDev, _, err := netstack.CreateNetTUN([]netip.Addr{testDNSAddr}, nil, 1420)
	if err != nil {
		b.Fatal(err)
	}
	defer serverDev.Close()
	go pumpPackets(clientDev, serverDev)
	go pumpPackets(serverDev, clientDev)

	targetAP := netip.AddrPortFrom(testDNSAddr, 9100)
	targetStr := targetAP.String()

	b.Run("udp_netstack_DialContext", func(b *testing.B) {
		ctx := b.Context()
		b.ReportAllocs()
		for b.Loop() {
			c, dialErr := clientNet.DialContext(ctx, "udp", targetStr)
			if dialErr != nil {
				b.Fatal(dialErr)
			}
			_ = c.Close()
		}
	})

	b.Run("udp_direct_dialTunnelAddr", func(b *testing.B) {
		ctx := b.Context()
		b.ReportAllocs()
		for b.Loop() {
			c, dialErr := dialTunnelAddr(ctx, clientNet, "udp", targetStr)
			if dialErr != nil {
				b.Fatal(dialErr)
			}
			_ = c.Close()
		}
	})

	b.Run("udp_direct_dialAddrPort", func(b *testing.B) {
		ctx := b.Context()
		b.ReportAllocs()
		for b.Loop() {
			c, dialErr := dialAddrPort(ctx, clientNet, "udp", targetAP)
			if dialErr != nil {
				b.Fatal(dialErr)
			}
			_ = c.Close()
		}
	})

	for _, tc := range []struct {
		name string
		dial func(context.Context, *netstack.Net) (net.Conn, error)
	}{
		{
			name: "tcp_netstack_DialContext",
			dial: func(ctx context.Context, n *netstack.Net) (net.Conn, error) {
				return n.DialContext(ctx, "tcp", targetStr)
			},
		},
		{
			name: "tcp_direct_dialTunnelAddr",
			dial: func(ctx context.Context, n *netstack.Net) (net.Conn, error) {
				return dialTunnelAddr(ctx, n, "tcp", targetStr)
			},
		},
		{
			name: "tcp_direct_dialAddrPort",
			dial: func(ctx context.Context, n *netstack.Net) (net.Conn, error) {
				return dialAddrPort(ctx, n, "tcp", targetAP)
			},
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			cDev, cNet, err := netstack.CreateNetTUN([]netip.Addr{testClientAddr}, nil, 1420)
			if err != nil {
				b.Fatal(err)
			}
			defer cDev.Close()
			sDev, sNet, err := netstack.CreateNetTUN([]netip.Addr{testDNSAddr}, nil, 1420)
			if err != nil {
				b.Fatal(err)
			}
			defer sDev.Close()
			go pumpPackets(cDev, sDev)
			go pumpPackets(sDev, cDev)

			ln, err := sNet.ListenTCPAddrPort(targetAP)
			if err != nil {
				b.Fatal(err)
			}
			defer ln.Close()
			go func() {
				for {
					c, acceptErr := ln.Accept()
					if acceptErr != nil {
						return
					}
					_ = c.Close()
				}
			}()

			ctx := b.Context()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				c, dialErr := tc.dial(ctx, cNet)
				if dialErr != nil {
					b.Fatal(dialErr)
				}
				_ = c.Close()
			}
		})
	}
}
