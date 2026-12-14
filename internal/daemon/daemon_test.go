package daemon_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/application"
	"github.com/NRngnl/wireproxy-gui/internal/daemon"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeApp struct {
	mu             sync.Mutex
	autoConnectN   int
	autoConnectErr error
	shutdownN      int
	shutdownErr    error
	loadN          int
	loadErr        error
	changes        chan application.Change
}

func newFakeApp() *fakeApp {
	return &fakeApp{changes: make(chan application.Change, 4)}
}

func (f *fakeApp) AutoConnect() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.autoConnectN++
	return f.autoConnectErr
}

func (*fakeApp) LocalForwardStates(string) []application.LocalForwardState { return nil }

func (f *fakeApp) Changes() <-chan application.Change {
	return f.changes
}

func (f *fakeApp) Shutdown(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shutdownN++
	return f.shutdownErr
}

func (f *fakeApp) Profiles() []profile.Profile { return nil }

func (f *fakeApp) Status(_ string) application.Status { return application.StatusStopped }

func (f *fakeApp) Logs(_ string) []application.LogEntry { return nil }

func (f *fakeApp) Load() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadN++
	return f.loadErr
}

func (f *fakeApp) autoConnectCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.autoConnectN
}

func (f *fakeApp) shutdownCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.shutdownN
}

func startDaemon(t *testing.T, app daemon.Application, loadErr error, logger *slog.Logger) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- daemon.Run(ctx, app, loadErr, logger, daemon.Options{ShutdownTimeout: 200 * time.Millisecond})
	}()
	return func() {
		t.Helper()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return in time")
		}
	}
}

func waitUntil(cond func() bool) {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRun_CallsAutoConnectOnce(t *testing.T) {
	app := newFakeApp()
	var buf syncBuffer
	stop := startDaemon(t, app, nil, daemon.NewLogger(&buf, false))

	time.Sleep(50 * time.Millisecond)
	stop()

	if got := app.autoConnectCalls(); got != 1 {
		t.Fatalf("AutoConnect calls = %d, want 1", got)
	}
}

func TestRun_CancelTriggersExactlyOneShutdown(t *testing.T) {
	app := newFakeApp()
	var buf syncBuffer
	stop := startDaemon(t, app, nil, daemon.NewLogger(&buf, false))

	time.Sleep(20 * time.Millisecond)
	stop()

	if got := app.shutdownCalls(); got != 1 {
		t.Fatalf("Shutdown calls = %d, want 1", got)
	}
}

func TestRun_ChangeProducesLogLine(t *testing.T) {
	app := newFakeApp()
	var buf syncBuffer
	stop := startDaemon(t, app, nil, daemon.NewLogger(&buf, false))

	app.changes <- application.Change{
		ProfileID: "profile-xyz",
		Operation: application.OperationConnect,
	}

	waitUntil(func() bool { return strings.Contains(buf.String(), "profile-xyz") })
	stop()

	out := buf.String()
	if !strings.Contains(out, "profile-xyz") {
		t.Fatalf("log output does not contain profile ID, got: %s", out)
	}
	if !strings.Contains(out, "connect") {
		t.Fatalf("log output does not contain operation, got: %s", out)
	}
}

func TestRun_LoadErrDoesNotFailRun(t *testing.T) {
	app := newFakeApp()
	var buf syncBuffer
	stop := startDaemon(t, app, errLoadStore, daemon.NewLogger(&buf, false))

	time.Sleep(20 * time.Millisecond)
	stop()

	if got := app.autoConnectCalls(); got != 1 {
		t.Fatalf("AutoConnect calls = %d, want 1 (loadErr should not block continuing)", got)
	}
	if !strings.Contains(buf.String(), "boom") {
		t.Fatalf("expected loadErr to be logged, got: %s", buf.String())
	}
}

var errLoadStore = errors.New("boom: failed to load store")
