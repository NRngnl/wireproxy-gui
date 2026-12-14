package tailscale

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"tailscale.com/ipn/ipnstate"
)

var (
	errTargetNotFound  = errors.New("target is not a peer, tailnet IP or advertised subnet route")
	errTargetAmbiguous = errors.New("target name matches several peers; use the full name or an IP")
)

func trimDNS(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

func looksLikeIP(host string) bool {
	if strings.IndexByte(host, ':') >= 0 {
		return true
	}
	return len(host) >= 7 &&
		host[0] >= '0' && host[0] <= '9' &&
		host[len(host)-1] >= '0' && host[len(host)-1] <= '9'
}

type routeEntry struct {
	prefix netip.Prefix
	peer   *ipnstate.PeerStatus
}

type peerIndex struct {
	status  *ipnstate.Status
	byName  map[string]netip.Addr
	byShort map[string]netip.Addr
	byIP    map[netip.Addr]*ipnstate.PeerStatus
	routes  []routeEntry
	names   []string
}

func newPeerIndex(status *ipnstate.Status) *peerIndex {
	idx := &peerIndex{status: status}
	if status == nil {
		return idx
	}
	size := len(status.Peer) + 1
	idx.byName = make(map[string]netip.Addr, size)
	idx.byShort = make(map[string]netip.Addr, size)
	idx.byIP = make(map[netip.Addr]*ipnstate.PeerStatus, size)
	idx.names = make([]string, 0, len(status.Peer))
	if status.Self != nil {
		idx.addNode(status.Self, nil)
	}
	for _, peer := range status.Peer {
		if peer == nil {
			continue
		}
		idx.addNode(peer, peer)
		if name := trimDNS(peer.DNSName); name != "" {
			idx.names = append(idx.names, name)
		}
		if !peer.Online || peer.PrimaryRoutes == nil {
			continue
		}
		for _, route := range peer.PrimaryRoutes.All() {
			idx.routes = append(idx.routes, routeEntry{prefix: route, peer: peer})
		}
	}
	slices.Sort(idx.names)
	return idx
}

func (idx *peerIndex) addNode(node, peer *ipnstate.PeerStatus) {
	for _, ip := range node.TailscaleIPs {
		idx.byIP[ip.Unmap()] = peer
	}
	if len(node.TailscaleIPs) == 0 {
		return
	}
	full := trimDNS(node.DNSName)
	if full == "" {
		return
	}
	ip := node.TailscaleIPs[0].Unmap()
	if _, ok := idx.byName[full]; !ok {
		idx.byName[full] = ip
	}
	short, _, _ := strings.Cut(full, ".")
	if _, ok := idx.byShort[short]; ok {
		idx.byShort[short] = netip.Addr{}
		return
	}
	idx.byShort[short] = ip
}

func (idx *peerIndex) resolve(host string) (netip.Addr, *ipnstate.PeerStatus, error) {
	if looksLikeIP(host) {
		ip, err := netip.ParseAddr(host)
		if err == nil {
			return idx.resolveIP(ip.Unmap())
		}
	}
	name := trimDNS(host)
	if ip, ok := idx.byName[name]; ok {
		return ip, idx.byIP[ip], nil
	}
	ip, ok := idx.byShort[name]
	switch {
	case !ok:
		return netip.Addr{}, nil, fmt.Errorf("%w: %s", errTargetNotFound, host)
	case !ip.IsValid():
		return netip.Addr{}, nil, fmt.Errorf("%w: %s", errTargetAmbiguous, host)
	}
	return ip, idx.byIP[ip], nil
}

func (idx *peerIndex) resolveIP(ip netip.Addr) (netip.Addr, *ipnstate.PeerStatus, error) {
	if peer, ok := idx.byIP[ip]; ok {
		return ip, peer, nil
	}
	for _, route := range idx.routes {
		if route.prefix.Contains(ip) {
			return ip, route.peer, nil
		}
	}
	return netip.Addr{}, nil, fmt.Errorf("%w: %s", errTargetNotFound, ip)
}

func (idx *peerIndex) path(target string) connection.PeerPath {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return connection.PeerPath{}
	}
	ip, _, err := idx.resolve(host)
	if err != nil {
		return connection.PeerPath{}
	}
	return peerPath(idx.byIP[ip])
}

func resolveTarget(status *ipnstate.Status, host string) (netip.Addr, error) {
	ip, _, err := resolveTargetStatus(status, host)
	return ip, err
}

func resolveTargetStatus(status *ipnstate.Status, host string) (netip.Addr, *ipnstate.PeerStatus, error) {
	if status == nil {
		return netip.Addr{}, nil, fmt.Errorf("%w: %s", errTargetNotFound, host)
	}
	if looksLikeIP(host) {
		ip, err := netip.ParseAddr(host)
		if err == nil {
			return resolveIPStatus(status, ip.Unmap())
		}
	}
	name := trimDNS(host)
	var (
		shortIP    netip.Addr
		shortPeer  *ipnstate.PeerStatus
		shortCount int
	)
	check := func(node, peer *ipnstate.PeerStatus) (netip.Addr, *ipnstate.PeerStatus, bool) {
		if node == nil || len(node.TailscaleIPs) == 0 {
			return netip.Addr{}, nil, false
		}
		full := trimDNS(node.DNSName)
		if full == name {
			return node.TailscaleIPs[0], peer, true
		}
		short, _, _ := strings.Cut(full, ".")
		if short == name {
			shortIP = node.TailscaleIPs[0]
			shortPeer = peer
			shortCount++
		}
		return netip.Addr{}, nil, false
	}
	if ip, peer, ok := check(status.Self, nil); ok {
		return ip, peer, nil
	}
	for _, peer := range status.Peer {
		if ip, matched, ok := check(peer, peer); ok {
			return ip, matched, nil
		}
	}
	switch shortCount {
	case 0:
		return netip.Addr{}, nil, fmt.Errorf("%w: %s", errTargetNotFound, host)
	case 1:
		return shortIP, shortPeer, nil
	default:
		return netip.Addr{}, nil, fmt.Errorf("%w: %s", errTargetAmbiguous, host)
	}
}

func resolveIPStatus(status *ipnstate.Status, ip netip.Addr) (netip.Addr, *ipnstate.PeerStatus, error) {
	if status.Self != nil && slices.Contains(status.Self.TailscaleIPs, ip) {
		return ip, nil, nil
	}
	for _, peer := range status.Peer {
		if peer != nil && slices.Contains(peer.TailscaleIPs, ip) {
			return ip, peer, nil
		}
	}
	for _, peer := range status.Peer {
		if peer == nil || !peer.Online || peer.PrimaryRoutes == nil {
			continue
		}
		for _, route := range peer.PrimaryRoutes.All() {
			if route.Contains(ip) {
				return ip, nil, nil
			}
		}
	}
	return netip.Addr{}, nil, fmt.Errorf("%w: %s", errTargetNotFound, ip)
}
