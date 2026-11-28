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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	if j.PidStartTime != 0 {
		started, err := ProcessStartTime(j.Pid)
		switch {
		case err == ErrProcessInfoUnsupported:
			// No start time on this platform; the prefix check below is the
			// remaining guard.
		case err != nil:
			return fmt.Errorf("cancel: read start time of pid %d: %w", j.Pid, err)
		case started != j.PidStartTime:
			return fmt.Errorf("cancel: pid %d was reused (start time %d, expected %d)", j.Pid, started, j.PidStartTime)
		}
	}
	argv, err := ProcessCmdline(j.Pid)
	if err != nil {
		if err == ErrProcessInfoUnsupported {
			return nil
		}
		return fmt.Errorf("cancel: read command line of pid %d: %w", j.Pid, err)
	}
	if len(j.CmdPrefix) > 0 && len(argv) > 0 {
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
	return nil
}

// redactionMarker is the substring secretguard writes; a stored argv entry
// carrying it is a wildcard for process matching.
const redactionMarker = "velruna-redacted"

// Terminate stops a verified process group: a polite signal first, then a hard
// kill after the grace period. The second call is what removes children that
// ignored SIGTERM.
func Terminate(j *model.Job, grace time.Duration) error {
	if err := VerifyProcess(j); err != nil {
		return err
	}
	if err := SignalGroup(j.Pid, false); err != nil {
		return fmt.Errorf("cancel: signal pid %d: %w", j.Pid, err)
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !ProcessAlive(j.Pid) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := SignalGroup(j.Pid, true); err != nil {
		return fmt.Errorf("cancel: kill pid %d: %w", j.Pid, err)
	}
	return nil
}
