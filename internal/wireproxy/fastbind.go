package wireproxy

import (
	"context"
	"errors"
	"math"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.zx2c4.com/wireguard/conn"
)

const (
	fastBindMaxRetries       = 100
	fastEndpointCacheEntries = 64
)

var udpSocketBufferLadder = [...]int{
	7 << 20,
	4 << 20,
	2 << 20,
	1 << 20,
}

func newFastBind() conn.Bind {
	switch runtime.GOOS {
	case "linux", "android", "windows":
		return conn.NewDefaultBind()
	default:
		return newFastUDPBind()
	}
}

type fastEndpoint struct {
	addrPort netip.AddrPort
	dstBytes []byte
	dstStr   string
}

var _ conn.Endpoint = (*fastEndpoint)(nil)

func newFastEndpoint(ap netip.AddrPort) *fastEndpoint {
	if ap.Addr().Is4In6() {
		ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	}
	b, _ := ap.MarshalBinary()
	return &fastEndpoint{
		addrPort: ap,
		dstBytes: b,
		dstStr:   ap.String(),
	}
}

func (*fastEndpoint) ClearSrc() {}

func (*fastEndpoint) SrcToString() string { return "" }

func (*fastEndpoint) SrcIP() netip.Addr { return netip.Addr{} }

func (e *fastEndpoint) DstIP() netip.Addr { return e.addrPort.Addr() }

func (e *fastEndpoint) DstToString() string { return e.dstStr }

func (e *fastEndpoint) DstToBytes() []byte { return e.dstBytes }

type endpointCache struct {
	last    atomic.Pointer[fastEndpoint]
	mu      sync.RWMutex
	entries map[netip.AddrPort]*fastEndpoint
}

func (c *endpointCache) get(ap netip.AddrPort) *fastEndpoint {
	if ap.Addr().Is4In6() {
		ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	}
	if ep := c.last.Load(); ep != nil && ep.addrPort == ap {
		return ep
	}
	c.mu.RLock()
	ep := c.entries[ap]
	c.mu.RUnlock()
	if ep != nil {
		c.last.Store(ep)
		return ep
	}
	ep = newFastEndpoint(ap)
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[netip.AddrPort]*fastEndpoint, 4)
	}
	if existing := c.entries[ap]; existing != nil {
		c.mu.Unlock()
		c.last.Store(existing)
		return existing
	}
	if len(c.entries) >= fastEndpointCacheEntries {
		clear(c.entries)
	}
	c.entries[ap] = ep
	c.mu.Unlock()
	c.last.Store(ep)
	return ep
}

type fastUDPBind struct {
	mu    sync.Mutex
	v4    atomic.Pointer[net.UDPConn]
	v6    atomic.Pointer[net.UDPConn]
	v4Eps endpointCache
	v6Eps endpointCache
}

var _ conn.Bind = (*fastUDPBind)(nil)

func newFastUDPBind() *fastUDPBind {
	return &fastUDPBind{}
}

func tuneUDPSocketBuffers(c *net.UDPConn) {
	if c == nil {
		return
	}
	for _, size := range udpSocketBufferLadder {
		if c.SetReadBuffer(size) == nil {
			break
		}
	}
	for _, size := range udpSocketBufferLadder {
		if c.SetWriteBuffer(size) == nil {
			break
		}
	}
}

func listenFastUDP(network string, port int) (*net.UDPConn, int, error) {
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(context.Background(), network, ":"+strconv.Itoa(port))
	if err != nil {
		return nil, 0, err
	}
	udpConn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, 0, syscall.EAFNOSUPPORT
	}
	tuneUDPSocketBuffers(udpConn)
	uaddr, ok := udpConn.LocalAddr().(*net.UDPAddr)
	if !ok {
		_ = udpConn.Close()
		return nil, 0, syscall.EAFNOSUPPORT
	}
	return udpConn, uaddr.Port, nil
}

func (b *fastUDPBind) Open(uport uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.v4.Load() != nil || b.v6.Load() != nil {
		return nil, 0, conn.ErrBindAlreadyOpen
	}

	var v4conn, v6conn *net.UDPConn
	var port int
	for tries := range fastBindMaxRetries + 1 {
		var v4Port, v6Port int
		var err error
		v4conn, v4Port, err = listenFastUDP("udp4", int(uport))
		if err != nil && !errors.Is(err, syscall.EAFNOSUPPORT) {
			return nil, 0, err
		}

		targetPort := int(uport)
		if v4conn != nil {
			targetPort = v4Port
		}
		v6conn, v6Port, err = listenFastUDP("udp6", targetPort)
		if uport == 0 && errors.Is(err, syscall.EADDRINUSE) && tries < fastBindMaxRetries {
			if v4conn != nil {
				_ = v4conn.Close()
				v4conn = nil
			}
			continue
		}
		if err != nil && !errors.Is(err, syscall.EAFNOSUPPORT) {
			if v4conn != nil {
				_ = v4conn.Close()
			}
			return nil, 0, err
		}
		if v4conn != nil {
			port = v4Port
		} else {
			port = v6Port
		}
		break
	}

	var fns []conn.ReceiveFunc
	if v4conn != nil {
		b.v4.Store(v4conn)
		fns = append(fns, b.makeReceiveIPv4(v4conn))
	}
	if v6conn != nil {
		b.v6.Store(v6conn)
		fns = append(fns, b.makeReceiveIPv6(v6conn))
	}
	if len(fns) == 0 {
		return nil, 0, syscall.EAFNOSUPPORT
	}
	if port < 0 || port > math.MaxUint16 {
		_ = b.closeLocked()
		return nil, 0, syscall.EINVAL
	}
	return fns, uint16(port), nil
}

func (b *fastUDPBind) makeReceiveIPv4(c *net.UDPConn) conn.ReceiveFunc {
	return func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		return receiveFastUDP(c, &b.v4Eps, bufs, sizes, eps)
	}
}

func (b *fastUDPBind) makeReceiveIPv6(c *net.UDPConn) conn.ReceiveFunc {
	return func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		return receiveFastUDP(c, &b.v6Eps, bufs, sizes, eps)
	}
}

func receiveFastUDP(c *net.UDPConn, cache *endpointCache, bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
	if len(bufs) == 0 {
		return 0, nil
	}
	n, ap, err := c.ReadFromUDPAddrPort(bufs[0])
	if err != nil {
		return 0, err
	}
	sizes[0] = n
	if n > 0 {
		eps[0] = cache.get(ap)
	}
	return 1, nil
}

func (b *fastUDPBind) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closeLocked()
}

func (b *fastUDPBind) closeLocked() error {
	var err1, err2 error
	if c := b.v4.Swap(nil); c != nil {
		err1 = c.Close()
	}
	if c := b.v6.Swap(nil); c != nil {
		err2 = c.Close()
	}
	if err1 != nil {
		return err1
	}
	return err2
}

func (*fastUDPBind) SetMark(uint32) error { return nil }

func (b *fastUDPBind) Send(bufs [][]byte, endpoint conn.Endpoint) error {
	ep, ok := endpoint.(*fastEndpoint)
	if !ok {
		return conn.ErrWrongEndpointType
	}
	var c *net.UDPConn
	if ep.addrPort.Addr().Is6() {
		c = b.v6.Load()
	} else {
		c = b.v4.Load()
	}
	if c == nil {
		return syscall.EAFNOSUPPORT
	}
	for _, buf := range bufs {
		_, err := c.WriteToUDPAddrPort(buf, ep.addrPort)
		if err != nil {
			return err
		}
	}
	return nil
}

func (*fastUDPBind) ParseEndpoint(s string) (conn.Endpoint, error) {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return nil, err
	}
	return newFastEndpoint(ap), nil
}

func (*fastUDPBind) BatchSize() int { return 1 }
