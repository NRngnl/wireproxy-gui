package daemon

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/application"
	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
)

// defaultShutdownTimeout is used when Options.ShutdownTimeout is zero.
const defaultShutdownTimeout = 10 * time.Second

// Application is the narrow port the daemon needs from the application
// service. It intentionally excludes mutating use-case methods (connect,
// save, import, etc.) that the headless daemon does not drive directly.
type Application interface {
	AutoConnect() error
	Changes() <-chan application.Change
	Shutdown(context.Context) error
	Profiles() []profile.Profile
	Status(profileID string) application.Status
	Logs(profileID string) []application.LogEntry
	LocalForwardStates(profileID string) []application.LocalForwardState
	Load() error
}

// Options configures Run.
type Options struct {
	// ShutdownTimeout bounds core.Shutdown when the run loop is asked to
	// stop. If zero, defaultShutdownTimeout (10s) is used.
	ShutdownTimeout time.Duration
}

// Run executes the headless daemon loop until ctx is canceled or a signal
// requests shutdown, then returns the result of core.Shutdown.
//
// loadErr is the error (possibly nil) returned by the composition root's
// core.Load() call; it is logged as a non-fatal warning so the daemon can
// still run with whatever profiles were successfully loaded, matching the
// GUI's behavior.
func Run(ctx context.Context, core Application, loadErr error, logger *slog.Logger, opts Options) error {
	if loadErr != nil {
		logger.Warn("failed to load profile store", "error", loadErr)
	}

	err := core.AutoConnect()
	if err != nil {
		logger.Warn("auto-connect failed", "error", err)
	}

	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = defaultShutdownTimeout
	}

	// signal.NotifyContext fires once and then stops relaying further
	// signals, so it is used only for the terminating signals. SIGHUP is
	// handled by a separate persistent channel below since it must keep
	// triggering reload notifications for the lifetime of the process.
	signalCtx, stopSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()

	hangup := make(chan os.Signal, 1)
	signal.Notify(hangup, syscall.SIGHUP)
	defer signal.Stop(hangup)

	changes := core.Changes()

	for {
		select {
		case change, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			logger.LogAttrs(ctx, slog.LevelInfo, "application change",
				slog.String("profile_id", change.ProfileID),
				slog.String("operation", string(change.Operation)),
				slog.String("runtime_event", string(change.RuntimeEvent)),
				slog.String("error", errString(change.Err)),
			)
			if change.RuntimeEvent == connection.EventLocalForwardChanged {
				logLocalForwards(ctx, logger, core, change.ProfileID)
			}
		case <-hangup:
			logger.Info("reload requested (SIGHUP)")
			err := core.Load()
			if err != nil {
				logger.Warn("reload: failed to load profile store", "error", err)
			} else {
				logger.Info("reload: profile store reloaded")
			}
			err = core.AutoConnect()
			if err != nil {
				logger.Warn("reload: auto-connect failed", "error", err)
			} else {
				logger.Info("reload: auto-connect complete")
			}
		case <-signalCtx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			err := core.Shutdown(shutdownCtx)
			cancel()
			if err != nil {
				logger.Error("shutdown failed", "error", err)
			} else {
				logger.Info("shutdown complete")
			}
			return err
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func logLocalForwards(ctx context.Context, logger *slog.Logger, core Application, profileID string) {
	for _, state := range core.LocalForwardStates(profileID) {
		logger.LogAttrs(ctx, slog.LevelInfo, "local forward",
			slog.String("profile_id", profileID),
			slog.String("protocol", string(state.Key.Protocol)),
			slog.String("listen", state.Key.ListenAddr),
			slog.String("status", string(state.Status)),
			slog.String("error", state.Err),
		)
	}
}
