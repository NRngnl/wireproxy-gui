package socksconn

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestRelayTCPModes(t *testing.T) {
	modes := []struct {
		name   string
		pairer func(t *testing.T) (net.Conn, net.Conn, net.Conn, net.Conn)
		half   bool
	}{
		{
			name: "os",
			pairer: func(t *testing.T) (net.Conn, net.Conn, net.Conn, net.Conn) {
				t.Helper()
				p := newOSPairer(t)
				cApp, cRel := p.pair(t)
				tRel, tApp := p.pair(t)
				return cApp, cRel, tRel, tApp
			},
			half: true,
		},
		{
			name: "gvisor",
			pairer: func(t *testing.T) (net.Conn, net.Conn, net.Conn, net.Conn) {
				t.Helper()
				s, addr := newGvisorStack(t)
				p := newGvisorPairer(t, s, addr, 9090)
				cApp, cRel := p.pair(t)
				tRel, tApp := p.pair(t)
				return cApp, cRel, tRel, tApp
			},
			half: true,
		},
		{
			name: "pipe",
			pairer: func(t *testing.T) (net.Conn, net.Conn, net.Conn, net.Conn) {
				t.Helper()
				cApp, cRel := net.Pipe()
				tRel, tApp := net.Pipe()
				return cApp, cRel, tRel, tApp
			},
			half: false,
		},
	}

	for _, m := range modes {
		t.Run(m.name+"/bidirectional", func(t *testing.T) {
			cApp, cRel, tRel, tApp := m.pairer(t)
			defer cApp.Close()
			defer tApp.Close()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				RelayTCP(ctx, cRel, tRel, Timeouts{TCPIdle: time.Second, Drain: time.Second})
				close(done)
			}()

			payload := bytes.Repeat([]byte("abcdefgh"), 16*1024)
			errCh := make(chan error, 2)
			go func() {
				_, err := cApp.Write(payload)
				errCh <- err
			}()
			got := make([]byte, len(payload))
			_, err := io.ReadFull(tApp, got)
			if err != nil {
				t.Fatal(err)
			}
			wErr := <-errCh
			if wErr != nil {
				t.Fatal(wErr)
			}
			if !bytes.Equal(got, payload) {
				t.Fatal("client->target payload mismatch")
			}

			go func() {
				_, err := tApp.Write(payload)
				errCh <- err
			}()
			gotBack := make([]byte, len(payload))
			_, err = io.ReadFull(cApp, gotBack)
			if err != nil {
				t.Fatal(err)
			}
			wErr = <-errCh
			if wErr != nil {
				t.Fatal(wErr)
			}
			if !bytes.Equal(gotBack, payload) {
				t.Fatal("target->client payload mismatch")
			}

			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("RelayTCP did not exit after cancel")
			}
		})

		if !m.half {
			continue
		}

		t.Run(m.name+"/half-close-drain", func(t *testing.T) {
			cApp, cRel, tRel, tApp := m.pairer(t)
			defer cApp.Close()
			defer tApp.Close()

			done := make(chan struct{})
			go func() {
				RelayTCP(t.Context(), cRel, tRel, Timeouts{TCPIdle: time.Second, Drain: time.Second})
				close(done)
			}()

			_, err := cApp.Write([]byte("req"))
			if err != nil {
				t.Fatal(err)
			}
			err = cApp.(interface{ CloseWrite() error }).CloseWrite()
			if err != nil {
				t.Fatal(err)
			}

			req, err := io.ReadAll(tApp)
			if err != nil {
				t.Fatal(err)
			}
			if string(req) != "req" {
				t.Fatalf("target read = %q, want req", req)
			}

			_, err = tApp.Write([]byte("resp"))
			if err != nil {
				t.Fatal(err)
			}
			err = tApp.(interface{ CloseWrite() error }).CloseWrite()
			if err != nil {
				t.Fatal(err)
			}

			resp, err := io.ReadAll(cApp)
			if err != nil {
				t.Fatal(err)
			}
			if string(resp) != "resp" {
				t.Fatalf("client read = %q, want resp", resp)
			}

			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("RelayTCP did not exit after both half-closes")
			}
		})

		t.Run(m.name+"/drain-timeout-not-extended", func(t *testing.T) {
			cApp, cRel, tRel, tApp := m.pairer(t)
			defer cApp.Close()
			defer tApp.Close()

			done := make(chan struct{})
			go func() {
				RelayTCP(t.Context(), cRel, tRel, Timeouts{TCPIdle: 2 * time.Second, Drain: 80 * time.Millisecond})
				close(done)
			}()

			err := cApp.(interface{ CloseWrite() error }).CloseWrite()
			if err != nil {
				t.Fatal(err)
			}

			stop := make(chan struct{})
			defer close(stop)
			go func() {
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-stop:
						return
					case <-ticker.C:
						_, wErr := tApp.Write([]byte("x"))
						if wErr != nil {
							return
						}
					}
				}
			}()
			go func() {
				_, _ = io.Copy(io.Discard, cApp)
			}()

			select {
			case <-done:
			case <-time.After(800 * time.Millisecond):
				t.Fatal("RelayTCP drain was extended past Drain timeout")
			}
		})

		t.Run(m.name+"/idle-timeout", func(t *testing.T) {
			cApp, cRel, tRel, tApp := m.pairer(t)
			defer cApp.Close()
			defer tApp.Close()

			done := make(chan struct{})
			go func() {
				RelayTCP(t.Context(), cRel, tRel, Timeouts{TCPIdle: 60 * time.Millisecond, Drain: 60 * time.Millisecond})
				close(done)
			}()

			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("silent RelayTCP did not time out")
			}
		})

		t.Run(m.name+"/one-way-keeps-alive", func(t *testing.T) {
			cApp, cRel, tRel, tApp := m.pairer(t)
			defer cApp.Close()
			defer tApp.Close()

			done := make(chan struct{})
			go func() {
				RelayTCP(t.Context(), cRel, tRel, Timeouts{TCPIdle: 120 * time.Millisecond, Drain: 60 * time.Millisecond})
				close(done)
			}()

			go func() {
				_, _ = io.Copy(io.Discard, tApp)
			}()

			for range 8 {
				time.Sleep(30 * time.Millisecond)
				_, err := cApp.Write([]byte("keepalive"))
				if err != nil {
					t.Fatalf("write failed during active one-way relay: %v", err)
				}
				select {
				case <-done:
					t.Fatal("RelayTCP closed prematurely during one-way writes")
				default:
				}
			}

			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("RelayTCP did not time out after writes stopped")
			}
		})
	}
}

func TestRelayTCPNoCloseWriteClosesPeer(t *testing.T) {
	cApp, cRel := net.Pipe()
	tRel, tApp := net.Pipe()
	defer cApp.Close()
	defer tApp.Close()

	done := make(chan struct{})
	go func() {
		RelayTCP(t.Context(), cRel, tRel, Timeouts{TCPIdle: time.Second, Drain: time.Second})
		close(done)
	}()

	_ = cApp.Close()
	_, err := tApp.Read(make([]byte, 1))
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("tApp read = %v, want EOF or ErrClosedPipe", err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RelayTCP did not exit")
	}
}
