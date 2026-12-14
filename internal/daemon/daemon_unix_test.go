//go:build unix

package daemon_test

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/daemon"
)

func (f *fakeApp) loadCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loadN
}

func TestRun_HangupTriggersReload(t *testing.T) {
	app := newFakeApp()
	var buf syncBuffer
	stop := startDaemon(t, app, nil, daemon.NewLogger(&buf, false))

	time.Sleep(50 * time.Millisecond)

	err := syscall.Kill(os.Getpid(), syscall.SIGHUP)
	if err != nil {
		t.Fatalf("failed to send SIGHUP to test process: %v", err)
	}

	waitUntil(func() bool { return app.loadCalls() >= 1 && app.autoConnectCalls() >= 2 })
	stop()

	if got := app.loadCalls(); got != 1 {
		t.Fatalf("Load calls = %d, want 1 after SIGHUP", got)
	}
	if got := app.autoConnectCalls(); got != 2 {
		t.Fatalf("AutoConnect calls = %d, want 2 (1 startup + 1 reload)", got)
	}
	if !strings.Contains(buf.String(), "reload requested (SIGHUP)") {
		t.Fatalf("expected SIGHUP reload log line, got: %s", buf.String())
	}
}
