package tailscale

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"

	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/localforward"
	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
	"tailscale.com/wgengine/netstack"
)

var errNoNetstack = errors.New("tailscale userspace netstack is unavailable; refusing to dial through the host network")

func noNetstack(context.Context, string) (net.Conn, error) {
	return nil, errNoNetstack
}

type userspaceDialer interface {
	DialUserspace(ctx context.Context, network string, remote netip.AddrPort) (net.Conn, error)
}

// DialUserspace dials through the embedded netstack only. tsnet's own Dial falls
// back to host DNS and the host network on a miss, so it is never used here.
// TCP connections get Nagle disabled and keepalives shorter than magicsock's
// session timeout so idle forwards keep the direct UDP path warm.
func (n *realNode) DialUserspace(ctx context.Context, network string, remote netip.AddrPort) (net.Conn, error) {
	impl, ok := n.server.Sys().Netstack.GetOK()
	if !ok {
		return nil, errNoNetstack
	}
	ns, ok := impl.(*netstack.Impl)
	if !ok {
		return nil, errNoNetstack
	}
	if network == "udp" {
		conn, err := ns.DialContextUDP(ctx, remote)
		if err != nil {
			return nil, err
		}
		return conn, nil
	}
	conn, err := ns.DialContextTCP(ctx, remote)
	if err != nil {
		return nil, err
	}
	socksconn.TuneTCPConn(conn)
	return conn, nil
}

func localForwardDialer(node tsNode, peers *peerView) localforward.Dialer {
	dial := func(network string) func(context.Context, string) (net.Conn, error) {
		return func(ctx context.Context, addr string) (net.Conn, error) {
			return dialTailnet(ctx, node, peers, network, addr)
		}
	}
	return localforward.Dialer{TCP: dial("tcp"), UDP: dial("udp")}
}

func dialTailnet(ctx context.Context, node tsNode, peers *peerView, network, addr string) (net.Conn, error) {
	dialer, ok := node.(userspaceDialer)
	if !ok {
		return nil, errNoNetstack
	}
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return nil, err
	}
	ip, peer, err := peers.lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	conn, err := dialer.DialUserspace(ctx, network, netip.AddrPortFrom(ip, uint16(port)))
	if err != nil {
		return nil, err
	}
	if peer == nil || peerPath(peer).Kind != connection.PeerPathUnknown {
		return conn, nil
	}
	if network == "udp" {
		return &kickOnFirstWriteConn{Conn: conn, kick: peers.kick}, nil
	}
	peers.kick()
	return conn, nil
}

type kickOnFirstWriteConn struct {
	net.Conn
	once sync.Once
	kick func()
}

func (c *kickOnFirstWriteConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err == nil {
		c.once.Do(c.kick)
	}
	return n, err
}
