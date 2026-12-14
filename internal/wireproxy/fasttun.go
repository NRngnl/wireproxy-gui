package wireproxy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const (
	fastTUNNICID            = tcpip.NICID(1)
	fastTUNOutboundSlots    = 2048
	fastTUNOutboundMask     = fastTUNOutboundSlots - 1
	fastTUNEventsBuf        = 10
	fastTUNDefaultMTU       = 1420
	fastTUNBatchSize        = conn.IdealBatchSize
	fastTUNTCPRXMaxBuf      = 8 << 20
	fastTUNTCPTXMaxBuf      = 6 << 20
	fastTUNWindowsClockStep = 500 * time.Microsecond
)

var (
	errFastTUNStackOption       = errors.New("fast tun stack option failed")
	errFastTUNCreateNIC         = errors.New("fast tun create NIC failed")
	errFastTUNAddAddress        = errors.New("fast tun add address failed")
	errFastTUNInvalidOffset     = errors.New("fast tun negative offset")
	errFastTUNNilContext        = errors.New("nil context")
	errFastTUNInvalidPort       = errors.New("port must be numeric")
	errFastTUNNoSuitableAddress = errors.New("no suitable address found")
	errFastTUNNoDNSServers      = errors.New("no tunnel DNS servers configured")
)

var (
	_ tun.Device         = (*fastNetTUN)(nil)
	_ stack.LinkEndpoint = (*fastLinkEndpoint)(nil)
)

type fastLinkEndpoint struct {
	mu            sync.RWMutex
	dispatcher    stack.NetworkDispatcher
	linkAddr      tcpip.LinkAddress
	onCloseAction func()
	mtu           atomic.Uint32

	qMu     sync.Mutex
	ring    [fastTUNOutboundSlots]*stack.PacketBuffer
	head    int
	tail    int
	count   int
	waiters int
	closed  bool
	dropped atomic.Uint64

	wakeCh  chan struct{}
	closeCh chan struct{}
}

type fastNetTUN struct {
	ep         fastLinkEndpoint
	stack      *stack.Stack
	events     chan tun.Event
	dnsServers []netip.Addr
	hasV4      bool
	hasV6      bool
	closeOnce  sync.Once
}

type fastNet fastNetTUN

func createFastNetTUN(localAddresses, dnsServers []netip.Addr, mtu int) (tun.Device, *fastNet, error) {
	if mtu <= 0 {
		mtu = fastTUNDefaultMTU
	}
	if mtu > math.MaxUint16 {
		mtu = math.MaxUint16
	}

	opts := stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol6, icmp.NewProtocol4},
		HandleLocal:        true,
	}
	if runtime.GOOS == "windows" {
		opts.ClockResolution = fastTUNWindowsClockStep
	}

	dev := &fastNetTUN{
		ep: fastLinkEndpoint{
			wakeCh:  make(chan struct{}, 1),
			closeCh: make(chan struct{}),
		},
		stack:      stack.New(opts),
		events:     make(chan tun.Event, fastTUNEventsBuf),
		dnsServers: slices.Clone(dnsServers),
	}
	dev.ep.mtu.Store(uint32(mtu))

	err := configureFastTCPStack(dev.stack)
	if err != nil {
		dev.stack.Close()
		dev.stack.Wait()
		return nil, nil, err
	}

	tcpipErr := dev.stack.CreateNIC(fastTUNNICID, &dev.ep)
	if tcpipErr != nil {
		dev.stack.Close()
		dev.stack.Wait()
		return nil, nil, fmt.Errorf("%w: %s", errFastTUNCreateNIC, tcpipErr)
	}

	for _, rawIP := range localAddresses {
		ip := rawIP.Unmap()
		if !ip.IsValid() {
			continue
		}
		var protoNumber tcpip.NetworkProtocolNumber
		var tcpipAddr tcpip.Address
		if ip.Is4() {
			protoNumber = ipv4.ProtocolNumber
			tcpipAddr = tcpip.AddrFrom4(ip.As4())
			dev.hasV4 = true
		} else {
			protoNumber = ipv6.ProtocolNumber
			tcpipAddr = tcpip.AddrFrom16(ip.As16())
			dev.hasV6 = true
		}
		protoAddr := tcpip.ProtocolAddress{
			Protocol:          protoNumber,
			AddressWithPrefix: tcpipAddr.WithPrefix(),
		}
		addErr := dev.stack.AddProtocolAddress(fastTUNNICID, protoAddr, stack.AddressProperties{})
		if addErr != nil {
			_ = dev.Close()
			return nil, nil, fmt.Errorf("%w (%s): %s", errFastTUNAddAddress, ip, addErr)
		}
	}

	if dev.hasV4 {
		dev.stack.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: fastTUNNICID})
	}
	if dev.hasV6 {
		dev.stack.AddRoute(tcpip.Route{Destination: header.IPv6EmptySubnet, NIC: fastTUNNICID})
	}

	dev.events <- tun.EventUp
	return dev, (*fastNet)(dev), nil
}

func configureFastTCPStack(s *stack.Stack) error {
	cubicOpt := tcpip.CongestionControlOption("cubic")
	sackOpt := tcpip.TCPSACKEnabled(true)
	delayOpt := tcpip.TCPDelayEnabled(false)
	moderateOpt := tcpip.TCPModerateReceiveBufferOption(true)
	rxBufOpt := tcpip.TCPReceiveBufferSizeRangeOption{
		Min:     tcp.MinBufferSize,
		Default: tcp.DefaultReceiveBufferSize,
		Max:     fastTUNTCPRXMaxBuf,
	}
	txBufOpt := tcpip.TCPSendBufferSizeRangeOption{
		Min:     tcp.MinBufferSize,
		Default: tcp.DefaultSendBufferSize,
		Max:     fastTUNTCPTXMaxBuf,
	}
	recoveryOpt := tcpip.TCPRecovery(0)

	options := [...]tcpip.SettableTransportProtocolOption{
		&cubicOpt,
		&sackOpt,
		&delayOpt,
		&moderateOpt,
		&rxBufOpt,
		&txBufOpt,
		&recoveryOpt,
	}
	for _, opt := range options {
		tcpipErr := s.SetTransportProtocolOption(tcp.ProtocolNumber, opt)
		if tcpipErr != nil {
			return fmt.Errorf("%w (%T): %s", errFastTUNStackOption, opt, tcpipErr)
		}
	}
	return nil
}

func (ep *fastLinkEndpoint) MTU() uint32 {
	return ep.mtu.Load()
}

func (ep *fastLinkEndpoint) SetMTU(mtu uint32) {
	ep.mtu.Store(mtu)
}

func (*fastLinkEndpoint) MaxHeaderLength() uint16 {
	return 0
}

func (ep *fastLinkEndpoint) LinkAddress() tcpip.LinkAddress {
	ep.mu.RLock()
	addr := ep.linkAddr
	ep.mu.RUnlock()
	return addr
}

func (ep *fastLinkEndpoint) SetLinkAddress(addr tcpip.LinkAddress) {
	ep.mu.Lock()
	ep.linkAddr = addr
	ep.mu.Unlock()
}

func (*fastLinkEndpoint) Capabilities() stack.LinkEndpointCapabilities {
	return stack.CapabilityNone
}

func (ep *fastLinkEndpoint) Attach(dispatcher stack.NetworkDispatcher) {
	ep.mu.Lock()
	ep.dispatcher = dispatcher
	ep.mu.Unlock()
}

func (ep *fastLinkEndpoint) IsAttached() bool {
	ep.mu.RLock()
	attached := ep.dispatcher != nil
	ep.mu.RUnlock()
	return attached
}

func (*fastLinkEndpoint) Wait() {}

func (*fastLinkEndpoint) ARPHardwareType() header.ARPHardwareType {
	return header.ARPHardwareNone
}

func (*fastLinkEndpoint) AddHeader(*stack.PacketBuffer) {}

func (*fastLinkEndpoint) ParseHeader(*stack.PacketBuffer) bool {
	return true
}

func (ep *fastLinkEndpoint) SetOnCloseAction(action func()) {
	ep.mu.Lock()
	ep.onCloseAction = action
	ep.mu.Unlock()
}

func (ep *fastLinkEndpoint) loadDispatcher() stack.NetworkDispatcher {
	ep.mu.RLock()
	d := ep.dispatcher
	ep.mu.RUnlock()
	return d
}

func (ep *fastLinkEndpoint) WritePackets(pkts stack.PacketBufferList) (int, tcpip.Error) {
	slice := pkts.AsSlice()
	if len(slice) == 0 {
		return 0, nil
	}

	ep.qMu.Lock()
	if ep.closed {
		ep.qMu.Unlock()
		return 0, &tcpip.ErrClosedForSend{}
	}

	written := 0
	var dropped uint64
	for _, pkt := range slice {
		if ep.count == fastTUNOutboundSlots {
			dropped++
			continue
		}
		ep.ring[ep.tail] = pkt.IncRef()
		ep.tail = (ep.tail + 1) & fastTUNOutboundMask
		ep.count++
		written++
	}
	shouldWake := written > 0 && ep.waiters > 0
	ep.qMu.Unlock()

	if dropped > 0 {
		ep.dropped.Add(dropped)
	}
	if shouldWake {
		select {
		case ep.wakeCh <- struct{}{}:
		default:
		}
	}
	if dropped > 0 {
		return written, &tcpip.ErrNoBufferSpace{}
	}
	return written, nil
}

func (ep *fastLinkEndpoint) Close() {
	ep.mu.Lock()
	ep.dispatcher = nil
	onClose := ep.onCloseAction
	ep.onCloseAction = nil
	ep.mu.Unlock()

	var drained [fastTUNBatchSize]*stack.PacketBuffer
	ep.qMu.Lock()
	if !ep.closed {
		ep.closed = true
		close(ep.closeCh)
	}
	for ep.count > 0 {
		n := min(ep.count, len(drained))
		for i := range n {
			drained[i] = ep.ring[ep.head]
			ep.ring[ep.head] = nil
			ep.head = (ep.head + 1) & fastTUNOutboundMask
		}
		ep.count -= n
		if ep.count == 0 {
			ep.head = 0
			ep.tail = 0
		}
		ep.qMu.Unlock()
		for i := range n {
			drained[i].DecRef()
			drained[i] = nil
		}
		ep.qMu.Lock()
	}
	ep.qMu.Unlock()

	if onClose != nil {
		onClose()
	}
}

func (ep *fastLinkEndpoint) droppedPackets() uint64 {
	return ep.dropped.Load()
}

func (t *fastNetTUN) Name() (string, error) {
	return "go", nil
}

func (t *fastNetTUN) File() *os.File {
	return nil
}

func (t *fastNetTUN) Events() <-chan tun.Event {
	return t.events
}

func (t *fastNetTUN) MTU() (int, error) {
	return int(t.ep.MTU()), nil
}

func (t *fastNetTUN) BatchSize() int {
	return fastTUNBatchSize
}

func (t *fastNetTUN) Close() error {
	t.closeOnce.Do(func() {
		t.ep.Close()
		_ = t.stack.RemoveNIC(fastTUNNICID)
		t.stack.Close()
		t.stack.Wait()
		close(t.events)
	})
	return nil
}

func (t *fastNetTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	if offset < 0 {
		return 0, errFastTUNInvalidOffset
	}
	maxBatch := min(len(bufs), len(sizes), fastTUNBatchSize)
	if maxBatch == 0 {
		return 0, nil
	}

	var batch [fastTUNBatchSize]*stack.PacketBuffer
	ep := &t.ep

	ep.qMu.Lock()
	for ep.count == 0 {
		if ep.closed {
			ep.qMu.Unlock()
			return 0, os.ErrClosed
		}
		ep.waiters++
		ep.qMu.Unlock()
		select {
		case <-ep.wakeCh:
		case <-ep.closeCh:
		}
		ep.qMu.Lock()
		ep.waiters--
	}

	n := min(ep.count, maxBatch)
	for i := range n {
		batch[i] = ep.ring[ep.head]
		ep.ring[ep.head] = nil
		ep.head = (ep.head + 1) & fastTUNOutboundMask
	}
	ep.count -= n
	if ep.count == 0 {
		ep.head = 0
		ep.tail = 0
	}
	wakeMore := ep.count > 0 && ep.waiters > 0
	ep.qMu.Unlock()

	if wakeMore {
		select {
		case ep.wakeCh <- struct{}{}:
		default:
		}
	}

	for i := range n {
		pkt := batch[i]
		if offset < len(bufs[i]) {
			sizes[i] = copyPacketBuffer(bufs[i][offset:], pkt)
		} else {
			sizes[i] = 0
		}
		pkt.DecRef()
	}
	return n, nil
}

func copyPacketBuffer(dst []byte, pkt *stack.PacketBuffer) int {
	vl, skip := pkt.AsViewList()
	written := 0
	for v := vl.Front(); v != nil && written < len(dst); v = v.Next() {
		slice := v.AsSlice()
		if skip >= len(slice) {
			skip -= len(slice)
			continue
		}
		if skip > 0 {
			slice = slice[skip:]
			skip = 0
		}
		written += copy(dst[written:], slice)
	}
	return written
}

func (t *fastNetTUN) Write(bufs [][]byte, offset int) (int, error) {
	if offset < 0 {
		return 0, errFastTUNInvalidOffset
	}
	d := t.ep.loadDispatcher()
	if d == nil {
		return 0, os.ErrClosed
	}

	for i, buf := range bufs {
		if len(buf) <= offset {
			continue
		}
		packet := buf[offset:]
		var proto tcpip.NetworkProtocolNumber
		switch packet[0] >> 4 {
		case 4:
			proto = header.IPv4ProtocolNumber
		case 6:
			proto = header.IPv6ProtocolNumber
		default:
			return i, syscall.EAFNOSUPPORT
		}

		pkb := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithView(buffer.NewViewWithData(packet)),
		})
		d.DeliverNetworkPacket(proto, pkb)
		pkb.DecRef()
	}
	return len(bufs), nil
}

func fastFullAddr(endpoint netip.AddrPort) (tcpip.FullAddress, tcpip.NetworkProtocolNumber) {
	ip := endpoint.Addr().Unmap()
	if ip.Is4() {
		return tcpip.FullAddress{
			NIC:  fastTUNNICID,
			Addr: tcpip.AddrFrom4(ip.As4()),
			Port: endpoint.Port(),
		}, ipv4.ProtocolNumber
	}
	if ip.Is6() {
		return tcpip.FullAddress{
			NIC:  fastTUNNICID,
			Addr: tcpip.AddrFrom16(ip.As16()),
			Port: endpoint.Port(),
		}, ipv6.ProtocolNumber
	}
	return tcpip.FullAddress{
		NIC:  fastTUNNICID,
		Port: endpoint.Port(),
	}, ipv6.ProtocolNumber
}

func (n *fastNet) HasV4() bool {
	return n.hasV4
}

func (n *fastNet) HasV6() bool {
	return n.hasV6
}

func (n *fastNet) DialContextTCPAddrPort(ctx context.Context, addr netip.AddrPort) (*gonet.TCPConn, error) {
	fa, pn := fastFullAddr(addr)
	return gonet.DialContextTCP(ctx, n.stack, fa, pn)
}

func (n *fastNet) DialUDPAddrPort(laddr, raddr netip.AddrPort) (*gonet.UDPConn, error) {
	var lfa, rfa *tcpip.FullAddress
	var pn tcpip.NetworkProtocolNumber
	if laddr.IsValid() || laddr.Port() > 0 {
		addr, lpn := fastFullAddr(laddr)
		lfa = &addr
		if laddr.Addr().IsValid() {
			pn = lpn
		}
	}
	if raddr.IsValid() || raddr.Port() > 0 {
		addr, rpn := fastFullAddr(raddr)
		rfa = &addr
		if raddr.Addr().IsValid() || pn == 0 {
			pn = rpn
		}
	}
	if pn == 0 {
		if n.hasV4 {
			pn = ipv4.ProtocolNumber
		} else {
			pn = ipv6.ProtocolNumber
		}
	}
	return gonet.DialUDP(n.stack, lfa, rfa, pn)
}

func (n *fastNet) ListenTCPAddrPort(addr netip.AddrPort) (*gonet.TCPListener, error) {
	fa, pn := fastFullAddr(addr)
	return gonet.ListenTCP(n.stack, fa, pn)
}

func (n *fastNet) ListenUDPAddrPort(addr netip.AddrPort) (*gonet.UDPConn, error) {
	return n.DialUDPAddrPort(addr, netip.AddrPort{})
}

func (n *fastNet) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if ctx == nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errFastTUNNilContext}
	}
	err := ctx.Err()
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: err}
	}

	var isUDP, acceptV4, acceptV6 bool
	switch network {
	case "tcp":
		acceptV4, acceptV6 = true, true
	case "tcp4":
		acceptV4 = true
	case "tcp6":
		acceptV6 = true
	case "udp":
		isUDP, acceptV4, acceptV6 = true, true, true
	case "udp4":
		isUDP, acceptV4 = true, true
	case "udp6":
		isUDP, acceptV6 = true, true
	default:
		return nil, &net.OpError{Op: "dial", Net: network, Err: net.UnknownNetworkError(network)}
	}

	ap, parseErr := netip.ParseAddrPort(address)
	if parseErr == nil {
		return n.dialAddrPortChecked(ctx, network, isUDP, acceptV4, acceptV6, ap)
	}

	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: err}
	}
	portNum, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errFastTUNInvalidPort}
	}
	port := uint16(portNum)

	ip, ipErr := netip.ParseAddr(host)
	if ipErr == nil {
		return n.dialAddrPortChecked(ctx, network, isUDP, acceptV4, acceptV6, netip.AddrPortFrom(ip, port))
	}

	resolved, err := n.resolveHost(ctx, host, acceptV4, acceptV6)
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: err}
	}
	return n.dialAddrPortChecked(ctx, network, isUDP, acceptV4, acceptV6, netip.AddrPortFrom(resolved, port))
}

func (n *fastNet) dialAddrPortChecked(ctx context.Context, network string, isUDP, acceptV4, acceptV6 bool, ap netip.AddrPort) (net.Conn, error) {
	ip := ap.Addr().Unmap()
	if ip.Zone() != "" {
		ip = ip.WithZone("")
	}
	if (ip.Is4() && !acceptV4) || (ip.Is6() && !acceptV6) {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errFastTUNNoSuitableAddress}
	}
	target := netip.AddrPortFrom(ip, ap.Port())
	if isUDP {
		return n.DialUDPAddrPort(netip.AddrPort{}, target)
	}
	return n.DialContextTCPAddrPort(ctx, target)
}

func (n *fastNet) resolveHost(ctx context.Context, host string, acceptV4, acceptV6 bool) (netip.Addr, error) {
	wantV4 := acceptV4 && n.hasV4
	wantV6 := acceptV6 && n.hasV6
	if !wantV4 && !wantV6 {
		return netip.Addr{}, errFastTUNNoSuitableAddress
	}
	if len(n.dnsServers) == 0 {
		return netip.Addr{}, errFastTUNNoDNSServers
	}
	addr, _, err := lookupTunnelStrategy(ctx, n, n.dnsServers, host, wantV4, wantV6, !wantV4)
	return addr, err
}
