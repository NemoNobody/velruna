//go:build !windows

package job

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/NemoNobody/velruna/internal/model"
)

// liveProcess starts a real process in its own group, the way the worker
// starts a command, and returns what a job record would carry about it.
func liveProcess(t *testing.T) (*exec.Cmd, *model.Job) {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	pid := cmd.Process.Pid
	start, err := ProcessStartTime(pid)
	if err != nil {
		t.Fatalf("ProcessStartTime: %v", err)
	}
	argv, err := ProcessCmdline(pid)
	if err != nil {
		t.Fatalf("ProcessCmdline: %v", err)
	}
	return cmd, &model.Job{Pid: pid, PidStartTime: start, CmdPrefix: argv}
}

func TestVerifyProcessChecksStartTime(t *testing.T) {
	_, job := liveProcess(t)
	if err := VerifyProcess(job); err != nil {
		t.Fatalf("VerifyProcess on the live process: %v", err)
	}

	reused := *job
	reused.PidStartTime = job.PidStartTime + 1
	if err := VerifyProcess(&reused); err == nil {
		t.Fatal("a reused pid (different start time) must be refused")
	}
}

func TestVerifyProcessChecksCommandLine(t *testing.T) {
	_, job := liveProcess(t)

	other := *job
	other.CmdPrefix = []string{"totally-different-binary"}
	if err := VerifyProcess(&other); err == nil {
		t.Fatal("a pid running another command must be refused")
	}

	// A masked prefix entry is a wildcard: the store hides secrets, and the
	// check must not fail because of that masking.
	masked := *job
	masked.CmdPrefix = []string{"sleep", "[velruna-redacted:credential-assignment]"}
	if err := VerifyProcess(&masked); err != nil {
		t.Fatalf("a redacted prefix entry must match: %v", err)
	}
}

func TestVerifyProcessRejectsDeadPid(t *testing.T) {
	job := &model.Job{Pid: 0}
	if err := VerifyProcess(job); err == nil {
		t.Fatal("a job without a pid must not pass verification")
	}
}

func TestTerminateKillsTheGroup(t *testing.T) {
	_, job := liveProcess(t)

	if err := Terminate(job, 500*time.Millisecond); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !ProcessAlive(job.Pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("pid %d is still alive after Terminate", job.Pid)
}

func TestTerminateRefusesUnverifiedProcess(t *testing.T) {
	_, job := liveProcess(t)
	other := *job
	other.PidStartTime = job.PidStartTime + 99
	if err := Terminate(&other, 100*time.Millisecond); err == nil {
		t.Fatal("Terminate must not signal a process that failed verification")
	}
	if !ProcessAlive(job.Pid) {
		t.Fatal("the refused Terminate killed the process anyway")
	}
}

// TestTerminateEscalatesToHardKill pins the escalation: a process that ignores
// SIGTERM is still stopped after the grace, and the soft signal is never the
// last word.
func TestTerminateEscalatesToHardKill(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "trap-installed")
	cmd := exec.Command("sh", "-c", `trap "" TERM; : > "$1"; while :; do :; done`, "sh", ready)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the SIGTERM-ignoring process: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	// Wait for the trap to be installed, or the very first SIGTERM could land
	// before the shell is ready to ignore it and the grace would never apply.
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the SIGTERM-ignoring process never signalled readiness")
		}
		time.Sleep(10 * time.Millisecond)
	}

	pid := cmd.Process.Pid
	start, err := ProcessStartTime(pid)
	if err != nil && !errors.Is(err, ErrProcessInfoUnsupported) {
		t.Fatalf("ProcessStartTime: %v", err)
	}
	argv, err := ProcessCmdline(pid)
	if err != nil && !errors.Is(err, ErrProcessInfoUnsupported) {
		t.Fatalf("ProcessCmdline: %v", err)
	}
	// A platform without a process table records no start time or argv; the
	// liveness signal is then the only guard, which VerifyProcess already
	// tolerates.
	job := &model.Job{Pid: pid, PidStartTime: start, CmdPrefix: argv}

	grace := 300 * time.Millisecond
	began := time.Now()
	if err := Terminate(job, grace); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if elapsed := time.Since(began); elapsed < grace {
		t.Errorf("Terminate returned after %s, before the %s grace: SIGTERM must get its chance first", elapsed, grace)
	}
	if ProcessAlive(pid) {
		t.Fatal("the process survived the hard kill")
	}
}

// TestProcessInfoDegradesWithoutProcfs pins the macOS/container path: with no
// process table the readers return ErrProcessInfoUnsupported, and VerifyProcess
// must refuse rather than degrade to a bare "pid is alive" check. Killing a pid
// we cannot prove still names the recorded process is worse than not killing.
func TestProcessInfoDegradesWithoutProcfs(t *testing.T) {
	old := procRoot
	procRoot = t.TempDir() // an empty tree: no /proc/<pid>/stat there
	t.Cleanup(func() { procRoot = old })

	if _, err := ProcessStartTime(os.Getpid()); !errors.Is(err, ErrProcessInfoUnsupported) {
		t.Fatalf("ProcessStartTime = %v, want ErrProcessInfoUnsupported", err)
	}
	if _, err := ProcessCmdline(os.Getpid()); !errors.Is(err, ErrProcessInfoUnsupported) {
		t.Fatalf("ProcessCmdline = %v, want ErrProcessInfoUnsupported", err)
	}
	// The pid is alive, but the platform cannot verify its identity: VerifyProcess
	// must refuse, and a record that carries a command-line prefix must also be
	// refused (the prefix cannot be checked).
	if err := VerifyProcess(&model.Job{Pid: os.Getpid()}); err == nil {
		t.Fatal("VerifyProcess passed with only a liveness check on the degraded platform")
	}
	if err := VerifyProcess(&model.Job{Pid: os.Getpid(), CmdPrefix: []string{"velruna", "job", "__run", "j1"}}); err == nil {
		t.Fatal("VerifyProcess passed a command-line check it could not perform")
	}
}
