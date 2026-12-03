package testutil

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// XNU's bsd/sys/proc.h defines SZOMB as the state awaiting reaping.
const darwinZombieState = 5

func groupHasLiveMembers(pgid int) (bool, error) {
	err := syscall.Kill(-pgid, 0)
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return false, nil
	}
	return err == nil, err
}

// ObserveProcess pins the original PID's start time and checks whether that
// process can still execute. A successful signal-zero probe alone is not
// sufficient, as an exited process may await reaping.
func ObserveProcess(pid int) (func() (bool, error), error) {
	original, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return nil, err
	}
	started := original.Proc.P_starttime
	return func() (bool, error) {
		// The slice accessor distinguishes an empty kernel result from a
		// failed read and avoids reporting a reaped child as an I/O error.
		records, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		switch len(records) {
		case 0:
			return false, nil
		case 1:
			current := &records[0].Proc
			return current.P_starttime == started && current.P_stat != darwinZombieState, nil
		default:
			return false, fmt.Errorf("expected at most one process record for pid %d", pid)
		}
	}, nil
}
