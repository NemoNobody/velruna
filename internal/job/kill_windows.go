//go:build windows

package job

import (
	"errors"
	"os/exec"
	"strconv"
	"syscall"
)

// ErrProcessInfoUnsupported reports that the platform cannot answer a
// process question (start time, command line). Callers degrade to the checks
// they do have instead of failing the operation.
var ErrProcessInfoUnsupported = errors.New("process information is not available on this platform")

// gracefulStop reports whether a soft signal is worth waiting out before the
// hard kill. taskkill without /F is not a reliable stop for a console process,
// so Windows goes straight to /F instead of waiting out a grace that changes
// nothing.
func gracefulStop() bool { return false }

// processQueryLimitedInformation is PROCESS_QUERY_LIMITED_INFORMATION from
// winnt.h. It is spelled out here because the syscall package does not export
// it, and querying with it needs no extra privileges for a process the caller
// already owns.
const processQueryLimitedInformation = 0x1000

// ProcessAlive reports whether a pid currently exists. OpenProcess is the
// cheapest query that distinguishes "no such process" from "no permission".
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	_ = syscall.CloseHandle(h)
	return true
}

// ProcessStartTime is not exposed without extra syscalls on Windows; the
// command-line check and the pulse are the guards there.
func ProcessStartTime(pid int) (uint64, error) {
	return 0, ErrProcessInfoUnsupported
}

// ProcessCmdline is not exposed without extra syscalls on Windows.
func ProcessCmdline(pid int) ([]string, error) {
	return nil, ErrProcessInfoUnsupported
}

// setProcessGroup is a no-op: Windows has no process groups to join, and the
// tree is stopped through `taskkill /T` (SignalGroup) instead of a group
// signal, so there is no SysProcAttr equivalent to set.
func setProcessGroup(cmd *exec.Cmd) { _ = cmd }

// SignalGroup terminates a process tree. Windows has no portable group signal,
// so taskkill /T does the tree walk: the wrapper created its children normally,
// and /F is the only reliable stop for a console process with no handler.
func SignalGroup(pid int, hard bool) error {
	if pid <= 0 {
		return ErrProcessInfoUnsupported
	}
	args := []string{"/PID", strconv.Itoa(pid), "/T"}
	if hard {
		args = append(args, "/F")
	}
	return exec.Command("taskkill", args...).Run()
}
