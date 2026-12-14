package tailscale

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"

	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
)

const (
	maxUDPForwardSessions     = 1024
	udpForwardPendingPackets  = 16
	udpForwardPendingBytes    = 64 * 1024
	udpForwardDatagramBufSize = 64 * 1024
)

var udpForwardBufPool = sync.Pool{New: func() any {
	buf := make([]byte, udpForwardDatagramBufSize)
	return &buf
}}

type udpForward struct {
	ctx        context.Context
	packetConn net.PacketConn
	udpConn    *net.UDPConn
	target     string
	timeouts   socksconn.Timeouts
	onError    func(error)
	dialer     net.Dialer

	mu       sync.RWMutex
	closed   bool
	sessions map[netip.AddrPort]*udpSession
	wg       sync.WaitGroup
}

type udpSession struct {
	source net.Addr
	ready  atomic.Bool

	mu           sync.Mutex
	conn         net.Conn
	pending      [][]byte
	pendingBytes int
	closed       bool
}

func newUDPForward(ctx context.Context, packetConn net.PacketConn, target string, timeouts socksconn.Timeouts, onError func(error)) *udpForward {
	socksconn.TuneUDPConn(packetConn)
	udpConn, _ := packetConn.(*net.UDPConn)
	return &udpForward{
		ctx:        ctx,
		packetConn: packetConn,
		udpConn:    udpConn,
		target:     target,
		timeouts:   timeouts,
		onError:    onError,
		sessions:   map[netip.AddrPort]*udpSession{},
	}
}

func (f *udpForward) run() error {
	stop := context.AfterFunc(f.ctx, f.close)
	defer func() {
		stop()
		f.close()
		f.wg.Wait()
	}()
	buf := make([]byte, udpForwardDatagramBufSize)
	if f.udpConn != nil {
		for {
			n, src, err := f.udpConn.ReadFromUDPAddrPort(buf)
			if err != nil {
				if f.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return nil
				}
				return err
			}
			f.forward(normalizeAddrPort(src), nil, buf[:n])
		}
	}
	for {
		n, src, err := f.packetConn.ReadFrom(buf)
		if err != nil {
			if f.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		key, ok := udpSourceKey(src)
		if !ok {
			continue
		}
		f.forward(key, src, buf[:n])
	}
}

func (f *udpForward) forward(key netip.AddrPort, src net.Addr, payload []byte) {
	f.mu.RLock()
	sess := f.sessions[key]
	f.mu.RUnlock()
	if sess == nil {
		sess = f.open(key, src)
		if sess == nil {
			return
		}
	}
	err := sess.send(payload)
	if err == nil {
		return
	}
	f.remove(key, sess)
	if !errors.Is(err, net.ErrClosed) {
		return
	}
	sess = f.open(key, src)
	if sess != nil && sess.send(payload) != nil {
		f.remove(key, sess)
	}
}

func normalizeAddrPort(ap netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}

func udpSourceKey(src net.Addr) (netip.AddrPort, bool) {
	if addr, ok := src.(*net.UDPAddr); ok {
		return normalizeAddrPort(addr.AddrPort()), true
	}
	if src == nil {
		return netip.AddrPort{}, false
	}
	key, err := netip.ParseAddrPort(src.String())
	if err != nil {
		return netip.AddrPort{}, false
	}
	return normalizeAddrPort(key), true
}

func (f *udpForward) open(key netip.AddrPort, src net.Addr) *udpSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	if sess := f.sessions[key]; sess != nil {
		return sess
	}
	if len(f.sessions) >= maxUDPForwardSessions {
		return nil
	}
	sess := &udpSession{source: src}
	f.sessions[key] = sess
	f.wg.Go(func() { f.serve(key, sess) })
	return sess
}

func (f *udpForward) serve(key netip.AddrPort, sess *udpSession) {
	defer f.remove(key, sess)
	dialCtx, cancel := socksconn.DialContext(f.ctx, f.ctx, f.timeouts.Dial)
	target, err := f.dialer.DialContext(dialCtx, "udp", f.target)
	cancel()
	if err != nil {
		return
	}
	conn := socksconn.WrapUDP(target, f.timeouts.UDPIdle)
	if !sess.attach(conn) {
		_ = conn.Close()
		return
	}
	bufp := udpForwardBufPool.Get().(*[]byte)
	defer udpForwardBufPool.Put(bufp)
	buf := *bufp
	for {
		n, readErr := conn.Read(buf)
		if n > 0 || readErr == nil {
			var writeErr error
			if f.udpConn != nil {
				_, writeErr = f.udpConn.WriteToUDPAddrPort(buf[:n], key)
			} else {
				_, writeErr = f.packetConn.WriteTo(buf[:n], sess.source)
			}
			if writeErr != nil {
				if f.ctx.Err() == nil && !errors.Is(writeErr, net.ErrClosed) {
					f.onError(writeErr)
				}
				return
			}
		}
		if readErr != nil || f.ctx.Err() != nil {
			return
		}
	}
}

func (f *udpForward) remove(key netip.AddrPort, sess *udpSession) {
	f.mu.Lock()
	if f.sessions[key] == sess {
		delete(f.sessions, key)
	}
	f.mu.Unlock()
	sess.close()
}

func (f *udpForward) close() {
	_ = f.packetConn.Close()
	f.mu.Lock()
	f.closed = true
	sessions := make([]*udpSession, 0, len(f.sessions))
	for _, sess := range f.sessions {
		sessions = append(sessions, sess)
	}
	clear(f.sessions)
	f.mu.Unlock()
	for _, sess := range sessions {
		sess.close()
	}
}

func (s *udpSession) send(payload []byte) error {
	if s.ready.Load() {
		_, err := s.conn.Write(payload)
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return net.ErrClosed
	}
	if conn := s.conn; conn != nil {
		s.mu.Unlock()
		_, err := conn.Write(payload)
		return err
	}
	if len(s.pending) < udpForwardPendingPackets && s.pendingBytes+len(payload) <= udpForwardPendingBytes {
		s.pending = append(s.pending, bytes.Clone(payload))
		s.pendingBytes += len(payload)
	}
	s.mu.Unlock()
	return nil
}

func (s *udpSession) attach(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conn = conn
	for _, payload := range s.pending {
		_, _ = conn.Write(payload)
	}
	s.pending = nil
	s.pendingBytes = 0
	s.ready.Store(true)
	return true
}

func (s *udpSession) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.pending = nil
	s.pendingBytes = 0
	if s.conn != nil {
		_ = s.conn.Close()
	}
}
