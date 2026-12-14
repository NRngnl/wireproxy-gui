package svcinstall

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func daemonBinaryName() string {
	if runtime.GOOS == "windows" {
		return "wireproxy-daemon.exe"
	}
	return "wireproxy-daemon"
}

var (
	osExecutable         = os.Executable
	filepathEvalSymlinks = filepath.EvalSymlinks
	osStat               = os.Stat
	execLookPath         = exec.LookPath
)

func evalSymlinksOrKeep(p string) string {
	resolved, err := filepathEvalSymlinks(p)
	if err == nil {
		return resolved
	}
	return p
}

func resolveDaemonBinaryPath(override string) (string, error) {
	if override != "" {
		return evalSymlinksOrKeep(override), nil
	}

	name := daemonBinaryName()
	var siblingAttempted string

	self, err := osExecutable()
	if err == nil {
		self = evalSymlinksOrKeep(self)
		sibling := filepath.Join(filepath.Dir(self), name)
		siblingAttempted = sibling
		info, err := osStat(sibling)
		if err == nil && info.Mode().IsRegular() {
			return evalSymlinksOrKeep(sibling), nil
		}
	}

	found, err := execLookPath(name)
	if err == nil {
		return evalSymlinksOrKeep(found), nil
	}

	if siblingAttempted != "" {
		return "", fmt.Errorf("%w (tried sibling path %q and searched $PATH)", ErrDaemonBinaryNotFound, siblingAttempted)
	}
	return "", fmt.Errorf("%w (could not determine the running executable's own path, so no sibling path was tried; searched $PATH)", ErrDaemonBinaryNotFound)
}
