package socksconn

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	socks5 "github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/statute"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/waiter"
)

var (
	errLocalAddrNotTCP = errors.New("local address is not TCP")
	errGvisorUDPRead   = errors.New("gvisor udp read")
)

const (
	maxUDPAssocTargets    = 4096
	maxUDPPendingPackets  = 16
	maxUDPPendingBytes    = 64 * 1024
	maxGvisorUDPBurst     = 64
	fastDialFailThreshold = 5 * time.Millisecond
)

// PendingPackets is a bounded FIFO queue of copied datagram payloads buffered
// while an outbound UDP socket is dialing. The zero value is ready to use.
// PendingPackets is not safe for concurrent use; callers must synchronize access.
type PendingPackets struct {
	packets [][]byte
	bytes   int
}

// Enqueue appends a copy of p if doing so stays within maxPackets and maxBytes.
// It reports whether p was queued.
func (q *PendingPackets) Enqueue(p []byte, maxPackets, maxBytes int) bool {
	if maxPackets <= 0 || maxBytes < 0 || len(q.packets) >= maxPackets || len(p) > maxBytes-q.bytes {
		return false
	}
	q.packets = append(q.packets, slices.Clone(p))
	q.bytes += len(p)
	return true
}

// Take returns all queued packets in FIFO order and resets the queue.
func (q *PendingPackets) Take() [][]byte {
	pkts := q.packets
	q.packets = nil
	q.bytes = 0
	return pkts
}

// Clear drops all queued packets and resets the queue.
func (q *PendingPackets) Clear() {
	q.packets = nil
	q.bytes = 0
}

// Len returns the number of queued packets.
func (q *PendingPackets) Len() int {
	return len(q.packets)
}

// Bytes returns the total payload size of queued packets.
func (q *PendingPackets) Bytes() int {
	return q.bytes
}

func (q *PendingPackets) dropFirst() bool {
	if len(q.packets) == 0 {
		return false
	}
	q.bytes -= len(q.packets[0])
	q.packets[0] = nil
	q.packets = q.packets[1:]
	if len(q.packets) == 0 {
		q.packets = nil
	}
	return true
}

func (q *PendingPackets) prepend(rem [][]byte) {
	if len(rem) == 0 {
		return
	}
	combined := make([][]byte, 0, len(rem)+len(q.packets))
	combined = append(combined, rem...)
	combined = append(combined, q.packets...)
	for _, p := range rem {
		q.bytes += len(p)
	}
	q.packets = combined
}

type udpAssocKey struct {
	src     netip.AddrPort
	dst     netip.AddrPort
	dstFQDN string
	dstPort uint16
}

func (k udpAssocKey) dstAddrString() string {
	if k.dstFQDN != "" {
		return net.JoinHostPort(k.dstFQDN, strconv.Itoa(int(k.dstPort)))
	}
	return k.dst.String()
}

type udpAssocTarget struct {
	ready      atomic.Bool
	conn       net.Conn
	pending    PendingPackets
	headerCopy []byte
	isRedial   bool
}

var udpBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, UDPBufferSize)
		return &buf
	},
}

type udpBindConn interface {
	ReadFromUDP(b []byte) (int, *net.UDPAddr, error)
	WriteTo(b []byte, addr net.Addr) (int, error)
	LocalAddr() net.Addr
	Close() error
}

func defaultListenUDP(laddr *net.UDPAddr) (udpBindConn, error) {
	return net.ListenUDP("udp", laddr)
}

func parseSOCKS5UDP(b []byte) (netip.AddrPort, string, uint16, []byte, []byte, bool) {
	if len(b) < 5 {
		return netip.AddrPort{}, "", 0, nil, nil, false
	}
	switch b[3] {
	case statute.ATYPIPv4:
		const headLen = 4 + net.IPv4len + 2
		if len(b) < headLen {
			return netip.AddrPort{}, "", 0, nil, nil, false
		}
		addr := netip.AddrFrom4([4]byte(b[4:8]))
		port := binary.BigEndian.Uint16(b[8:10])
		return netip.AddrPortFrom(addr, port), "", 0, b[:headLen], b[headLen:], true
	case statute.ATYPIPv6:
		const headLen = 4 + net.IPv6len + 2
		if len(b) < headLen {
			return netip.AddrPort{}, "", 0, nil, nil, false
		}
		addr := netip.AddrFrom16([16]byte(b[4:20]))
		port := binary.BigEndian.Uint16(b[20:22])
		return netip.AddrPortFrom(addr, port), "", 0, b[:headLen], b[headLen:], true
	case statute.ATYPDomain:
		addrLen := int(b[4])
		headLen := 5 + addrLen + 2
		if len(b) < headLen {
			return netip.AddrPort{}, "", 0, nil, nil, false
		}
		port := binary.BigEndian.Uint16(b[5+addrLen : headLen])
		return netip.AddrPort{}, string(b[5 : 5+addrLen]), port, b[:headLen], b[headLen:], true
	default:
		return netip.AddrPort{}, "", 0, nil, nil, false
	}
}

func copySOCKS5UDPHeader(hdr []byte) []byte {
	cp := slices.Clone(hdr)
	cp[0] = 0
	cp[1] = 0
	return cp
}

// NormalizeAddrPort converts IPv4-mapped IPv6 addresses to IPv4 while leaving
// other addresses unchanged.
func NormalizeAddrPort(ap netip.AddrPort) netip.AddrPort {
	if ap.Addr().Is4In6() {
		return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	}
	return ap
}

// ClearIdleTimeoutMiddleware clears the TCP idle timeout on a SOCKS5 UDP
// ASSOCIATE control connection when the underlying writer supports it.
func ClearIdleTimeoutMiddleware(_ context.Context, writer io.Writer, _ *socks5.Request) error {
	if c, ok := writer.(interface{ ClearIdleTimeout() error }); ok {
		return c.ClearIdleTimeout()
	}
	return nil
}

func gvisorUDPTarget(conn net.Conn) (tcpip.Endpoint, *waiter.Queue, *UDPConn, bool) {
	var udpConn *UDPConn
	if uc, ok := conn.(*UDPConn); ok {
		udpConn = uc
		conn = uc.Conn
	}
	if _, isGvisor := unwrapConn(conn).(*gonet.UDPConn); !isGvisor {
		return nil, nil, nil, false
	}
	ep, wq, epOK := GvisorEndpoint(conn)
	if !epOK {
		return nil, nil, nil, false
	}
	return ep, wq, udpConn, true
}

func osUDPTarget(conn net.Conn) (syscall.RawConn, *UDPConn, bool) {
	var udpConn *UDPConn
	if uc, ok := conn.(*UDPConn); ok {
		udpConn = uc
		conn = uc.Conn
	}
	rawUDP, isUDP := conn.(*net.UDPConn)
	if !isUDP {
		return nil, nil, false
	}
	raw, err := rawUDP.SyscallConn()
	if err != nil {
		return nil, nil, false
	}
	return raw, udpConn, true
}

func readGvisorUDPReplies(
	ep tcpip.Endpoint,
	wq *waiter.Queue,
	udpConn *UDPConn,
	headerCopy []byte,
	writeReply func([]byte) bool,
	onReadErr func(error),
) {
	const events = waiter.ReadableEvents | waiter.EventErr | waiter.EventHUp
	waitEntry, notifyCh := waiter.NewChannelEntry(events)
	wq.EventRegister(&waitEntry)
	defer wq.EventUnregister(&waitEntry)

	if udpConn != nil {
		udpConn.idle.setWakeCh(notifyCh)
		defer udpConn.idle.setWakeCh(nil)
		udpConn.idle.ensureActivity()
	}

	hdrLen := len(headerCopy)
	var (
		w         tcpip.SliceWriter
		timer     *time.Timer
		timeoutCh <-chan time.Time
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		if udpConn != nil && udpConn.idle.readStopped() {
			onReadErr(os.ErrDeadlineExceeded)
			return
		}
		if ep.Readiness(events) == 0 {
			if udpConn != nil {
				remaining, hasDeadline := udpConn.idle.nextReadWait()
				var expired bool
				timer, timeoutCh, expired = armIdleTimer(timer, remaining, hasDeadline)
				if expired {
					onReadErr(os.ErrDeadlineExceeded)
					return
				}
			}
			select {
			case <-notifyCh:
			case <-timeoutCh:
			}
			continue
		}

		bufPtr := udpBufferPool.Get().(*[]byte)
		replyBuf := *bufPtr
		copy(replyBuf[:hdrLen], headerCopy)
		done := false
		for range maxGvisorUDPBurst {
			w = replyBuf[hdrLen:]
			res, terr := ep.Read(&w, tcpip.ReadOptions{})
			if terr != nil {
				if _, ok := terr.(*tcpip.ErrWouldBlock); ok {
					break
				}
				if _, ok := terr.(*tcpip.ErrClosedForReceive); ok {
					onReadErr(io.EOF)
				} else {
					onReadErr(fmt.Errorf("%w: %s", errGvisorUDPRead, terr.String()))
				}
				done = true
				break
			}
			if udpConn != nil {
				udpConn.idle.recordActivity(udpConn.idle.elapsedNs())
			}
			if !writeReply(replyBuf[:hdrLen+res.Count]) {
				done = true
				break
			}
		}
		udpBufferPool.Put(bufPtr)
		if done {
			return
		}
	}
}

func readFallbackUDPReplies(
	conn net.Conn,
	headerCopy []byte,
	writeReply func([]byte) bool,
	onReadErr func(error),
) {
	bufPtr := udpBufferPool.Get().(*[]byte)
	defer udpBufferPool.Put(bufPtr)
	replyBuf := *bufPtr
	hdrLen := len(headerCopy)
	copy(replyBuf[:hdrLen], headerCopy)

	for {
		rn, readErr := conn.Read(replyBuf[hdrLen:])
		if rn > 0 || readErr == nil {
			if !writeReply(replyBuf[:hdrLen+rn]) {
				return
			}
		}
		if readErr != nil {
			onReadErr(readErr)
			return
		}
	}
}

// AssociateHandler handles SOCKS5 UDP ASSOCIATE requests with full-size UDP
// buffers, isolated per-destination expiration and failure recovery, and
// lifecycle cancellation tied to parentCtx. When onError is non-nil, terminal
// per-packet relay failures and unexpected read errors are reported with
// rate-limited, allowlisted reasons.
func AssociateHandler(
	parentCtx context.Context,
	dial func(context.Context, string, string) (net.Conn, error),
	onError func(error),
) func(context.Context, io.Writer, *socks5.Request) error {
	return associateHandler(parentCtx, dial, onError, defaultListenUDP, defaultUDPErrorInterval)
}

func associateHandler(
	parentCtx context.Context,
	dial func(context.Context, string, string) (net.Conn, error),
	onError func(error),
	listenUDP func(*net.UDPAddr) (udpBindConn, error),
	errorInterval time.Duration,
) func(context.Context, io.Writer, *socks5.Request) error {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if listenUDP == nil {
		listenUDP = defaultListenUDP
	}
	return func(_ context.Context, writer io.Writer, request *socks5.Request) error {
		err := parentCtx.Err()
		if err != nil {
			return err
		}
		tcpAddr, ok := request.LocalAddr.(*net.TCPAddr)
		if !ok {
			_ = socks5.SendReply(writer, statute.RepServerFailure, nil)
			return fmt.Errorf("%w: %T", errLocalAddrNotTCP, request.LocalAddr)
		}

		bindLn, err := listenUDP(&net.UDPAddr{IP: tcpAddr.IP, Port: 0})
		if err != nil {
			_ = socks5.SendReply(writer, statute.RepServerFailure, nil)
			return err
		}
		if pc, pcOK := bindLn.(net.PacketConn); pcOK {
			TuneUDPConn(pc)
		}

		err = socks5.SendReply(writer, statute.RepSuccess, bindLn.LocalAddr())
		if err != nil {
			_ = bindLn.Close()
			return err
		}

		rawBindUDP, isRawBindUDP := bindLn.(*net.UDPConn)

		var allowedSrcIP netip.Addr
		var allowedSrcPort uint16
		if request.DestAddr != nil {
			if len(request.DestAddr.IP) > 0 && !request.DestAddr.IP.IsUnspecified() {
				if ip, ipOK := netip.AddrFromSlice(request.DestAddr.IP); ipOK {
					allowedSrcIP = ip.Unmap()
				}
			}
			if request.DestAddr.Port > 0 && request.DestAddr.Port <= math.MaxUint16 {
				allowedSrcPort = uint16(request.DestAddr.Port)
			}
		}

		assocCtx, assocCancel := context.WithCancel(parentCtx)
		var (
			mu        sync.RWMutex
			closed    atomic.Bool
			targets   = map[udpAssocKey]*udpAssocTarget{}
			closeOnce sync.Once
		)
		closeAll := func() {
			closeOnce.Do(func() {
				closed.Store(true)
				assocCancel()
				mu.Lock()
				conns := make([]net.Conn, 0, len(targets))
				for key, target := range targets {
					if target.conn != nil {
						conns = append(conns, target.conn)
					}
					delete(targets, key)
				}
				mu.Unlock()

				_ = bindLn.Close()
				for _, conn := range conns {
					_ = conn.Close()
				}
			})
		}
		isClosed := func() bool {
			return closed.Load() || parentCtx.Err() != nil
		}

		reporter := newUDPErrorReporter(errorInterval, onError)
		var wg sync.WaitGroup
		stopAfter := context.AfterFunc(parentCtx, closeAll)
		defer stopAfter()
		defer reporter.close()
		defer wg.Wait()
		defer closeAll()

		err = parentCtx.Err()
		if err != nil {
			return err
		}

		removeTarget := func(key udpAssocKey, target *udpAssocTarget) {
			mu.Lock()
			if targets[key] == target {
				delete(targets, key)
			}
			conn := target.conn
			mu.Unlock()
			if conn != nil {
				_ = conn.Close()
			}
		}

		runTarget := func(key udpAssocKey, target *udpAssocTarget, srcAddrPort netip.AddrPort, srcAddr *net.UDPAddr) {
			defer wg.Done()

			dstAddr := key.dstAddrString()
			var conn net.Conn

		dialLoop:
			for {
				dialStart := time.Now()
				dialed, dialErr := dial(assocCtx, "udp", dstAddr)
				if dialErr != nil {
					if isClosed() {
						removeTarget(key, target)
						return
					}
					op := udpOpDial
					if target.isRedial {
						op = udpOpRedial
					}
					mu.Lock()
					if closed.Load() || targets[key] != target {
						mu.Unlock()
						return
					}
					if target.pending.Len() > 1 && time.Since(dialStart) < fastDialFailThreshold {
						target.pending.dropFirst()
						mu.Unlock()
						reporter.report(op, dialErr)
						continue dialLoop
					}
					dropCount := max(target.pending.Len(), 1)
					target.pending.Clear()
					delete(targets, key)
					mu.Unlock()
					for range dropCount {
						reporter.report(op, dialErr)
					}
					return
				}

				mu.Lock()
				if closed.Load() || targets[key] != target {
					mu.Unlock()
					_ = dialed.Close()
					return
				}
				target.conn = dialed
				conn = dialed
				mu.Unlock()

				for {
					mu.Lock()
					if closed.Load() || targets[key] != target {
						mu.Unlock()
						_ = conn.Close()
						return
					}
					if target.pending.Len() == 0 {
						target.ready.Store(true)
						mu.Unlock()
						break dialLoop
					}
					batch := target.pending.Take()
					mu.Unlock()

					for i, pkt := range batch {
						_, writeErr := conn.Write(pkt)
						if writeErr == nil {
							continue
						}
						if !target.isRedial && errors.Is(writeErr, net.ErrClosed) && !isClosed() {
							mu.Lock()
							if closed.Load() || targets[key] != target {
								mu.Unlock()
								_ = conn.Close()
								return
							}
							target.conn = nil
							target.isRedial = true
							target.pending.prepend(batch[i:])
							mu.Unlock()
							_ = conn.Close()
							continue dialLoop
						}
						op := udpOpWrite
						if target.isRedial {
							op = udpOpRetryWrite
						}
						removeTarget(key, target)
						if !isClosed() {
							reporter.report(op, writeErr)
						}
						return
					}
				}
			}

			defer removeTarget(key, target)

			if len(target.headerCopy) >= UDPBufferSize {
				return
			}

			writeReply := func(pkt []byte) bool {
				var writeErr error
				if isRawBindUDP {
					_, writeErr = rawBindUDP.WriteToUDPAddrPort(pkt, srcAddrPort)
				} else {
					_, writeErr = bindLn.WriteTo(pkt, srcAddr)
				}
				if writeErr != nil {
					if isClosed() {
						return false
					}
					reporter.report(udpOpReplyWrite, writeErr)
					if errors.Is(writeErr, net.ErrClosed) {
						return false
					}
				}
				return true
			}

			onReadErr := func(readErr error) {
				if !isClosed() &&
					!errors.Is(readErr, os.ErrDeadlineExceeded) &&
					!errors.Is(readErr, io.EOF) &&
					!errors.Is(readErr, net.ErrClosed) {
					reporter.report(udpOpTargetRead, readErr)
				}
			}

			if ep, wq, udpConn, gvisorOK := gvisorUDPTarget(conn); gvisorOK {
				readGvisorUDPReplies(ep, wq, udpConn, target.headerCopy, writeReply, onReadErr)
				return
			}
			if rawConn, udpConn, osOK := osUDPTarget(conn); osOK {
				readOSUDPReplies(rawConn, conn, udpConn, target.headerCopy, writeReply, onReadErr)
				return
			}
			readFallbackUDPReplies(conn, target.headerCopy, writeReply, onReadErr)
		}

		enqueueOrStartTarget := func(
			key udpAssocKey,
			srcAddrPort netip.AddrPort,
			srcAddr *net.UDPAddr,
			hdr []byte,
			data []byte,
			isRedial bool,
		) *udpAssocTarget {
			mu.Lock()
			if closed.Load() {
				mu.Unlock()
				return nil
			}
			if existing := targets[key]; existing != nil {
				if existing.ready.Load() {
					mu.Unlock()
					return existing
				}
				existing.pending.Enqueue(data, maxUDPPendingPackets, maxUDPPendingBytes)
				mu.Unlock()
				return nil
			}
			if len(targets) >= maxUDPAssocTargets || len(data) > maxUDPPendingBytes {
				mu.Unlock()
				return nil
			}

			target := &udpAssocTarget{
				headerCopy: copySOCKS5UDPHeader(hdr),
				isRedial:   isRedial,
			}
			target.pending.Enqueue(data, maxUDPPendingPackets, maxUDPPendingBytes)
			targets[key] = target
			wg.Add(1)
			mu.Unlock()

			go runTarget(key, target, srcAddrPort, srcAddr)
			return nil
		}

		wg.Go(func() {
			defer closeAll()

			bufPtr := udpBufferPool.Get().(*[]byte)
			defer udpBufferPool.Put(bufPtr)
			buf := *bufPtr

			for {
				var (
					n           int
					srcAddrPort netip.AddrPort
					srcAddr     *net.UDPAddr
					readErr     error
				)
				if isRawBindUDP {
					n, srcAddrPort, readErr = rawBindUDP.ReadFromUDPAddrPort(buf)
					if readErr == nil {
						srcAddrPort = NormalizeAddrPort(srcAddrPort)
					}
				} else {
					n, srcAddr, readErr = bindLn.ReadFromUDP(buf)
					if readErr == nil && srcAddr != nil {
						srcAddrPort = NormalizeAddrPort(srcAddr.AddrPort())
					}
				}
				if readErr != nil {
					if isClosed() {
						return
					}
					reporter.report(udpOpClientRead, readErr)
					if errors.Is(readErr, io.EOF) || errors.Is(readErr, net.ErrClosed) {
						return
					}
					continue
				}

				dstAP, dstFQDN, dstPort, hdr, data, parsed := parseSOCKS5UDP(buf[:n])
				if !parsed {
					continue
				}

				if allowedSrcIP.IsValid() && srcAddrPort.Addr() != allowedSrcIP {
					continue
				}
				if allowedSrcPort != 0 && srcAddrPort.Port() != allowedSrcPort {
					continue
				}

				key := udpAssocKey{
					src:     srcAddrPort,
					dst:     dstAP,
					dstFQDN: dstFQDN,
					dstPort: dstPort,
				}

				mu.RLock()
				target := targets[key]
				mu.RUnlock()

				if target == nil || !target.ready.Load() {
					target = enqueueOrStartTarget(key, srcAddrPort, srcAddr, hdr, data, false)
					if target == nil {
						continue
					}
				}

				_, writeErr := target.conn.Write(data)
				if writeErr != nil {
					removeTarget(key, target)
					if !errors.Is(writeErr, net.ErrClosed) {
						if !isClosed() {
							reporter.report(udpOpWrite, writeErr)
						}
						continue
					}
					if isClosed() {
						continue
					}
					redialed := enqueueOrStartTarget(key, srcAddrPort, srcAddr, hdr, data, true)
					if redialed != nil {
						_, retryWriteErr := redialed.conn.Write(data)
						if retryWriteErr != nil {
							removeTarget(key, redialed)
							if !isClosed() {
								reporter.report(udpOpRetryWrite, retryWriteErr)
							}
						}
					}
				}
			}
		})

		ctrlBuf := make([]byte, 256)
		for {
			_, ctrlErr := request.Reader.Read(ctrlBuf)
			if ctrlErr != nil {
				closeAll()
				if errors.Is(ctrlErr, io.EOF) || errors.Is(ctrlErr, net.ErrClosed) {
					return nil
				}
				return ctrlErr
			}
		}
	}
}
