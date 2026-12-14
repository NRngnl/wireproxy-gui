//go:build linux

package svcinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const unitFileName = "wireproxy-daemon.service"

type linuxInstaller struct{}

func newPlatformInstaller() Installer {
	return linuxInstaller{}
}

func unitDir() (string, error) {
	return userHomeJoin(".config", "systemd", "user")
}

func unitPath() (string, error) {
	return userHomeJoin(".config", "systemd", "user", unitFileName)
}

func (linuxInstaller) Supported() bool { return true }

func (linuxInstaller) Status(ctx context.Context) (Status, error) {
	path, err := unitPath()
	if err != nil {
		return Status{Detail: err.Error()}, err
	}

	exists, err := fileExists(path)
	if err != nil {
		return Status{Detail: err.Error()}, err
	}

	status := Status{}
	if !exists {
		status.Detail = "not installed"
		return status, nil
	}
	status.Installed = true
	status.UnitPath = path

	enabled, enabledErr := systemctlQueryState(ctx, "is-enabled")
	if enabledErr != nil {
		return Status{Detail: enabledErr.Error()}, enabledErr
	}
	status.Enabled = enabled

	running, runningErr := systemctlQueryState(ctx, "is-active")
	if runningErr != nil {
		return Status{Detail: runningErr.Error()}, runningErr
	}
	status.Running = running

	switch {
	case status.Enabled && status.Running:
		status.Detail = "installed, enabled, and running"
	case status.Enabled && !status.Running:
		status.Detail = "installed and enabled, but not running"
	case !status.Enabled && status.Running:
		status.Detail = "installed and running, but not enabled at login"
	default:
		status.Detail = "installed, but not enabled or running"
	}
	return status, nil
}

func systemctlQueryState(ctx context.Context, subcommand string) (bool, error) {
	out, err := runCommand(ctx, "systemctl", "--user", subcommand, unitFileName)
	trimmed := strings.TrimSpace(string(out))
	if err == nil {
		return trimmed == "enabled" || trimmed == "active", nil
	}

	if _, ok := errors.AsType[*exec.ExitError](err); ok {
		return false, nil
	}

	return false, fmt.Errorf("systemctl --user %s %s: %w", subcommand, unitFileName, err)
}

func (linuxInstaller) Install(ctx context.Context, opts Options) error {
	storePath, daemonBinaryPath, err := prepareInstall(opts)
	if err != nil {
		return err
	}

	rendered, err := RenderSystemdUnit(RenderInput{
		DaemonBinaryPath: daemonBinaryPath,
		StorePath:        storePath,
	})
	if err != nil {
		return err
	}

	dir, err := unitDir()
	if err != nil {
		return err
	}
	err = os.MkdirAll(dir, 0o755)
	if err != nil {
		return fmt.Errorf("svcinstall: creating unit directory %q: %w", dir, err)
	}

	path := filepath.Join(dir, unitFileName)
	err = os.WriteFile(path, rendered, 0o600)
	if err != nil {
		return fmt.Errorf("svcinstall: writing unit file %q: %w", path, err)
	}

	_, err = runCommand(ctx, "systemctl", "--user", "daemon-reload")
	if err != nil {
		return fmt.Errorf("svcinstall: systemctl --user daemon-reload: %w", err)
	}
	_, err = runCommand(ctx, "systemctl", "--user", "enable", "--now", unitFileName)
	if err != nil {
		return fmt.Errorf("svcinstall: systemctl --user enable --now %s: %w", unitFileName, err)
	}

	return nil
}

func (linuxInstaller) Uninstall(ctx context.Context) error {
	path, err := unitPath()
	if err != nil {
		return err
	}

	exists, err := fileExists(path)
	if err != nil || !exists {
		return err
	}

	err = systemctlTolerant(ctx, "stop")
	if err != nil {
		return err
	}
	err = systemctlTolerant(ctx, "disable")
	if err != nil {
		return err
	}

	err = os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("svcinstall: removing unit file %q: %w", path, err)
	}

	_, err = runCommand(ctx, "systemctl", "--user", "daemon-reload")
	if err != nil {
		return fmt.Errorf("svcinstall: systemctl --user daemon-reload: %w", err)
	}

	return nil
}

func systemctlTolerant(ctx context.Context, subcommand string) error {
	_, err := runCommand(ctx, "systemctl", "--user", subcommand, unitFileName)
	if err != nil {
		return fmt.Errorf("svcinstall: systemctl --user %s %s: %w", subcommand, unitFileName, err)
	}
	return nil
}
