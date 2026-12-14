package wireproxy

import (
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	upstream "github.com/windtf/wireproxy"
	"golang.org/x/net/dns/dnsmessage"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

var (
	testClientAddr = netip.MustParseAddr("10.77.0.2")
	testDNSAddr    = netip.MustParseAddr("10.77.0.53")
	testAnswerV4   = netip.MustParseAddr("192.0.2.10")
	testAnswerV6   = netip.MustParseAddr("2001:db8::10")
)

type testDNSServer struct {
	tnet    *netstack.Net
	tun     *upstream.VirtualTun
	queries atomic.Int64
	ttl     uint32
	delay   time.Duration
	delayA  time.Duration
	noA     bool
}

func newTestDNSServer(tb testing.TB, ttl uint32) *testDNSServer {
	tb.Helper()
	clientDev, clientNet, err := netstack.CreateNetTUN([]netip.Addr{testClientAddr}, []netip.Addr{testDNSAddr}, 1420)
	if err != nil {
		tb.Fatal(err)
	}
	serverDev, serverNet, err := netstack.CreateNetTUN([]netip.Addr{testDNSAddr}, nil, 1420)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		_ = clientDev.Close()
		_ = serverDev.Close()
	})
	go pumpPackets(clientDev, serverDev)
	go pumpPackets(serverDev, clientDev)

	srv := &testDNSServer{
		tnet: clientNet,
		ttl:  ttl,
		tun: &upstream.VirtualTun{
			Tnet:          clientNet,
			Conf:          &upstream.DeviceConfig{DNS: []netip.Addr{testDNSAddr}},
			ResolveConfig: &upstream.ResolveConfig{ResolveStrategy: "ipv4"},
		},
	}
	conn, err := serverNet.ListenUDPAddrPort(netip.AddrPortFrom(testDNSAddr, 53))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = conn.Close() })
	go srv.serve(conn)
	return srv
}

func pumpPackets(from, to tun.Device) {
	bufs, sizes := [][]byte{make([]byte, 2048)}, []int{0}
	for {
		n, err := from.Read(bufs, sizes, 0)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		_, err = to.Write([][]byte{bufs[0][:sizes[0]]}, 0)
		if err != nil && errors.Is(err, net.ErrClosed) {
			return
		}
	}
}

func (s *testDNSServer) serve(conn interface {
	ReadFrom([]byte) (int, net.Addr, error)
	WriteTo([]byte, net.Addr) (int, error)
},
) {
	buf := make([]byte, 1500)
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		var query dnsmessage.Message
		if query.Unpack(buf[:n]) != nil || len(query.Questions) != 1 {
			continue
		}
		s.queries.Add(1)
		reply := s.reply(query)
		delay := s.delay
		if query.Questions[0].Type == dnsmessage.TypeA {
			delay += s.delayA
		}
		if delay > 0 {
			go func() {
				time.Sleep(delay)
				_, _ = conn.WriteTo(reply, addr)
			}()
			continue
		}
		_, _ = conn.WriteTo(reply, addr)
	}
}

func (s *testDNSServer) reply(query dnsmessage.Message) []byte {
	question := query.Questions[0]
	msg := dnsmessage.Message{
		ID:                 query.ID,
		Response:           true,
		RecursionAvailable: true,
		Questions:          query.Questions,
	}
	header := dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: s.ttl}
	switch question.Type {
	case dnsmessage.TypeA:
		if !s.noA {
			header.Type = dnsmessage.TypeA
			msg.Answers = append(msg.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AResource{A: testAnswerV4.As4()}})
		}
	case dnsmessage.TypeAAAA:
		header.Type = dnsmessage.TypeAAAA
		msg.Answers = append(msg.Answers, dnsmessage.Resource{Header: header, Body: &dnsmessage.AAAAResource{AAAA: testAnswerV6.As16()}})
	}
	packed, err := msg.Pack()
	if err != nil {
		return nil
	}
	return packed
}
