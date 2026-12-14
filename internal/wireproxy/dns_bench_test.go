package wireproxy

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"
)

func benchLookupFunc(tb testing.TB, srv *testDNSServer, _ bool) func(context.Context, string) (netip.Addr, error) {
	cache := newDNSCache(tb.Context(), 5*time.Second, func(ctx context.Context, host string) (netip.Addr, time.Duration, error) {
		return lookupTunnel(ctx, srv.tnet, srv.tun.conf.DNS, host, false)
	})
	return cache.lookup
}

func benchResolver(tb testing.TB, srv *testDNSServer) interface {
	Resolve(context.Context, string) (context.Context, net.IP, error)
} {
	r := NewRunner()
	return boundedResolver{
		parentCtx: tb.Context(),
		timeout:   5 * time.Second,
		cache:     r.newTunnelDNSCache(tb.Context(), srv.tun, 5*time.Second),
	}
}

func benchUpstreamResolver(tb testing.TB, srv *testDNSServer) interface {
	Resolve(context.Context, string) (context.Context, net.IP, error)
} {
	return boundedResolver{
		parentCtx: tb.Context(),
		timeout:   5 * time.Second,
		cache: newDNSCache(tb.Context(), 5*time.Second, func(ctx context.Context, name string) (netip.Addr, time.Duration, error) {
			addr, err := srv.upstreamTun.ResolveAddrWithContext(ctx, name)
			if err != nil {
				return netip.Addr{}, 0, err
			}
			return *addr, dnsDefaultTTL, nil
		}),
	}
}

type dnsBenchCase struct {
	name   string
	unique bool
	delay  time.Duration
	noA    bool
}

var dnsBenchCases = []dnsBenchCase{
	{name: "cold", unique: true},
	{name: "cached"},
	{name: "aaaa-only", unique: true, noA: true},
	{name: "cold-rtt2ms", unique: true, delay: 2 * time.Millisecond},
	{name: "cached-rtt2ms", delay: 2 * time.Millisecond},
	{name: "aaaa-only-rtt2ms", unique: true, delay: 2 * time.Millisecond, noA: true},
}

func benchHost(c dnsBenchCase, i int) string {
	if c.unique {
		return "u" + strconv.Itoa(i) + ".example"
	}
	return "same.example"
}

func BenchmarkLookupTunnel(b *testing.B) {
	for _, c := range dnsBenchCases {
		b.Run(c.name, func(b *testing.B) {
			srv := newTestDNSServer(b, 60)
			srv.delay, srv.noA = c.delay, c.noA
			lookup := benchLookupFunc(b, srv, c.unique)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				_, err := lookup(b.Context(), benchHost(c, i))
				if err != nil {
					b.Fatal(err)
				}
				i++
			}
		})
	}
	b.Run("burst-parallel-rtt2ms", func(b *testing.B) {
		srv := newTestDNSServer(b, 60)
		srv.delay = 2 * time.Millisecond
		lookup := benchLookupFunc(b, srv, false)
		b.ReportAllocs()
		b.SetParallelism(16)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_, err := lookup(context.Background(), "burst.example")
				if err != nil {
					b.Error(err)
					return
				}
			}
		})
		b.ReportMetric(float64(srv.queries.Load())/float64(b.N), "dnsq/op")
	})
}

func BenchmarkBoundedResolver(b *testing.B) {
	for _, c := range dnsBenchCases {
		if c.noA {
			continue
		}
		b.Run(c.name, func(b *testing.B) {
			srv := newTestDNSServer(b, 60)
			srv.delay = c.delay
			resolver := benchResolver(b, srv)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				ctx, _, err := resolver.Resolve(b.Context(), benchHost(c, i))
				if err != nil {
					b.Fatal(err)
				}
				releaseResolve(ctx)
				i++
			}
		})
	}
	b.Run("burst-parallel-rtt2ms", func(b *testing.B) {
		srv := newTestDNSServer(b, 60)
		srv.delay = 2 * time.Millisecond
		resolver := benchResolver(b, srv)
		b.ReportAllocs()
		b.SetParallelism(16)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				ctx, _, err := resolver.Resolve(context.Background(), "burst.example")
				if err != nil {
					b.Error(err)
					return
				}
				releaseResolve(ctx)
			}
		})
		b.ReportMetric(float64(srv.queries.Load())/float64(b.N), "dnsq/op")
	})
}

func BenchmarkDNSCompareDualStack(b *testing.B) {
	cases := []struct {
		name      string
		delay     time.Duration
		delayAAAA time.Duration
	}{
		{name: "cold"},
		{name: "cold-slow-aaaa", delay: time.Millisecond, delayAAAA: 8 * time.Millisecond},
	}
	for _, tc := range cases {
		b.Run("upstream_"+tc.name, func(b *testing.B) {
			srv := newDualStackTestDNSServer(b, 60, "ipv4")
			srv.delay, srv.delayAAAA = tc.delay, tc.delayAAAA
			resolver := benchUpstreamResolver(b, srv)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				ctx, _, err := resolver.Resolve(b.Context(), "u"+strconv.Itoa(i)+".example")
				if err != nil {
					b.Fatal(err)
				}
				releaseResolve(ctx)
				i++
			}
		})
		b.Run("unified_"+tc.name, func(b *testing.B) {
			srv := newDualStackTestDNSServer(b, 60, "ipv4")
			srv.delay, srv.delayAAAA = tc.delay, tc.delayAAAA
			resolver := benchResolver(b, srv)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				ctx, _, err := resolver.Resolve(b.Context(), "u"+strconv.Itoa(i)+".example")
				if err != nil {
					b.Fatal(err)
				}
				releaseResolve(ctx)
				i++
			}
		})
	}
}

func releaseResolve(ctx context.Context) {
	if cancel, ok := ctx.Value(resolveCancelKey{}).(context.CancelFunc); ok {
		cancel()
	}
}
