package localforward

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"

	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
)

const (
	udpPendingPackets = 8
	udpPendingBytes   = 64 << 10
)

var replyBuffers = sync.Pool{New: func() any {
	buf := make([]byte, socksconn.UDPBufferSize)
	return &buf
}}

type udpSession struct {
	conn         udpSessionConn
	pending      [][]byte
	pendingBytes int
}

func (s *udpSession) enqueue(p []byte) {
	if len(s.pending) >= udpPendingPackets || s.pendingBytes+len(p) > udpPendingBytes {
		return
	}
	s.pending = append(s.pending, append([]byte(nil), p...))
	s.pendingBytes += len(p)
}

func (s *udpSession) takePending() [][]byte {
	pending := s.pending
	s.pending = nil
	s.pendingBytes = 0
	return pending
}

type udpPacketConn interface {
	readFrom([]byte) (int, netip.AddrPort, error)
	writeTo([]byte, netip.AddrPort)
}

type udpAddrPortConn struct {
	*net.UDPConn
}

func (c udpAddrPortConn) readFrom(b []byte) (int, netip.AddrPort, error) {
	return c.ReadFromUDPAddrPort(b)
}

func (c udpAddrPortConn) writeTo(b []byte, addr netip.AddrPort) {
	_, _ = c.WriteToUDPAddrPort(b, addr)
}

type genericPacketConn struct {
	net.PacketConn
}

func (c genericPacketConn) readFrom(b []byte) (int, netip.AddrPort, error) {
	for {
		n, addr, err := c.ReadFrom(b)
		if err != nil {
			return n, netip.AddrPort{}, err
		}
		if ua, ok := addr.(*net.UDPAddr); ok {
			return n, ua.AddrPort(), nil
		}
		ap, perr := netip.ParseAddrPort(addr.String())
		if perr == nil {
			return n, ap, nil
		}
	}
}

func (c genericPacketConn) writeTo(b []byte, addr netip.AddrPort) {
	_, _ = c.WriteTo(b, net.UDPAddrFromAddrPort(addr))
}

func newUDPPacketConn(pc net.PacketConn) udpPacketConn {
	if uc, ok := pc.(*net.UDPConn); ok {
		return udpAddrPortConn{UDPConn: uc}
	}
	return genericPacketConn{PacketConn: pc}
}

func (s *Set) bindUDP(ctx context.Context, e *entry) (func(), error) {
	var lc net.ListenConfig
	packetConn, err := lc.ListenPacket(ctx, "udp", e.rule.ListenAddr)
	if err != nil {
		return nil, err
	}
	socksconn.TuneUDPConn(packetConn)
	e.closer = func() { _ = packetConn.Close() }
	return func() {
		s.serveUDP(ctx, e, packetConn)
	}, nil
}

func (s *Set) serveUDP(ctx context.Context, e *entry, packetConn net.PacketConn) {
	pc := newUDPPacketConn(packetConn)
	var (
		mu       sync.RWMutex
		sessions = map[netip.AddrPort]*udpSession{}
		wg       sync.WaitGroup
	)
	closing := false
	defer func() {
		mu.Lock()
		closing = true
		for _, sess := range sessions {
			if sess.conn != nil {
				_ = sess.conn.Close()
			}
		}
		mu.Unlock()
		wg.Wait()
	}()

	retire := func(key netip.AddrPort, sess *udpSession) {
		mu.Lock()
		if sessions[key] == sess {
			delete(sessions, key)
		}
		conn := sess.conn
		mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
	}

	abandon := func(key netip.AddrPort, sess *udpSession, conn udpSessionConn, err error) udpSessionConn {
		_ = conn.Close()
		if ctx.Err() == nil {
			s.dialFailed(e, err)
		}
		retire(key, sess)
		return nil
	}

	dialAndSend := func(key netip.AddrPort, sess *udpSession, first []byte) udpSessionConn {
		dialCtx, cancel := socksconn.DialContext(ctx, ctx, s.timeouts.Dial)
		raw, err := s.dial.UDP(dialCtx, e.rule.TargetAddr)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				s.dialFailed(e, err)
			}
			retire(key, sess)
			return nil
		}
		conn := wrapUDPSession(raw, s.timeouts.UDPIdle)
		_, werr := conn.Write(first)
		if werr != nil {
			return abandon(key, sess, conn, werr)
		}
		s.dialSucceeded(e)
		for {
			mu.Lock()
			stale := sessions[key] != sess || ctx.Err() != nil || closing
			pending := sess.takePending()
			if stale || len(pending) == 0 {
				sess.conn = conn
			}
			mu.Unlock()
			if stale {
				_ = conn.Close()
				return nil
			}
			if len(pending) == 0 {
				return conn
			}
			for _, p := range pending {
				_, werr = conn.Write(p)
				if werr != nil {
					return abandon(key, sess, conn, werr)
				}
			}
		}
	}

	open := func(key netip.AddrPort, sess *udpSession, first []byte) {
		conn := dialAndSend(key, sess, first)
		if conn == nil {
			return
		}
		_ = conn.readLoop(func(reply []byte) {
			pc.writeTo(reply, key)
		})
		retire(key, sess)
	}

	start := func(key netip.AddrPort, first []byte) bool {
		if !s.udpBudget.tryAcquire() {
			return false
		}
		sess := &udpSession{}
		sessions[key] = sess
		payload := append([]byte(nil), first...)
		wg.Go(func() {
			defer s.udpBudget.release()
			initial := payload
			payload = nil
			open(key, sess, initial)
		})
		return true
	}

	buf := make([]byte, socksconn.UDPBufferSize)
	for {
		n, source, err := pc.readFrom(buf)
		if err != nil {
			s.fail(ctx, e, err)
			return
		}
		mu.RLock()
		sess, ok := sessions[source]
		var conn udpSessionConn
		if ok {
			conn = sess.conn
		}
		mu.RUnlock()
		if !ok {
			mu.Lock()
			admitted := start(source, buf[:n])
			mu.Unlock()
			if !admitted {
				s.dialFailed(e, ErrSessionLimitReached)
			}
			continue
		}
		if conn == nil {
			mu.Lock()
			conn = sess.conn
			if conn == nil && sessions[source] == sess {
				sess.enqueue(buf[:n])
			}
			mu.Unlock()
			if conn == nil {
				continue
			}
		}
		_, werr := conn.Write(buf[:n])
		if werr != nil {
			retire(source, sess)
			if !errors.Is(werr, net.ErrClosed) {
				continue
			}
			admitted := true
			mu.Lock()
			if _, ok := sessions[source]; !ok && !closing {
				admitted = start(source, buf[:n])
			}
			mu.Unlock()
			if !admitted {
				s.dialFailed(e, ErrSessionLimitReached)
			}
		}
	}
}
