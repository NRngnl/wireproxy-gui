package tailscale

import (
	"net"
	"sync"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
)

// NOTE: Shorter than magicsock's 45s sessionActiveTimeout so an idle tailnet TCP connection keeps its direct UDP path warm instead of falling back to DERP.
const tailnetKeepAlive = 30 * time.Second

var sharedSocksBuffers = &socksBufferPool{
	pool: sync.Pool{New: func() any {
		return new([socksconn.BufferSize]byte)
	}},
}

type socksBufferPool struct {
	pool sync.Pool
}

func (p *socksBufferPool) Get() []byte {
	return p.pool.Get().(*[socksconn.BufferSize]byte)[:0]
}

func (p *socksBufferPool) Put(b []byte) {
	if cap(b) != socksconn.BufferSize {
		return
	}
	p.pool.Put((*[socksconn.BufferSize]byte)(b[:socksconn.BufferSize]))
}

func tuneTailnetTCP(conn net.Conn) {
	socksconn.TuneTCPConn(conn)
}
