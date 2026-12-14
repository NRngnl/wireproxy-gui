package tui

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

type shutdownTrackingApplication struct {
	*fakeApplication

	shutdownCalled int
	shutdownErr    error
}

func (f *shutdownTrackingApplication) Shutdown(_ context.Context) error {
	f.shutdownCalled++
	return f.shutdownErr
}

func newShutdownTrackingApplication() *shutdownTrackingApplication {
	return &shutdownTrackingApplication{fakeApplication: newFakeApplication(newTestProfile("alpha", 1080))}
}

func TestRunCallsShutdownOnQuit(t *testing.T) {
	app := newShutdownTrackingApplication()

	input := strings.NewReader("q")

	done := make(chan error, 1)
	go func() {
		done <- run(app, nil, false, tea.WithInput(input), tea.WithOutput(io.Discard), tea.WithoutSignals())
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() returned unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("run() did not return within timeout")
	}

	if app.shutdownCalled != 1 {
		t.Fatalf("expected Shutdown to be called once, got %d calls", app.shutdownCalled)
	}
}

func TestRunReturnsShutdownErrorWhenRunSucceeds(t *testing.T) {
	app := newShutdownTrackingApplication()
	app.shutdownErr = errShutdownBoom

	input := strings.NewReader("q")

	done := make(chan error, 1)
	go func() {
		done <- run(app, nil, false, tea.WithInput(input), tea.WithOutput(io.Discard), tea.WithoutSignals())
	}()

	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("run() did not return within timeout")
	}

	if app.shutdownCalled != 1 {
		t.Fatalf("expected Shutdown to be called once, got %d calls", app.shutdownCalled)
	}
	if err == nil {
		t.Fatalf("expected run() to surface the Shutdown error")
	}
	if !strings.Contains(err.Error(), "shutdown boom") {
		t.Fatalf("expected error to mention shutdown failure, got: %v", err)
	}
}

var errShutdownBoom = errors.New("shutdown boom")
