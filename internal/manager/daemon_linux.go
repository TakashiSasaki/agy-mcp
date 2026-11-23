//go:build linux

package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const daemonStateTimeout = 2 * time.Second

// daemonExecutableState compares the running antigravity-cli-daemon.service
// executable inode with its configured ExecStart path and checks for a staged
// agy release beside a managed current/ directory.
func daemonExecutableState(ctx context.Context) (state, advice string, staged bool) {
	return inspectDaemonExecutableState(ctx, querySystemdDaemon, os.Stat)
}

func querySystemdDaemon(ctx context.Context) (activeState string, pid int, execPath string, err error) {
	probeCtx, cancel := context.WithTimeout(ctx, daemonStateTimeout)
	defer cancel()
	out, err := remoteControlCommand(probeCtx, "show", "-p", "ActiveState,MainPID,ExecStart", remoteControlService).Output()
	if err != nil {
		return "", 0, "", err
	}
	activeState, pid, execPath = parseSystemdDaemonShow(string(out))
	return activeState, pid, execPath, nil
}

func parseSystemdDaemonShow(raw string) (activeState string, pid int, execPath string) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "ActiveState":
			activeState = strings.TrimSpace(val)
		case "MainPID":
			if parsed, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && parsed > 0 {
				pid = parsed
			}
		case "ExecStart":
			execPath = parseSystemdExecStartPath(val)
		}
	}
	return activeState, pid, execPath
}

func parseSystemdExecStartPath(val string) string {
	const prefix = "path="
	idx := strings.Index(val, prefix)
	if idx < 0 {
		return ""
	}
	rest := val[idx+len(prefix):]
	if end := strings.Index(rest, " ;"); end >= 0 {
		rest = rest[:end]
	} else if end := strings.Index(rest, "}"); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

func inspectDaemonExecutableState(
	ctx context.Context,
	query func(context.Context) (activeState string, pid int, execPath string, err error),
	stat func(string) (os.FileInfo, error),
) (state, advice string, staged bool) {
	activeState, pid, execPath, err := query(ctx)
	if err != nil || activeState == "" {
		return executableStateUnknown, "", false
	}
	if pid <= 0 {
		switch activeState {
		case "inactive", "failed", "deactivating":
			return "inactive", "", false
		default:
			return executableStateUnknown, "", false
		}
	}
	if execPath == "" {
		return executableStateUnknown, "", false
	}

	running, err := stat(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil || !running.Mode().IsRegular() {
		return executableStateUnknown, "", false
	}

	if filepath.Base(filepath.Dir(execPath)) == "current" {
		stagedPath := filepath.Join(filepath.Dir(filepath.Dir(execPath)), "staged", filepath.Base(execPath))
		if stagedInfo, err := stat(stagedPath); err == nil && stagedInfo.Mode().IsRegular() && !os.SameFile(running, stagedInfo) {
			staged = true
		}
	}

	installed, err := stat(execPath)
	if errors.Is(err, os.ErrNotExist) {
		return "missing", "The running antigravity-cli-daemon executable path is missing. Restore the installation before restarting the daemon.", staged
	}
	if err != nil || !installed.Mode().IsRegular() {
		return executableStateUnknown, "", staged
	}
	if !os.SameFile(running, installed) {
		return "replaced", "The running antigravity-cli-daemon executable differs from its installed path. Call agy_restart_sync_daemon when idle to load the replacement.", staged
	}
	return "current", "", staged
}
