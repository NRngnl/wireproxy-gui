// Package socksconn bounds how long proxied SOCKS5 connections and dials may
// stay idle or linger after half-close.
package socksconn

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/things-go/go-socks5/bufferpool"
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

	drainListenerShards = 16
)

type socksBufferPool struct {
	pool sync.Pool
}

var (
	_ bufferpool.BufPool = (*socksBufferPool)(nil)

	sharedBufferPool = &socksBufferPool{
		pool: sync.Pool{
			New: func() any { return new([BufferSize]byte) },
		},
	}
)

func (p *socksBufferPool) Get() []byte {
	return p.pool.Get().(*[BufferSize]byte)[:0]
}

func (p *socksBufferPool) Put(b []byte) {
	if cap(b) != BufferSize {
		return
	}
	p.pool.Put((*[BufferSize]byte)(b[:BufferSize]))
}

// BufferPool returns the process-wide shared SOCKS5 copy buffer pool.
func BufferPool() bufferpool.BufPool {
	return sharedBufferPool
}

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

func (d *idleDeadline) shouldRetryRead(conn net.Conn, err error) (bool, error) {
	if !IsTimeoutError(err) {
		return false, nil
	}
	return d.retryReadDeadline(conn)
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
		return 0, d.beforeWriteSlow(conn, 0)
	}
	nowNs := d.elapsedNs()
	d.recordActivity(nowNs)
	wd := d.writeDeadlineNs.Load()
	if wd != 0 && (nowNs+d.timeoutNs)-wd < d.refreshStepNs {
		return nowNs, nil
	}
	return nowNs, d.beforeWriteSlow(conn, nowNs)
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
	if nowNs == 0 {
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
	if last := d.lastActivityNs.Load(); st&idleFlagDisabled == 0 && last != 0 {
		ddNs = min(ddNs, last+d.timeoutNs)
	} else if rd := d.readDeadlineNs.Load(); rd != 0 {
		ddNs = min(ddNs, rd)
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
		retry, retryErr := idle.shouldRetryRead(conn, readErr)
		if retryErr != nil {
			return 0, retryErr
		}
		if retry {
			continue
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
		if IsTimeoutError(writeErr) {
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
		retry, err := c.handleReadTimeout(deadlineNs, readErr)
		if retry {
			deadlineNs = c.idle.readDeadlineNs.Load()
			continue
		}
		return n, err
	}
}

func (c *UDPConn) handleReadTimeout(deadlineNs int64, readErr error) (bool, error) {
	if deadlineNs != 0 && c.idle.elapsedNs() >= deadlineNs && IsTimeoutError(readErr) {
		retry, retryErr := c.idle.retryReadDeadline(c.Conn)
		if retryErr != nil {
			return false, retryErr
		}
		if retry {
			return true, nil
		}
		return false, normalizeUDPIdleTimeout(readErr)
	}
	return false, readErr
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

// IsTimeoutError reports whether err indicates a deadline or network timeout.
func IsTimeoutError(err error) bool {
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
