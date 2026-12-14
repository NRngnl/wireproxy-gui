// Package tui implements a terminal user interface frontend for the
// Wireproxy GUI application core. It mirrors the composition role of
// internal/ui but renders with Bubble Tea instead of lobe-mygo.
package tui

import (
	"context"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/NRngnl/wireproxy-gui/internal/application"
	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
)

const shutdownWaitTimeout = 5 * time.Second

// Application is the inbound port the TUI depends on. It mirrors
// ui.Application's method set so internal/application.Service satisfies both
// presentation adapters without modification.
type Application interface {
	Changes() <-chan application.Change
	Profiles() []profile.Profile
	Profile(string) (profile.Profile, bool)
	Status(string) application.Status
	Logs(string) []application.LogEntry
	RuntimeLocked(string) bool
	Add(string) (profile.Profile, error)
	Save(profile.Profile) (application.SaveResult, error)
	Delete(string) error
	Import(string, []byte) ([]profile.Profile, error)
	Export([]string) ([]byte, error)
	Connect(string) error
	Login(string) error
	ConnectAll() error
	AutoConnect() error
	Disconnect(string) bool
	DisconnectFromTray(string) bool
	DisconnectAll()
	ExitNodes(context.Context, string) ([]connection.ExitNode, error)
	Logout(context.Context, string) error
	AddLocalForward(context.Context, string, profile.LocalForward) error
	UpdateLocalForward(context.Context, string, profile.LocalForwardKey, profile.LocalForward) error
	RemoveLocalForward(context.Context, string, profile.LocalForwardKey) error
	RetryLocalForward(context.Context, string, profile.LocalForwardKey) error
	LocalForwardStates(string) []application.LocalForwardState
	Shutdown(context.Context) error
}

type changeMsg struct {
	change application.Change
}

// Run constructs and runs the Bubble Tea program for the terminal UI. It
// blocks until the program exits and returns any error the program loop
// surfaces. noColor forces plain ASCII output.
func Run(core Application, loadErr error, noColor bool) error {
	if noColor {
		return run(core, loadErr, true, tea.WithColorProfile(colorprofile.Ascii))
	}
	return run(core, loadErr, true)
}

func run(core Application, loadErr error, altScreen bool, opts ...tea.ProgramOption) error {
	model := newModel(core, loadErr)
	model.altScreen = altScreen
	program := tea.NewProgram(model, opts...)
	model.program = program

	changes := core.Changes()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for change := range changes {
			program.Send(changeMsg{change: change})
		}
	}()

	_, runErr := program.Run()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownWaitTimeout)
	shutdownErr := core.Shutdown(shutdownCtx)
	cancel()

	if runErr != nil {
		return runErr
	}
	if shutdownErr != nil {
		return fmt.Errorf("shutdown: %w", shutdownErr)
	}
	return nil
}
