package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime"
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

// spawnDetachedWorker starts `velruna job __run` in its own session and feeds
// it the spec over a pipe.
//
// The payload is written before Start: a pipe buffer holds it (the spec is a
// few hundred bytes), so the child never blocks on a writer that has not been
// started yet. The child's stdout/stderr stay nil (= /dev/null) because when
// the parent is the MCP server those descriptors carry JSON-RPC frames, and a
// single stray write from a job would corrupt the protocol stream.
func spawnDetachedWorker(spec *job.Spec) (<-chan error, error) {
	if spec == nil {
		return nil, fmt.Errorf("spawn job: nil spec")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("spawn job: locate executable: %w", err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("spawn job: create stdin pipe: %w", err)
	}
	writeErr := job.WriteSpec(pw, spec)
	closeErr := pw.Close()
	if writeErr != nil {
		_ = pr.Close()
		return nil, writeErr
	}
	if closeErr != nil {
		_ = pr.Close()
		return nil, fmt.Errorf("spawn job: close spec pipe: %w", closeErr)
	}

	cmd := newWorkerCmd(exe)
	cmd.Stdin = pr
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		return nil, fmt.Errorf("spawn job: %w", err)
	}
	// The child owns its copy of the read end now; keeping ours open would
	// leak a descriptor for the lifetime of the parent.
	_ = pr.Close()

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return exited, nil
}

// newWorkerCmd builds the detached worker command. Stdout and Stderr are left
// nil on purpose: os/exec connects them to the null device, and inheriting the
// parent's descriptors would let one stray write from a job corrupt the MCP
// server's JSON-RPC stream. The invariant has its own test, because a spawn that
// looks fine on a CLI run is exactly the one that breaks the server.
func newWorkerCmd(exe string) *exec.Cmd {
	cmd := exec.Command(exe, "job", "__run")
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
// the MCP case that stream is the JSON-RPC channel.
func jobRunCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "__run",
		Hidden: true,
		Args:   cobra.NoArgs,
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
