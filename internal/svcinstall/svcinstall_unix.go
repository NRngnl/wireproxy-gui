//go:build linux || darwin

package svcinstall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/NRngnl/wireproxy-gui/internal/profilejson"
)

var runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

func userHomeJoin(elems ...string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(elems)+1)
	parts = append(parts, home)
	parts = append(parts, elems...)
	return filepath.Join(parts...), nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func prepareInstall(opts Options) (storePath, binaryPath string, err error) {
	storePath = opts.StorePath
	if storePath == "" {
		resolved, err := profilejson.DefaultStorePath()
		if err != nil {
			return "", "", err
		}
		storePath = resolved
	}

	err = checkLockBeforeInstall(storePath, opts.Force)
	if err != nil {
		return "", "", err
	}

	binaryPath, err = resolveDaemonBinaryPath(opts.DaemonBinaryPath)
	if err != nil {
		return "", "", err
	}
	return storePath, binaryPath, nil
}
