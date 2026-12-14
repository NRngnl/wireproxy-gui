package wireproxy

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
)

type benchTunnelPair struct {
	dialTCP   func(context.Context, netip.AddrPort) (*gonet.TCPConn, error)
	listenTCP func(netip.AddrPort) (*gonet.TCPListener, error)
	dialUDP   func(netip.AddrPort, netip.AddrPort) (*gonet.UDPConn, error)
	listenUDP func(netip.AddrPort) (*gonet.UDPConn, error)
	closeFn   func()
}

func newBenchTunnelPair(b *testing.B, fast bool, clientIP, serverIP netip.Addr) benchTunnelPair {
	b.Helper()
	if fast {
		pair := newPairedFastWGTunnels(b, []netip.Addr{clientIP}, []netip.Addr{serverIP}, nil)
		return benchTunnelPair{
			dialTCP:   pair.clientNet.DialContextTCPAddrPort,
			listenTCP: pair.serverNet.ListenTCPAddrPort,
			dialUDP:   pair.clientNet.DialUDPAddrPort,
			listenUDP: pair.serverNet.ListenUDPAddrPort,
			closeFn:   pair.close,
		}
	}
	pair := newPairedUpstreamWGTunnels(b, []netip.Addr{clientIP}, []netip.Addr{serverIP})
	return benchTunnelPair{
		dialTCP:   pair.clientNet.DialContextTCPAddrPort,
		listenTCP: pair.serverNet.ListenTCPAddrPort,
		dialUDP:   pair.clientNet.DialUDPAddrPort,
		listenUDP: pair.serverNet.ListenUDPAddrPort,
		closeFn:   pair.close,
	}
}

func BenchmarkWireGuardTCPThroughput(b *testing.B) {
	const (
		chunkSize   = 256 << 10
		warmupBytes = 512 << 10
	)
	clientIP := netip.MustParseAddr("10.210.0.1")
	serverIP := netip.MustParseAddr("10.210.0.2")
	target := netip.AddrPortFrom(serverIP, 9100)

	for _, tc := range []struct {
		name string
		fast bool
	}{
		{name: "upstream", fast: false},
		{name: "fast", fast: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			pair := newBenchTunnelPair(b, tc.fast, clientIP, serverIP)
			defer pair.closeFn()

			ln, err := pair.listenTCP(target)
			if err != nil {
				b.Fatalf("listenTCP failed: %v", err)
			}
			defer ln.Close()

			srvErr := make(chan error, 1)
			go func() {
				conn, aErr := ln.Accept()
				if aErr != nil {
					srvErr <- aErr
					return
				}
				defer conn.Close()

				drainBuf := make([]byte, 64<<10)
				wErr := drainExact(conn, drainBuf, warmupBytes)
				if wErr != nil {
					srvErr <- wErr
					return
				}
				_, wErr = conn.Write([]byte{1})
				if wErr != nil {
					srvErr <- wErr
					return
				}

				var hdr [8]byte
				_, rErr := io.ReadFull(conn, hdr[:])
				if rErr != nil {
					srvErr <- rErr
					return
				}
				total := int64(binary.BigEndian.Uint64(hdr[:]))
				rErr = drainExact(conn, drainBuf, total)
				if rErr != nil {
					srvErr <- rErr
					return
				}
				_, wErr = conn.Write([]byte{2})
				srvErr <- wErr
			}()

			ctx, cancel := context.WithTimeout(b.Context(), 10*time.Second)
			defer cancel()

			conn, err := pair.dialTCP(ctx, target)
			if err != nil {
				b.Fatalf("dialTCP failed: %v", err)
			}
			defer conn.Close()

			chunk := make([]byte, chunkSize)
			for i := range chunk {
				chunk[i] = byte(i)
			}

			for written := 0; written < warmupBytes; written += len(chunk) {
				_, err = conn.Write(chunk)
				if err != nil {
					b.Fatalf("warmup write failed: %v", err)
				}
			}
			var ack [1]byte
			_, err = io.ReadFull(conn, ack[:])
			if err != nil {
				b.Fatalf("warmup ack failed: %v", err)
			}

			totalBytes := uint64(b.N) * chunkSize
			var hdr [8]byte
			binary.BigEndian.PutUint64(hdr[:], totalBytes)

			b.SetBytes(chunkSize)
			b.ReportAllocs()
			b.ResetTimer()

			_, err = conn.Write(hdr[:])
			if err != nil {
				b.Fatalf("write header failed: %v", err)
			}
			for range b.N {
				_, err = conn.Write(chunk)
				if err != nil {
					b.Fatalf("write chunk failed: %v", err)
				}
			}
			_, err = io.ReadFull(conn, ack[:])
			if err != nil {
				b.Fatalf("read ack failed: %v", err)
			}

			b.StopTimer()
			_ = conn.Close()
			sErr := <-srvErr
			if sErr != nil {
				b.Fatalf("server err: %v", sErr)
			}
		})
	}
}

func drainExact(r io.Reader, buf []byte, total int64) error {
	remaining := total
	for remaining > 0 {
		readLen := min(remaining, int64(len(buf)))
		n, err := r.Read(buf[:readLen])
		if err != nil {
			return err
		}
		remaining -= int64(n)
	}
	return nil
}

func BenchmarkWireGuardTCPLatencyRR(b *testing.B) {
	const msgSize = 64
	clientIP := netip.MustParseAddr("10.211.0.1")
	serverIP := netip.MustParseAddr("10.211.0.2")
	target := netip.AddrPortFrom(serverIP, 9101)

	for _, tc := range []struct {
		name string
		fast bool
	}{
		{name: "upstream", fast: false},
		{name: "fast", fast: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			pair := newBenchTunnelPair(b, tc.fast, clientIP, serverIP)
			defer pair.closeFn()

			ln, err := pair.listenTCP(target)
			if err != nil {
				b.Fatalf("listenTCP failed: %v", err)
			}
			defer ln.Close()

			go func() {
				conn, aErr := ln.Accept()
				if aErr != nil {
					return
				}
				defer conn.Close()
				buf := make([]byte, msgSize)
				for {
					_, rErr := io.ReadFull(conn, buf)
					if rErr != nil {
						return
					}
					_, wErr := conn.Write(buf)
					if wErr != nil {
						return
					}
				}
			}()

			ctx, cancel := context.WithTimeout(b.Context(), 10*time.Second)
			defer cancel()

			conn, err := pair.dialTCP(ctx, target)
			if err != nil {
				b.Fatalf("dialTCP failed: %v", err)
			}
			defer conn.Close()

			req := make([]byte, msgSize)
			resp := make([]byte, msgSize)
			for i := range req {
				req[i] = byte(i + 1)
			}

			for range 16 {
				_, err = conn.Write(req)
				if err != nil {
					b.Fatalf("warmup write failed: %v", err)
				}
				_, err = io.ReadFull(conn, resp)
				if err != nil {
					b.Fatalf("warmup read failed: %v", err)
				}
			}

			b.SetBytes(msgSize)
			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				_, err = conn.Write(req)
				if err != nil {
					b.Fatalf("write failed: %v", err)
				}
				_, err = io.ReadFull(conn, resp)
				if err != nil {
					b.Fatalf("read failed: %v", err)
				}
			}

			b.StopTimer()
		})
	}
}

func BenchmarkWireGuardUDPBurst(b *testing.B) {
	const (
		burstSize = 32
		pktSize   = 1200
	)
	clientIP := netip.MustParseAddr("10.212.0.1")
	serverIP := netip.MustParseAddr("10.212.0.2")
	target := netip.AddrPortFrom(serverIP, 9102)

	for _, tc := range []struct {
		name string
		fast bool
	}{
		{name: "upstream", fast: false},
		{name: "fast", fast: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			pair := newBenchTunnelPair(b, tc.fast, clientIP, serverIP)
			defer pair.closeFn()

			srv, err := pair.listenUDP(target)
			if err != nil {
				b.Fatalf("listenUDP failed: %v", err)
			}
			defer srv.Close()

			go func() {
				buf := make([]byte, 2048)
				for {
					n, raddr, rErr := srv.ReadFrom(buf)
					if rErr != nil {
						return
					}
					_, _ = srv.WriteTo(buf[:n], raddr)
				}
			}()

			cli, err := pair.dialUDP(netip.AddrPort{}, target)
			if err != nil {
				b.Fatalf("dialUDP failed: %v", err)
			}
			defer cli.Close()

			payload := make([]byte, pktSize)
			for i := range payload {
				payload[i] = byte(i)
			}
			recvBuf := make([]byte, 2048)

			for range 4 {
				_ = cli.SetDeadline(time.Now().Add(2 * time.Second))
				_, err = cli.Write(payload)
				if err != nil {
					b.Fatalf("warmup write failed: %v", err)
				}
				_, err = cli.Read(recvBuf)
				if err == nil {
					break
				}
			}
			_ = cli.SetDeadline(time.Time{})

			b.SetBytes(burstSize * pktSize)
			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				for range burstSize {
					_, err = cli.Write(payload)
					if err != nil {
						b.Fatalf("udp write failed: %v", err)
					}
				}
				for range burstSize {
					_, err = cli.Read(recvBuf)
					if err != nil {
						b.Fatalf("udp read failed: %v", err)
					}
				}
			}

			b.StopTimer()
		})
	}
}

func BenchmarkFastTUNBatchReadWrite(b *testing.B) {
	const (
		batchPackets = 128
		udpPayload   = 512
		offset       = device.MessageTransportHeaderSize
	)
	localIP := netip.MustParseAddr("10.213.0.1")
	remoteIP := netip.MustParseAddr("10.213.0.2")
	localPort := uint16(9200)
	remotePort := uint16(9201)

	rawPkt := buildBenchUDPIPv4Packet(remoteIP, remotePort, localIP, localPort, udpPayload)

	for _, tc := range []struct {
		name string
		fast bool
	}{
		{name: "upstream_batch1_outbound", fast: false},
		{name: "fast_batch128_outbound", fast: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var (
				dev     tun.Device
				udpConn *gonet.UDPConn
				err     error
			)
			if tc.fast {
				var fnet *fastNet
				dev, fnet, err = createFastNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
				if err != nil {
					b.Fatalf("createFastNetTUN failed: %v", err)
				}
				udpConn, err = fnet.DialUDPAddrPort(netip.AddrPortFrom(localIP, localPort), netip.AddrPortFrom(remoteIP, remotePort))
			} else {
				var unet *netstack.Net
				dev, unet, err = netstack.CreateNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
				if err != nil {
					b.Fatalf("CreateNetTUN failed: %v", err)
				}
				udpConn, err = unet.DialUDPAddrPort(netip.AddrPortFrom(localIP, localPort), netip.AddrPortFrom(remoteIP, remotePort))
			}
			if err != nil {
				_ = dev.Close()
				b.Fatalf("DialUDPAddrPort failed: %v", err)
			}

			batchSize := dev.BatchSize()
			outBufs := make([][]byte, batchSize)
			outSizes := make([]int, batchSize)
			for i := range outBufs {
				outBufs[i] = make([]byte, offset+2048)
			}
			payload := make([]byte, udpPayload)

			readReq := make(chan int, 1)
			readDone := make(chan error, 1)
			var readerWG sync.WaitGroup
			readerWG.Go(func() {
				for targetCount := range readReq {
					got := 0
					var lastErr error
					for got < targetCount {
						want := min(batchSize, targetCount-got)
						n, rErr := dev.Read(outBufs[:want], outSizes[:want], offset)
						if rErr != nil {
							lastErr = rErr
							break
						}
						got += n
					}
					readDone <- lastErr
				}
			})

			b.SetBytes(int64(batchPackets * len(rawPkt)))
			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				if tc.fast {
					for range batchPackets {
						_, err = udpConn.Write(payload)
						if err != nil {
							b.Fatalf("udpConn.Write failed: %v", err)
						}
					}
					readReq <- batchPackets
					rErr := <-readDone
					if rErr != nil {
						b.Fatalf("dev.Read failed: %v", rErr)
					}
				} else {
					readReq <- batchPackets
					for range batchPackets {
						_, err = udpConn.Write(payload)
						if err != nil {
							b.Fatalf("udpConn.Write failed: %v", err)
						}
					}
					rErr := <-readDone
					if rErr != nil {
						b.Fatalf("dev.Read failed: %v", rErr)
					}
				}
			}

			b.StopTimer()
			close(readReq)
			_ = udpConn.Close()
			_ = dev.Close()
			readerWG.Wait()
		})
	}

	for _, tc := range []struct {
		name string
		fast bool
	}{
		{name: "upstream_batch1_roundtrip", fast: false},
		{name: "fast_batch128_roundtrip", fast: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var (
				dev     tun.Device
				udpConn *gonet.UDPConn
				err     error
			)
			if tc.fast {
				var fnet *fastNet
				dev, fnet, err = createFastNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
				if err != nil {
					b.Fatalf("createFastNetTUN failed: %v", err)
				}
				udpConn, err = fnet.ListenUDPAddrPort(netip.AddrPortFrom(localIP, localPort))
			} else {
				var unet *netstack.Net
				dev, unet, err = netstack.CreateNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
				if err != nil {
					b.Fatalf("CreateNetTUN failed: %v", err)
				}
				udpConn, err = unet.ListenUDPAddrPort(netip.AddrPortFrom(localIP, localPort))
			}
			if err != nil {
				_ = dev.Close()
				b.Fatalf("ListenUDPAddrPort failed: %v", err)
			}

			var echoWG sync.WaitGroup
			echoWG.Go(func() {
				buf := make([]byte, 2048)
				for {
					n, raddr, rErr := udpConn.ReadFrom(buf)
					if rErr != nil {
						return
					}
					_, _ = udpConn.WriteTo(buf[:n], raddr)
				}
			})

			batchSize := dev.BatchSize()
			inBufs := make([][]byte, batchPackets)
			for i := range inBufs {
				buf := make([]byte, offset+len(rawPkt))
				copy(buf[offset:], rawPkt)
				inBufs[i] = buf
			}
			outBufs := make([][]byte, batchSize)
			outSizes := make([]int, batchSize)
			for i := range outBufs {
				outBufs[i] = make([]byte, offset+2048)
			}

			readReq := make(chan int, 1)
			readDone := make(chan error, 1)
			var readerWG sync.WaitGroup
			readerWG.Go(func() {
				for targetCount := range readReq {
					got := 0
					var lastErr error
					for got < targetCount {
						want := min(batchSize, targetCount-got)
						n, rErr := dev.Read(outBufs[:want], outSizes[:want], offset)
						if rErr != nil {
							lastErr = rErr
							break
						}
						got += n
					}
					readDone <- lastErr
				}
			})

			b.SetBytes(int64(batchPackets * len(rawPkt)))
			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				readReq <- batchPackets
				for sent := 0; sent < batchPackets; sent += batchSize {
					end := min(sent+batchSize, batchPackets)
					_, err = dev.Write(inBufs[sent:end], offset)
					if err != nil {
						b.Fatalf("tun.Write failed: %v", err)
					}
				}
				rErr := <-readDone
				if rErr != nil {
					b.Fatalf("tun.Read failed: %v", rErr)
				}
			}

			b.StopTimer()
			close(readReq)
			_ = udpConn.Close()
			_ = dev.Close()
			readerWG.Wait()
			echoWG.Wait()
		})
	}
}

func BenchmarkFastNetDialAddrPort(b *testing.B) {
	localIP := netip.MustParseAddr("10.214.0.1")
	target := netip.AddrPortFrom(netip.MustParseAddr("10.214.0.2"), 9300)
	targetStr := target.String()
	ctx := b.Context()

	b.Run("upstream_DialContext_UDP", func(b *testing.B) {
		uDev, uNet, err := netstack.CreateNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
		if err != nil {
			b.Fatalf("CreateNetTUN failed: %v", err)
		}
		defer uDev.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			c, dErr := uNet.DialContext(ctx, "udp", targetStr)
			if dErr != nil {
				b.Fatal(dErr)
			}
			_ = c.Close()
		}
		b.StopTimer()
	})

	b.Run("fast_DialContext_UDP", func(b *testing.B) {
		fDev, fNet, err := createFastNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
		if err != nil {
			b.Fatalf("createFastNetTUN failed: %v", err)
		}
		defer fDev.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			c, dErr := fNet.DialContext(ctx, "udp", targetStr)
			if dErr != nil {
				b.Fatal(dErr)
			}
			_ = c.Close()
		}
		b.StopTimer()
	})

	b.Run("fast_DialUDPAddrPort", func(b *testing.B) {
		fDev, fNet, err := createFastNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
		if err != nil {
			b.Fatalf("createFastNetTUN failed: %v", err)
		}
		defer fDev.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			c, dErr := fNet.DialUDPAddrPort(netip.AddrPort{}, target)
			if dErr != nil {
				b.Fatal(dErr)
			}
			_ = c.Close()
		}
		b.StopTimer()
	})

	b.Run("upstream_DialContext_TCP", func(b *testing.B) {
		uDev, uNet, err := netstack.CreateNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
		if err != nil {
			b.Fatalf("CreateNetTUN failed: %v", err)
		}
		defer uDev.Close()
		ln, lErr := uNet.ListenTCPAddrPort(netip.AddrPortFrom(localIP, 0))
		if lErr != nil {
			b.Fatal(lErr)
		}
		defer ln.Close()
		go acceptAndCloseAll(ln)
		addrStr := ln.Addr().String()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			c, dErr := uNet.DialContext(ctx, "tcp", addrStr)
			if dErr != nil {
				b.Fatal(dErr)
			}
			_ = c.Close()
		}
		b.StopTimer()
	})

	b.Run("fast_DialContext_TCP", func(b *testing.B) {
		fDev, fNet, err := createFastNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
		if err != nil {
			b.Fatalf("createFastNetTUN failed: %v", err)
		}
		defer fDev.Close()
		ln, lErr := fNet.ListenTCPAddrPort(netip.AddrPortFrom(localIP, 0))
		if lErr != nil {
			b.Fatal(lErr)
		}
		defer ln.Close()
		go acceptAndCloseAll(ln)
		addrStr := ln.Addr().String()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			c, dErr := fNet.DialContext(ctx, "tcp", addrStr)
			if dErr != nil {
				b.Fatal(dErr)
			}
			_ = c.Close()
		}
		b.StopTimer()
	})

	b.Run("fast_DialContextTCPAddrPort", func(b *testing.B) {
		fDev, fNet, err := createFastNetTUN([]netip.Addr{localIP}, nil, fastTUNDefaultMTU)
		if err != nil {
			b.Fatalf("createFastNetTUN failed: %v", err)
		}
		defer fDev.Close()
		ln, lErr := fNet.ListenTCPAddrPort(netip.AddrPortFrom(localIP, 0))
		if lErr != nil {
			b.Fatal(lErr)
		}
		defer ln.Close()
		go acceptAndCloseAll(ln)
		lnAddr := netip.MustParseAddrPort(ln.Addr().String())
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			c, dErr := fNet.DialContextTCPAddrPort(ctx, lnAddr)
			if dErr != nil {
				b.Fatal(dErr)
			}
			_ = c.Close()
		}
		b.StopTimer()
	})
}

func acceptAndCloseAll(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_ = c.Close()
	}
}

func buildBenchUDPIPv4Packet(srcIP netip.Addr, srcPort uint16, dstIP netip.Addr, dstPort uint16, payloadLen int) []byte {
	const (
		ipHdrLen  = 20
		udpHdrLen = 8
	)
	totalLen := ipHdrLen + udpHdrLen + payloadLen
	pkt := make([]byte, totalLen)
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[8] = 64
	pkt[9] = 17
	src4 := srcIP.As4()
	dst4 := dstIP.As4()
	copy(pkt[12:16], src4[:])
	copy(pkt[16:20], dst4[:])

	ipSum := ipv4Checksum(pkt[:ipHdrLen])
	binary.BigEndian.PutUint16(pkt[10:12], ipSum)

	udp := pkt[ipHdrLen:]
	binary.BigEndian.PutUint16(udp[0:2], srcPort)
	binary.BigEndian.PutUint16(udp[2:4], dstPort)
	binary.BigEndian.PutUint16(udp[4:6], uint16(udpHdrLen+payloadLen))
	for i := udpHdrLen; i < len(udp); i++ {
		udp[i] = byte(i)
	}
	return pkt
}

func ipv4Checksum(hdr []byte) uint16 {
	var sum uint32
	for i := 0; i < len(hdr); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(hdr[i : i+2]))
	}
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}
