// Command wireproxy-daemon is the headless composition root: it wires the
// same application.Service used by the GUI to a daemon.Run loop instead of
// a GUI, with structured logging suitable for systemd/journald.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/NRngnl/wireproxy-gui/internal/application"
	"github.com/NRngnl/wireproxy-gui/internal/daemon"
	"github.com/NRngnl/wireproxy-gui/internal/lock"
	"github.com/NRngnl/wireproxy-gui/internal/profilejson"
	"github.com/NRngnl/wireproxy-gui/internal/runner"
	"github.com/NRngnl/wireproxy-gui/internal/tailscale"
	"github.com/NRngnl/wireproxy-gui/internal/wireproxy"
)

func main() {
	os.Exit(run())
}

func run() int {
	defaultStorePath, err := profilejson.DefaultStorePath()
	if err != nil {
		defaultStorePath = filepath.Join(".", "profiles.json")
	}

	storePath := flag.String("store", defaultStorePath, "path to the profile store JSON file")
	logFile := flag.String("log-file", "", "path to write logs to (default: stdout)")
	jsonLogs := flag.Bool("json-logs", false, "emit logs as JSON lines instead of text")
	flag.Parse()

	logWriter := os.Stdout
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "wireproxy-daemon: failed to open log file %q: %v\n", *logFile, err)
			return 1
		}
		defer func() { _ = f.Close() }()
		logWriter = f
	}

	return runDaemon(*storePath, daemon.NewLogger(logWriter, *jsonLogs))
}

func runDaemon(storePath string, logger *slog.Logger) int {
	err := os.MkdirAll(filepath.Dir(storePath), 0o700)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wireproxy-daemon: failed to create profile store directory for %q: %v\n", storePath, err)
		return 1
	}

	lockHandle, held, err := lock.TryLock(storePath + ".lock")
	if err != nil {
		fmt.Fprintf(os.Stderr, "wireproxy-daemon: failed to acquire lock for %q: %v\n", storePath, err)
		return 1
	}
	if !held {
		fmt.Fprintf(os.Stderr, "wireproxy-daemon: another daemon instance already holds the lock for %s — only one daemon may run per profile store\n", storePath)
		return 1
	}
	defer func() { _ = lockHandle.Release() }()

	runtime := runner.New(wireproxy.NewRunner(), tailscale.NewRunner())
	core := application.New(profilejson.NewRepository(storePath), profilejson.Codec{}, runtime)
	loadErr := core.Load()

	err = daemon.Run(context.Background(), core, loadErr, logger, daemon.Options{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "wireproxy-daemon: %v\n", err)
		return 1
	}
	return 0
}
