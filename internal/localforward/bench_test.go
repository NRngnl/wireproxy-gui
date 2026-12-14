package localforward

import (
	"context"
	"io"
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/profile"
	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

func freeUDPAddrTB(tb testing.TB) string {
	tb.Helper()
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	_ = pc.Close()
	return addr
}

func BenchmarkServeUDPRelayGvisor(b *testing.B) {
	s, remote := newGvisorUDPEcho(b)
	listen := freeUDPAddrTB(b)
	set := New(b.Context(), Dialer{UDP: func(_ context.Context, _ string) (net.Conn, error) {
		return gonet.DialUDP(s, nil, &remote, ipv4.ProtocolNumber)
	}}, socksconn.Timeouts{UDPIdle: time.Minute}, nil)
	defer set.Close()
	set.Apply([]profile.LocalForward{{Protocol: profile.PortForwardUDP, ListenAddr: listen, TargetAddr: "127.0.0.1:9000"}})

	var d net.Dialer
	client, err := d.DialContext(b.Context(), "udp", listen)
	if err != nil {
		b.Fatal(err)
	}
	defer client.Close()
	payload := make([]byte, 512)
	reply := make([]byte, 2048)
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _ = client.Write(payload)
	_, err = client.Read(reply)
	if err != nil {
		b.Fatal(err)
	}
	_ = client.SetReadDeadline(time.Time{})

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, werr := client.Write(payload)
		if werr != nil {
			b.Fatal(werr)
		}
		_, rerr := client.Read(reply)
		if rerr != nil {
			b.Fatal(rerr)
		}
	}
}

func BenchmarkGvisorUDPConnWriteReadLoop(b *testing.B) {
	s, addr := newGvisorLoopbackStack(b)
	sessAddr := tcpip.FullAddress{NIC: 1, Addr: addr, Port: 9100}
	peerAddr := tcpip.FullAddress{NIC: 1, Addr: addr, Port: 9200}
	sessRaw, err := gonet.DialUDP(s, &sessAddr, &peerAddr, ipv4.ProtocolNumber)
	if err != nil {
		b.Fatal(err)
	}
	peerRaw, err := gonet.DialUDP(s, &peerAddr, &sessAddr, ipv4.ProtocolNumber)
	if err != nil {
		b.Fatal(err)
	}
	sess, ok := newGvisorUDPConn(sessRaw, 0)
	if !ok {
		b.Fatal("session is not a gvisor udp conn")
	}
	peer, ok := newGvisorUDPConn(peerRaw, 0)
	if !ok {
		b.Fatal("peer is not a gvisor udp conn")
	}
	defer peer.Close()

	const batch = 32
	var got, want atomic.Int64
	done := make(chan struct{}, 1)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = sess.readLoop(func([]byte) {
			if got.Add(1) == want.Load() {
				done <- struct{}{}
			}
		})
	}()
	payload := make([]byte, 512)

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	sent := 0
	for sent < b.N {
		n := min(batch, b.N-sent)
		want.Store(int64(sent + n))
		for range n {
			_, werr := peer.Write(payload)
			if werr != nil {
				b.Fatal(werr)
			}
		}
		sent += n
		<-done
	}
	b.StopTimer()
	_ = sess.Close()
	<-loopDone
}

func BenchmarkSlotBudgetParallel(b *testing.B) {
	b.Run("headroom", func(b *testing.B) {
		budget := slotBudget{limit: 1 << 40}
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if budget.tryAcquire() {
					budget.release()
				}
			}
		})
	})
	b.Run("saturated", func(b *testing.B) {
		budget := slotBudget{limit: int64(max(1, runtime.GOMAXPROCS(0)/2))}
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if budget.tryAcquire() {
					budget.release()
				}
			}
		})
	})
}

func BenchmarkDialSucceededParallel(b *testing.B) {
	set := New(b.Context(), Dialer{}, socksconn.Timeouts{}, nil)
	defer set.Close()
	e := &entry{}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			set.dialSucceeded(e)
		}
	})
}

func BenchmarkTCPAcceptRelay(b *testing.B) {
	listenProbe, err := (&net.ListenConfig{}).Listen(b.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	listen := listenProbe.Addr().String()
	_ = listenProbe.Close()
	set := New(b.Context(), Dialer{TCP: func(context.Context, string) (net.Conn, error) {
		local, remote := net.Pipe()
		go func() {
			_, _ = io.Copy(remote, remote)
			_ = remote.Close()
		}()
		return local, nil
	}}, socksconn.Timeouts{}, nil)
	defer set.Close()
	set.Apply([]profile.LocalForward{tcpRule(listen, "pipe:1")})

	var d net.Dialer
	msg := []byte("ping")
	reply := make([]byte, len(msg))
	b.ReportAllocs()
	for b.Loop() {
		c, derr := d.DialContext(b.Context(), "tcp", listen)
		if derr != nil {
			b.Fatal(derr)
		}
		_ = c.(*net.TCPConn).SetLinger(0)
		_, werr := c.Write(msg)
		if werr != nil {
			b.Fatal(werr)
		}
		_, rerr := io.ReadFull(c, reply)
		if rerr != nil {
			b.Fatal(rerr)
		}
		_ = c.Close()
	}
}
