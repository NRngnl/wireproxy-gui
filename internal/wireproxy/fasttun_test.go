package wireproxy

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

func TestFastTUNStackOptions(t *testing.T) {
	v4 := netip.MustParseAddr("10.200.0.1")
	v6 := netip.MustParseAddr("fd00:200::1")
	dev, fnet, err := createFastNetTUN([]netip.Addr{v4, v6}, nil, 1420)
	if err != nil {
		t.Fatalf("createFastNetTUN failed: %v", err)
	}
	defer dev.Close()

	if dev.BatchSize() != conn.IdealBatchSize {
		t.Fatalf("BatchSize() = %d, want %d", dev.BatchSize(), conn.IdealBatchSize)
	}
	mtu, err := dev.MTU()
	if err != nil || mtu != 1420 {
		t.Fatalf("MTU() = (%d, %v), want (1420, nil)", mtu, err)
	}
	name, err := dev.Name()
	if err != nil || name != "go" {
		t.Fatalf("Name() = (%q, %v), want (\"go\", nil)", name, err)
	}
	if dev.File() != nil {
		t.Fatalf("File() = %v, want nil", dev.File())
	}
	if !fnet.HasV4() || !fnet.HasV6() {
		t.Fatalf("HasV4=%v HasV6=%v, want both true", fnet.HasV4(), fnet.HasV6())
	}

	select {
	case ev := <-dev.Events():
		if ev != tun.EventUp {
			t.Fatalf("initial event = %v, want EventUp", ev)
		}
	default:
		t.Fatal("expected initial EventUp on Events()")
	}

	s := fnet.stack
	var cc tcpip.CongestionControlOption
	if tcpErr := s.TransportProtocolOption(tcp.ProtocolNumber, &cc); tcpErr != nil || cc != "cubic" {
		t.Fatalf("CongestionControl = (%q, %v), want \"cubic\"", cc, tcpErr)
	}
	var sack tcpip.TCPSACKEnabled
	if tcpErr := s.TransportProtocolOption(tcp.ProtocolNumber, &sack); tcpErr != nil || !bool(sack) {
		t.Fatalf("TCPSACKEnabled = (%v, %v), want true", sack, tcpErr)
	}
	var delay tcpip.TCPDelayEnabled
	if tcpErr := s.TransportProtocolOption(tcp.ProtocolNumber, &delay); tcpErr != nil || bool(delay) {
		t.Fatalf("TCPDelayEnabled = (%v, %v), want false", delay, tcpErr)
	}
	var mod tcpip.TCPModerateReceiveBufferOption
	if tcpErr := s.TransportProtocolOption(tcp.ProtocolNumber, &mod); tcpErr != nil || !bool(mod) {
		t.Fatalf("TCPModerateReceiveBufferOption = (%v, %v), want true", mod, tcpErr)
	}
	var rxBuf tcpip.TCPReceiveBufferSizeRangeOption
	if tcpErr := s.TransportProtocolOption(tcp.ProtocolNumber, &rxBuf); tcpErr != nil {
		t.Fatalf("TCPReceiveBufferSizeRangeOption err: %v", tcpErr)
	}
	if rxBuf.Min != tcp.MinBufferSize || rxBuf.Default != tcp.DefaultReceiveBufferSize || rxBuf.Max != 8<<20 {
		t.Fatalf("rxBuf = %+v, want {Min:%d Default:%d Max:%d}", rxBuf, tcp.MinBufferSize, tcp.DefaultReceiveBufferSize, 8<<20)
	}
	var txBuf tcpip.TCPSendBufferSizeRangeOption
	if tcpErr := s.TransportProtocolOption(tcp.ProtocolNumber, &txBuf); tcpErr != nil {
		t.Fatalf("TCPSendBufferSizeRangeOption err: %v", tcpErr)
	}
	if txBuf.Min != tcp.MinBufferSize || txBuf.Default != tcp.DefaultSendBufferSize || txBuf.Max != 6<<20 {
		t.Fatalf("txBuf = %+v, want {Min:%d Default:%d Max:%d}", txBuf, tcp.MinBufferSize, tcp.DefaultSendBufferSize, 6<<20)
	}
	var rec tcpip.TCPRecovery
	if tcpErr := s.TransportProtocolOption(tcp.ProtocolNumber, &rec); tcpErr != nil || rec != 0 {
		t.Fatalf("TCPRecovery = (%v, %v), want 0", rec, tcpErr)
	}
}

func TestFastTUNRingDropTailAndZeroLeak(t *testing.T) {
	dev, fnet, err := createFastNetTUN([]netip.Addr{netip.MustParseAddr("10.200.0.1")}, nil, 1420)
	if err != nil {
		t.Fatalf("createFastNetTUN failed: %v", err)
	}
	ftun := (*fastNetTUN)(fnet)

	var released atomic.Int64
	const overflow = 100
	total := fastTUNOutboundSlots + overflow

	for i := range total {
		payload := []byte{0x45, 0x00, byte(i >> 8), byte(i)}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload:   buffer.MakeWithData(payload),
			OnRelease: func() { released.Add(1) },
		})
		var pkts stack.PacketBufferList
		pkts.PushBack(pkt)
		n, writeErr := ftun.ep.WritePackets(pkts)
		pkt.DecRef()

		if i < fastTUNOutboundSlots {
			if n != 1 || writeErr != nil {
				t.Fatalf("packet %d: WritePackets = (%d, %v), want (1, nil)", i, n, writeErr)
			}
		} else {
			if n != 0 {
				t.Fatalf("overflow packet %d: wrote %d, want 0", i, n)
			}
			if _, ok := writeErr.(*tcpip.ErrNoBufferSpace); !ok {
				t.Fatalf("overflow packet %d: err = %v, want ErrNoBufferSpace", i, writeErr)
			}
		}
	}

	if got := ftun.ep.droppedPackets(); got != overflow {
		t.Fatalf("droppedPackets() = %d, want %d", got, overflow)
	}
	if got := released.Load(); got != overflow {
		t.Fatalf("released after overflow = %d, want %d", got, overflow)
	}

	const offset = device.MessageTransportHeaderSize
	bufs := make([][]byte, fastTUNBatchSize)
	sizes := make([]int, fastTUNBatchSize)
	for i := range bufs {
		bufs[i] = make([]byte, offset+64)
	}

	n, err := dev.Read(bufs, sizes, offset)
	if err != nil || n != fastTUNBatchSize {
		t.Fatalf("Read() = (%d, %v), want (%d, nil)", n, err, fastTUNBatchSize)
	}
	for i := range n {
		if sizes[i] != 4 {
			t.Fatalf("sizes[%d] = %d, want 4", i, sizes[i])
		}
		got := bufs[i][offset : offset+4]
		want := []byte{0x45, 0x00, byte(i >> 8), byte(i)}
		if !bytes.Equal(got, want) {
			t.Fatalf("packet %d = %x, want %x", i, got, want)
		}
	}
	if got := released.Load(); got != overflow+fastTUNBatchSize {
		t.Fatalf("released after batch read = %d, want %d", got, overflow+fastTUNBatchSize)
	}

	err = dev.Close()
	if err != nil {
		t.Fatalf("Close() failed: %v", err)
	}
	err = dev.Close()
	if err != nil {
		t.Fatalf("second Close() failed: %v", err)
	}

	if got := released.Load(); got != int64(total) {
		t.Fatalf("released after Close = %d, want %d (leaked %d packets)", got, total, int64(total)-got)
	}

	_, err = dev.Read(bufs, sizes, offset)
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Read after Close = %v, want os.ErrClosed", err)
	}

	_, err = dev.Write([][]byte{make([]byte, offset+20)}, offset)
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Write after Close = %v, want os.ErrClosed", err)
	}

	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		OnRelease: func() { released.Add(1) },
	})
	var pkts stack.PacketBufferList
	pkts.PushBack(pkt)
	_, writeErr := ftun.ep.WritePackets(pkts)
	pkt.DecRef()
	if _, ok := writeErr.(*tcpip.ErrClosedForSend); !ok {
		t.Fatalf("WritePackets after Close = %v, want ErrClosedForSend", writeErr)
	}
	if got := released.Load(); got != int64(total)+1 {
		t.Fatalf("closed WritePackets leaked packet: released=%d, want %d", got, int64(total)+1)
	}
}

func TestFastTUNConcurrentReadWriteClose(t *testing.T) {
	dev, fnet, err := createFastNetTUN([]netip.Addr{netip.MustParseAddr("10.200.0.1")}, nil, 1420)
	if err != nil {
		t.Fatalf("createFastNetTUN failed: %v", err)
	}
	ftun := (*fastNetTUN)(fnet)

	const (
		writers = 4
		perW    = 512
		readers = 2
	)
	var released atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup

	for range writers {
		wg.Go(func() {
			<-start
			for range perW {
				pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
					Payload:   buffer.MakeWithData([]byte{0x45, 0x00, 0x00, 0x14}),
					OnRelease: func() { released.Add(1) },
				})
				var pkts stack.PacketBufferList
				pkts.PushBack(pkt)
				_, _ = ftun.ep.WritePackets(pkts)
				pkt.DecRef()
			}
		})
	}

	for range readers {
		wg.Go(func() {
			<-start
			bufs := make([][]byte, 32)
			sizes := make([]int, 32)
			for i := range bufs {
				bufs[i] = make([]byte, 128)
			}
			for {
				_, rErr := dev.Read(bufs, sizes, 16)
				if errors.Is(rErr, os.ErrClosed) {
					return
				}
				if rErr != nil {
					t.Errorf("unexpected Read error: %v", rErr)
					return
				}
			}
		})
	}

	wg.Go(func() {
		<-start
		time.Sleep(2 * time.Millisecond)
		_ = dev.Close()
	})

	close(start)
	wg.Wait()

	if got, want := released.Load(), int64(writers*perW); got != want {
		t.Fatalf("released = %d, want %d (leaked %d packets)", got, want, want-got)
	}
}

func TestFastTUNCopyMultiViewPacketBuffer(t *testing.T) {
	payload := buffer.MakeWithData([]byte("hello "))
	_ = payload.Append(buffer.NewViewWithData([]byte("batched ")))
	_ = payload.Append(buffer.NewViewWithData([]byte("world")))

	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		ReserveHeaderBytes: 64,
		Payload:            payload,
	})
	defer pkt.DecRef()

	hdr := pkt.TransportHeader().Push(4)
	copy(hdr, []byte{0xAA, 0xBB, 0xCC, 0xDD})
	ipHdr := pkt.NetworkHeader().Push(4)
	copy(ipHdr, []byte{0x45, 0x00, 0x00, 0x1B})

	want := append([]byte{0x45, 0x00, 0x00, 0x1B, 0xAA, 0xBB, 0xCC, 0xDD}, []byte("hello batched world")...)
	dst := make([]byte, 128)

	n := copyPacketBuffer(dst, pkt)
	if n != len(want) || !bytes.Equal(dst[:n], want) {
		t.Fatalf("copyPacketBuffer = (%d, %x), want (%d, %x)", n, dst[:n], len(want), want)
	}

	allocs := testing.AllocsPerRun(100, func() {
		_ = copyPacketBuffer(dst, pkt)
	})
	if allocs != 0 {
		t.Fatalf("copyPacketBuffer allocs = %v, want 0", allocs)
	}
}

func TestFastTUNWriteValidation(t *testing.T) {
	dev, _, err := createFastNetTUN([]netip.Addr{netip.MustParseAddr("10.200.0.1")}, nil, 1420)
	if err != nil {
		t.Fatalf("createFastNetTUN failed: %v", err)
	}
	defer dev.Close()

	bad := [][]byte{{0x30, 0x00, 0x00, 0x00}}
	_, err = dev.Write(bad, 0)
	if !errors.Is(err, syscall.EAFNOSUPPORT) {
		t.Fatalf("Write invalid IP version err = %v, want EAFNOSUPPORT", err)
	}

	_, err = dev.Write(bad, -1)
	if !errors.Is(err, errFastTUNInvalidOffset) {
		t.Fatalf("Write negative offset err = %v, want errFastTUNInvalidOffset", err)
	}
}

func TestFastNetDialContextErrorsAndFamilies(t *testing.T) {
	v4 := netip.MustParseAddr("10.200.0.1")
	v6 := netip.MustParseAddr("fd00:200::1")
	dev, fnet, err := createFastNetTUN([]netip.Addr{v4, v6}, nil, 1420)
	if err != nil {
		t.Fatalf("createFastNetTUN failed: %v", err)
	}
	defer dev.Close()

	ctx := t.Context()

	_, err = fnet.DialContext(ctx, "sctp", "10.200.0.1:80")
	if err == nil {
		t.Fatal("expected error for unknown network")
	}

	_, err = fnet.DialContext(ctx, "tcp4", "[fd00:200::1]:80")
	if !errors.Is(err, errFastTUNNoSuitableAddress) {
		t.Fatalf("tcp4 with IPv6 err = %v, want errFastTUNNoSuitableAddress", err)
	}

	_, err = fnet.DialContext(ctx, "tcp6", "10.200.0.1:80")
	if !errors.Is(err, errFastTUNNoSuitableAddress) {
		t.Fatalf("tcp6 with IPv4 err = %v, want errFastTUNNoSuitableAddress", err)
	}

	_, err = fnet.DialContext(ctx, "tcp", "10.200.0.1:notaport")
	if !errors.Is(err, errFastTUNInvalidPort) {
		t.Fatalf("invalid port err = %v, want errFastTUNInvalidPort", err)
	}

	_, err = fnet.DialContext(ctx, "tcp", "example.invalid:80")
	if !errors.Is(err, errFastTUNNoDNSServers) {
		t.Fatalf("hostname without DNS err = %v, want errFastTUNNoDNSServers", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = fnet.DialContext(canceledCtx, "udp", "10.200.0.1:53")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled udp dial err = %v, want context.Canceled", err)
	}
}

func TestFastNetDialContextHostnameDNS(t *testing.T) {
	clientIP := netip.MustParseAddr("10.201.0.1")
	serverIP := netip.MustParseAddr("10.201.0.2")

	pair := newPairedFastWGTunnels(t, []netip.Addr{clientIP}, []netip.Addr{serverIP}, []netip.Addr{serverIP})
	defer pair.close()

	tcpLn, err := pair.serverNet.ListenTCPAddrPort(netip.AddrPortFrom(serverIP, 9001))
	if err != nil {
		t.Fatalf("ListenTCPAddrPort failed: %v", err)
	}
	defer tcpLn.Close()

	go func() {
		conn, acceptErr := tcpLn.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}()

	dnsConn, err := pair.serverNet.ListenUDPAddrPort(netip.AddrPortFrom(serverIP, 53))
	if err != nil {
		t.Fatalf("ListenUDPAddrPort DNS failed: %v", err)
	}
	defer dnsConn.Close()

	go serveSingleHostDNS(dnsConn, "echo.internal.", serverIP)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c, err := pair.clientNet.DialContext(ctx, "tcp", "echo.internal:9001")
	if err != nil {
		t.Fatalf("DialContext hostname failed: %v", err)
	}
	defer c.Close()

	msg := []byte("dns-resolved-echo")
	_, err = c.Write(msg)
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	got := make([]byte, len(msg))
	_, err = io.ReadFull(c, got)
	if err != nil {
		t.Fatalf("ReadFull failed: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
}

func TestFastTUNRealWireGuardPairedTCPAndUDP(t *testing.T) {
	clientV4 := netip.MustParseAddr("10.202.0.1")
	serverV4 := netip.MustParseAddr("10.202.0.2")
	clientV6 := netip.MustParseAddr("fd00:202::1")
	serverV6 := netip.MustParseAddr("fd00:202::2")

	pair := newPairedFastWGTunnels(t, []netip.Addr{clientV4, clientV6}, []netip.Addr{serverV4, serverV6}, nil)
	defer pair.close()

	for _, tc := range []struct {
		name    string
		tcpNet  string
		udpNet  string
		srvAddr netip.Addr
	}{
		{name: "IPv4", tcpNet: "tcp4", udpNet: "udp4", srvAddr: serverV4},
		{name: "IPv6", tcpNet: "tcp6", udpNet: "udp6", srvAddr: serverV6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tcpLn, err := pair.serverNet.ListenTCPAddrPort(netip.AddrPortFrom(tc.srvAddr, 8080))
			if err != nil {
				t.Fatalf("ListenTCPAddrPort failed: %v", err)
			}
			defer tcpLn.Close()

			const totalBytes = 2 << 20
			srvErrCh := make(chan error, 1)
			go func() {
				conn, aErr := tcpLn.Accept()
				if aErr != nil {
					srvErrCh <- aErr
					return
				}
				defer conn.Close()
				_, cErr := io.Copy(conn, conn)
				srvErrCh <- cErr
			}()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			c, err := pair.clientNet.DialContext(ctx, tc.tcpNet, netip.AddrPortFrom(tc.srvAddr, 8080).String())
			if err != nil {
				t.Fatalf("DialContext TCP failed: %v", err)
			}

			payload := make([]byte, totalBytes)
			for i := range payload {
				payload[i] = byte(i*31 + 7)
			}

			writeErrCh := make(chan error, 1)
			go func() {
				_, wErr := c.Write(payload)
				writeErrCh <- wErr
			}()

			got := make([]byte, totalBytes)
			_, err = io.ReadFull(c, got)
			if err != nil {
				t.Fatalf("ReadFull TCP failed: %v", err)
			}
			wErr := <-writeErrCh
			if wErr != nil {
				t.Fatalf("Write TCP failed: %v", wErr)
			}
			if !bytes.Equal(got, payload) {
				t.Fatal("TCP echo payload mismatch")
			}
			_ = c.Close()

			select {
			case sErr := <-srvErrCh:
				if sErr != nil && !errors.Is(sErr, io.EOF) {
					t.Fatalf("server copy err: %v", sErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for server TCP handler")
			}

			udpSrv, err := pair.serverNet.ListenUDPAddrPort(netip.AddrPortFrom(tc.srvAddr, 8081))
			if err != nil {
				t.Fatalf("ListenUDPAddrPort failed: %v", err)
			}
			defer udpSrv.Close()

			go func() {
				buf := make([]byte, 2048)
				for {
					n, raddr, rErr := udpSrv.ReadFrom(buf)
					if rErr != nil {
						return
					}
					_, _ = udpSrv.WriteTo(buf[:n], raddr)
				}
			}()

			udpCli, err := pair.clientNet.DialContext(ctx, tc.udpNet, netip.AddrPortFrom(tc.srvAddr, 8081).String())
			if err != nil {
				t.Fatalf("DialContext UDP failed: %v", err)
			}
			defer udpCli.Close()

			_ = udpCli.SetDeadline(time.Now().Add(5 * time.Second))
			udpBuf := make([]byte, 512)
			for i := range 32 {
				req := fmt.Appendf(nil, "udp-packet-%d", i)
				_, err = udpCli.Write(req)
				if err != nil {
					t.Fatalf("UDP write %d failed: %v", i, err)
				}
				n, err := udpCli.Read(udpBuf)
				if err != nil {
					t.Fatalf("UDP read %d failed: %v", i, err)
				}
				if !bytes.Equal(udpBuf[:n], req) {
					t.Fatalf("UDP echo %d = %q, want %q", i, udpBuf[:n], req)
				}
			}
		})
	}
}

func serveSingleHostDNS(conn net.PacketConn, fqdn string, target netip.Addr) {
	buf := make([]byte, 1232)
	out := make([]byte, 0, 1232)
	for {
		n, raddr, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		var parser dnsmessage.Parser
		hdr, err := parser.Start(buf[:n])
		if err != nil {
			continue
		}
		q, err := parser.Question()
		if err != nil {
			continue
		}
		respHdr := dnsmessage.Header{
			ID:                 hdr.ID,
			Response:           true,
			RecursionDesired:   hdr.RecursionDesired,
			RecursionAvailable: true,
			RCode:              dnsmessage.RCodeSuccess,
		}
		builder := dnsmessage.NewBuilder(out[:0], respHdr)
		_ = builder.StartQuestions()
		_ = builder.Question(q)
		_ = builder.StartAnswers()
		if q.Name.String() == fqdn {
			switch {
			case q.Type == dnsmessage.TypeA && target.Is4():
				_ = builder.AResource(
					dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
					dnsmessage.AResource{A: target.As4()},
				)
			case q.Type == dnsmessage.TypeAAAA && target.Is6():
				_ = builder.AAAAResource(
					dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET, TTL: 60},
					dnsmessage.AAAAResource{AAAA: target.As16()},
				)
			}
		}
		packed, err := builder.Finish()
		if err != nil {
			continue
		}
		_, _ = conn.WriteTo(packed, raddr)
	}
}

type wgKeyPair struct {
	privHex string
	pubHex  string
}

func generateWGKeyPair(tb testing.TB) wgKeyPair {
	tb.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		tb.Fatalf("GenerateKey failed: %v", err)
	}
	return wgKeyPair{
		privHex: hex.EncodeToString(priv.Bytes()),
		pubHex:  hex.EncodeToString(priv.PublicKey().Bytes()),
	}
}

func readIPCListenPort(tb testing.TB, dev *device.Device) uint16 {
	tb.Helper()
	ipc, err := dev.IpcGet()
	if err != nil {
		tb.Fatalf("IpcGet failed: %v", err)
	}
	for line := range strings.SplitSeq(ipc, "\n") {
		portStr, ok := strings.CutPrefix(line, "listen_port=")
		if !ok {
			continue
		}
		port, pErr := strconv.ParseUint(strings.TrimSpace(portStr), 10, 16)
		if pErr != nil || port == 0 {
			tb.Fatalf("invalid listen_port %q: %v", portStr, pErr)
		}
		return uint16(port)
	}
	tb.Fatalf("listen_port not found in IpcGet output:\n%s", ipc)
	return 0
}

type pairedFastWGTunnels struct {
	clientDev *device.Device
	serverDev *device.Device
	clientTUN tun.Device
	serverTUN tun.Device
	clientNet *fastNet
	serverNet *fastNet
}

func newPairedFastWGTunnels(tb testing.TB, clientAddrs, serverAddrs, clientDNS []netip.Addr) *pairedFastWGTunnels {
	tb.Helper()

	clientTUN, clientNet, err := createFastNetTUN(clientAddrs, clientDNS, fastTUNDefaultMTU)
	if err != nil {
		tb.Fatalf("createFastNetTUN client failed: %v", err)
	}
	serverTUN, serverNet, err := createFastNetTUN(serverAddrs, nil, fastTUNDefaultMTU)
	if err != nil {
		_ = clientTUN.Close()
		tb.Fatalf("createFastNetTUN server failed: %v", err)
	}

	clientDev, serverDev := wirePairedWGDevices(tb, clientTUN, serverTUN, newFastBind, clientAddrs, serverAddrs)
	return &pairedFastWGTunnels{
		clientDev: clientDev,
		serverDev: serverDev,
		clientTUN: clientTUN,
		serverTUN: serverTUN,
		clientNet: clientNet,
		serverNet: serverNet,
	}
}

func (p *pairedFastWGTunnels) close() {
	p.clientDev.Close()
	p.serverDev.Close()
}

type pairedUpstreamWGTunnels struct {
	clientDev *device.Device
	serverDev *device.Device
	clientTUN tun.Device
	serverTUN tun.Device
	clientNet *netstack.Net
	serverNet *netstack.Net
}

func newPairedUpstreamWGTunnels(tb testing.TB, clientAddrs, serverAddrs []netip.Addr) *pairedUpstreamWGTunnels {
	tb.Helper()

	clientTUN, clientNet, err := netstack.CreateNetTUN(clientAddrs, nil, fastTUNDefaultMTU)
	if err != nil {
		tb.Fatalf("CreateNetTUN client failed: %v", err)
	}
	serverTUN, serverNet, err := netstack.CreateNetTUN(serverAddrs, nil, fastTUNDefaultMTU)
	if err != nil {
		_ = clientTUN.Close()
		tb.Fatalf("CreateNetTUN server failed: %v", err)
	}

	clientDev, serverDev := wirePairedWGDevices(tb, clientTUN, serverTUN, conn.NewDefaultBind, clientAddrs, serverAddrs)
	return &pairedUpstreamWGTunnels{
		clientDev: clientDev,
		serverDev: serverDev,
		clientTUN: clientTUN,
		serverTUN: serverTUN,
		clientNet: clientNet,
		serverNet: serverNet,
	}
}

func (p *pairedUpstreamWGTunnels) close() {
	p.clientDev.Close()
	p.serverDev.Close()
}

func wirePairedWGDevices(tb testing.TB, clientTUN, serverTUN tun.Device, makeBind func() conn.Bind, clientAddrs, serverAddrs []netip.Addr) (*device.Device, *device.Device) {
	tb.Helper()

	clientKey := generateWGKeyPair(tb)
	serverKey := generateWGKeyPair(tb)

	clientDev := device.NewDevice(clientTUN, makeBind(), device.NewLogger(device.LogLevelSilent, ""))
	serverDev := device.NewDevice(serverTUN, makeBind(), device.NewLogger(device.LogLevelSilent, ""))

	err := clientDev.IpcSet("private_key=" + clientKey.privHex + "\nlisten_port=0\n")
	if err != nil {
		clientDev.Close()
		serverDev.Close()
		tb.Fatalf("client IpcSet key failed: %v", err)
	}
	err = serverDev.IpcSet("private_key=" + serverKey.privHex + "\nlisten_port=0\n")
	if err != nil {
		clientDev.Close()
		serverDev.Close()
		tb.Fatalf("server IpcSet key failed: %v", err)
	}

	err = clientDev.Up()
	if err != nil {
		clientDev.Close()
		serverDev.Close()
		tb.Fatalf("client Up failed: %v", err)
	}
	err = serverDev.Up()
	if err != nil {
		clientDev.Close()
		serverDev.Close()
		tb.Fatalf("server Up failed: %v", err)
	}

	clientPort := readIPCListenPort(tb, clientDev)
	serverPort := readIPCListenPort(tb, serverDev)

	err = clientDev.IpcSet(buildPairPeerIPCConfig(serverKey.pubHex, serverPort, serverAddrs))
	if err != nil {
		clientDev.Close()
		serverDev.Close()
		tb.Fatalf("client IpcSet peer failed: %v", err)
	}
	err = serverDev.IpcSet(buildPairPeerIPCConfig(clientKey.pubHex, clientPort, clientAddrs))
	if err != nil {
		clientDev.Close()
		serverDev.Close()
		tb.Fatalf("server IpcSet peer failed: %v", err)
	}
	return clientDev, serverDev
}

func buildPairPeerIPCConfig(peerPubHex string, peerPort uint16, peerAddrs []netip.Addr) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "public_key=%s\nendpoint=127.0.0.1:%d\n", peerPubHex, peerPort)
	for _, addr := range peerAddrs {
		ip := addr.Unmap()
		if ip.Is4() {
			fmt.Fprintf(&b, "allowed_ip=%s/32\n", ip)
		} else {
			fmt.Fprintf(&b, "allowed_ip=%s/128\n", ip)
		}
	}
	return b.String()
}
