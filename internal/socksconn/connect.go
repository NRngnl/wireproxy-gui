package socksconn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"

	socks5 "github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/statute"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
)

var (
	errConnectMissingRequest = errors.New("missing SOCKS5 request")
	errConnectNilTarget      = errors.New("SOCKS5 dial returned nil connection")
)

// ConnectHandler handles SOCKS5 TCP CONNECT requests using RelayTCP so idle
// connections do not pin copy buffers or spawn an extra relay goroutine.
func ConnectHandler(
	parentCtx context.Context,
	dial func(context.Context, string, *socks5.Request) (net.Conn, error),
	timeouts Timeouts,
) func(context.Context, io.Writer, *socks5.Request) error {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	timeouts = timeouts.WithDefaults()
	if dial == nil {
		dial = func(reqCtx context.Context, addr string, _ *socks5.Request) (net.Conn, error) {
			dialCtx, cancel := DialContext(parentCtx, reqCtx, timeouts.Dial)
			defer cancel()
			var dialer net.Dialer
			return dialer.DialContext(dialCtx, "tcp", addr)
		}
	}

	return func(reqCtx context.Context, writer io.Writer, request *socks5.Request) error {
		err := parentCtx.Err()
		if err != nil {
			return err
		}
		if request == nil {
			_ = socks5.SendReply(writer, statute.RepServerFailure, nil)
			return errConnectMissingRequest
		}

		destAddr := request.DestAddr
		if destAddr == nil {
			destAddr = request.RawDestAddr
		}
		addr := ""
		if destAddr != nil {
			addr = destAddr.String()
		}

		target, err := dial(reqCtx, addr, request)
		if err != nil {
			replyErr := socks5.SendReply(writer, connectReplyCode(err), nil)
			if replyErr != nil {
				return fmt.Errorf("failed to send reply: %w", replyErr)
			}
			return fmt.Errorf("connect to %v failed: %w", request.RawDestAddr, err)
		}
		if target == nil {
			_ = socks5.SendReply(writer, statute.RepServerFailure, nil)
			return errConnectNilTarget
		}

		err = parentCtx.Err()
		if err != nil {
			_ = target.Close()
			return err
		}

		err = socks5.SendReply(writer, statute.RepSuccess, safeBindAddr(target.LocalAddr()))
		if err != nil {
			_ = target.Close()
			return fmt.Errorf("failed to send reply: %w", err)
		}

		client, isConn := writer.(net.Conn)
		if !isConn {
			relayStreamFallback(parentCtx, writer, request.Reader, target, timeouts)
			return nil
		}

		initial, client, err := drainClientReader(client, request)
		if err != nil {
			_ = target.Close()
			return err
		}
		relayTCP(parentCtx, client, target, timeouts, initial)
		return nil
	}
}

func connectReplyCode(err error) uint8 {
	msg := err.Error()
	if strings.Contains(msg, "refused") {
		return statute.RepConnectionRefused
	}
	if strings.Contains(msg, "network is unreachable") {
		return statute.RepNetworkUnreachable
	}
	return statute.RepHostUnreachable
}

func safeBindAddr(addr net.Addr) net.Addr {
	switch a := addr.(type) {
	case *net.TCPAddr:
		if a != nil && (a.IP.To4() != nil || a.IP.To16() != nil) {
			return a
		}
	case *net.UDPAddr:
		if a != nil && (a.IP.To4() != nil || a.IP.To16() != nil) {
			return a
		}
	}
	return &net.TCPAddr{IP: net.IPv4zero, Port: 0}
}

func drainClientReader(client net.Conn, request *socks5.Request) ([]byte, net.Conn, error) {
	reader := request.Reader
	if reader == nil || sameReaderConn(client, reader) {
		request.Reader = nil
		return nil, client, nil
	}
	if br, ok := reader.(*bufio.Reader); ok {
		n := br.Buffered()
		var initial []byte
		if n > 0 {
			peeked, err := br.Peek(n)
			if err != nil {
				return nil, client, err
			}
			initial = append([]byte(nil), peeked...)
			_, _ = br.Discard(n)
		}
		request.Reader = nil
		return initial, client, nil
	}
	if br, ok := reader.(interface{ Buffered() int }); ok {
		n := br.Buffered()
		var initial []byte
		if n > 0 {
			initial = make([]byte, n)
			_, err := io.ReadFull(reader, initial)
			if err != nil {
				return nil, client, err
			}
		}
		request.Reader = nil
		return initial, client, nil
	}
	return nil, &readerConn{Conn: client, r: reader}, nil
}

func sameReaderConn(client net.Conn, reader io.Reader) bool {
	if c, ok := client.(*Conn); ok {
		r, rOK := reader.(*Conn)
		return rOK && c == r
	}
	if c, ok := client.(*net.TCPConn); ok {
		r, rOK := reader.(*net.TCPConn)
		return rOK && c == r
	}
	if c, ok := client.(*gonet.TCPConn); ok {
		r, rOK := reader.(*gonet.TCPConn)
		return rOK && c == r
	}
	return false
}

type readerConn struct {
	net.Conn
	r io.Reader
}

func (c *readerConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func relayStreamFallback(ctx context.Context, writer io.Writer, reader io.Reader, target net.Conn, timeouts Timeouts) {
	wrappedTarget := ensureTCPConn(target, timeouts.TCPIdle, timeouts.Drain)
	defer wrappedTarget.Close()

	if ctx != nil && ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() {
			_ = wrappedTarget.Close()
		})
		defer stop()
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		copyPooled(writer, wrappedTarget)
		if cw, ok := writer.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	})
	if reader != nil {
		copyPooled(wrappedTarget, reader)
	}
	closeWriteOrClose(wrappedTarget)
	wg.Wait()
}
