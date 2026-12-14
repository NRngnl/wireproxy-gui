//go:build darwin

package svcinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	launchdLabel         = "com.github.nrngnl.wireproxy-daemon"
	launchdPlistFileName = launchdLabel + ".plist"
)

type darwinInstaller struct{}

func newPlatformInstaller() Installer {
	return darwinInstaller{}
}

func launchAgentsDir() (string, error) {
	return userHomeJoin("Library", "LaunchAgents")
}

func logDir() (string, error) {
	return userHomeJoin("Library", "Logs", "wireproxy-daemon")
}

func plistPath() (string, error) {
	return userHomeJoin("Library", "LaunchAgents", launchdPlistFileName)
}

func (darwinInstaller) Supported() bool { return true }

var pidPattern = regexp.MustCompile(`"PID"\s*=\s*(\d+);`)

func (darwinInstaller) Status(ctx context.Context) (Status, error) {
	path, err := plistPath()
	if err != nil {
		return Status{}, err
	}

	exists, err := fileExists(path)
	if err != nil {
		return Status{}, err
	}

	st := Status{}
	if !exists {
		st.Detail = "not installed"
		return st, nil
	}
	st.Installed = true
	st.UnitPath = path

	out, err := runCommand(ctx, "launchctl", "list", launchdLabel)
	if err != nil {
		st.Enabled = false
		st.Running = false
		st.Detail = "installed but not loaded into launchd"
		return st, nil //nolint:nilerr // non-zero launchctl list means the job is not loaded
	}

	st.Enabled = true
	if m := pidPattern.FindSubmatch(out); m != nil {
		pid, convErr := strconv.Atoi(string(m[1]))
		if convErr == nil && pid > 0 {
			st.Running = true
			st.Detail = fmt.Sprintf("loaded and running (pid %d)", pid)
		}
	}
	if !st.Running {
		st.Detail = "loaded but not running"
	}
	return st, nil
}

func (darwinInstaller) Install(ctx context.Context, opts Options) error {
	storePath, binaryPath, err := prepareInstall(opts)
	if err != nil {
		return err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	rendered, err := RenderLaunchdPlist(RenderInput{
		DaemonBinaryPath: binaryPath,
		StorePath:        storePath,
		HomeDir:          home,
	})
	if err != nil {
		return err
	}

	agentsDir, err := launchAgentsDir()
	if err != nil {
		return err
	}
	err = os.MkdirAll(agentsDir, 0o755)
	if err != nil {
		return err
	}

	logsDir, err := logDir()
	if err != nil {
		return err
	}
	err = os.MkdirAll(logsDir, 0o755)
	if err != nil {
		return err
	}

	path := filepath.Join(agentsDir, launchdPlistFileName)

	alreadyLoaded, err := fileExists(path)
	if err != nil {
		return err
	}

	err = os.WriteFile(path, rendered, 0o600)
	if err != nil {
		return err
	}

	if alreadyLoaded {
		out, unloadErr := runCommand(ctx, "launchctl", "unload", path)
		if unloadErr != nil && !isNotLoadedOutput(out) {
			return fmt.Errorf("launchctl unload %s: %w (output: %s)", path, unloadErr, strings.TrimSpace(string(out)))
		}
	}

	out, err := runCommand(ctx, "launchctl", "load", path)
	if err != nil {
		return fmt.Errorf("launchctl load %s: %w (output: %s)", path, err, strings.TrimSpace(string(out)))
	}

	return nil
}

func (darwinInstaller) Uninstall(ctx context.Context) error {
	path, err := plistPath()
	if err != nil {
		return err
	}

	exists, err := fileExists(path)
	if err != nil || !exists {
		return err
	}

	out, err := runCommand(ctx, "launchctl", "unload", path)
	if err != nil && !isNotLoadedOutput(out) {
		return fmt.Errorf("launchctl unload %s: %w (output: %s)", path, err, strings.TrimSpace(string(out)))
	}

	err = os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

var notLoadedPhrases = []string{
	"could not find specified service",
	"no such process",
	"not loaded",
}

func isNotLoadedOutput(out []byte) bool {
	if out == nil {
		return false
	}
	lower := strings.ToLower(string(out))
	return slices.ContainsFunc(notLoadedPhrases, func(phrase string) bool {
		return strings.Contains(lower, phrase)
	})
}
