package wireproxy

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	dnsMessageSize    = 1232
	dnsResendInterval = time.Second
	dnsSendsPerServer = 4
	dnsIPv6Grace      = 50 * time.Millisecond
)

var (
	errTargetNameNotFound = errors.New("target name has no address in the WireGuard DNS")
	errDNSTimeout         = errors.New("WireGuard DNS server did not answer")
)

var dnsBufferPool = sync.Pool{New: func() any { return new([dnsMessageSize]byte) }}

type dnsAnswer struct {
	addr netip.Addr
	ttl  time.Duration
	done bool
}

func lookupTunnel(ctx context.Context, tnet tunnelNet, servers []netip.Addr, host string, ipv6Usable bool) (netip.Addr, time.Duration, error) {
	return lookupTunnelStrategy(ctx, tnet, servers, host, true, ipv6Usable, false)
}

func lookupTunnelStrategy(ctx context.Context, tnet tunnelNet, servers []netip.Addr, host string, ipv4Usable, ipv6Usable, preferIPv6 bool) (netip.Addr, time.Duration, error) {
	if tnet == nil || len(servers) == 0 {
		return netip.Addr{}, 0, errTargetNameNotFound
	}
	if !strings.HasSuffix(host, ".") {
		host += "."
	}
	name, err := dnsmessage.NewName(host)
	if err != nil {
		return netip.Addr{}, 0, err
	}
	fallbackUsable := ipv6Usable
	if preferIPv6 {
		fallbackUsable = ipv4Usable
	}
	lastErr := errTargetNameNotFound
	for _, server := range servers {
		addr, ttl, err := queryTunnel(ctx, tnet, netip.AddrPortFrom(server, 53), name, fallbackUsable, preferIPv6)
		if err == nil {
			return addr, ttl, nil
		}
		if ctx.Err() != nil {
			return netip.Addr{}, 0, ctx.Err()
		}
		lastErr = err
	}
	return netip.Addr{}, 0, lastErr
}

func lookupSystemDNS(ctx context.Context, host string, preferIPv6 bool) (netip.Addr, time.Duration, error) {
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return netip.Addr{}, 0, err
	}
	addr, ok := selectPreferredAddr(addrs, preferIPv6)
	if !ok {
		return netip.Addr{}, 0, errTargetNameNotFound
	}
	return addr, dnsDefaultTTL, nil
}

func selectPreferredAddr(addrs []netip.Addr, preferIPv6 bool) (netip.Addr, bool) {
	var fallback netip.Addr
	for _, addr := range addrs {
		if !addr.IsValid() {
			continue
		}
		addr = addr.Unmap()
		if preferIPv6 {
			if addr.Is6() {
				return addr, true
			}
		} else if addr.Is4() {
			return addr, true
		}
		if !fallback.IsValid() {
			fallback = addr
		}
	}
	return fallback, fallback.IsValid()
}

func queryTunnel(ctx context.Context, tnet tunnelNet, server netip.AddrPort, name dnsmessage.Name, fallbackUsable, preferIPv6 bool) (netip.Addr, time.Duration, error) {
	conn, err := tnet.DialUDPAddrPort(netip.AddrPort{}, server)
	if err != nil {
		return netip.Addr{}, 0, err
	}
	defer conn.Close()
	if ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
	}

	buf := dnsBufferPool.Get().(*[dnsMessageSize]byte)
	defer dnsBufferPool.Put(buf)

	ids := newQueryIDs()
	qtypes := [2]dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA}
	if preferIPv6 {
		qtypes = [2]dnsmessage.Type{dnsmessage.TypeAAAA, dnsmessage.TypeA}
	}
	var answers [2]dnsAnswer
	var grace time.Time
	for range dnsSendsPerServer {
		for i, qtype := range qtypes {
			if answers[i].done {
				continue
			}
			err = sendQuery(conn, buf[:0], ids[i], name, qtype)
			if err != nil {
				return netip.Addr{}, 0, ctxErrOr(ctx, err)
			}
		}
		resend := time.Now().Add(dnsResendInterval)
		for {
			deadline := resend
			if !grace.IsZero() && grace.Before(deadline) {
				deadline = grace
			}
			_ = conn.SetReadDeadline(deadline)
			n, err := conn.Read(buf[:])
			if err != nil {
				if ctx.Err() != nil || !isTimeout(err) {
					return netip.Addr{}, 0, ctxErrOr(ctx, err)
				}
				if !grace.IsZero() && !time.Now().Before(grace) {
					return answers[1].addr, answers[1].ttl, nil
				}
				break
			}
			index, answer, ok := parseReply(buf[:n], ids)
			if !ok || answers[index].done {
				continue
			}
			answers[index] = answer
			switch {
			case answers[0].addr.IsValid():
				return answers[0].addr, answers[0].ttl, nil
			case answers[1].addr.IsValid() && answers[0].done:
				return answers[1].addr, answers[1].ttl, nil
			case answers[0].done && answers[1].done:
				return netip.Addr{}, 0, errTargetNameNotFound
			case answers[1].addr.IsValid() && fallbackUsable && grace.IsZero():
				grace = time.Now().Add(dnsIPv6Grace)
			}
		}
	}
	if answers[1].addr.IsValid() {
		return answers[1].addr, answers[1].ttl, nil
	}
	return netip.Addr{}, 0, errDNSTimeout
}

func sendQuery(conn net.Conn, buf []byte, id uint16, name dnsmessage.Name, qtype dnsmessage.Type) error {
	builder := dnsmessage.NewBuilder(buf, dnsmessage.Header{ID: id, RecursionDesired: true})
	err := builder.StartQuestions()
	if err != nil {
		return err
	}
	err = builder.Question(dnsmessage.Question{Name: name, Type: qtype, Class: dnsmessage.ClassINET})
	if err != nil {
		return err
	}
	packed, err := builder.Finish()
	if err != nil {
		return err
	}
	_, err = conn.Write(packed)
	return err
}

func parseReply(msg []byte, ids [2]uint16) (int, dnsAnswer, bool) {
	var parser dnsmessage.Parser
	header, err := parser.Start(msg)
	if err != nil || !header.Response {
		return 0, dnsAnswer{}, false
	}
	index := 0
	switch header.ID {
	case ids[0]:
	case ids[1]:
		index = 1
	default:
		return 0, dnsAnswer{}, false
	}
	failed := dnsAnswer{done: true}
	if header.RCode != dnsmessage.RCodeSuccess || parser.SkipAllQuestions() != nil {
		return index, failed, true
	}
	ttl := uint32(math.MaxUint32)
	for {
		answer, err := parser.AnswerHeader()
		if err != nil {
			return index, failed, true
		}
		ttl = min(ttl, answer.TTL)
		switch answer.Type {
		case dnsmessage.TypeA:
			body, err := parser.AResource()
			if err != nil {
				return index, failed, true
			}
			return index, dnsAnswer{addr: netip.AddrFrom4(body.A), ttl: time.Duration(ttl) * time.Second, done: true}, true
		case dnsmessage.TypeAAAA:
			body, err := parser.AAAAResource()
			if err != nil {
				return index, failed, true
			}
			return index, dnsAnswer{addr: netip.AddrFrom16(body.AAAA), ttl: time.Duration(ttl) * time.Second, done: true}, true
		default:
			if parser.SkipAnswer() != nil {
				return index, failed, true
			}
		}
	}
}

func newQueryIDs() [2]uint16 {
	var raw [4]byte
	_, _ = rand.Read(raw[:])
	ids := [2]uint16{binary.BigEndian.Uint16(raw[:2]), binary.BigEndian.Uint16(raw[2:])}
	if ids[0] == ids[1] {
		ids[1] ^= 1
	}
	return ids
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func ctxErrOr(ctx context.Context, err error) error {
	ctxErr := ctx.Err()
	if ctxErr != nil {
		return ctxErr
	}
	return err
}
