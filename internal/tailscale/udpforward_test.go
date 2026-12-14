package tailscale

import (
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

func TestUDPSessionQueuesWhileDialingInOrder(t *testing.T) {
	targetConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer targetConn.Close()
	client, err := net.DialUDP("udp", nil, targetConn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	sess := &udpSession{}
	for i := range udpForwardPendingPackets + 4 {
		if sess.send([]byte{byte(i)}) != nil {
			t.Fatal("send while dialing failed")
		}
	}
	if !sess.attach(client) {
		t.Fatal("attach failed")
	}
	defer sess.close()
	_ = targetConn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 8)
	for i := range udpForwardPendingPackets {
		n, _, err := targetConn.ReadFromUDP(buf)
		if err != nil || n != 1 || buf[0] != byte(i) {
			t.Fatalf("packet %d = %v %v, want [%d]", i, buf[:n], err, i)
		}
	}
	if sess.send([]byte{0xff}) != nil {
		t.Fatal("send after attach failed")
	}
	n, _, err := targetConn.ReadFromUDP(buf)
	if err != nil || n != 1 || buf[0] != 0xff {
		t.Fatalf("direct packet = %v %v, want [255]", buf[:n], err)
	}
	sess.close()
	if !errors.Is(sess.send([]byte{1}), net.ErrClosed) {
		t.Fatal("send after close did not report net.ErrClosed")
	}
}

func TestSocksReplyConnUnwraps(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	wrapped := socksReplyConn{Conn: c1}
	if wrapped.Unwrap() != c1 {
		t.Fatal("socksReplyConn.Unwrap() did not return underlying connection")
	}
}

func TestAwaitExitNodePeersWakesOnWatchNotification(t *testing.T) {
	empty := &ipnstate.Status{
		BackendState: ipn.Running.String(),
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.2")},
	}
	ready := &ipnstate.Status{
		BackendState: ipn.Running.String(),
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.2")},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): {ID: tailcfg.StableNodeID("exit-1"), ExitNodeOption: true},
		},
	}
	client := &dynamicStatusClient{status: empty}
	node := &dynamicPeerNode{
		tsNode:  &fakeTSNode{client: client},
		initial: make(chan func(*ipnstate.Status), 1),
		changed: make(chan func(), 1),
	}
	runner := NewRunner()
	runner.exitNodeReadyTimeout = 2 * time.Second
	runner.exitNodeReadyPoll = time.Second

	cfg := profile.TailscaleConfig{ExitNode: "exit-1"}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := runner.awaitExitNodePeers(t.Context(), node, cfg, empty)
		done <- err
	}()

	<-node.initial
	notifyChanged := <-node.changed
	client.setStatus(ready)
	notifyChanged()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("awaitExitNodePeers: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("awaitExitNodePeers took %v, expected immediate wakeup on watch notification", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for awaitExitNodePeers")
	}
}

func BenchmarkPeerIndexTargetPath(b *testing.B) {
	idx := newPeerIndex(benchStatus(true))
	b.ReportAllocs()
	for b.Loop() {
		if idx.path("peer-150:22").Kind != connection.PeerPathDirect {
			b.Fatal("unknown path")
		}
	}
}
