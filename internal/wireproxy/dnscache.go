package wireproxy

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	dnsCacheMaxEntries = 1024
	dnsMinTTL          = 5 * time.Second
	dnsMaxTTL          = 5 * time.Minute
	dnsDefaultTTL      = 15 * time.Second
)

type dnsResolveFunc func(context.Context, string) (netip.Addr, time.Duration, error)

type dnsCache struct {
	parent  context.Context
	timeout time.Duration
	resolve dnsResolveFunc
	group   singleflight.Group

	mu      sync.RWMutex
	entries map[string]dnsEntry
	order   []string
	head    int
}

type dnsEntry struct {
	addr    netip.Addr
	ip      net.IP
	expires time.Time
}

func newDNSCache(parent context.Context, timeout time.Duration, resolve dnsResolveFunc) *dnsCache {
	return &dnsCache{
		parent:  parent,
		timeout: timeout,
		resolve: resolve,
		entries: map[string]dnsEntry{},
	}
}

func (c *dnsCache) cachedIP(name string) (net.IP, bool) {
	entry, ok := c.get(strings.ToLower(name))
	return entry.ip, ok
}

func (c *dnsCache) lookup(ctx context.Context, name string) (netip.Addr, error) {
	entry, err := c.lookupEntry(ctx, name)
	return entry.addr, err
}

func (c *dnsCache) lookupEntry(ctx context.Context, name string) (dnsEntry, error) {
	key := strings.ToLower(name)
	if entry, ok := c.get(key); ok {
		return entry, nil
	}
	results := c.group.DoChan(key, func() (any, error) {
		if entry, ok := c.get(key); ok {
			return entry, nil
		}
		flightCtx, cancel := context.WithTimeout(c.parent, c.timeout)
		defer cancel()
		addr, ttl, err := c.resolve(flightCtx, name)
		if err != nil {
			return dnsEntry{}, err
		}
		return c.put(key, addr, ttl), nil
	})
	select {
	case res := <-results:
		if res.Err != nil {
			return dnsEntry{}, res.Err
		}
		entry, _ := res.Val.(dnsEntry)
		return entry, nil
	case <-ctx.Done():
		return dnsEntry{}, ctx.Err()
	}
}

func (c *dnsCache) get(key string) (dnsEntry, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || !time.Now().Before(entry.expires) {
		return dnsEntry{}, false
	}
	return entry, true
}

func (c *dnsCache) put(key string, addr netip.Addr, ttl time.Duration) dnsEntry {
	now := time.Now()
	entry := dnsEntry{
		addr:    addr,
		ip:      addr.AsSlice(),
		expires: now.Add(min(max(ttl, dnsMinTTL), dnsMaxTTL)),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; exists {
		c.entries[key] = entry
		return entry
	}
	if len(c.order) < dnsCacheMaxEntries {
		c.order = append(c.order, key)
	} else {
		delete(c.entries, c.order[c.head])
		c.order[c.head] = key
		c.head = (c.head + 1) % dnsCacheMaxEntries
	}
	c.entries[key] = entry
	return entry
}
