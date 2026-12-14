package wireproxy

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
)

func TestLookupTunnelReturnsARecordWithTTL(t *testing.T) {
	srv := newTestDNSServer(t, 42)
	addr, ttl, err := lookupTunnel(t.Context(), srv.tnet, srv.tun.Conf.DNS, "host.example", true)
	if err != nil {
		t.Fatal(err)
	}
	if addr != testAnswerV4 || ttl != 42*time.Second {
		t.Fatalf("lookup = %v ttl %v", addr, ttl)
	}
}

func TestLookupTunnelFallsBackToAAAA(t *testing.T) {
	srv := newTestDNSServer(t, 60)
	srv.noA = true
	addr, _, err := lookupTunnel(t.Context(), srv.tnet, srv.tun.Conf.DNS, "v6.example", false)
	if err != nil {
		t.Fatal(err)
	}
	if addr != testAnswerV6 {
		t.Fatalf("lookup = %v", addr)
	}
}

func TestLookupTunnelSlowARecord(t *testing.T) {
	srv := newTestDNSServer(t, 60)
	srv.delayA = 400 * time.Millisecond

	start := time.Now()
	addr, _, err := lookupTunnel(t.Context(), srv.tnet, srv.tun.Conf.DNS, "slow-a.example", true)
	if err != nil {
		t.Fatal(err)
	}
	if addr != testAnswerV6 || time.Since(start) > 300*time.Millisecond {
		t.Fatalf("IPv6 tunnel lookup = %v after %v, want AAAA without waiting for slow A", addr, time.Since(start))
	}

	addr, _, err = lookupTunnel(t.Context(), srv.tnet, srv.tun.Conf.DNS, "slow-a.example", false)
	if err != nil {
		t.Fatal(err)
	}
	if addr != testAnswerV4 {
		t.Fatalf("IPv4-only tunnel lookup = %v, want A", addr)
	}
}

func TestLookupTunnelTriesNextServerWhenFirstIsSilent(t *testing.T) {
	srv := newTestDNSServer(t, 60)
	silent := netip.MustParseAddr("10.77.0.99")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	addr, _, err := lookupTunnel(ctx, srv.tnet, []netip.Addr{silent, testDNSAddr}, "fallback.example", false)
	if err != nil {
		t.Fatal(err)
	}
	if addr != testAnswerV4 {
		t.Fatalf("lookup = %v", addr)
	}
}

func TestTunDialerCachesAndDeduplicatesLookups(t *testing.T) {
	srv := newTestDNSServer(t, 60)
	srv.delay = 30 * time.Millisecond
	cache := newDNSCache(t.Context(), 5*time.Second, func(ctx context.Context, host string) (netip.Addr, time.Duration, error) {
		return lookupTunnel(ctx, srv.tnet, srv.tun.Conf.DNS, host, false)
	})

	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			addr, err := cache.lookup(t.Context(), "Burst.Example")
			if err != nil || addr != testAnswerV4 {
				t.Errorf("lookup = %v, %v", addr, err)
			}
		})
	}
	wg.Wait()
	if queries := srv.queries.Load(); queries > 2 {
		t.Fatalf("burst sent %d DNS queries, want one A/AAAA exchange", queries)
	}
	before := srv.queries.Load()
	addr, err := cache.lookup(t.Context(), "burst.example")
	if err != nil || addr != testAnswerV4 {
		t.Fatalf("cached lookup = %v, %v", addr, err)
	}
	if srv.queries.Load() != before {
		t.Fatal("cached lookup sent DNS queries")
	}
}

func TestDNSCacheClampsTTLAndExpires(t *testing.T) {
	var calls atomic.Int64
	cache := newDNSCache(t.Context(), time.Second, func(context.Context, string) (netip.Addr, time.Duration, error) {
		calls.Add(1)
		return testAnswerV4, 0, nil
	})
	_, err := cache.lookup(t.Context(), "ttl.example")
	if err != nil {
		t.Fatal(err)
	}
	cache.mu.Lock()
	remaining := time.Until(cache.entries["ttl.example"].expires)
	cache.mu.Unlock()
	if remaining < dnsMinTTL-time.Second || remaining > dnsMinTTL {
		t.Fatalf("zero TTL cached for %v, want clamp to %v", remaining, dnsMinTTL)
	}

	cache.put("long.example", testAnswerV4, time.Hour)
	cache.mu.Lock()
	remaining = time.Until(cache.entries["long.example"].expires)
	cache.entries["ttl.example"] = dnsEntry{addr: testAnswerV4, expires: time.Now().Add(-time.Second)}
	cache.mu.Unlock()
	if remaining > dnsMaxTTL {
		t.Fatalf("long TTL cached for %v, want clamp to %v", remaining, dnsMaxTTL)
	}

	_, err = cache.lookup(t.Context(), "ttl.example")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("resolve calls = %d, want re-resolve after expiry", calls.Load())
	}
}

func TestDNSCacheIsBounded(t *testing.T) {
	cache := newDNSCache(t.Context(), time.Second, nil)
	for i := range dnsCacheMaxEntries + 100 {
		cache.put("h"+strconv.Itoa(i)+".example", testAnswerV4, time.Duration(i+10)*time.Second)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.entries) != dnsCacheMaxEntries {
		t.Fatalf("cache size = %d, want %d", len(cache.entries), dnsCacheMaxEntries)
	}
	if _, ok := cache.entries["h0.example"]; ok {
		t.Fatal("soonest-expiring entry was not evicted")
	}
}

var errResolve = errors.New("resolve failed")

func TestDNSCacheDoesNotCacheErrors(t *testing.T) {
	var calls atomic.Int64
	cache := newDNSCache(t.Context(), time.Second, func(context.Context, string) (netip.Addr, time.Duration, error) {
		calls.Add(1)
		return netip.Addr{}, 0, errResolve
	})
	for range 2 {
		_, err := cache.lookup(t.Context(), "fail.example")
		if !errors.Is(err, errResolve) {
			t.Fatalf("err = %v", err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("resolve calls = %d, want 2", calls.Load())
	}
}

func TestDNSCacheWaiterCancelDoesNotAbortSharedLookup(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	var flightErr atomic.Value
	cache := newDNSCache(t.Context(), 5*time.Second, func(ctx context.Context, _ string) (netip.Addr, time.Duration, error) {
		close(started)
		select {
		case <-release:
			return testAnswerV4, time.Minute, nil
		case <-ctx.Done():
			flightErr.Store(ctx.Err())
			return netip.Addr{}, 0, ctx.Err()
		}
	})

	firstCtx, cancelFirst := context.WithCancel(t.Context())
	firstErr := make(chan error, 1)
	go func() {
		_, err := cache.lookup(firstCtx, "shared.example")
		firstErr <- err
	}()
	<-started
	secondResult := make(chan netip.Addr, 1)
	go func() {
		addr, _ := cache.lookup(t.Context(), "shared.example")
		secondResult <- addr
	}()
	cancelFirst()
	err := <-firstErr
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("first waiter err = %v", err)
	}
	close(release)
	addr := <-secondResult
	if addr != testAnswerV4 {
		t.Fatalf("second waiter = %v", addr)
	}
	if flightErr.Load() != nil {
		t.Fatalf("shared lookup was canceled: %v", flightErr.Load())
	}
}

func TestBoundedResolverServesCacheHitsWithoutResolving(t *testing.T) {
	var calls atomic.Int64
	resolver := boundedResolver{
		parentCtx: t.Context(),
		timeout:   time.Second,
		cache: newDNSCache(t.Context(), time.Second, func(context.Context, string) (netip.Addr, time.Duration, error) {
			calls.Add(1)
			return testAnswerV4, dnsDefaultTTL, nil
		}),
	}
	ctx, ip, err := resolver.Resolve(t.Context(), "hit.example")
	if err != nil || !ip.Equal(testAnswerV4.AsSlice()) {
		t.Fatalf("Resolve = %v, %v", ip, err)
	}
	cancel, ok := ctx.Value(resolveCancelKey{}).(context.CancelFunc)
	if !ok {
		t.Fatal("miss did not carry the resolve cancel func")
	}
	cancel()

	reqCtx := t.Context()
	ctx, ip, err = resolver.Resolve(reqCtx, "HIT.example")
	if err != nil || !ip.Equal(testAnswerV4.AsSlice()) || ctx != reqCtx {
		t.Fatalf("cached Resolve = %v, %v, same ctx %v", ip, err, ctx == reqCtx)
	}
	if calls.Load() != 1 {
		t.Fatalf("resolve calls = %d, want 1", calls.Load())
	}

	ctx, ip, err = resolver.Resolve(reqCtx, "192.0.2.55")
	if err != nil || !ip.Equal(netip.MustParseAddr("192.0.2.55").AsSlice()) || ctx != reqCtx {
		t.Fatalf("literal Resolve = %v, %v, same ctx %v", ip, err, ctx == reqCtx)
	}
	if calls.Load() != 1 {
		t.Fatalf("literal Resolve triggered lookup: calls = %d", calls.Load())
	}
}

func TestSocksBufferPool(t *testing.T) {
	buf := sharedSocksBufferPool.Get()
	if len(buf) != 0 || cap(buf) != socksconn.BufferSize {
		t.Fatalf("Get() = len %d cap %d, want 0/%d", len(buf), cap(buf), socksconn.BufferSize)
	}
	sharedSocksBufferPool.Put(buf)
	sharedSocksBufferPool.Put(make([]byte, 0, 16))
	buf2 := sharedSocksBufferPool.Get()
	if len(buf2) != 0 || cap(buf2) != socksconn.BufferSize {
		t.Fatalf("second Get() = len %d cap %d, want 0/%d", len(buf2), cap(buf2), socksconn.BufferSize)
	}
	sharedSocksBufferPool.Put(buf2)
}
