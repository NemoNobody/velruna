package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"syscall"

	"github.com/NemoNobody/velruna/internal/job"

	"github.com/spf13/cobra"
)

// jobSpawnFunc starts one detached worker and returns a channel that receives
// its exit status. It is a variable so tests can prove that a failed preflight
// never reaches the spawn step.
type jobSpawnFunc func(spec *job.Spec) (<-chan error, error)

// spawnJobProcess is the production spawner. Tests swap it out.
var spawnJobProcess jobSpawnFunc = spawnDetachedWorker

// spawnDetachedWorker starts `velruna job __run <id>` in its own session and
// feeds it the spec over a pipe.
//
// The payload is marshalled up front (so a validation, marshal or size error
// refuses the spawn before the worker starts), then written only after Start:
// the spec may be larger than the OS pipe buffer (MaxSpecBytes is 64 KiB, a
// pipe holds a few KiB), and writing before a reader exists would block
// forever. The worker's stderr is captured (not inherited): in the MCP case
// the parent's descriptors carry JSON-RPC frames, and a stray write would
// corrupt the protocol stream — but the parent still needs the pre-running
// error text, not just "exit status 1".
func spawnDetachedWorker(spec *job.Spec) (<-chan error, error) {
	if spec == nil {
		return nil, fmt.Errorf("spawn job: nil spec")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("spawn job: locate executable: %w", err)
	}

	var buf bytes.Buffer
	if err := job.WriteSpec(&buf, spec); err != nil {
		return nil, err
	}
	raw := buf.Bytes()

	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("spawn job: create stdin pipe: %w", err)
	}
	cmd := newWorkerCmd(exe, spec.JobID)
	cmd.Stdin = pr
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, fmt.Errorf("spawn job: %w", err)
	}
	// The child owns its copy of the read end now; keeping ours open would
	// leak a descriptor for the lifetime of the parent.
	_ = pr.Close()

	exited := make(chan error, 1)
	go func() {
		_, werr := pw.Write(raw)
		cerr := pw.Close()
		exited <- workerSpawnError(werr, cerr, cmd.Wait(), stderrBuf.String())
	}()
	return exited, nil
}

// workerSpawnError folds the deferred spec write/close errors, the worker's
// exit status and its captured stderr into the single error the parent reads
// off the exited channel. A short spec write is the worker's own failure: the
// parent reports "worker exited before running" plus this reason.
func workerSpawnError(writeErr, closeErr, waitErr error, stderr string) error {
	var runErr error
	switch {
	case writeErr != nil:
		runErr = fmt.Errorf("spawn job: write spec: %w", writeErr)
	case closeErr != nil:
		runErr = fmt.Errorf("spawn job: close spec pipe: %w", closeErr)
	default:
		runErr = waitErr
	}
	if runErr != nil {
		if msg := strings.TrimSpace(stderr); msg != "" {
			runErr = fmt.Errorf("%w: %s", runErr, msg)
		}
	}
	return runErr
}

// newWorkerCmd builds the detached worker command. Stdout and Stderr are left
// nil on purpose: os/exec connects them to the null device, and inheriting the
// parent's descriptors would let one stray write from a job corrupt the MCP
// server's JSON-RPC stream. The spawner overrides Stderr with a buffer to
// capture pre-running failures. The invariant has its own test, because a
// spawn that looks fine on a CLI run is exactly the one that breaks the server.
func newWorkerCmd(exe, jobID string) *exec.Cmd {
	cmd := exec.Command(exe, "job", "__run", jobID)
	cmd.Stdout = nil
	cmd.Stderr = nil
	detachJobProcess(cmd)
	return cmd
}

// detachJobProcess puts the worker in its own session (unix) or a detached
// process group (windows), so closing the editor does not deliver a hangup to
// a job that is supposed to outlive it.
//
// The branch is resolved by field name at runtime instead of a build-tagged
// pair of files: SysProcAttr has no cross-platform field in common (Setsid on
// unix, CreationFlags on windows), and a build-tag split would need files
// outside this change's write set.
func detachJobProcess(cmd *exec.Cmd) {
	attr := &syscall.SysProcAttr{}
	fields := reflect.ValueOf(attr).Elem()
	if runtime.GOOS == "windows" {
		if f := fields.FieldByName("CreationFlags"); f.IsValid() && f.CanSet() {
			f.SetUint(0x00000008) // DETACHED_PROCESS
		}
	} else if f := fields.FieldByName("Setsid"); f.IsValid() && f.CanSet() {
		f.SetBool(true)
	}
	cmd.SysProcAttr = attr
}

// jobRunCmd is the hidden worker entry point. It writes nothing to stdout: in
// the MCP case that stream is the JSON-RPC channel. The job id is carried on
// the command line (not only in the spec) so `cancel --force` can verify the
// worker process by argv, matching the stored CmdPrefix.
func jobRunCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "__run <id>",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			spec, err := job.ReadSpec(os.Stdin)
			if err != nil {
				_, _ = io.WriteString(os.Stderr, "velruna job __run: "+err.Error()+"\n")
				os.Exit(1)
			}
			if err := job.RunWorker(context.Background(), spec); err != nil {
				_, _ = io.WriteString(os.Stderr, "velruna job __run: "+err.Error()+"\n")
				os.Exit(1)
			}
		},
	}
	return cmd
}
