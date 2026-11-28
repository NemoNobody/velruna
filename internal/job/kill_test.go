//go:build !windows

package job

import (
	"os/exec"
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
