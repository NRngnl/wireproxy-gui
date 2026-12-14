// Package socksconn bounds how long proxied SOCKS5 connections and dials may
// stay idle or linger after half-close.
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
	// DrainTimeout is how long a connection may keep reading after CloseWrite.
	DrainTimeout = 60 * time.Second

	// IdleTimeout is how long a TCP relay may stay idle in both directions before timing out.
	IdleTimeout = 5 * time.Minute

	// UDPIdleTimeout is how long a UDP relay may stay idle before timing out.
	UDPIdleTimeout = 60 * time.Second

	// DialTimeout bounds outbound SOCKS5 and port-forward dial attempts.
	DialTimeout = 30 * time.Second

	// BufferSize is the SOCKS5 copy buffer pool size.
	BufferSize = 32 * 1024

	// UDPBufferSize holds a maximum-size UDP datagram plus its SOCKS5 UDP header.
	UDPBufferSize = 64*1024 + 512

	// NOTE: keepAlivePeriod is the keepalive idle time and probe interval. It
	// must stay below magicsock's 45 s sessionActiveTimeout so a quiet session
	// keeps the direct UDP path warm; replied probes make the NAT mapping
	// assured (Linux conntrack 120 s, versus 30 s unreplied).
	keepAlivePeriod = 30 * time.Second

	drainListenerShards   = 16
	maxUDPAssocTargets    = 4096
	maxUDPPendingPackets  = 16
	maxUDPPendingBytes    = 64 * 1024
	maxGvisorUDPBurst     = 64
	fastDialFailThreshold = 5 * time.Millisecond
)

// Timeouts configures dial, idle, and half-close drain bounds for SOCKS5 and
// port-forward relays. Zero values fall back to package defaults.
type Timeouts struct {
	Dial    time.Duration
	TCPIdle time.Duration
	Drain   time.Duration
	UDPIdle time.Duration
}

// WithDefaults returns a copy of t with non-positive fields set to package defaults.
func (t Timeouts) WithDefaults() Timeouts {
	if t.Dial <= 0 {
		t.Dial = DialTimeout
	}
	if t.TCPIdle <= 0 {
		t.TCPIdle = IdleTimeout
	}
	if t.Drain <= 0 {
		t.Drain = DrainTimeout
	}
	if t.UDPIdle <= 0 {
		t.UDPIdle = UDPIdleTimeout
	}
	return t
}

const (
	idleFlagDisabled   uint32 = 1 << 0
	idleFlagHalfClosed uint32 = 1 << 1
	idleFlagClosed     uint32 = 1 << 2
)

type idleDeadline struct {
	created        time.Time
	timeoutNs      int64
	refreshStepNs  int64
	activityStepNs int64

	state           atomic.Uint32
	lastActivityNs  atomic.Int64
	readDeadlineNs  atomic.Int64
	writeDeadlineNs atomic.Int64
	drainDeadlineNs atomic.Int64

	mu     sync.Mutex
	wakeCh chan struct{}
}

func (d *idleDeadline) init(timeout time.Duration) {
	d.created = time.Now()
	if timeout <= 0 {
		d.state.Store(idleFlagDisabled)
		return
	}
	d.timeoutNs = int64(timeout)
	d.refreshStepNs = d.timeoutNs / 4
	d.activityStepNs = min(d.timeoutNs/64, int64(time.Millisecond))
}

func (d *idleDeadline) elapsedNs() int64 {
	ns := int64(time.Since(d.created))
	if ns < 1 {
		return 1
	}
	return ns
}

func (d *idleDeadline) timeAt(ns int64) time.Time {
	return d.created.Add(time.Duration(ns))
}

func (d *idleDeadline) setWakeCh(ch chan struct{}) {
	d.mu.Lock()
	d.wakeCh = ch
	d.mu.Unlock()
}

func (d *idleDeadline) notifyWakeLocked() {
	if d.wakeCh != nil {
		select {
		case d.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (d *idleDeadline) ensureActivity() {
	if d.state.Load() != 0 {
		return
	}
	if d.lastActivityNs.Load() == 0 {
		d.lastActivityNs.CompareAndSwap(0, d.elapsedNs())
	}
}

func (d *idleDeadline) readStopped() bool {
	st := d.state.Load()
	if st == 0 {
		return false
	}
	if st&idleFlagClosed != 0 {
		return true
	}
	if st&idleFlagHalfClosed != 0 {
		if dd := d.drainDeadlineNs.Load(); dd != 0 && d.elapsedNs() >= dd {
			return true
		}
	}
	return false
}

func (d *idleDeadline) nextReadWait() (time.Duration, bool) {
	st := d.state.Load()
	if st&idleFlagClosed != 0 {
		return 0, true
	}
	if st&idleFlagHalfClosed != 0 {
		dd := d.drainDeadlineNs.Load()
		if dd == 0 {
			return 0, false
		}
		return time.Duration(dd - d.elapsedNs()), true
	}
	if st&idleFlagDisabled != 0 {
		return 0, false
	}
	last := d.lastActivityNs.Load()
	if last == 0 {
		last = d.elapsedNs()
		d.lastActivityNs.CompareAndSwap(0, last)
	}
	return time.Duration((last + d.timeoutNs) - d.elapsedNs()), true
}

func (d *idleDeadline) nextWriteWait(startNs int64) (time.Duration, bool) {
	st := d.state.Load()
	if st&idleFlagClosed != 0 {
		return 0, true
	}
	if st&idleFlagHalfClosed != 0 {
		dd := d.drainDeadlineNs.Load()
		if dd == 0 {
			return 0, false
		}
		return time.Duration(dd - d.elapsedNs()), true
	}
	if st&idleFlagDisabled != 0 {
		return 0, false
	}
	return time.Duration((startNs + d.timeoutNs) - d.elapsedNs()), true
}

func (d *idleDeadline) beforeRead(conn net.Conn) error {
	if d.state.Load() != 0 {
		return nil
	}
	last := d.lastActivityNs.Load()
	rd := d.readDeadlineNs.Load()
	if last != 0 && rd != 0 && (last+d.timeoutNs)-rd < d.refreshStepNs {
		return nil
	}
	return d.beforeReadSlow(conn)
}

func (d *idleDeadline) beforeReadSlow(conn net.Conn) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.Load() != 0 {
		return nil
	}
	last := d.lastActivityNs.Load()
	if last == 0 {
		last = d.elapsedNs()
		d.lastActivityNs.Store(last)
	}
	target := last + d.timeoutNs
	if rd := d.readDeadlineNs.Load(); rd != 0 && target-rd < d.refreshStepNs {
		return nil
	}

	err := conn.SetReadDeadline(d.timeAt(target))
	if err != nil {
		return err
	}
	d.readDeadlineNs.Store(target)
	return nil
}

func (d *idleDeadline) recordActivity(nowNs int64) {
	if d.state.Load() != 0 {
		return
	}
	prev := d.lastActivityNs.Load()
	if prev != 0 && nowNs-prev < d.activityStepNs {
		return
	}
	for nowNs > prev {
		if d.lastActivityNs.CompareAndSwap(prev, nowNs) {
			return
		}
		prev = d.lastActivityNs.Load()
		if prev != 0 && nowNs-prev < d.activityStepNs {
			return
		}
	}
}

func (d *idleDeadline) retryReadDeadline(conn net.Conn) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.Load() != 0 {
		return false, nil
	}
	last := d.lastActivityNs.Load()
	if last == 0 {
		return false, nil
	}
	target := last + d.timeoutNs
	if d.elapsedNs() >= target {
		return false, nil
	}

	err := conn.SetReadDeadline(d.timeAt(target))
	if err != nil {
		return false, err
	}
	d.readDeadlineNs.Store(target)
	return true, nil
}

func (d *idleDeadline) beforeWrite(conn net.Conn) (int64, error) {
	st := d.state.Load()
	if st&(idleFlagClosed|idleFlagDisabled) != 0 {
		return 0, nil
	}
	if st&idleFlagHalfClosed != 0 {
		dd := d.drainDeadlineNs.Load()
		wd := d.writeDeadlineNs.Load()
		if dd == 0 || (wd != 0 && dd >= wd) {
			return 0, nil
		}
		return 0, d.beforeWriteDrainSlow(conn)
	}
	nowNs := d.elapsedNs()
	d.recordActivity(nowNs)
	wd := d.writeDeadlineNs.Load()
	if wd != 0 && (nowNs+d.timeoutNs)-wd < d.refreshStepNs {
		return nowNs, nil
	}
	return nowNs, d.beforeWriteSlow(conn, nowNs)
}

func (d *idleDeadline) beforeWriteDrainSlow(conn net.Conn) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.state.Load()
	if st&(idleFlagClosed|idleFlagDisabled) != 0 || st&idleFlagHalfClosed == 0 {
		return nil
	}
	dd := d.drainDeadlineNs.Load()
	wd := d.writeDeadlineNs.Load()
	if dd == 0 || (wd != 0 && dd >= wd) {
		return nil
	}

	err := conn.SetWriteDeadline(d.timeAt(dd))
	if err != nil {
		return err
	}
	d.writeDeadlineNs.Store(dd)
	return nil
}

func (d *idleDeadline) beforeWriteSlow(conn net.Conn, nowNs int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.state.Load()
	if st&(idleFlagClosed|idleFlagDisabled) != 0 {
		return nil
	}
	if st&idleFlagHalfClosed != 0 {
		dd := d.drainDeadlineNs.Load()
		wd := d.writeDeadlineNs.Load()
		if dd == 0 || (wd != 0 && dd >= wd) {
			return nil
		}

		err := conn.SetWriteDeadline(d.timeAt(dd))
		if err != nil {
			return err
		}
		d.writeDeadlineNs.Store(dd)
		return nil
	}
	next := nowNs + d.timeoutNs
	if wd := d.writeDeadlineNs.Load(); wd != 0 && next-wd < d.refreshStepNs {
		return nil
	}

	err := conn.SetWriteDeadline(d.timeAt(next))
	if err != nil {
		return err
	}
	d.writeDeadlineNs.Store(next)
	return nil
}

func (d *idleDeadline) afterWrite(conn net.Conn) error {
	if d.state.Load() != 0 {
		return nil
	}
	nowNs := d.elapsedNs()
	d.recordActivity(nowNs)
	rd := d.readDeadlineNs.Load()
	if rd != 0 && (nowNs+d.timeoutNs)-rd < d.refreshStepNs {
		return nil
	}
	return d.afterWriteSlow(conn, nowNs)
}

func (d *idleDeadline) afterWriteSlow(conn net.Conn, nowNs int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.Load() != 0 {
		return nil
	}
	next := nowNs + d.timeoutNs
	if rd := d.readDeadlineNs.Load(); rd != 0 && next-rd < d.refreshStepNs {
		return nil
	}

	err := conn.SetReadDeadline(d.timeAt(next))
	if err != nil {
		return err
	}
	d.readDeadlineNs.Store(next)
	return nil
}

func (d *idleDeadline) retryWriteDeadline(conn net.Conn, startNs int64) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.Load() != 0 || startNs == 0 {
		return false, nil
	}
	target := startNs + d.timeoutNs
	if d.elapsedNs() >= target {
		return false, nil
	}

	err := conn.SetWriteDeadline(d.timeAt(target))
	if err != nil {
		return false, err
	}
	d.writeDeadlineNs.Store(target)
	return true, nil
}

func (d *idleDeadline) enterDrain(conn net.Conn, drainTimeout time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.state.Load()
	if st&(idleFlagClosed|idleFlagHalfClosed) != 0 {
		return nil
	}
	if drainTimeout <= 0 {
		d.state.Or(idleFlagHalfClosed)
		d.notifyWakeLocked()
		return nil
	}
	ddNs := d.elapsedNs() + int64(drainTimeout)
	if st&idleFlagDisabled == 0 {
		if last := d.lastActivityNs.Load(); last != 0 {
			if idleLimit := last + d.timeoutNs; idleLimit < ddNs {
				ddNs = idleLimit
			}
		} else if rd := d.readDeadlineNs.Load(); rd != 0 && rd < ddNs {
			ddNs = rd
		}
	} else if rd := d.readDeadlineNs.Load(); rd != 0 && rd < ddNs {
		ddNs = rd
	}

	err := conn.SetDeadline(d.timeAt(ddNs))
	if err != nil {
		d.state.Or(idleFlagHalfClosed)
		d.notifyWakeLocked()
		return err
	}
	d.drainDeadlineNs.Store(ddNs)
	d.readDeadlineNs.Store(ddNs)
	d.writeDeadlineNs.Store(ddNs)
	d.state.Or(idleFlagHalfClosed)
	d.notifyWakeLocked()
	return nil
}

func (d *idleDeadline) clear(conn net.Conn) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state.Or(idleFlagDisabled)
	if d.state.Load()&idleFlagHalfClosed != 0 {
		return nil
	}
	d.lastActivityNs.Store(0)
	d.readDeadlineNs.Store(0)
	d.writeDeadlineNs.Store(0)
	d.drainDeadlineNs.Store(0)
	d.notifyWakeLocked()
	return conn.SetDeadline(time.Time{})
}

func (d *idleDeadline) close(conn net.Conn) bool {
	d.mu.Lock()
	first := d.state.Or(idleFlagClosed)&idleFlagClosed == 0
	d.notifyWakeLocked()
	_ = conn.SetDeadline(time.Time{})
	d.mu.Unlock()
	return first
}

func readWithIdle(conn net.Conn, idle *idleDeadline, b []byte) (int, error) {
	err := idle.beforeRead(conn)
	if err != nil {
		return 0, err
	}
	for {
		n, readErr := conn.Read(b)
		if n > 0 || readErr == nil {
			idle.recordActivity(idle.elapsedNs())
			return n, readErr
		}
		if isTimeoutError(readErr) {
			retry, retryErr := idle.retryReadDeadline(conn)
			if retryErr != nil {
				return 0, retryErr
			}
			if retry {
				continue
			}
		}
		return n, readErr
	}
}

func writeWithIdle(conn net.Conn, idle *idleDeadline, b []byte) (int, error) {
	startNs, err := idle.beforeWrite(conn)
	if err != nil {
		return 0, err
	}
	total := 0
	for {
		n, writeErr := conn.Write(b[total:])
		total += n
		if writeErr == nil {
			refreshErr := idle.afterWrite(conn)
			if refreshErr != nil {
				return total, refreshErr
			}
			return total, nil
		}
		if n > 0 {
			startNs = idle.elapsedNs()
			idle.recordActivity(startNs)
		}
		if isTimeoutError(writeErr) {
			retry, retryErr := idle.retryWriteDeadline(conn, startNs)
			if retryErr != nil {
				return total, retryErr
			}
			if retry {
				continue
			}
		}
		return total, writeErr
	}
}

// Conn bounds reads and writes on a TCP connection by an activity-based idle
// deadline and a fixed drain deadline after CloseWrite.
type Conn struct {
	net.Conn

	idle         idleDeadline
	drainTimeout time.Duration
	owner        *drainListener
	ownerShard   uint8
}

// Wrap returns conn wrapped with the default TCP idle and half-close drain timeouts.
func Wrap(conn net.Conn) net.Conn {
	return WrapTCP(conn, IdleTimeout, DrainTimeout)
}

// WrapTCP returns conn with TCP keepalive and low-latency socket options
// enabled where supported, an activity-based idle deadline, and a bounded
// drain after CloseWrite.
func WrapTCP(conn net.Conn, idleTimeout, drainTimeout time.Duration) net.Conn {
	return wrapTCPConn(conn, idleTimeout, drainTimeout)
}

func wrapTCPConn(conn net.Conn, idleTimeout, drainTimeout time.Duration) *Conn {
	TuneTCPConn(conn)
	c := &Conn{
		Conn:         conn,
		drainTimeout: drainTimeout,
	}
	c.idle.init(idleTimeout)
	return c
}

func (c *Conn) matchesTimeouts(idleTimeout, drainTimeout time.Duration) bool {
	if c.drainTimeout != drainTimeout {
		return false
	}
	st := c.idle.state.Load()
	if st&(idleFlagClosed|idleFlagHalfClosed) != 0 {
		return false
	}
	if idleTimeout <= 0 {
		return st&idleFlagDisabled != 0
	}
	return st&idleFlagDisabled == 0 && c.idle.timeoutNs == int64(idleTimeout)
}

func ensureTCPConn(conn net.Conn, idleTimeout, drainTimeout time.Duration) *Conn {
	if existing, ok := conn.(*Conn); ok && existing.matchesTimeouts(idleTimeout, drainTimeout) {
		return existing
	}
	return wrapTCPConn(conn, idleTimeout, drainTimeout)
}

// Unwrap returns the underlying net.Conn.
func (c *Conn) Unwrap() net.Conn {
	return c.Conn
}

// Read refreshes the idle deadline while open and reads from the underlying connection.
func (c *Conn) Read(b []byte) (int, error) {
	return readWithIdle(c.Conn, &c.idle, b)
}

// Write writes to the underlying connection and refreshes the idle deadline while open.
func (c *Conn) Write(b []byte) (int, error) {
	return writeWithIdle(c.Conn, &c.idle, b)
}

// Close closes the underlying connection and runs any listener tracking cleanup once.
func (c *Conn) Close() error {
	if c.idle.close(c.Conn) && c.owner != nil {
		c.owner.remove(c)
	}
	return c.Conn.Close()
}

// CloseWrite half-closes the connection when supported and locks in the drain deadline.
func (c *Conn) CloseWrite() error {
	var err error
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		err = cw.CloseWrite()
	} else if cw, ok := unwrapConn(c.Conn).(interface{ CloseWrite() error }); ok {
		err = cw.CloseWrite()
	}
	deadlineErr := c.idle.enterDrain(c.Conn, c.drainTimeout)
	if err == nil {
		err = deadlineErr
	}
	return err
}

// ClearIdleTimeout disables the activity-based idle deadline for connections
// whose control channel must remain open without TCP traffic, such as UDP ASSOCIATE.
func (c *Conn) ClearIdleTimeout() error {
	return c.idle.clear(c.Conn)
}

// UDPConn bounds reads and writes on a UDP relay connection by an activity-based idle deadline.
type UDPConn struct {
	net.Conn

	idle idleDeadline
}

// WrapUDP returns conn wrapped with an activity-based idle deadline.
func WrapUDP(conn net.Conn, idleTimeout time.Duration) net.Conn {
	c := &UDPConn{Conn: conn}
	c.idle.init(idleTimeout)
	return c
}

// Unwrap returns the underlying net.Conn.
func (c *UDPConn) Unwrap() net.Conn {
	return c.Conn
}

// Read refreshes the idle deadline and reads from the underlying connection.
func (c *UDPConn) Read(b []byte) (int, error) {
	err := c.idle.beforeRead(c.Conn)
	if err != nil {
		return 0, err
	}
	deadlineNs := c.idle.readDeadlineNs.Load()
	for {
		n, readErr := c.Conn.Read(b)
		if n > 0 || readErr == nil {
			c.idle.recordActivity(c.idle.elapsedNs())
			return n, readErr
		}
		nowNs := c.idle.elapsedNs()
		if deadlineNs != 0 && nowNs >= deadlineNs && isTimeoutError(readErr) {
			retry, retryErr := c.idle.retryReadDeadline(c.Conn)
			if retryErr != nil {
				return 0, retryErr
			}
			if retry {
				deadlineNs = c.idle.readDeadlineNs.Load()
				continue
			}
			return 0, normalizeUDPIdleTimeout(readErr)
		}
		return n, readErr
	}
}

type idleTimeoutError struct {
	err error
}

func (e idleTimeoutError) Error() string {
	return e.err.Error()
}

func (e idleTimeoutError) Unwrap() error {
	return e.err
}

func (e idleTimeoutError) Is(target error) bool {
	return target == os.ErrDeadlineExceeded
}

func isTimeoutError(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

func normalizeUDPIdleTimeout(err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return err
	}
	return idleTimeoutError{err: err}
}

// Close stops the idle deadline for good and closes the underlying connection.
func (c *UDPConn) Close() error {
	c.idle.close(c.Conn)
	return c.Conn.Close()
}

// Write writes to the underlying connection and refreshes the idle deadline.
func (c *UDPConn) Write(b []byte) (int, error) {
	return writeWithIdle(c.Conn, &c.idle, b)
}

// WrapListener returns listener with accepted TCP connections wrapped for
// activity-based idle deadlines, bounded half-close drains, and teardown on Close.
func WrapListener(listener net.Listener, idleTimeout, drainTimeout time.Duration) net.Listener {
	return &drainListener{
		Listener:     listener,
		idleTimeout:  idleTimeout,
		drainTimeout: drainTimeout,
	}
}

type drainShard struct {
	mu     sync.Mutex
	closed bool
	conns  map[*Conn]struct{}
	_      [32]byte
}

type drainListener struct {
	net.Listener

	idleTimeout  time.Duration
	drainTimeout time.Duration

	closed    atomic.Bool
	_         [64]byte
	nextShard atomic.Uint32
	_         [64]byte
	shards    [drainListenerShards]drainShard
}

func (l *drainListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if l.closed.Load() {
		_ = conn.Close()
		return nil, net.ErrClosed
	}

	idx := uint8(l.nextShard.Add(1) & (drainListenerShards - 1))
	wrapped := wrapTCPConn(conn, l.idleTimeout, l.drainTimeout)
	wrapped.owner = l
	wrapped.ownerShard = idx

	sh := &l.shards[idx]
	sh.mu.Lock()
	if sh.closed {
		sh.mu.Unlock()
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	if sh.conns == nil {
		sh.conns = make(map[*Conn]struct{})
	}
	sh.conns[wrapped] = struct{}{}
	sh.mu.Unlock()
	return wrapped, nil
}

func (l *drainListener) remove(c *Conn) {
	if l.closed.Load() {
		return
	}
	sh := &l.shards[c.ownerShard]
	sh.mu.Lock()
	if !sh.closed {
		delete(sh.conns, c)
	}
	sh.mu.Unlock()
}

func (l *drainListener) Close() error {
	if l.closed.Swap(true) {
		return l.Listener.Close()
	}

	var conns []*Conn
	for i := range l.shards {
		sh := &l.shards[i]
		sh.mu.Lock()
		sh.closed = true
		for c := range sh.conns {
			conns = append(conns, c)
		}
		clear(sh.conns)
		sh.mu.Unlock()
	}

	err := l.Listener.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	return err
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
	ready        atomic.Bool
	conn         net.Conn
	pending      [][]byte
	pendingBytes int
	headerCopy   []byte
	isRedial     bool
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
	cp := make([]byte, len(hdr))
	copy(cp, hdr)
	cp[0] = 0
	cp[1] = 0
	return cp
}

func normalizeAddrPort(ap netip.AddrPort) netip.AddrPort {
	if ap.Addr().Is4In6() {
		return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	}
	return ap
}

func gvisorUDPTarget(conn net.Conn) (tcpip.Endpoint, *waiter.Queue, *UDPConn, bool) {
	if uc, ok := conn.(*UDPConn); ok {
		if _, isGvisor := unwrapConn(uc.Conn).(*gonet.UDPConn); !isGvisor {
			return nil, nil, nil, false
		}
		ep, wq, epOK := GvisorEndpoint(uc.Conn)
		if !epOK {
			return nil, nil, nil, false
		}
		return ep, wq, uc, true
	}
	if _, isGvisor := unwrapConn(conn).(*gonet.UDPConn); !isGvisor {
		return nil, nil, nil, false
	}
	ep, wq, epOK := GvisorEndpoint(conn)
	if !epOK {
		return nil, nil, nil, false
	}
	return ep, wq, nil, true
}

func osUDPTarget(conn net.Conn) (syscall.RawConn, *UDPConn, bool) {
	if uc, ok := conn.(*UDPConn); ok {
		rawUDP, isUDP := uc.Conn.(*net.UDPConn)
		if !isUDP {
			return nil, nil, false
		}
		raw, err := rawUDP.SyscallConn()
		if err != nil {
			return nil, nil, false
		}
		return raw, uc, true
	}
	rawUDP, isUDP := conn.(*net.UDPConn)
	if !isUDP {
		return nil, nil, false
	}
	raw, err := rawUDP.SyscallConn()
	if err != nil {
		return nil, nil, false
	}
	return raw, nil, true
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
				if hasDeadline {
					if remaining <= 0 {
						onReadErr(os.ErrDeadlineExceeded)
						return
					}
					if timer == nil {
						timer = time.NewTimer(remaining)
					} else {
						timer.Reset(remaining)
					}
					timeoutCh = timer.C
				} else {
					if timer != nil {
						timer.Stop()
					}
					timeoutCh = nil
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
					if len(target.pending) > 1 && time.Since(dialStart) < fastDialFailThreshold {
						dropped := target.pending[0]
						target.pending = target.pending[1:]
						target.pendingBytes -= len(dropped)
						mu.Unlock()
						reporter.report(op, dialErr)
						continue dialLoop
					}
					dropCount := max(len(target.pending), 1)
					target.pending = nil
					target.pendingBytes = 0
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
					if len(target.pending) == 0 {
						target.ready.Store(true)
						mu.Unlock()
						break dialLoop
					}
					batch := target.pending
					target.pending = nil
					target.pendingBytes = 0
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
							rem := batch[i:]
							combined := make([][]byte, 0, len(rem)+len(target.pending))
							combined = append(combined, rem...)
							combined = append(combined, target.pending...)
							totalBytes := 0
							for _, p := range combined {
								totalBytes += len(p)
							}
							target.pending = combined
							target.pendingBytes = totalBytes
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
				if len(existing.pending) < maxUDPPendingPackets && existing.pendingBytes+len(data) <= maxUDPPendingBytes {
					pktCopy := append([]byte(nil), data...)
					existing.pending = append(existing.pending, pktCopy)
					existing.pendingBytes += len(pktCopy)
				}
				mu.Unlock()
				return nil
			}
			if len(targets) >= maxUDPAssocTargets {
				mu.Unlock()
				return nil
			}

			pktCopy := append([]byte(nil), data...)
			target := &udpAssocTarget{
				pending:      [][]byte{pktCopy},
				pendingBytes: len(pktCopy),
				headerCopy:   copySOCKS5UDPHeader(hdr),
				isRedial:     isRedial,
			}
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
						srcAddrPort = normalizeAddrPort(srcAddrPort)
					}
				} else {
					n, srcAddr, readErr = bindLn.ReadFromUDP(buf)
					if readErr == nil && srcAddr != nil {
						srcAddrPort = normalizeAddrPort(srcAddr.AddrPort())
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

// DialContext bounds reqCtx with timeout while honoring earlier cancellation
// or deadlines on either parentCtx or reqCtx.
func DialContext(parentCtx, reqCtx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if reqCtx == nil || reqCtx == context.Background() || reqCtx == context.TODO() {
		if parentCtx != nil {
			return context.WithTimeout(parentCtx, timeout)
		}
		return context.WithTimeout(context.Background(), timeout)
	}
	if parentCtx == nil || parentCtx == reqCtx || parentCtx.Done() == nil {
		return context.WithTimeout(reqCtx, timeout)
	}
	ctx, cancel := context.WithTimeout(reqCtx, timeout)
	if parentCtx.Err() != nil {
		cancel()
		return ctx, cancel
	}
	stop := context.AfterFunc(parentCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}
