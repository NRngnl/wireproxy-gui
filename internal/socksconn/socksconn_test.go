package socksconn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

var errDeadlineBoom = errors.New("deadline failed")

func TestCloseWriteHalfClosesAndKeepsDrainReadable(t *testing.T) {
	client, remote := newLoopbackTCPPair(t)

	conn := Wrap(client)
	err := conn.(*Conn).CloseWrite()
	if err != nil {
		t.Fatal(err)
	}
	_ = remote.SetReadDeadline(time.Now().Add(time.Second))
	_, err = remote.Read(make([]byte, 1))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("remote read = %v, want EOF from half-close", err)
	}
	_, err = remote.Write([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadFull(conn, make([]byte, 1))
	if err != nil {
		t.Fatalf("drain read = %v, want data before deadline", err)
	}
}

func TestConnIdleAndHalfCloseBehavior(t *testing.T) {
	t.Run("idle closes silent connection", func(t *testing.T) {
		client, remote := newLoopbackTCPPair(t)
		defer remote.Close()

		conn := WrapTCP(client, 40*time.Millisecond, 200*time.Millisecond)
		_, err := conn.Read(make([]byte, 1))
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("read = %v, want os.ErrDeadlineExceeded", err)
		}
	})

	t.Run("one-way writes keep read alive", func(t *testing.T) {
		client, remote := newLoopbackTCPPair(t)
		defer remote.Close()

		go func() {
			buf := make([]byte, 64)
			for {
				_, err := remote.Read(buf)
				if err != nil {
					return
				}
			}
		}()

		conn := WrapTCP(client, 80*time.Millisecond, 200*time.Millisecond)
		readErr := make(chan error, 1)
		go func() {
			_, err := conn.Read(make([]byte, 1))
			readErr <- err
		}()

		for range 8 {
			time.Sleep(20 * time.Millisecond)
			_, err := conn.Write([]byte("ping"))
			if err != nil {
				t.Fatalf("write failed during active one-way stream: %v", err)
			}
			select {
			case err := <-readErr:
				t.Fatalf("read exited prematurely during active writes: %v", err)
			default:
			}
		}

		select {
		case err := <-readErr:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("read after idle = %v, want os.ErrDeadlineExceeded", err)
			}
		case <-time.After(time.Second):
			t.Fatal("read did not time out after writes stopped")
		}
	})

	t.Run("drain is not extended by reads", func(t *testing.T) {
		client, remote := newLoopbackTCPPair(t)

		conn := WrapTCP(client, 400*time.Millisecond, 60*time.Millisecond)
		err := conn.(*Conn).CloseWrite()
		if err != nil {
			t.Fatal(err)
		}

		stopWrites := make(chan struct{})
		defer close(stopWrites)
		go func() {
			ticker := time.NewTicker(15 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopWrites:
					return
				case <-ticker.C:
					_, err := remote.Write([]byte("x"))
					if err != nil {
						return
					}
				}
			}
		}()

		deadline := time.Now().Add(500 * time.Millisecond)
		buf := make([]byte, 16)
		for time.Now().Before(deadline) {
			_, err := conn.Read(buf)
			if err != nil {
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("drain read = %v, want os.ErrDeadlineExceeded", err)
				}
				return
			}
		}
		t.Fatal("half-close drain deadline was extended past expected bound")
	})

	t.Run("clear idle timeout keeps control connection open", func(t *testing.T) {
		client, remote := newLoopbackTCPPair(t)
		defer remote.Close()

		conn := WrapTCP(client, 30*time.Millisecond, 200*time.Millisecond)
		err := conn.(*Conn).ClearIdleTimeout()
		if err != nil {
			t.Fatal(err)
		}

		readErr := make(chan error, 1)
		go func() {
			buf := make([]byte, 1)
			_, err := conn.Read(buf)
			readErr <- err
		}()

		time.Sleep(60 * time.Millisecond)
		select {
		case err := <-readErr:
			t.Fatalf("read exited unexpectedly after ClearIdleTimeout: %v", err)
		default:
		}

		_, err = remote.Write([]byte("z"))
		if err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-readErr:
			if err != nil {
				t.Fatalf("read = %v, want nil", err)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for cleared read")
		}
	})

	t.Run("preserves deadline errors", func(t *testing.T) {
		fc := &deadlineErrConn{deadlineErr: errDeadlineBoom}

		conn := WrapTCP(fc, 50*time.Millisecond, 50*time.Millisecond)
		_, err := conn.Read(make([]byte, 1))
		if !errors.Is(err, errDeadlineBoom) {
			t.Fatalf("read error = %v, want %v", err, errDeadlineBoom)
		}
		_, err = conn.Write([]byte("a"))
		if !errors.Is(err, errDeadlineBoom) {
			t.Fatalf("write error = %v, want %v", err, errDeadlineBoom)
		}
		err = conn.(*Conn).CloseWrite()
		if !errors.Is(err, errDeadlineBoom) {
			t.Fatalf("closeWrite error = %v, want %v", err, errDeadlineBoom)
		}
	})

	t.Run("blocked write times out while reads stay active", func(t *testing.T) {
		client, remote := net.Pipe()
		defer client.Close()
		defer remote.Close()

		conn := WrapTCP(client, 60*time.Millisecond, 200*time.Millisecond)

		stopReads := make(chan struct{})
		defer close(stopReads)
		go func() {
			ticker := time.NewTicker(15 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopReads:
					return
				case <-ticker.C:
					_, err := remote.Write([]byte("r"))
					if err != nil {
						return
					}
				}
			}
		}()

		go func() {
			buf := make([]byte, 8)
			for {
				_, err := conn.Read(buf)
				if err != nil {
					return
				}
			}
		}()

		writeErr := make(chan error, 1)
		go func() {
			_, err := conn.Write([]byte("blocked"))
			writeErr <- err
		}()

		select {
		case err := <-writeErr:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("blocked write = %v, want os.ErrDeadlineExceeded", err)
			}
		case <-time.After(time.Second):
			t.Fatal("blocked write did not time out while reads were active")
		}
	})

	t.Run("drain deadline bounds blocked write", func(t *testing.T) {
		client, remote := net.Pipe()
		defer client.Close()
		defer remote.Close()

		conn := WrapTCP(client, 500*time.Millisecond, 60*time.Millisecond).(*Conn)
		err := conn.CloseWrite()
		if err != nil {
			t.Fatal(err)
		}

		writeErr := make(chan error, 1)
		go func() {
			_, err := conn.Write([]byte("blocked-after-closewrite"))
			writeErr <- err
		}()

		select {
		case err := <-writeErr:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("write during drain = %v, want os.ErrDeadlineExceeded", err)
			}
		case <-time.After(300 * time.Millisecond):
			t.Fatal("blocked write was not bounded by drain deadline")
		}
	})

	t.Run("coalesced write activity counts full inactivity before read expires", func(t *testing.T) {
		client, remote := newLoopbackTCPPair(t)
		defer remote.Close()

		go func() {
			buf := make([]byte, 64)
			for {
				_, err := remote.Read(buf)
				if err != nil {
					return
				}
			}
		}()

		const idle = 160 * time.Millisecond
		conn := WrapTCP(client, idle, time.Second)
		readErr := make(chan error, 1)
		go func() {
			_, err := conn.Read(make([]byte, 1))
			readErr <- err
		}()

		time.Sleep(30 * time.Millisecond)
		_, err := conn.Write([]byte("x"))
		if err != nil {
			t.Fatal(err)
		}
		lastWrite := time.Now()

		select {
		case err := <-readErr:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("read = %v, want os.ErrDeadlineExceeded", err)
			}
			if elapsed := time.Since(lastWrite); elapsed < idle-10*time.Millisecond {
				t.Fatalf("read expired early after %v of inactivity, want at least %v", elapsed, idle)
			}
		case <-time.After(time.Second):
			t.Fatal("read did not time out after inactivity")
		}
	})
}

func TestWrapListenerWrapsAcceptedConnsAndEnablesKeepAlive(t *testing.T) {
	ctx := t.Context()
	rawLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := WrapListener(rawLn, 200*time.Millisecond, 50*time.Millisecond)
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, acceptErr := ln.Accept()
		if acceptErr == nil {
			accepted <- c
		}
	}()

	client, err := (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	serverConn := <-accepted
	defer serverConn.Close()

	err = serverConn.(*Conn).CloseWrite()
	if err != nil {
		t.Fatal(err)
	}
	_, err = serverConn.Read(make([]byte, 1))
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("accepted conn drain read = %v, want os.ErrDeadlineExceeded", err)
	}

	kaConn := &keepAliveRecorderConn{}
	_ = WrapTCP(kaConn, time.Second, time.Second)
	if !kaConn.keepAlive || kaConn.period != keepAlivePeriod {
		t.Fatalf("keepAlive=%v period=%v, want true %v", kaConn.keepAlive, kaConn.period, keepAlivePeriod)
	}
}

func TestWrapListenerCloseClosesAcceptedConns(t *testing.T) {
	ctx := t.Context()
	rawLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := WrapListener(rawLn, time.Second, time.Second)

	accepted := make(chan net.Conn, 1)
	go func() {
		c, acceptErr := ln.Accept()
		if acceptErr == nil {
			accepted <- c
		}
	}()

	client, err := (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	serverConn := <-accepted
	err = serverConn.(*Conn).ClearIdleTimeout()
	if err != nil {
		t.Fatal(err)
	}

	readErr := make(chan error, 1)
	go func() {
		_, rErr := serverConn.Read(make([]byte, 1))
		readErr <- rErr
	}()

	err = ln.Close()
	if err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-readErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("accepted conn read after listener close = %v, want net.ErrClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("accepted conn remained open after WrapListener.Close")
	}
}

func TestDialContextBoundsTimeoutAndHonorsCancellation(t *testing.T) {
	t.Run("bounds by timeout", func(t *testing.T) {
		ctx, cancel := DialContext(t.Context(), context.Background(), 30*time.Millisecond)
		defer cancel()

		select {
		case <-ctx.Done():
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", ctx.Err())
			}
		case <-time.After(time.Second):
			t.Fatal("DialContext did not expire")
		}
	})

	t.Run("honors earlier request deadline", func(t *testing.T) {
		reqCtx, reqCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer reqCancel()

		ctx, cancel := DialContext(t.Context(), reqCtx, 30*time.Second)
		defer cancel()

		select {
		case <-ctx.Done():
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", ctx.Err())
			}
		case <-time.After(time.Second):
			t.Fatal("DialContext did not honor earlier request deadline")
		}
	})

	t.Run("honors parent cancellation", func(t *testing.T) {
		parentCtx, parentCancel := context.WithCancel(t.Context())
		ctx, cancel := DialContext(parentCtx, context.Background(), 30*time.Second)
		defer cancel()

		parentCancel()
		select {
		case <-ctx.Done():
			if !errors.Is(ctx.Err(), context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", ctx.Err())
			}
		case <-time.After(time.Second):
			t.Fatal("DialContext did not cancel when parent canceled")
		}
	})
}

func newLoopbackTCPPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ctx := t.Context()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan net.Conn, 1)
	go func() {
		c, acceptErr := ln.Accept()
		if acceptErr == nil {
			accepted <- c
		}
	}()

	client, err := (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	remote := <-accepted
	t.Cleanup(func() { _ = remote.Close() })
	return client, remote
}

type deadlineErrConn struct {
	net.Conn
	deadlineErr error
}

func (c *deadlineErrConn) Read(_ []byte) (int, error)         { return 0, nil }
func (c *deadlineErrConn) Write(b []byte) (int, error)        { return len(b), nil }
func (c *deadlineErrConn) Close() error                       { return nil }
func (c *deadlineErrConn) LocalAddr() net.Addr                { return nil }
func (c *deadlineErrConn) RemoteAddr() net.Addr               { return nil }
func (c *deadlineErrConn) SetDeadline(_ time.Time) error      { return c.deadlineErr }
func (c *deadlineErrConn) SetReadDeadline(_ time.Time) error  { return c.deadlineErr }
func (c *deadlineErrConn) SetWriteDeadline(_ time.Time) error { return nil }

type keepAliveRecorderConn struct {
	net.Conn
	mu        sync.Mutex
	keepAlive bool
	period    time.Duration
}

func (c *keepAliveRecorderConn) SetKeepAlive(on bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keepAlive = on
	return nil
}

func (c *keepAliveRecorderConn) SetKeepAlivePeriod(d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.period = d
	return nil
}

func TestBufferPool(t *testing.T) {
	pool := BufferPool()
	if pool != BufferPool() {
		t.Fatal("BufferPool did not return the shared singleton")
	}

	buf := pool.Get()
	if len(buf) != 0 || cap(buf) != BufferSize {
		t.Fatalf("Get() = len %d cap %d, want len 0 cap %d", len(buf), cap(buf), BufferSize)
	}
	buf = append(buf, "hello"...)
	pool.Put(buf)

	pool.Put(make([]byte, 16))
	pool.Put(nil)

	allocs := testing.AllocsPerRun(100, func() {
		b := pool.Get()
		pool.Put(b)
	})
	if allocs != 0 {
		t.Fatalf("BufferPool Get/Put allocs = %v, want 0", allocs)
	}
}

func TestPendingPackets(t *testing.T) {
	var q PendingPackets
	if q.Len() != 0 || q.Bytes() != 0 || q.Take() != nil {
		t.Fatalf("zero queue = (%d, %d, %v), want (0, 0, nil)", q.Len(), q.Bytes(), q.Take())
	}

	src := []byte("alpha")
	if !q.Enqueue(src, 2, 10) {
		t.Fatal("first Enqueue failed")
	}
	src[0] = 'X'

	if !q.Enqueue([]byte("beta"), 2, 10) {
		t.Fatal("second Enqueue failed")
	}
	if q.Enqueue([]byte("c"), 2, 10) {
		t.Fatal("Enqueue exceeded maxPackets")
	}
	if q.Len() != 2 || q.Bytes() != 9 {
		t.Fatalf("queue = (%d, %d), want (2, 9)", q.Len(), q.Bytes())
	}

	got := q.Take()
	if q.Len() != 0 || q.Bytes() != 0 {
		t.Fatalf("queue after Take = (%d, %d), want (0, 0)", q.Len(), q.Bytes())
	}
	if len(got) != 2 || !bytes.Equal(got[0], []byte("alpha")) || !bytes.Equal(got[1], []byte("beta")) {
		t.Fatalf("Take() = %q, want [alpha beta]", got)
	}

	if q.Enqueue([]byte("12345"), 4, 4) {
		t.Fatal("Enqueue exceeded maxBytes")
	}
	if q.Enqueue([]byte("a"), 0, 10) || q.Enqueue([]byte("a"), 2, -1) {
		t.Fatal("Enqueue accepted non-positive limits")
	}
	if !q.Enqueue([]byte("1234"), 4, 4) {
		t.Fatal("Enqueue at exact maxBytes failed")
	}
	if q.Enqueue([]byte("5"), 4, 4) {
		t.Fatal("Enqueue past exact maxBytes succeeded")
	}
	q.Clear()
	if q.Len() != 0 || q.Bytes() != 0 || q.Take() != nil {
		t.Fatalf("queue after Clear = (%d, %d), want (0, 0)", q.Len(), q.Bytes())
	}

	q.Enqueue([]byte("one"), 4, 16)
	q.Enqueue([]byte("two"), 4, 16)
	if !q.dropFirst() || q.Len() != 1 || q.Bytes() != 3 {
		t.Fatalf("after dropFirst = (%d, %d), want (1, 3)", q.Len(), q.Bytes())
	}
	q.prepend([][]byte{[]byte("zero")})
	if q.Len() != 2 || q.Bytes() != 7 {
		t.Fatalf("after prepend = (%d, %d), want (2, 7)", q.Len(), q.Bytes())
	}
	got = q.Take()
	if len(got) != 2 || !bytes.Equal(got[0], []byte("zero")) || !bytes.Equal(got[1], []byte("two")) {
		t.Fatalf("after prepend Take() = %q, want [zero two]", got)
	}
}

func TestIsTimeoutError(t *testing.T) {
	if IsTimeoutError(nil) {
		t.Fatal("nil reported as timeout")
	}
	if IsTimeoutError(errDeadlineBoom) {
		t.Fatal("plain error reported as timeout")
	}
	if !IsTimeoutError(os.ErrDeadlineExceeded) {
		t.Fatal("os.ErrDeadlineExceeded not reported as timeout")
	}
	if !IsTimeoutError(fmt.Errorf("wrapped: %w", os.ErrDeadlineExceeded)) {
		t.Fatal("wrapped os.ErrDeadlineExceeded not reported as timeout")
	}
	if !IsTimeoutError(&net.OpError{Op: "read", Net: "udp", Err: backendTimeoutError{}}) {
		t.Fatal("net.Error timeout not reported as timeout")
	}
}
