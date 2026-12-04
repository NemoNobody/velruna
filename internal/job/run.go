// Package job runs one async job in a detached process and keeps its state in
// the OpenSearch store.
//
// The design rule that explains most of this file: the store is the only
// shared, long-lived thing. A job record exists before the command runs
// (`running` is written BEFORE exec), the worker refreshes a pulse while it
// runs, and readers judge liveness from the pulse age — no /proc probing, no
// host-side checker, so Windows behaves like Linux.
//
// Credentials and the raw command line travel from the parent to the worker
// over stdin, never through argv or the environment: the worker starts the
// user's command itself, and an inherited OPENSEARCH_PASSWORD would leak into
// build logs.
package job

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/config"
	"github.com/NemoNobody/velruna/internal/model"
	"github.com/NemoNobody/velruna/internal/secretguard"
)

// MaxSpecBytes bounds the stdin payload. The real payload is a few hundred
// bytes (argv + cwd + config), so this is a guard against a rogue writer, not
// a budget: reading stops at the limit and the job refuses to start.
const MaxSpecBytes = 64 << 10

// Spec is everything the worker needs to run one job. It reaches the worker
// over stdin, holds the RAW command line (the store keeps a masked copy), and
// carries the resolved config, so the worker never consults the keyring or
// re-discovers a config file from its working directory.
type Spec struct {
	JobID          string         `json:"job_id"`
	Cwd            string         `json:"cwd"`
	Argv           []string       `json:"argv"`
	TimeoutSeconds int            `json:"timeout_seconds,omitempty"`
	Config         *config.Config `json:"config"`
}

// ReadSpec decodes the payload. A truncated or oversized payload is an error:
// a worker that cannot prove it has the whole spec must not start anything.
func ReadSpec(r io.Reader) (*Spec, error) {
	limited := io.LimitReader(r, MaxSpecBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read job spec: %w", err)
	}
	if len(raw) > MaxSpecBytes {
		return nil, fmt.Errorf("read job spec: payload exceeds %d bytes", MaxSpecBytes)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("read job spec: empty payload")
	}
	var spec Spec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("read job spec: %w", err)
	}
	if err := spec.validate(); err != nil {
		return nil, err
	}
	return &spec, nil
}

// WriteSpec encodes a payload for the worker's stdin.
func WriteSpec(w io.Writer, spec *Spec) error {
	if spec == nil {
		return fmt.Errorf("write job spec: nil spec")
	}
	if err := spec.validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("write job spec: %w", err)
	}
	if len(raw) > MaxSpecBytes {
		return fmt.Errorf("write job spec: payload exceeds %d bytes", MaxSpecBytes)
	}
	if _, err := w.Write(raw); err != nil {
		return fmt.Errorf("write job spec: %w", err)
	}
	return nil
}

func (s *Spec) validate() error {
	switch {
	case s.JobID == "":
		return fmt.Errorf("job spec: empty job id")
	case len(s.Argv) == 0:
		return fmt.Errorf("job spec: empty argv")
	case s.Cwd == "":
		return fmt.Errorf("job spec: empty working directory")
	case s.Config == nil:
		return fmt.Errorf("job spec: missing config")
	case s.Config.OpenSearchPassword == "":
		return fmt.Errorf("job spec: missing resolved OpenSearch credentials")
	}
	return nil
}

// KeyHash is the idempotency key of a command: the same argv in the same
// (normalized) directory is the same job. Symlinks are resolved so `/tmp/x`
// and `/private/tmp/x` do not produce two keys for one command.
func KeyHash(cwd string, argv []string) (string, error) {
	dir, err := NormalizeCwd(cwd)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := h.Write([]byte(dir)); err != nil {
		return "", err
	}
	for _, arg := range argv {
		if _, err := h.Write([]byte{0}); err != nil {
			return "", err
		}
		if _, err := h.Write([]byte(arg)); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// NormalizeCwd resolves a working directory the same way exec does: absolute
// and symlink-free. A missing directory is an error (the job would fail
// anyway, and the error is cheaper to read than a mystery exit code).
func NormalizeCwd(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("job: empty working directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("job: resolve working directory %q: %w", dir, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("job: resolve working directory %q: %w", dir, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("job: resolve working directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("job: working directory %q is not a directory", dir)
	}
	return resolved, nil
}

// MaskArgv is the stored form of a command line: credential-shaped entries are
// masked (paths and host names stay readable), everything else is kept as is.
// The raw argv never reaches the store.
func MaskArgv(argv []string) (masked []string, count int) {
	masked = make([]string, len(argv))
	for i, arg := range argv {
		red, findings := secretguard.RedactAll("job_argv", arg)
		masked[i] = red
		if len(findings) > 0 || red != arg {
			count++
		}
	}
	return masked, count
}

// WrapperPrefix is the argv prefix the worker's own process carries
// (`velruna job __run <id>`). `cancel --force` verifies THIS, not the user's
// command: the pid in the job record is the worker, and the group kill covers
// the command it started.
func WrapperPrefix(jobID string) []string {
	exe, err := os.Executable()
	name := "velruna"
	if err == nil {
		name = filepath.Base(exe)
	}
	return []string{name, "job", "__run", jobID}
}

// SanitizedEnv is the environment the user's command runs with: the store
// password and any variable whose value carries it are removed. Without this,
// a build script that prints its environment would publish the credential into
// the log stream.
func SanitizedEnv(env []string, secret string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if key == "OPENSEARCH_PASSWORD" {
			continue
		}
		if secret != "" && strings.Contains(value, secret) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// VerifyProcess pins the three facts that make `cancel --force` safe: the pid,
// its start time, and the beginning of its command line. Killing a pid the OS
// reused for an unrelated process would be worse than not canceling.
//
// A masked prefix entry (one carrying the redaction marker) matches anything:
// the stored line hides secrets on purpose, so the comparison must not fail
// because of the masking it asked for.
func VerifyProcess(j *model.Job) error {
	if j == nil || j.Pid <= 0 {
		return fmt.Errorf("cancel: the job record carries no pid")
	}
	if !ProcessAlive(j.Pid) {
		return fmt.Errorf("cancel: pid %d is not running", j.Pid)
	}
	// A kill is only safe when we can prove the pid still names the process the
	// record described. "pid is alive" is not proof: the OS may have reused the
	// pid for an unrelated process. The record carries the facts we verify
	// against — a start time and a command-line prefix — and a platform that
	// cannot answer either must refuse, not downgrade to a bare liveness check.
	if j.PidStartTime != 0 {
		started, err := ProcessStartTime(j.Pid)
		switch {
		case errors.Is(err, ErrProcessInfoUnsupported):
			return fmt.Errorf("cancel: cannot read the start time of pid %d on this platform; refusing --force", j.Pid)
		case err != nil:
			return fmt.Errorf("cancel: read start time of pid %d: %w", j.Pid, err)
		case started != j.PidStartTime:
			return fmt.Errorf("cancel: pid %d was reused (start time %d, expected %d)", j.Pid, started, j.PidStartTime)
		}
	}
	if len(j.CmdPrefix) > 0 {
		argv, err := ProcessCmdline(j.Pid)
		if err != nil {
			if errors.Is(err, ErrProcessInfoUnsupported) {
				return fmt.Errorf("cancel: cannot read the command line of pid %d on this platform; refusing --force", j.Pid)
			}
			return fmt.Errorf("cancel: read command line of pid %d: %w", j.Pid, err)
		}
		if len(argv) == 0 {
			return fmt.Errorf("cancel: pid %d has no command line to verify; refusing --force", j.Pid)
		}
		for i, want := range j.CmdPrefix {
			if i >= len(argv) {
				break
			}
			if strings.Contains(want, redactionMarker) {
				continue
			}
			if filepath.Base(argv[i]) != filepath.Base(want) && argv[i] != want {
				return fmt.Errorf("cancel: pid %d runs %q, expected %q", j.Pid, argv[i], want)
			}
		}
	}
	if j.PidStartTime == 0 && len(j.CmdPrefix) == 0 {
		return fmt.Errorf("cancel: the job record carries nothing to verify pid %d against; refusing --force", j.Pid)
	}
	return nil
}

// redactionMarker is the substring secretguard writes; a stored argv entry
// carrying it is a wildcard for process matching.
const redactionMarker = "velruna-redacted"

// terminateWaitLimit bounds the wait after a hard kill. A process that ignores
// even SIGKILL must not hang the caller: report it instead of waiting forever.
const terminateWaitLimit = 5 * time.Second

// Terminate stops a verified process group: a polite signal first (where the
// platform supports one), then a hard kill after the grace period. An error
// from the soft signal must not abort the escalation — the command may simply
// not handle it — so the hard kill always runs, and the caller only learns of
// failure when the group is still alive after it.
func Terminate(j *model.Job, grace time.Duration) error {
	if err := VerifyProcess(j); err != nil {
		return err
	}
	var softErr error
	if gracefulStop() {
		softErr = SignalGroup(j.Pid, false)
		// Only a delivered signal earns the grace; a failed one goes straight to
		// the hard kill.
		if softErr == nil && processGoneWithin(j.Pid, grace) {
			return nil
		}
	}
	hardErr := SignalGroup(j.Pid, true)
	if processGoneWithin(j.Pid, terminateWaitLimit) {
		return nil
	}
	return fmt.Errorf("cancel: pid %d is still alive %s after a hard kill (soft: %v, hard: %v)",
		j.Pid, terminateWaitLimit, softErr, hardErr)
}

// processGoneWithin polls a pid until it disappears or the bound expires.
func processGoneWithin(pid int, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		if !ProcessAlive(pid) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// exitGrace is how long a command gets between SIGTERM and SIGKILL. It is kept
// below the grace `cancel --force` allows the whole worker, so a forced cancel
// can still let the worker kill its child group and write the terminal record
// before the outer SIGKILL arrives.
const exitGrace = 5 * time.Second

// killWaitLimit bounds the wait after a hard kill; a process that ignores even
// SIGKILL must not hang the worker forever.
const killWaitLimit = 30 * time.Second

// RunWorker executes one job described by spec: it records `running` BEFORE the
// command starts, refreshes the pulse, streams merged stdout+stderr and writes
// the terminal state.
//
// The write order is the contract, not an implementation detail: a command must
// never run without a `running` record a reader can see. Everything after that
// record is best-effort by design — a store outage stalls the pulse and the log
// but does not kill the job.
func RunWorker(ctx context.Context, spec *Spec) error {
	if spec == nil {
		return fmt.Errorf("job worker: nil spec")
	}
	cfg := spec.Config
	c, err := client.NewClient(cfg)
	if err != nil {
		return fmt.Errorf("job worker: %w", err)
	}

	// The pulse and the final writes must survive ctx cancellation: a worker
	// being torn down still owes the store a terminal state. Individual store
	// calls are already bounded, so "without cancel" does not mean "forever".
	keepCtx := context.WithoutCancel(ctx)

	if err := c.EnsureJobsIndexes(ctx); err != nil {
		return fmt.Errorf("job worker: %w", err)
	}

	// Record the wrapper's pid and start time before anything executes. The
	// start time is what makes `cancel --force` refuse a reused pid.
	pid := os.Getpid()
	pidStart, err := ProcessStartTime(pid)
	if err != nil {
		if !errors.Is(err, ErrProcessInfoUnsupported) {
			return fmt.Errorf("job worker: read start time of pid %d: %w", pid, err)
		}
		pidStart = 0
	}
	if _, err := c.MarkJobRunning(ctx, spec.JobID, pid, pidStart, time.Now().UTC()); err != nil {
		return fmt.Errorf("job worker: %w", err)
	}

	streamer := NewStreamer(StreamOptions{
		JobID:           spec.JobID,
		Sink:            c,
		ChunkBytes:      DefaultStreamChunkBytes,
		SegmentBytes:    cfg.JobLogSegmentBytes,
		MaxTotalBytes:   cfg.JobLogMaxTotalBytes,
		RedactTailBytes: int(cfg.JobRedactTailBytes),
		Context:         keepCtx,
	})
	hb := NewHeartbeat(HeartbeatOptions{
		JobID:    spec.JobID,
		Interval: heartbeatInterval(cfg),
		Beater:   c,
	})
	hbCtx, hbCancel := context.WithCancel(ctx)
	defer hbCancel()
	go hb.Run(hbCtx)

	// No shell, no stdin, a scrubbed environment: nothing the user's command
	// can print may contain the store credential.
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Cwd
	cmd.Env = SanitizedEnv(os.Environ(), cfg.OpenSearchPassword)
	cmd.Stdin = nil
	cmd.Stdout = streamer
	cmd.Stderr = streamer
	setProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		// The record says running and nothing executed: write the honest state
		// instead of leaving a record the pulse will eventually call lost.
		if _, ferr := c.FinishJob(keepCtx, spec.JobID, client.JobFinish{
			State:      model.JobFailed,
			Error:      fmt.Sprintf("start %q: %v", spec.Argv[0], err),
			StatsKnown: true, // the command never started, so nothing was captured
			At:         time.Now().UTC(),
		}); ferr != nil {
			return fmt.Errorf("job worker: start %q: %v (finish: %w)", spec.Argv[0], err, ferr)
		}
		return fmt.Errorf("job worker: start %q: %w", spec.Argv[0], err)
	}
	childPid := cmd.Process.Pid

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	// `cancel --force` signals the worker's own process group. The command runs in
	// its own group (Setpgid), so the signal reaches us and not the child: the
	// worker must forward it, or the command would survive its supervisor.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	timeout := jobTimeout(spec, cfg)
	var timeoutCh <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	var (
		runErr    error
		timedOut  bool
		cancelled bool
		ctxDone   bool
	)
loop:
	for {
		select {
		case runErr = <-waitCh:
			break loop
		case <-timeoutCh:
			timedOut = true
			terminateGroup(childPid, exitGrace)
			runErr, _ = awaitWait(waitCh, killWaitLimit)
			break loop
		case <-hb.Canceled():
			cancelled = true
			terminateGroup(childPid, exitGrace)
			runErr, _ = awaitWait(waitCh, killWaitLimit)
			break loop
		case <-ctx.Done():
			ctxDone = true
			terminateGroup(childPid, exitGrace)
			runErr, _ = awaitWait(waitCh, killWaitLimit)
			break loop
		case sig := <-sigCh:
			// A forced cancel from another process: forward it to the command's
			// group and record the job as cancelled, not as a crash.
			cancelled = true
			_ = sig
			terminateGroup(childPid, exitGrace)
			runErr, _ = awaitWait(waitCh, killWaitLimit)
			break loop
		}
	}
	hbCancel()

	// Flush refuses to lose the held tail; consolidation then makes each
	// closed segment durable in the docs index.
	flushErr := streamer.Flush()
	var (
		finalHash    string
		docHashes    []string
		collectErr   error
		logTruncated bool
	)
	tailBytes := cfg.JobRedactTailBytes
	if tailBytes <= 0 {
		tailBytes = DefaultStreamRedactTailBytes
	}
	maxBytes := collectMaxBytes(cfg.JobLogSegmentBytes, DefaultStreamChunkBytes, tailBytes)
	for _, segment := range streamer.ClosedSegments() {
		// Keep the hash slice aligned with segment numbers: a gap (or a failed
		// consolidation) is an empty entry, so a reader maps segment -> document
		// by index instead of guessing that only the tail failed.
		for len(docHashes) < segment {
			docHashes = append(docHashes, "")
		}
		hash, truncated, cerr := CollectSegment(keepCtx, c, spec.JobID, segment, maxBytes)
		if cerr != nil {
			collectErr = cerr
			docHashes = append(docHashes, "")
			continue
		}
		if truncated {
			logTruncated = true
		}
		docHashes = append(docHashes, hash)
		if hash != "" {
			finalHash = hash
		}
	}

	stats := streamer.Stats()
	state, exitCode, errText := classifyRun(runErr, timedOut, cancelled, ctxDone, timeout)
	// A consolidation failure means at least one segment exists only as live
	// chunks; that must be visible even when the command left its own error, or
	// the record would look fully consolidated.
	if collectErr != nil {
		if errText != "" {
			errText += "; "
		}
		errText += "log consolidation: " + collectErr.Error()
	}
	// A flush error is already counted in StreamErrors; naming it in the record
	// tells the reader why the tail may be short, not just that it was.
	if flushErr != nil {
		if errText != "" {
			errText += "; "
		}
		errText += "log flush: " + flushErr.Error()
	}
	if _, err := c.FinishJob(keepCtx, spec.JobID, client.JobFinish{
		State:        state,
		ExitCode:     exitCode,
		Error:        errText,
		StatsKnown:   true, // the worker's own measurement
		FinalDocHash: finalHash,
		LogSegments:  stats.Segments,
		LogBytes:     stats.Bytes,
		DroppedChars: stats.Dropped,
		StreamErrors: stats.Errors,
		LogTruncated: logTruncated,
		LogDocHashes: docHashes,
		TimedOut:     timedOut,
		At:           time.Now().UTC(),
	}); err != nil {
		return fmt.Errorf("job worker: %w", err)
	}

	// job_log_keep_days == 0 means "chunks are transient": the consolidated
	// documents are now durable and named in the job record, so the live chunks
	// can go. A failed consolidation keeps them — they are the only copy left.
	if cfg.JobLogKeepDays == 0 && collectErr == nil && stats.Chunks > 0 {
		_, _ = c.DeleteJobLogChunks(keepCtx, spec.JobID)
	}
	return nil
}

// jobTimeout resolves the effective timeout: the per-job override wins, then
// the config default. Zero means "no timeout".
func jobTimeout(spec *Spec, cfg *config.Config) time.Duration {
	if spec.TimeoutSeconds > 0 {
		return time.Duration(spec.TimeoutSeconds) * time.Second
	}
	if cfg.JobTimeoutMinutes > 0 {
		return time.Duration(cfg.JobTimeoutMinutes) * time.Minute
	}
	return 0
}

// heartbeatInterval is the pulse period the record declares, with the model
// default for an unset config.
func heartbeatInterval(cfg *config.Config) time.Duration {
	if cfg.JobHeartbeatSeconds > 0 {
		return time.Duration(cfg.JobHeartbeatSeconds) * time.Second
	}
	return model.DefaultJobHeartbeatInterval
}

// collectMaxBytes is the storage budget for one consolidated segment. The
// streamer closes a segment once its emitted bytes reach JobLogSegmentBytes,
// but the rotation is checked only after the chunk that crosses the threshold,
// and redaction markers can grow the stored text past the raw bytes it came
// from. The budget carries headroom for one full chunk plus the redaction
// window; a segment packed with short credential-shaped matches can still
// inflate further (a marker is longer than the span it replaces), and then
// StoreCaptured keeps head and tail and reports log_truncated — bounded and
// visible, never silent. With rotation off there is one unbounded segment, so
// the budget must be unlimited to keep the same promise.
func collectMaxBytes(segmentBytes, chunkBytes, tailBytes int64) int64 {
	if segmentBytes <= 0 {
		return 0
	}
	budget := segmentBytes + chunkBytes + tailBytes
	if budget < client.DefaultExecMaxBytes {
		return client.DefaultExecMaxBytes
	}
	return budget
}

// classifyRun turns the wait outcome into the terminal state, the exit code and
// the error text. A command that exited non-zero is data, not an error.
func classifyRun(runErr error, timedOut, cancelled, ctxDone bool, timeout time.Duration) (model.JobState, *int, string) {
	switch {
	case timedOut:
		return model.JobFailed, nil, fmt.Sprintf("timed out after %s", timeout)
	case cancelled:
		return model.JobCancelled, nil, ""
	case ctxDone:
		return model.JobFailed, nil, "worker context canceled"
	case runErr == nil:
		code := 0
		return model.JobDone, &code, ""
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return model.JobFailed, &code, runErr.Error()
		}
	}
	return model.JobFailed, nil, runErr.Error()
}

// terminateGroup asks the command's group to stop, then forces it after the
// grace period. The wrapper's own pid is never signalled: the group leader here
// is the child, not the worker.
func terminateGroup(pid int, grace time.Duration) {
	_ = SignalGroup(pid, false)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !ProcessAlive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = SignalGroup(pid, true)
}

// awaitWait waits for cmd.Wait with a hard bound.
func awaitWait(waitCh <-chan error, limit time.Duration) (error, bool) {
	select {
	case err := <-waitCh:
		return err, true
	case <-time.After(limit):
		return nil, false
	}
}
