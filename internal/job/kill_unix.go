//go:build !windows

package job

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// ErrProcessInfoUnsupported reports that the platform cannot answer a
// process question (start time, command line). Callers degrade to the checks
// they do have instead of failing the operation.
var ErrProcessInfoUnsupported = errors.New("process information is not available on this platform")

// procRoot is where the process table lives. It is a variable so a test can
// point it at an empty tree and prove the no-procfs degradation (macOS, a
// locked-down container) instead of only running on such a host.
var procRoot = "/proc"

// gracefulStop reports whether a soft signal is worth waiting out before the
// hard kill. A POSIX process can handle SIGTERM; on a platform where it cannot,
// the caller skips the grace instead of sleeping for nothing.
func gracefulStop() bool { return true }

// ProcessAlive reports whether a pid currently exists and can still do work.
// A zombie is reported as not alive: it exists in the pid table only because
// nobody reaped it, and treating it as "running" would make a cancel look
// failed forever. EPERM means the process exists but belongs to someone else —
// alive enough for our purposes.
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	if state, ok := processState(pid); ok && state == 'Z' {
		return false
	}
	return true
}

// processState reads the single-letter state of a pid (field 3 of
// /proc/<pid>/stat). The boolean is false when the file is unavailable (macOS
// has no procfs), in which case the caller keeps the plain kill(0) answer.
func processState(pid int) (byte, bool) {
	raw, err := os.ReadFile(procRoot + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 || end+2 >= len(raw) {
		return 0, false
	}
	return raw[end+2], true
}

// ProcessStartTime is the kernel's start time of a pid (field 22 of
// /proc/<pid>/stat, in clock ticks since boot). Together with the pid it makes
// pid reuse detectable.
func ProcessStartTime(pid int) (uint64, error) {
	raw, err := os.ReadFile(procRoot + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		// No procfs (macOS, a hardened container): the platform cannot answer,
		// which is a degradation to report, not a failure to propagate. A missing
		// pid (ESRCH) is a different matter and still surfaces as an error.
		if errors.Is(err, fs.ErrNotExist) {
			return 0, ErrProcessInfoUnsupported
		}
		return 0, err
	}
	// The comm field is parenthesized and may contain spaces and parens, so
	// fields are counted after the LAST ')'.
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 {
		return 0, fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(string(raw[end+1:]))
	// After comm: field 3 (state) is fields[0]; starttime is kernel field 22.
	idx := 22 - 3
	if len(fields) <= idx {
		return 0, fmt.Errorf("malformed /proc/%d/stat: %d fields", pid, len(fields))
	}
	v, err := strconv.ParseUint(fields[idx], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse starttime of pid %d: %w", pid, err)
	}
	return v, nil
}

// ProcessCmdline returns the argv of a pid, as the kernel recorded it.
func ProcessCmdline(pid int) ([]string, error) {
	raw, err := os.ReadFile(procRoot + "/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrProcessInfoUnsupported
		}
		return nil, err
	}
	parts := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	if len(parts) == 1 && parts[0] == "" {
		return nil, nil
	}
	return parts, nil
}

// setProcessGroup puts the command in its own process group, so the wrapper can
// signal the command and everything it spawned with one negative pid. Without
// it the command stays in the wrapper's group and a `kill(-childPid)` cannot
// reach the grandchildren at all.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// SignalGroup signals the process group led by pid. The wrapper is a
// session leader (Setsid), so its pgid equals its pid; a negative pid reaches
// the wrapper's group. The command runs in its OWN group (setProcessGroup), so
// it is not in the wrapper's group: the wrapper forwards the signal to it (see
// terminateGroup). `cancel --force` signals the wrapper, not the command group
// directly.
func SignalGroup(pid int, hard bool) error {
	sig := syscall.SIGTERM
	if hard {
		sig = syscall.SIGKILL
	}
	if err := syscall.Kill(-pid, sig); err != nil {
		// A group kill fails with ESRCH when the leader already exited; signal
		// the pid itself so a leftover child in a different group still goes.
		if errors.Is(err, syscall.ESRCH) {
			return syscall.Kill(pid, sig)
		}
		return err
	}
	return nil
}
