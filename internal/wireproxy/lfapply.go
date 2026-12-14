package wireproxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/localforward"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
	upstream "github.com/windtf/wireproxy"
)

var errNamedTargetNeedsDNS = errors.New("local forward target is a name but the WireGuard config has no DNS; set DNS in the WireGuard config or use an IP")

func tunDialer(ctx context.Context, tun *tunnel, timeout time.Duration) localforward.Dialer {
	var cache *dnsCache
	if tun != nil && !tun.systemDNS {
		cache = tun.dns
		if cache == nil {
			cache = newDNSCache(ctx, timeout, func(lookupCtx context.Context, host string) (netip.Addr, time.Duration, error) {
				return resolveTunnelHost(lookupCtx, tun, host)
			})
		}
	}
	dial := func(network string) func(context.Context, string) (net.Conn, error) {
		return func(dialCtx context.Context, addr string) (net.Conn, error) {
			ap, err := netip.ParseAddrPort(addr)
			if err == nil {
				return dialAddrPort(dialCtx, tun.net, network, ap)
			}
			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			port, err := strconv.ParseUint(portStr, 10, 16)
			if err != nil {
				return nil, &net.OpError{Op: "dial", Net: network, Err: errInvalidPort}
			}
			if cache == nil {
				return nil, errNamedTargetNeedsDNS
			}
			ip, err := cache.lookup(dialCtx, host)
			if err != nil {
				return nil, err
			}
			return dialAddrPort(dialCtx, tun.net, network, netip.AddrPortFrom(ip, uint16(port)))
		}
	}
	return localforward.Dialer{TCP: dial("tcp"), UDP: dial("udp")}
}

func tunnelHasIPv4(conf *upstream.DeviceConfig) bool {
	if conf == nil {
		return false
	}
	for _, addr := range conf.Endpoint {
		if addr.Is4() || addr.Is4In6() {
			return true
		}
	}
	return false
}

func tunnelHasIPv6(conf *upstream.DeviceConfig) bool {
	if conf == nil {
		return false
	}
	for _, addr := range conf.Endpoint {
		if addr.Is6() && !addr.Is4In6() {
			return true
		}
	}
	return false
}

func (p *process) startLocalForwards(ctx context.Context, tun *tunnel, timeouts socksconn.Timeouts, rules []profile.LocalForward, changed func()) {
	set := localforward.New(ctx, tunDialer(ctx, tun, timeouts.WithDefaults().Dial), timeouts, changed)
	p.mu.Lock()
	closed := p.closed
	if !closed {
		p.forwards = set
	}
	p.mu.Unlock()
	if closed {
		set.Close()
		return
	}
	set.Apply(rules)
}

func (r *Runner) localForwardSet(profileID string) *localforward.Set {
	r.mu.Lock()
	proc := r.procs[strings.TrimSpace(profileID)]
	r.mu.Unlock()
	if proc == nil {
		return nil
	}
	proc.mu.Lock()
	defer proc.mu.Unlock()
	return proc.forwards
}

// ApplyLocalForwards reconciles the running profile's local forwards with next, which must be normalized and validated.
func (r *Runner) ApplyLocalForwards(_ context.Context, profileID string, next []profile.LocalForward) error {
	set := r.localForwardSet(profileID)
	if set == nil {
		return connection.ErrNotRunning
	}
	set.Apply(next)
	return nil
}

// RetryLocalForward rebinds a local forward that is in the error state.
func (r *Runner) RetryLocalForward(profileID string, key profile.LocalForwardKey) {
	if set := r.localForwardSet(profileID); set != nil {
		set.Retry(key)
	}
}

// LocalForwardStates returns the live state of each local forward of a running profile.
func (r *Runner) LocalForwardStates(profileID string) []localforward.State {
	set := r.localForwardSet(profileID)
	if set == nil {
		return nil
	}
	return set.States()
}

// LocalForwardTargets returns no suggestions: WireGuard has no peer directory.
func (*Runner) LocalForwardTargets(string) []string { return nil }
