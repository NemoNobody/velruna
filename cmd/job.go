package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/config"
	"github.com/NemoNobody/velruna/internal/job"
	"github.com/NemoNobody/velruna/internal/model"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// Async-job command surface. The store is the only shared state: a job record
// is written (and read back) before the worker is spawned, and every reader
// derives liveness from the recorded pulse rather than from local processes.
const (
	// jobStartStateUnknown is a result-level state: the job record exists but
	// its outcome could not be read back, so the command may still have run.
	jobStartStateUnknown = "unknown"

	// jobDefaultTimeout is the CLI default: zero means "use job_timeout_minutes",
	// so the config knob stays the single source of truth. A literal flag value
	// overrides it; zero from an API caller does the same.
	jobDefaultTimeout = 0 * time.Minute

	// jobDefaultLogLines bounds a log read. The stream can be tens of
	// megabytes; the tail is what an agent needs to see why a build failed.
	jobDefaultLogLines = 50

	// jobWaitMax is the longest a single status call may block. MCP clients
	// cap a tool call at 60s, so the budget (not per-id) stays well below it.
	jobWaitMax = 30 * time.Second

	// jobCancelGrace is how long `cancel --force` lets a verified process
	// group exit on SIGTERM before SIGKILL.
	jobCancelGrace = 10 * time.Second

	// jobStartPoll is the preflight grace poll interval.
	jobStartPoll = 25 * time.Millisecond

	// jobStatusPoll is the wait poll interval.
	jobStatusPoll = 250 * time.Millisecond

	// jobWaitReadAttempts is how many consecutive store read failures `--wait`
	// tolerates: the Nth fails the wait (a long wait must survive a blip, not
	// a dead store).
	jobWaitReadAttempts = 5
)

// jobAPI is the slice of *client.Client the job commands use. Narrowing it
// keeps the command tests hermetic: a fake map behaves like the store, and a
// failed preflight can be proven to stop before the spawn.
type jobAPI interface {
	EnsureJobsIndexes(ctx context.Context) error
	CreateJob(ctx context.Context, j *model.Job) error
	GetJob(ctx context.Context, id string) (*model.Job, error)
	ListJobs(ctx context.Context, f client.JobFilter) ([]*model.Job, error)
	CountActiveJobs(ctx context.Context, limiter model.JobLimiter, host string) (int, error)
	FindActiveJobByKey(ctx context.Context, keyHash string) (*model.Job, error)
	RequestJobCancel(ctx context.Context, id string) (*model.Job, error)
	FinishJob(ctx context.Context, id string, f client.JobFinish) (*model.Job, error)
	ReadJobLogChunks(ctx context.Context, jobID string, segment, limit int) ([]model.JobLogChunk, error)
	GetDocByHash(ctx context.Context, hash string) (*model.Doc, error)
}

var jobFlags struct {
	startKind    string
	startTimeout time.Duration
	startCwd     string
	startForce   bool
	startWait    bool
	startJSON    bool

	statusAll  bool
	statusJSON bool
	statusWait time.Duration

	logGrep    string
	logLines   int
	logSegment int

	cancelForce bool
}

// JobCmd returns the `velruna job` command tree. The worker entry point
// (`job __run`) is hidden: it is spawned by `job start`, never typed.
func JobCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "job",
		Short: "Run commands as detached jobs recorded in the store",
		Long: `Run a command as a detached job: the worker, its pulse and its log stream
live in OpenSearch, so the command outlives the editor session that started it
and its output can be searched while it runs.

The store is written and read back BEFORE the command starts: when the store is
not writable the job is refused instead of running unobservable. Secret-shaped
argv entries are masked in the stored record (paths and host names stay
readable); the raw command line travels to the worker over a pipe.`,
	}
	cmd.AddCommand(
		jobStartCmd(),
		jobStatusCmd(),
		jobLogCmd(),
		jobCancelCmd(),
		jobGCCmd(),
		jobRunCmd(),
	)
	return cmd
}

// jobStartRequest is the normalized input shared by the CLI and the MCP tool.
type jobStartRequest struct {
	Argv           []string
	Cwd            string
	Kind           string
	TimeoutSeconds int
	Force          bool
}

// jobStartResult is the per-task answer. A batch keeps one of these per task,
// so a partial refusal is visible instead of being folded into one status.
type jobStartResult struct {
	ID          string `json:"id,omitempty"`
	State       string `json:"state"`
	StoredState string `json:"stored_state,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Host        string `json:"host,omitempty"`
	Cwd         string `json:"cwd,omitempty"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	Error       string `json:"error,omitempty"`
	OverLimit   bool   `json:"over_limit,omitempty"`
	Deduped     bool   `json:"deduped,omitempty"`
	// Busy marks a dedup hit: the identical command is already active, so
	// nothing was started. It is the script-facing spelling of "not an error,
	// not a start" (CLI exit 2) and the MCP spelling of the same answer.
	Busy bool `json:"busy,omitempty"`
	// started reports that the worker recorded `running`; with a nil exit code
	// it is not proof that exec succeeded (the worker writes it before starting
	// the command), see jobStartExitCode.
	started bool
	// unknown marks a start whose outcome could not be read back (the store
	// failed after the worker exited): it may still have run, so --wait must
	// keep polling instead of declaring a dead start.
	unknown bool
	// Waited marks a CLI --wait answer: the state and exit code are the job's
	// final ones, not the state at start time.
	Waited   bool     `json:"waited,omitempty"`
	Masked   int      `json:"masked,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// jobLimitError is a refusal, not a store failure: the limits are soft, and
// --force (or force=true) is the documented way past them.
type jobLimitError struct {
	violations []string
}

func (e *jobLimitError) Error() string {
	return "job start refused: " + strings.Join(e.violations, "; ") +
		". Re-run with --force (MCP: force=true) to start anyway"
}

// normalizeJobKind maps the user-facing kind to a limiter class.
func normalizeJobKind(kind string) (model.JobLimiter, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", string(model.JobLimiterExec):
		return model.JobLimiterExec, nil
	case string(model.JobLimiterFetch):
		return model.JobLimiterFetch, nil
	}
	return "", fmt.Errorf("unknown kind %q: use exec or fetch", kind)
}

// jobHost is the executing host recorded in the document. The host name is
// not a secret (rule: paths and hosts stay readable), and per-host limits are
// counted from it.
func jobHost() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "unknown"
	}
	return host
}

// startGrace resolves the preflight wait, with the model default for an unset
// config (older config files do not carry the key).
func startGrace(cfg *config.Config) time.Duration {
	ms := cfg.JobStartGraceMS
	if ms <= 0 {
		ms = 500
	}
	return time.Duration(ms) * time.Millisecond
}

// heartbeatSeconds is the pulse interval written to the record so readers can
// judge staleness without consulting this host's config.
func heartbeatSeconds(cfg *config.Config) int {
	if cfg.JobHeartbeatSeconds > 0 {
		return cfg.JobHeartbeatSeconds
	}
	return int(model.DefaultJobHeartbeatInterval / time.Second)
}

// startJob runs the whole start path: idempotency, limits, preflight, spawn,
// and the bounded grace wait. Any preflight failure returns before the spawn.
func startJob(ctx context.Context, api jobAPI, cfg *config.Config, req jobStartRequest, spawn jobSpawnFunc) (jobStartResult, error) {
	if cfg == nil {
		return jobStartResult{State: "refused"}, errors.New("job start: missing configuration")
	}
	if cfg.OpenSearchPassword == "" {
		return jobStartResult{State: "refused"}, errors.New("job start: OpenSearch credentials are unresolved; " +
			"run 'velruna creds set' or export OPENSEARCH_PASSWORD")
	}
	kind, err := normalizeJobKind(req.Kind)
	if err != nil {
		return jobStartResult{State: "refused"}, err
	}
	if len(req.Argv) == 0 {
		return jobStartResult{State: "refused"}, errors.New("job start: empty command")
	}
	if req.TimeoutSeconds < 0 {
		return jobStartResult{State: "refused"}, fmt.Errorf("job start: timeout must be 0 or greater, got %ds", req.TimeoutSeconds)
	}
	cwd := req.Cwd
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return jobStartResult{State: "refused"}, fmt.Errorf("job start: resolve working directory: %w", err)
		}
	}
	dir, err := job.NormalizeCwd(cwd)
	if err != nil {
		return jobStartResult{State: "refused"}, fmt.Errorf("job start: %w", err)
	}
	key, err := job.KeyHash(dir, req.Argv)
	if err != nil {
		return jobStartResult{State: "refused"}, fmt.Errorf("job start: %w", err)
	}

	// Idempotency first: an already active identical command is an answer,
	// not an error, and it must not consume another limit slot. --force is the
	// documented "I know what I am doing" word, so it overrides the dedup too:
	// the caller asked for a second copy, not for the existing id.
	existing, err := api.FindActiveJobByKey(ctx, key)
	if err != nil {
		return jobStartResult{State: "refused"}, fmt.Errorf("job start: %w", err)
	}
	now := time.Now().UTC()
	if existing != nil && !req.Force {
		res := jobStartResultOf(existing, now)
		res.Deduped = true
		res.Busy = true
		return res, nil
	}

	host := jobHost()
	violations, err := checkJobLimits(ctx, api, cfg, kind, host)
	if err != nil {
		return jobStartResult{State: "refused"}, fmt.Errorf("job start: %w", err)
	}
	var warnings []string
	over := len(violations) > 0
	if over {
		if !req.Force {
			lim := &jobLimitError{violations: violations}
			return jobStartResult{
				State:     "refused",
				Kind:      string(kind),
				Host:      host,
				Cwd:       dir,
				OverLimit: true,
				Error:     lim.Error(),
			}, lim
		}
		warnings = append(warnings, "over limit (forced): "+strings.Join(violations, "; "))
	}

	masked, maskedN := job.MaskArgv(req.Argv)
	id := uuid.NewString()
	record := &model.Job{
		ID:                id,
		KeyHash:           key,
		Cwd:               dir,
		Argv:              masked,
		Masked:            maskedN,
		CmdPrefix:         job.WrapperPrefix(id),
		State:             model.JobStarting,
		Limiter:           kind,
		Host:              host,
		HeartbeatInterval: heartbeatSeconds(cfg),
		CreatedAt:         now,
		OverLimit:         over,
	}

	// Preflight: a job whose record cannot be written and read back must not
	// start. Any failure here is terminal for this call.
	if err := api.EnsureJobsIndexes(ctx); err != nil {
		return jobStartResult{State: "refused"}, fmt.Errorf("job start: %w (the job was NOT started)", err)
	}
	if err := api.CreateJob(ctx, record); err != nil {
		return jobStartResult{State: "refused"}, fmt.Errorf("job start: %w (the job was NOT started)", err)
	}

	spec := &job.Spec{
		JobID:          id,
		Cwd:            dir,
		Argv:           req.Argv,
		TimeoutSeconds: req.TimeoutSeconds,
		Config:         cfg,
	}
	exited, err := spawn(spec)
	if err != nil {
		// The record exists and no command ran: say so instead of leaving a
		// `starting` row for the pulse to call lost a minute later.
		_, _ = api.FinishJob(ctx, id, client.JobFinish{
			State:      model.JobFailed,
			Error:      "spawn: " + err.Error(),
			StatsKnown: true, // no worker ran, so nothing was captured
			At:         time.Now().UTC(),
		})
		return jobStartResult{
			ID:        id,
			State:     string(model.JobFailed),
			Kind:      string(kind),
			Host:      host,
			Cwd:       dir,
			Masked:    maskedN,
			Error:     "spawn: " + err.Error(),
			OverLimit: over,
			Warnings:  warnings,
		}, fmt.Errorf("job start: spawn worker: %w", err)
	}

	res := awaitJobRunning(ctx, api, id, exited, startGrace(cfg))
	res.Kind = string(kind)
	res.Host = host
	res.Cwd = dir
	res.Masked = maskedN
	res.OverLimit = over
	res.Warnings = append(warnings, res.Warnings...)
	return res, nil
}

// checkJobLimits counts the active slots from the store. A count error aborts
// the start: the limits exist to protect the machine, and guessing is worse
// than an honest refusal.
func checkJobLimits(ctx context.Context, api jobAPI, cfg *config.Config, kind model.JobLimiter, host string) ([]string, error) {
	if cfg.JobMaxExec <= 0 && cfg.JobMaxFetch <= 0 && cfg.JobMaxTotal <= 0 && cfg.JobFetchPerHost <= 0 {
		return nil, nil
	}
	var violations []string
	kindCount, err := api.CountActiveJobs(ctx, kind, "")
	if err != nil {
		return nil, fmt.Errorf("count %s jobs: %w", kind, err)
	}
	switch kind {
	case model.JobLimiterExec:
		if cfg.JobMaxExec > 0 && kindCount >= cfg.JobMaxExec {
			violations = append(violations, fmt.Sprintf("running %d/%d (exec)", kindCount, cfg.JobMaxExec))
		}
	case model.JobLimiterFetch:
		if cfg.JobMaxFetch > 0 && kindCount >= cfg.JobMaxFetch {
			violations = append(violations, fmt.Sprintf("running %d/%d (fetch)", kindCount, cfg.JobMaxFetch))
		}
		if cfg.JobFetchPerHost > 0 {
			onHost, herr := api.CountActiveJobs(ctx, model.JobLimiterFetch, host)
			if herr != nil {
				return nil, fmt.Errorf("count fetch jobs on %s: %w", host, herr)
			}
			if onHost >= cfg.JobFetchPerHost {
				violations = append(violations, fmt.Sprintf("running %d/%d (fetch on %s)", onHost, cfg.JobFetchPerHost, host))
			}
		}
	}
	if cfg.JobMaxTotal > 0 {
		total, terr := api.CountActiveJobs(ctx, "", "")
		if terr != nil {
			return nil, fmt.Errorf("count all jobs: %w", terr)
		}
		if total >= cfg.JobMaxTotal {
			violations = append(violations, fmt.Sprintf("running %d/%d (total)", total, cfg.JobMaxTotal))
		}
	}
	return violations, nil
}

// awaitJobRunning waits out the start grace. A worker that dies before writing
// `running` is reported immediately (and its record is finished as failed); a
// live one normally confirms within a few milliseconds.
func awaitJobRunning(ctx context.Context, api jobAPI, id string, exited <-chan error, grace time.Duration) jobStartResult {
	deadline := time.Now().Add(grace)
	var last *model.Job
	for {
		select {
		case werr := <-exited:
			j, gerr := api.GetJob(ctx, id)
			switch {
			case gerr != nil:
				return jobStartResult{ID: id, State: jobStartStateUnknown,
					Error: "worker exited; its record could not be read (" + gerr.Error() +
						"); the command may have run — check job status", unknown: true}
			case j.State == model.JobStarting:
				reason := "worker exited before running"
				code := jobWaitExitCode(werr)
				if werr != nil {
					reason += ": " + werr.Error()
				}
				fin, ferr := api.FinishJob(ctx, id, client.JobFinish{
					State:      model.JobFailed,
					ExitCode:   code,
					Error:      reason,
					StatsKnown: true, // the worker never executed the command
					At:         time.Now().UTC(),
				})
				if ferr == nil {
					j = fin
				} else {
					j.State = model.JobFailed
					j.ExitCode = code
					j.Error = reason
				}
				return jobStartResultOf(j, time.Now().UTC())
			case model.ActiveJobState(j.State):
				// `running` was recorded, so the command may have executed; the
				// pulse dying afterwards is a different failure than a start
				// that never ran, and must not be rewritten as one.
				res := jobStartResultOf(j, time.Now().UTC())
				res.Warnings = append(res.Warnings, "worker exited after recording running; check job status for the final state")
				return res
			default:
				return jobStartResultOf(j, time.Now().UTC())
			}
		case <-time.After(jobStartPoll):
			j, gerr := api.GetJob(ctx, id)
			if gerr == nil {
				last = j
				if j.State == model.JobRunning || model.TerminalJobState(j.State) {
					return jobStartResultOf(j, time.Now().UTC())
				}
			}
			if !time.Now().Before(deadline) {
				if last != nil {
					res := jobStartResultOf(last, time.Now().UTC())
					res.Warnings = append(res.Warnings,
						fmt.Sprintf("worker has not confirmed running within %s; check job status", grace))
					return res
				}
				return jobStartResult{ID: id, State: string(model.JobStarting),
					Warnings: []string{"worker has not confirmed running yet; check job status"}}
			}
		}
	}
}

// awaitJobTerminal blocks until the record reaches a terminal state (or turns
// lost), so `job start --wait` can hand back the job's own outcome. A lost
// record is reported as is instead of waiting for a pulse that will not come.
func awaitJobTerminal(ctx context.Context, api jobAPI, id string) (*model.Job, error) {
	ticker := time.NewTicker(jobStatusPoll)
	defer ticker.Stop()
	failures := 0
	for {
		j, err := api.GetJob(ctx, id)
		if err != nil {
			if errors.Is(err, client.ErrJobNotFound) {
				return nil, fmt.Errorf("job %s disappeared while waiting (removed by gc?): %w", id, err)
			}
			failures++
			if failures >= jobWaitReadAttempts {
				return nil, fmt.Errorf("job %s: %w", id, err)
			}
		} else {
			failures = 0
			state := j.EffectiveState(time.Now().UTC())
			if model.TerminalJobState(state) || state == model.JobLost {
				return j, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("job %s: %w", id, ctx.Err())
		case <-ticker.C:
		}
	}
}

// jobStartExitCode maps a start outcome to the process status. 0 is reserved
// for "the command started": a dedup hit is 2 (busy — neither a start nor a
// failure), and every real failure stays 1. A failed record is only trusted as
// "ran" when the worker recorded `running` AND a final exit code: the worker
// stamps started_at before exec, so a failed exec leaves the former without the
// latter.
func jobStartExitCode(res jobStartResult, err error) int {
	if err != nil {
		return 1
	}
	if res.Deduped {
		return 2
	}
	if res.State == jobStartStateUnknown {
		return 1
	}
	if res.State == string(model.JobFailed) && (!res.started || res.ExitCode == nil) {
		return 1
	}
	return 0
}

// jobStartCanWait reports whether --wait has a record worth polling. A known
// failure before `running` is final (waiting would only stall for the
// never-started timeout); an unreadable outcome is not.
func jobStartCanWait(res jobStartResult, err error) bool {
	if err != nil {
		return false
	}
	if res.State == string(model.JobFailed) && !res.started && !res.unknown {
		return false
	}
	return true
}

// jobStartWritesStdout pins the stream contract: exit 1 stays clean on stdout
// unless the job record was created — its id is then the most useful thing to
// print, even though the start itself failed.
func jobStartWritesStdout(res jobStartResult, err error) bool {
	return err == nil || res.ID != ""
}

// jobTerminalExitCode is the `--wait` status: the job's own exit code when it
// has one, 0 for a clean done, and 1 for failed/cancelled/lost. The code is
// clamped to 1..255 so os.Exit cannot wrap it into a "success" (a process
// killed by a signal reports -1); a failed job never reports 0.
func jobTerminalExitCode(j *model.Job) int {
	if j == nil {
		return 1
	}
	switch j.State {
	case model.JobDone:
		if j.ExitCode == nil {
			return 0
		}
		// A process killed by a signal reports -1; a `done` record claiming
		// that is a contradiction, and 0 would turn it into a success.
		if *j.ExitCode < 0 {
			return 1
		}
		if *j.ExitCode > 255 {
			return 255
		}
		return *j.ExitCode
	case model.JobFailed:
		if j.ExitCode == nil || *j.ExitCode < 1 {
			return 1
		}
		if *j.ExitCode > 255 {
			return 255
		}
		return *j.ExitCode
	default:
		return 1
	}
}

// jobWaitExitCode turns the worker's exit error into a reported code.
func jobWaitExitCode(err error) *int {
	if err == nil {
		code := 0
		return &code
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		return &code
	}
	return nil
}

func jobStartResultOf(j *model.Job, now time.Time) jobStartResult {
	if j == nil {
		return jobStartResult{}
	}
	return jobStartResult{
		ID:          j.ID,
		State:       string(j.EffectiveState(now)),
		StoredState: string(j.State),
		Kind:        string(j.Limiter),
		Host:        j.Host,
		Cwd:         j.Cwd,
		ExitCode:    j.ExitCode,
		Error:       j.Error,
		started:     j.StartedAt != nil,
		Masked:      j.Masked,
	}
}

// jobStatusView is the reader-facing shape of one job. State is the EFFECTIVE
// state (a stale active record renders as `lost`), StoredState keeps what the
// document says so the two are never confused.
type jobStatusView struct {
	ID              string   `json:"id"`
	State           string   `json:"state"`
	StoredState     string   `json:"stored_state,omitempty"`
	Kind            string   `json:"kind,omitempty"`
	Host            string   `json:"host,omitempty"`
	Cwd             string   `json:"cwd,omitempty"`
	Argv            []string `json:"argv,omitempty"`
	Masked          int      `json:"masked,omitempty"`
	HeartbeatAgeS   *int     `json:"heartbeat_age_s,omitempty"`
	NoPulse         bool     `json:"no_pulse,omitempty"`
	Stale           bool     `json:"stale,omitempty"`
	CreatedAt       string   `json:"created_at,omitempty"`
	StartedAt       string   `json:"started_at,omitempty"`
	FinishedAt      string   `json:"finished_at,omitempty"`
	ExitCode        *int     `json:"exit_code,omitempty"`
	Error           string   `json:"error,omitempty"`
	DocHash         string   `json:"doc_hash,omitempty"`
	LogSegments     int      `json:"log_segments,omitempty"`
	LogBytes        int64    `json:"log_bytes,omitempty"`
	DroppedChars    int64    `json:"dropped_chars,omitempty"`
	StreamErrors    int      `json:"stream_errors,omitempty"`
	LogTruncated    bool     `json:"log_truncated,omitempty"`
	CancelRequested bool     `json:"cancel_requested,omitempty"`
	TimedOut        bool     `json:"timed_out,omitempty"`
}

type jobStatusOutput struct {
	Jobs  []jobStatusView `json:"jobs"`
	Count int             `json:"count"`
	Hint  string          `json:"hint,omitempty"`
}

func jobStatusViewOf(j *model.Job, now time.Time) jobStatusView {
	v := jobStatusView{
		ID:              j.ID,
		State:           string(j.EffectiveState(now)),
		StoredState:     string(j.State),
		Kind:            string(j.Limiter),
		Host:            j.Host,
		Cwd:             j.Cwd,
		Argv:            j.Argv,
		Masked:          j.Masked,
		CreatedAt:       formatJobTime(j.CreatedAt),
		ExitCode:        j.ExitCode,
		Error:           j.Error,
		DocHash:         j.FinalDocHash,
		LogSegments:     j.LogSegments,
		LogBytes:        j.LogBytes,
		DroppedChars:    j.DroppedChars,
		StreamErrors:    j.StreamErrors,
		LogTruncated:    j.LogTruncated,
		CancelRequested: j.CancelRequested,
		TimedOut:        j.TimedOut,
	}
	// Stale and NoPulse describe liveness, which only an active record has. A
	// terminal job's pulse stopped because it finished, not because it is lost;
	// reporting it as stale would misread a cleanly finished job as abandoned.
	// The pulse age is still meaningful for both, so it is kept.
	if model.ActiveJobState(j.State) {
		v.Stale = j.Stale(now)
		if j.HeartbeatAt.IsZero() {
			v.NoPulse = true
		}
	}
	if !j.HeartbeatAt.IsZero() {
		age := int(now.Sub(j.HeartbeatAt) / time.Second)
		if age < 0 {
			age = 0
		}
		v.HeartbeatAgeS = &age
	}
	if j.StartedAt != nil {
		v.StartedAt = formatJobTime(*j.StartedAt)
	}
	if j.FinishedAt != nil {
		v.FinishedAt = formatJobTime(*j.FinishedAt)
	}
	return v
}

func formatJobTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// loadJobViews reads the requested jobs, or the active/stale listing when no
// ids are given. A missing id is a row, not a failed call: a batch status
// should show which id disappeared.
func loadJobViews(ctx context.Context, api jobAPI, ids []string, all bool) ([]jobStatusView, error) {
	now := time.Now().UTC()
	if len(ids) > 0 {
		out := make([]jobStatusView, 0, len(ids))
		for _, raw := range ids {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			j, err := api.GetJob(ctx, id)
			if err != nil {
				if errors.Is(err, client.ErrJobNotFound) {
					out = append(out, jobStatusView{ID: id, State: "missing", Error: "job not found"})
					continue
				}
				return nil, fmt.Errorf("job status: %w", err)
			}
			out = append(out, jobStatusViewOf(j, now))
		}
		return out, nil
	}
	filter := client.JobFilter{}
	if !all {
		filter.States = []model.JobState{model.JobStarting, model.JobRunning}
	}
	jobs, err := api.ListJobs(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("job status: %w", err)
	}
	out := make([]jobStatusView, 0, len(jobs))
	for _, j := range jobs {
		if j == nil {
			continue
		}
		out = append(out, jobStatusViewOf(j, now))
	}
	return out, nil
}

// waitForJobViews polls until every returned job is no longer active or the
// single shared budget expires. The budget is per call, not per id.
func waitForJobViews(ctx context.Context, api jobAPI, ids []string, all bool, budget time.Duration) ([]jobStatusView, error) {
	deadline := time.Now().Add(budget)
	var views []jobStatusView
	for {
		next, err := loadJobViews(ctx, api, ids, all)
		if err != nil {
			return views, err
		}
		views = next
		if jobViewsSettled(views) {
			return views, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return views, nil
		}
		sleep := jobStatusPoll
		if remaining < sleep {
			sleep = remaining
		}
		select {
		case <-ctx.Done():
			return views, ctx.Err()
		case <-time.After(sleep):
		}
	}
}

func jobViewsSettled(views []jobStatusView) bool {
	for _, v := range views {
		switch model.JobState(v.State) {
		case model.JobStarting, model.JobRunning:
			return false
		}
	}
	return true
}

// filterJobLogLines keeps grep matches (case-insensitive) and then the tail.
// Grep is applied before the tail so "the last 50 matching lines" is what the
// caller asked for.
func filterJobLogLines(text, grep string, lines int) string {
	if text == "" {
		return ""
	}
	all := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	out := all
	if grep != "" {
		needle := strings.ToLower(grep)
		filtered := make([]string, 0, len(all))
		for _, line := range all {
			if strings.Contains(strings.ToLower(line), needle) {
				filtered = append(filtered, line)
			}
		}
		out = filtered
	}
	if lines > 0 && len(out) > lines {
		out = out[len(out)-lines:]
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

// jobLogChunkReadLimit asks the store for every chunk of a live job. Passing
// 0 would clamp the read to the store's default list size (200), which is the
// FIRST 200 chunks — the tail a failing build needs would be the part cut off.
const jobLogChunkReadLimit = 10000

// readJobLogText prefers the consolidated document (the durable copy written
// at finish) and falls back to the live chunks of a running job.
func readJobLogText(ctx context.Context, api jobAPI, cfg *config.Config, id string, segment int, grep string, lines int) (string, bool, string, error) {
	if id == "" {
		return "", false, "", errors.New("job log: empty job id")
	}
	j, err := api.GetJob(ctx, id)
	if err != nil {
		return "", false, "", fmt.Errorf("job log: %w", err)
	}
	final := j.FinalDocHash != ""
	var b strings.Builder
	var chunks []model.JobLogChunk
	liveCapped := false

	// readChunks appends live chunks to the output. One segment is read at a
	// time, so a chunk of an already-consolidated segment can never be picked
	// up by mistake.
	readChunks := func(segment int) error {
		got, cerr := api.ReadJobLogChunks(ctx, id, segment, jobLogChunkReadLimit)
		if cerr != nil {
			return cerr
		}
		if len(got) == jobLogChunkReadLimit {
			liveCapped = true
		}
		for _, chunk := range got {
			chunks = append(chunks, chunk)
			b.WriteString(chunk.Text)
		}
		return nil
	}
	readDocs := func(hashes []string) error {
		for _, hash := range hashes {
			doc, derr := api.GetDocByHash(ctx, hash)
			if derr != nil {
				return fmt.Errorf("read consolidated document %s: %w", hash, derr)
			}
			for _, s := range doc.Sections {
				b.WriteString(s.Text)
			}
		}
		return nil
	}

	// A long job is consolidated one document per segment. "The log" is all of
	// them in order; an explicit --segment picks one. LogDocHashes is indexed by
	// segment number (an empty entry means that segment was never consolidated),
	// so a gap in the middle is read from its chunks instead of shifting every
	// later segment by one.
	hashes := j.LogDocHashes
	if final && len(hashes) == 0 {
		hashes = []string{j.FinalDocHash}
	}
	segments := len(hashes)
	total := len(hashes)
	if j.LogSegments > total {
		total = j.LogSegments
	}
	var fromChunks []int

	readSegment := func(i int) error {
		if i < len(hashes) && hashes[i] != "" {
			return readDocs(hashes[i : i+1])
		}
		fromChunks = append(fromChunks, i)
		return readChunks(i)
	}

	if final {
		if segment >= 0 {
			switch {
			case segment < total:
				if derr := readSegment(segment); derr != nil {
					return "", true, "", fmt.Errorf("job log: %w", derr)
				}
			default:
				return "", true, fmt.Sprintf("segment %d does not exist: the job has %d segment(s) (0..%d)",
					segment, total, total-1), nil
			}
		} else {
			for i := 0; i < total; i++ {
				if derr := readSegment(i); derr != nil {
					return "", true, "", fmt.Errorf("job log: %w", derr)
				}
			}
		}
	} else {
		if cerr := readChunks(segment); cerr != nil {
			return "", false, "", fmt.Errorf("job log: %w", cerr)
		}
	}
	partialNote := ""
	if len(fromChunks) > 0 {
		partialNote = fmt.Sprintf("segment(s) %s were never consolidated; their text was read from live chunks, not durable documents",
			joinInts(fromChunks))
	}
	// A consolidated document may itself be shorter than its segment (the
	// head+tail store policy); without this note a reader would take the two
	// halves as the whole log.
	docTruncNote := ""
	if final && j.LogTruncated {
		docTruncNote = "a consolidated segment kept only its head and tail; the middle was dropped (log_truncated)"
	}
	text := b.String()

	// A live read is capped at jobLogChunkReadLimit chunks; when the store
	// returned exactly that many, the tail may have been cut silently. Say so
	// instead of pretending the text is complete.
	truncNote := ""
	if liveCapped {
		truncNote = jobLogTruncationNote()
	}
	combined := func(note string) string {
		for _, part := range []string{partialNote, docTruncNote, truncNote} {
			if part == "" {
				continue
			}
			if note != "" {
				note += "; "
			}
			note += part
		}
		return note
	}

	filtered := filterJobLogLines(text, grep, lines)
	if filtered != "" {
		return filtered, final, combined(""), nil
	}
	var bytes int64
	for _, chunk := range chunks {
		bytes += int64(len(chunk.Text))
	}
	note := jobLogNote(j, cfg, final, segments, chunks, bytes, grep, time.Now().UTC())
	return "", final, combined(note), nil
}

// joinInts renders segment numbers for a reader-facing note.
func joinInts(xs []int) string {
	parts := make([]string, len(xs))
	for i, v := range xs {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}

// jobLogNote explains an empty answer. Printing nothing reads as "the job wrote
// nothing", which is wrong in the most common early case: the live stream emits
// a chunk only once it holds a full chunk plus the redaction window, so a quiet
// job legitimately shows no lines for its first ~72 KiB. A grep that matches
// nothing is a different answer again, and must not be reported as an empty job.
func jobLogNote(j *model.Job, cfg *config.Config, final bool, segments int, chunks []model.JobLogChunk, bytes int64, grep string, now time.Time) string {
	if j == nil {
		return ""
	}
	state := j.EffectiveState(now)
	if grep != "" {
		if final {
			return fmt.Sprintf("no lines match %q in the consolidated output (%d segment(s)); try without --grep or read one segment with --segment",
				grep, segments)
		}
		return fmt.Sprintf("no lines match %q in %d chunk(s), %s streamed", grep, len(chunks), jobHumanBytes(bytes))
	}
	switch {
	case final:
		return fmt.Sprintf("the consolidated output is empty (%d segment(s))", segments)
	case len(chunks) == 0 && model.ActiveJobState(j.State):
		window := int64(0)
		if cfg != nil {
			window = cfg.JobRedactTailBytes
		}
		if window <= 0 {
			return fmt.Sprintf("no output yet: the job is %s; retry in a moment", state)
		}
		chunk := int64(job.DefaultStreamChunkBytes)
		return fmt.Sprintf("no output yet: live chunks start after %s (one %s chunk plus the %s redaction window, so a credential split across the boundary is seen whole); the job is %s, pulse %s ago — retry later, or read the log after it finishes",
			jobHumanBytes(chunk+window), jobHumanBytes(chunk), jobHumanBytes(window), state, jobHumanAge(j.HeartbeatAge(now)))
	case len(chunks) == 0:
		return fmt.Sprintf("no output was recorded: the job finished as %s without writing anything", state)
	default:
		return fmt.Sprintf("the streamed output is empty (%d chunk(s), %s)", len(chunks), jobHumanBytes(bytes))
	}
}

// jobLogTruncationNote explains that a live read was cut at the chunk cap. It
// is honest about the cut instead of silently dropping the tail (the store was
// asked for every chunk, but the reader only got the first cap-full).
func jobLogTruncationNote() string {
	return fmt.Sprintf("the live log is longer than %d chunks; only the first %d are shown (the tail may be missing)",
		jobLogChunkReadLimit, jobLogChunkReadLimit)
}

// jobHumanBytes renders a byte count for humans (KiB/MiB, one decimal).
func jobHumanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// jobHumanAge renders a pulse age without units noise.
func jobHumanAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// jobCancelResult is the cancel answer shared by the CLI and the MCP tool.
type jobCancelResult struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Forced  bool   `json:"forced,omitempty"`
	Message string `json:"message,omitempty"`
}

// cancelJob requests a cooperative cancel, or verifies and kills the process
// group with force. A failed verification kills nothing and returns the
// reason: the pid may now belong to an unrelated process.
func cancelJob(ctx context.Context, api jobAPI, id string, force bool) (jobCancelResult, error) {
	if strings.TrimSpace(id) == "" {
		return jobCancelResult{}, errors.New("job cancel: empty job id")
	}
	now := time.Now().UTC()
	if !force {
		j, err := api.RequestJobCancel(ctx, id)
		if err != nil {
			return jobCancelResult{}, fmt.Errorf("job cancel: %w", err)
		}
		state := j.EffectiveState(now)
		msg := "cancel requested; the worker terminates the process group on its next pulse"
		if state == model.JobLost {
			msg = "cancel requested, but the job is lost (its pulse stopped): the worker may be gone and may never read the flag"
		}
		return jobCancelResult{ID: id, State: string(state), Message: msg}, nil
	}
	j, err := api.GetJob(ctx, id)
	if err != nil {
		return jobCancelResult{}, fmt.Errorf("job cancel: %w", err)
	}
	if model.TerminalJobState(j.State) {
		return jobCancelResult{ID: id, State: string(j.State), Forced: true,
			Message: "already terminal; nothing to kill"}, nil
	}
	// The store is shared across hosts, but a pid is only meaningful on the
	// host that recorded it. Killing a pid on the wrong machine could hit an
	// unrelated process there.
	if j.Host != jobHost() {
		return jobCancelResult{}, fmt.Errorf("job cancel --force: the job runs on host %q, not this host (%q); a pid is only meaningful on the host that recorded it", j.Host, jobHost())
	}
	if err := job.Terminate(j, jobCancelGrace); err != nil {
		// A record whose pulse stopped has no process left to kill. Refusing
		// here would leave a phantom that holds a limiter slot and cannot be
		// cleared; closing the record is the honest action, and it touches no
		// process (verification already failed).
		if j.EffectiveState(now) == model.JobLost {
			if fin, ferr := api.FinishJob(ctx, id, client.JobFinish{
				State: model.JobFailed,
				Error: "lost: " + err.Error(),
				At:    time.Now().UTC(),
			}); ferr == nil {
				return jobCancelResult{ID: id, State: string(fin.State), Forced: true,
					Message: "no live process to kill; the stale record was closed as failed"}, nil
			}
		}
		return jobCancelResult{ID: id, State: string(j.EffectiveState(now))},
			fmt.Errorf("job cancel --force: %w (nothing was killed)", err)
	}
	latest, gerr := api.GetJob(ctx, id)
	if gerr != nil {
		return jobCancelResult{ID: id, State: string(j.EffectiveState(now)), Forced: true,
			Message: "process group verified and terminated, but the record could not be read back; check job status"}, nil
	}
	if model.ActiveJobState(latest.State) {
		fin, ferr := api.FinishJob(ctx, id, client.JobFinish{
			State: model.JobCancelled,
			Error: "canceled with --force",
			At:    time.Now().UTC(),
		})
		if ferr != nil {
			return jobCancelResult{ID: id, State: string(latest.EffectiveState(time.Now().UTC())), Forced: true,
				Message: "process group verified and terminated, but the terminal state could not be written; check job status"}, nil
		}
		latest = fin
	}
	return jobCancelResult{ID: id, State: string(latest.EffectiveState(time.Now().UTC())), Forced: true,
		Message: "process group verified and terminated"}, nil
}

func jobStartCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "start [flags] -- <cmd> [args...]",
		Short: "Start a detached job (store preflight before the command runs)",
		Long: `Start a command as a detached job. The record is written and read back
before the worker is spawned, so a store that does not accept writes refuses
the start instead of letting an unobservable command run.

The same command from the same (symlink-resolved) directory is idempotent
while it is active: the existing job id is returned and marked busy. Concurrency
limits are soft; exceeding one refuses the start unless --force is passed, and
the forced start is reported as over_limit. --force also starts a second copy
of an already active command instead of returning the existing id.

Exit status: 0 - a new job was created; normally the worker has already
confirmed running, but after a start-grace timeout the answer is
state: starting with a warning (read state, not the status alone); 2 - busy
(the identical command is already active, the id is printed, nothing was
started); 1 - the start failed (store unavailable, a refusal, a worker that
died before running, or a failed exec), with the reason on stderr, or in the
result block when the record was created. With
--wait the status is the job's own instead: its exit code, 0 for a clean
done, 1 for cancelled/lost and for a failed job without a usable code.
Ctrl-C/SIGTERM stops the wait (exit 130) and leaves the job running.

Put child flags after --, e.g. 'velruna job start -- go test ./...'.`,
		Args: cobra.MinimumNArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			if jobFlags.startTimeout < 0 {
				fatalErr(errors.New("--timeout must be 0 or greater"))
			}
			cfg, err := config.LoadConfig()
			if err != nil {
				fatalErr(err)
			}
			c, err := newClientFromConfig(cfg)
			if err != nil {
				fatalErr(err)
			}
			cwd := jobFlags.startCwd
			if cwd == "" {
				cwd, err = os.Getwd()
				if err != nil {
					fatalErr(fmt.Errorf("resolve working directory: %w", err))
				}
			}
			req := jobStartRequest{
				Argv:           args,
				Cwd:            cwd,
				Kind:           jobFlags.startKind,
				TimeoutSeconds: int(jobFlags.startTimeout / time.Second),
				Force:          jobFlags.startForce,
			}
			ctx := context.Background()
			res, err := startJob(ctx, c, cfg, req, spawnJobProcess)
			exitCode := jobStartExitCode(res, err)
			writeResult := func() {
				if !jobStartWritesStdout(res, err) {
					return
				}
				if jobFlags.startJSON {
					if werr := writeJobJSON(os.Stdout, res); werr != nil {
						fatalErr(werr)
					}
				} else if werr := writeJobStartResult(os.Stdout, res); werr != nil {
					fatalErr(werr)
				}
			}
			// A known dead start has nothing to poll; an unreadable outcome is
			// polled because the command may have run (see jobStartCanWait).
			if jobFlags.startWait && jobStartCanWait(res, err) {
				waitCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
				final, werr := awaitJobTerminal(waitCtx, c, res.ID)
				stop()
				if werr != nil {
					// The job already exists: hiding its id behind a bare
					// failure would invite the caller to start a duplicate.
					res.Warnings = append(res.Warnings, "wait failed: "+werr.Error())
					writeResult()
					if errors.Is(werr, context.Canceled) {
						_, _ = io.WriteString(os.Stderr, "wait interrupted; the job "+res.ID+" keeps running in the background\n")
						os.Exit(130)
					}
					fatalErr(werr)
				}
				startAt := res
				res = jobStartResultOf(final, time.Now().UTC())
				res.Deduped = startAt.Deduped
				res.Busy = startAt.Busy
				res.Waited = true
				// Start-time diagnostics ("check job status") are noise once the
				// final state is known; the over-limit warning still matters.
				if startAt.OverLimit {
					res.OverLimit = true
					res.Warnings = startAt.Warnings
				}
				exitCode = jobTerminalExitCode(final)
			}
			writeResult()
			if err != nil {
				fatalErr(err)
			}
			if exitCode != 0 {
				os.Exit(exitCode)
			}
		},
	}
	cmd.Flags().StringVar(&jobFlags.startKind, "kind", string(model.JobLimiterExec),
		"limiter class: exec or fetch")
	cmd.Flags().DurationVar(&jobFlags.startTimeout, "timeout", jobDefaultTimeout,
		"kill the job after this long (0 = the configured default)")
	cmd.Flags().StringVar(&jobFlags.startCwd, "cwd", "",
		"working directory of the command (default: current directory)")
	cmd.Flags().BoolVar(&jobFlags.startForce, "force", false,
		"start even when a soft concurrency limit is exceeded (over_limit only then), and start a second copy of an already active command")
	cmd.Flags().BoolVar(&jobFlags.startWait, "wait", false,
		"wait until the job is terminal or turns lost, then exit with its own code (a busy answer waits for the active job)")
	cmd.Flags().BoolVar(&jobFlags.startJSON, "json", false,
		"print the result as JSON")
	return cmd
}

func jobStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status [ids...] [--all] [--json] [--wait DURATION]",
		Short: "Show job state, pulse age and outcome",
		Long: `Show one or more jobs. Without ids, active and stale jobs are listed; --all
lists every stored job (newest first). The state is the EFFECTIVE one: a pulse
that stopped for six intervals renders as lost, and the stored state is shown
beside it.

--wait polls until every requested job is terminal. The budget is shared by the
whole call and may not exceed 30s (MCP clients time a tool call out at 60s).`,
		Args: cobra.ArbitraryArgs,
		Run: func(cmd *cobra.Command, args []string) {
			if jobFlags.statusWait < 0 {
				fatalErr(errors.New("--wait must be 0 or greater"))
			}
			if jobFlags.statusWait > jobWaitMax {
				fatalErr(fmt.Errorf("--wait %s exceeds the %s budget per call", jobFlags.statusWait, jobWaitMax))
			}
			cfg, err := config.LoadConfig()
			if err != nil {
				fatalErr(err)
			}
			c, err := newClientFromConfig(cfg)
			if err != nil {
				fatalErr(err)
			}
			ctx := context.Background()
			views, err := loadJobViews(ctx, c, args, jobFlags.statusAll)
			if err != nil {
				fatalErr(err)
			}
			if jobFlags.statusWait > 0 {
				views, err = waitForJobViews(ctx, c, args, jobFlags.statusAll, jobFlags.statusWait)
				if err != nil {
					fatalErr(err)
				}
			}
			if jobFlags.statusJSON {
				if werr := writeJobJSON(os.Stdout, jobStatusOutput{Jobs: views, Count: len(views)}); werr != nil {
					fatalErr(werr)
				}
				return
			}
			if werr := writeJobStatuses(os.Stdout, views); werr != nil {
				fatalErr(werr)
			}
		},
	}
	cmd.Flags().BoolVar(&jobFlags.statusAll, "all", false,
		"list every stored job, not only active/stale ones")
	cmd.Flags().BoolVar(&jobFlags.statusJSON, "json", false,
		"print the result as JSON")
	cmd.Flags().DurationVar(&jobFlags.statusWait, "wait", 0,
		"poll until the jobs are terminal (whole-call budget, max 30s)")
	return cmd
}

func jobLogCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "log <id> [--grep S] [--lines N] [--segment N]",
		Short: "Print a job's captured output",
		Long: `Print the output of a finished job from its consolidated document, or the
live chunks of a running job. --grep filters lines case-insensitively before
the tail is taken, so --lines counts matching lines.

A running job may show nothing yet: the live stream holds back a redaction
window (job_redact_tail_bytes, 8 KiB by default) so a credential split across
a chunk boundary is still caught. The command says so explicitly instead of
printing silence; the text appears once that much output was produced, and the
consolidated document is complete the moment the job finishes.`,
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			if jobFlags.logLines < 0 {
				fatalErr(errors.New("--lines must be 0 or greater (0 = all lines)"))
			}
			if jobFlags.logSegment < -1 {
				fatalErr(errors.New("--segment must be -1 (all) or a segment number"))
			}
			cfg, err := config.LoadConfig()
			if err != nil {
				fatalErr(err)
			}
			c, err := newClientFromConfig(cfg)
			if err != nil {
				fatalErr(err)
			}
			text, _, note, err := readJobLogText(context.Background(), c, cfg, args[0],
				jobFlags.logSegment, jobFlags.logGrep, jobFlags.logLines)
			if err != nil {
				fatalErr(err)
			}
			// The note explains an empty answer, or (for a truncated live
			// read) an answer whose tail was cut. Show it in both cases.
			if note != "" {
				if text != "" {
					text += note + "\n"
				} else {
					text = note + "\n"
				}
			}
			if _, err := io.WriteString(os.Stdout, text); err != nil {
				fatalErr(err)
			}
		},
	}
	cmd.Flags().StringVar(&jobFlags.logGrep, "grep", "",
		"only lines containing this text (case-insensitive)")
	cmd.Flags().IntVar(&jobFlags.logLines, "lines", jobDefaultLogLines,
		"print only the last N (matching) lines; 0 = all")
	cmd.Flags().IntVar(&jobFlags.logSegment, "segment", -1,
		"read one segment (-1 = all): a live one while the job runs, a consolidated one afterwards")
	return cmd
}

func jobCancelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cancel <id> [--force]",
		Short: "Request cancellation of a job",
		Long: `Without --force, set the cancel flag: the worker reads it on its next pulse
and terminates the command's process group (this is the way to stop a job on a
platform where --force cannot verify a pid). With --force, verify the recorded
pid (pid, start time and command-line prefix) and terminate the group from this
process; a record from another host, a mismatched pid or command line, or a
platform that cannot expose them is refused and nothing is killed. A forced
cancel on a lost record closes it as failed.`,
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			cfg, err := config.LoadConfig()
			if err != nil {
				fatalErr(err)
			}
			c, err := newClientFromConfig(cfg)
			if err != nil {
				fatalErr(err)
			}
			res, err := cancelJob(context.Background(), c, args[0], jobFlags.cancelForce)
			if err != nil {
				fatalErr(err)
			}
			if _, werr := io.WriteString(os.Stdout, fmt.Sprintf("%s: %s\n", res.ID, res.Message)); werr != nil {
				fatalErr(werr)
			}
		},
	}
	cmd.Flags().BoolVar(&jobFlags.cancelForce, "force", false,
		"verify the recorded pid/start time/command line and kill the process group")
	return cmd
}

// jobGCCmd removes what is safe to remove: terminal job records past their
// retention and old log-chunk indices. The rules that keep GC harmless live in
// internal/job.Sweep and the store methods it calls — active and stale records
// are never candidates, and a log index is only dropped when every job in it
// has a consolidated document (an index holding an unfinished or unconsolidated
// job's chunks is the only copy of that output, so it is skipped).
func jobGCCmd() *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "gc [--dry-run]",
		Short: "Delete terminal job records and old job-log indices",
		Long: `Delete job records that finished more than job_keep_days ago, and job-log
chunk indices older than job_log_keep_days.

Only terminal jobs (done, failed, cancelled) are ever removed: a running or
stale record is the journal of work in flight, not garbage. A log index is
skipped while it still holds chunks of an active job, or of a terminal job with
no consolidated document: those chunks are the only copy of that output. Zero
for either retention knob disables that half.`,
		Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			cfg, err := config.LoadConfig()
			if err != nil {
				fatalErr(err)
			}
			c, err := newClientFromConfig(cfg)
			if err != nil {
				fatalErr(err)
			}
			report, err := job.Sweep(context.Background(), c, cfg, time.Now().UTC(), dryRun)
			if err != nil {
				fatalErr(err)
			}
			verb := "deleted"
			if dryRun {
				verb = "would delete"
			}
			fmt.Printf("%s %d job record(s), %d log index(es)\n", verb, len(report.Jobs), len(report.LogIndices))
			for _, id := range report.Jobs {
				fmt.Printf("  job %s\n", id)
			}
			for _, name := range report.LogIndices {
				fmt.Printf("  index %s\n", name)
			}
			if len(report.LogIndicesSkipped) > 0 {
				fmt.Printf("kept %d log index(es): their chunks are the only copy of an unfinished or unconsolidated job's output\n",
					len(report.LogIndicesSkipped))
				for _, name := range report.LogIndicesSkipped {
					fmt.Printf("  kept %s\n", name)
				}
			}
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show the plan without deleting anything")
	return cmd
}

// writeJobJSON prints one answer as indented JSON.
func writeJobJSON(w io.Writer, v interface{}) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = w.Write(raw)
	return err
}

func writeJobStartResult(w io.Writer, res jobStartResult) error {
	var b strings.Builder
	if res.ID != "" {
		fmt.Fprintf(&b, "id: %s\n", res.ID)
	}
	fmt.Fprintf(&b, "state: %s\n", res.State)
	if res.Kind != "" {
		fmt.Fprintf(&b, "kind: %s\n", res.Kind)
	}
	if res.Host != "" {
		fmt.Fprintf(&b, "host: %s\n", res.Host)
	}
	if res.Cwd != "" {
		fmt.Fprintf(&b, "cwd: %s\n", res.Cwd)
	}
	if res.Deduped {
		if res.Waited {
			b.WriteString("deduplicated: true (waited for the already active job; nothing new was started)\n")
		} else {
			b.WriteString("deduplicated: true (the same command is already active; nothing was started; use --wait or --force)\n")
		}
	}
	if res.Waited {
		b.WriteString("waited: true (the job reached a terminal state)\n")
	}
	if res.StoredState != "" && res.StoredState != res.State {
		fmt.Fprintf(&b, "stored_state: %s\n", res.StoredState)
	}
	if res.Masked > 0 {
		noun := "entries"
		if res.Masked == 1 {
			noun = "entry"
		}
		fmt.Fprintf(&b, "masked: %d argv %s redacted (the stored command line is not re-runnable)\n", res.Masked, noun)
	}
	if res.OverLimit {
		b.WriteString("over_limit: true\n")
	}
	for _, warning := range res.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", warning)
	}
	if res.Error != "" {
		fmt.Fprintf(&b, "error: %s\n", res.Error)
	}
	if res.ExitCode != nil {
		fmt.Fprintf(&b, "exit_code: %d\n", *res.ExitCode)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writeJobStatuses(w io.Writer, views []jobStatusView) error {
	if len(views) == 0 {
		_, err := io.WriteString(w, "no active jobs\n")
		return err
	}
	var b strings.Builder
	for i, v := range views {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "id: %s\n", v.ID)
		b.WriteString("state: ")
		b.WriteString(v.State)
		if v.StoredState != "" && v.StoredState != v.State {
			fmt.Fprintf(&b, " (stored: %s)", v.StoredState)
		}
		b.WriteByte('\n')
		if v.Kind != "" || v.Host != "" {
			b.WriteString("kind: ")
			b.WriteString(v.Kind)
			if v.Host != "" {
				b.WriteString("  host: ")
				b.WriteString(v.Host)
			}
			b.WriteByte('\n')
		}
		if v.Cwd != "" {
			fmt.Fprintf(&b, "cwd: %s\n", v.Cwd)
		}
		if len(v.Argv) > 0 {
			fmt.Fprintf(&b, "command: %s\n", strings.Join(v.Argv, " "))
		}
		if v.NoPulse {
			b.WriteString("heartbeat: no pulse yet\n")
		} else if v.HeartbeatAgeS != nil {
			fmt.Fprintf(&b, "heartbeat: %s ago\n", (time.Duration(*v.HeartbeatAgeS) * time.Second).String())
		}
		if v.State == string(model.JobLost) {
			age := "an unknown time"
			if v.HeartbeatAgeS != nil {
				age = (time.Duration(*v.HeartbeatAgeS) * time.Second).String()
			}
			fmt.Fprintf(&b, "pulse not refreshed for %s; the worker may be gone\n", age)
		}
		if v.StartedAt != "" {
			fmt.Fprintf(&b, "started: %s\n", v.StartedAt)
		}
		if v.FinishedAt != "" {
			fmt.Fprintf(&b, "finished: %s\n", v.FinishedAt)
		}
		if v.ExitCode != nil {
			fmt.Fprintf(&b, "exit_code: %d\n", *v.ExitCode)
		}
		if v.DocHash != "" {
			fmt.Fprintf(&b, "doc_hash: %s\n", v.DocHash)
		}
		if v.DroppedChars > 0 {
			fmt.Fprintf(&b, "dropped_chars: %d (the log hit its size cap)\n", v.DroppedChars)
		}
		if v.StreamErrors > 0 {
			fmt.Fprintf(&b, "stream_errors: %d (live chunks the store rejected; the log has gaps)\n", v.StreamErrors)
		}
		if v.LogTruncated {
			b.WriteString("log_truncated: true (consolidation kept the head and tail, dropped the middle)\n")
		}
		if v.CancelRequested {
			b.WriteString("cancel_requested: true\n")
		}
		if v.Error != "" {
			fmt.Fprintf(&b, "error: %s\n", v.Error)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
