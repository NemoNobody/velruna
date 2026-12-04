package model

import "time"

// JobState is the lifecycle state of one async job.
//
// The state machine deliberately has fewer edges than the workset one: a job
// is a process, not a task somebody may re-open. `starting` is written by the
// parent before it spawns the worker (and read back as the preflight proof
// that the store accepts writes), `running` is written by the worker BEFORE it
// executes the command, and the three terminal states are written by the
// worker on the way out. Nothing else moves.
//
// JobLost is never stored: readers derive it from a `starting`/`running`
// record whose heartbeat stopped. Keeping it out of the document means a
// resurrected store cannot fake "this job is lost" forever, and a stale reader
// cannot overwrite a live job's state.
type JobState string

const (
	JobStarting  JobState = "starting"
	JobRunning   JobState = "running"
	JobDone      JobState = "done"
	JobFailed    JobState = "failed"
	JobCancelled JobState = "cancelled"

	// JobLost is a derived, never-stored state: the record says
	// starting/running but the pulse stopped. See EffectiveState.
	JobLost JobState = "lost"
)

// JobLimiter names the concurrency class a job is counted in.
type JobLimiter string

const (
	JobLimiterExec  JobLimiter = "exec"
	JobLimiterFetch JobLimiter = "fetch"
)

// ValidJobLimiter reports whether l names a known limiter class.
func ValidJobLimiter(l JobLimiter) bool {
	return l == JobLimiterExec || l == JobLimiterFetch
}

// ValidJobState reports whether s is a state this binary stores.
func ValidJobState(s JobState) bool {
	switch s {
	case JobStarting, JobRunning, JobDone, JobFailed, JobCancelled:
		return true
	}
	return false
}

// TerminalJobState reports whether s is an end state. Only these may be
// garbage-collected: an unfinished job is the journal of work in flight.
func TerminalJobState(s JobState) bool {
	switch s {
	case JobDone, JobFailed, JobCancelled:
		return true
	}
	return false
}

// ActiveJobState reports whether s counts towards concurrency limits.
func ActiveJobState(s JobState) bool {
	return s == JobStarting || s == JobRunning
}

// Liveness thresholds. The pulse is the only liveness signal: there is no
// /proc probe and no host-side checker, so the same rules hold on Linux,
// macOS and Windows.
const (
	// DefaultJobHeartbeatInterval is used when a document carries no
	// interval (older records, hand-built fixtures).
	DefaultJobHeartbeatInterval = 5 * time.Second

	// JobStaleFactor: a job is stale after this many missed pulses.
	JobStaleFactor = 6

	// JobOrphanAfter is when a stale job stops looking like "the link is
	// down" and starts looking like "nobody will come back for it".
	JobOrphanAfter = 5 * time.Minute

	// JobStartingTimeout is how long a `starting` record may exist without
	// a pulse before it is declared never-run. The worker writes `running`
	// before it executes anything, so a starting record that never pulsed
	// never ran a command.
	JobStartingTimeout = 60 * time.Second
)

// heartbeatInterval is the interval the record declares, with the default
// applied for records written before the field existed.
func (j *Job) heartbeatInterval() time.Duration {
	if j.HeartbeatInterval > 0 {
		return time.Duration(j.HeartbeatInterval) * time.Second
	}
	return DefaultJobHeartbeatInterval
}

// HeartbeatIntervalOrDefault exposes the effective pulse interval.
func (j *Job) HeartbeatIntervalOrDefault() time.Duration { return j.heartbeatInterval() }

// HeartbeatAge is how long ago the pulse was last refreshed. A zero pulse
// (the record was never started, or the field is absent) reports MaxInt64-ish
// behavior through `since` being zero: callers compare it against thresholds,
// so returning a large age is the honest answer.
func (j *Job) HeartbeatAge(now time.Time) time.Duration {
	if j.HeartbeatAt.IsZero() {
		return time.Duration(1<<63 - 1)
	}
	return now.Sub(j.HeartbeatAt)
}

// Stale reports whether the pulse stopped long enough that the job must not
// be reported as alive.
func (j *Job) Stale(now time.Time) bool {
	return j.HeartbeatAge(now) > time.Duration(JobStaleFactor)*j.heartbeatInterval()
}

// Orphan reports whether a stale job has been silent long enough to be
// considered abandoned rather than merely unreachable.
func (j *Job) Orphan(now time.Time) bool {
	return j.HeartbeatAge(now) > JobOrphanAfter && j.Stale(now)
}

// NeverStarted reports whether a `starting` record never got a pulse: by the
// write order invariant (running before exec) it means no command ran.
func (j *Job) NeverStarted(now time.Time) bool {
	return j.State == JobStarting && now.Sub(j.CreatedAt) > JobStartingTimeout && j.HeartbeatAt.IsZero()
}

// EffectiveState is the state a reader should show. It maps a stale
// active record to JobLost, and leaves terminal states alone: a done job whose
// pulse stopped hours ago is still done.
func (j *Job) EffectiveState(now time.Time) JobState {
	if !ActiveJobState(j.State) {
		return j.State
	}
	if j.State == JobStarting && j.HeartbeatAt.IsZero() {
		if j.NeverStarted(now) {
			return JobLost
		}
		// Freshly created: the parent is still in its start grace.
		return j.State
	}
	if j.Stale(now) {
		return JobLost
	}
	return j.State
}

// LogConsolidated reports whether every closed segment of the job has a durable
// consolidated document, so the live chunks are redundant and safe to garbage-
// collect. LogSegments counts the closed segments (a segment is only closed
// once it has output); LogDocHashes has one entry per closed segment, in
// segment order, and an empty entry marks a segment whose consolidation failed.
// Such a segment's chunks are still the only copy of its output.
func (j *Job) LogConsolidated() bool {
	if j.LogSegments > 0 {
		if len(j.LogDocHashes) < j.LogSegments {
			return false
		}
		for i := 0; i < j.LogSegments; i++ {
			if j.LogDocHashes[i] == "" {
				return false
			}
		}
		return true
	}
	// No per-segment layout was recorded (an older record, or a job that wrote
	// nothing): a single-segment job is consolidated iff its final document was
	// written.
	if j.FinalDocHash != "" {
		return true
	}
	// Nothing was captured and nothing failed: there is no chunk to protect.
	// Only the worker can vouch for that (LogFinal); a record closed by a
	// forced cancel has zeroed counters that prove nothing.
	return j.LogFinal && j.LogBytes == 0 && j.StreamErrors == 0
}

// Job is one async job record (one document in the jobs index).
//
// Argv holds the REDACTED command line: the raw one never reaches the store,
// it travels to the worker over stdin (see internal/job.Spec). Masked counts
// how many argv entries were redacted, so a reader knows the stored line is
// not re-runnable.
//
// PidStartTime and CmdPrefix exist for `job cancel --force`: killing a pid
// that the OS reused for an unrelated process would be worse than not
// canceling at all.
type Job struct {
	ID        string   `json:"job_id"`
	KeyHash   string   `json:"key_hash"`
	Cwd       string   `json:"cwd"`
	Argv      []string `json:"argv"`
	Masked    int      `json:"masked,omitempty"`
	CmdPrefix []string `json:"cmd_prefix,omitempty"`

	State   JobState   `json:"state"`
	Limiter JobLimiter `json:"limiter"`

	Host         string `json:"host"`
	Pid          int    `json:"pid,omitempty"`
	PidStartTime uint64 `json:"pid_start_time,omitempty"`

	HeartbeatAt       time.Time `json:"heartbeat_at,omitempty"`
	HeartbeatInterval int       `json:"heartbeat_interval,omitempty"`

	CancelRequested bool `json:"cancel_requested,omitempty"`

	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Error      string     `json:"error,omitempty"`
	TimedOut   bool       `json:"timed_out,omitempty"`

	LogSegments  int   `json:"log_segments,omitempty"`
	LogBytes     int64 `json:"log_bytes,omitempty"`
	DroppedChars int64 `json:"dropped_chars,omitempty"`
	// LogFinal records that the WORKER wrote the counters below: it is the only
	// writer that knows how much it captured. A terminal record closed by
	// someone else (a forced cancel of a lost job) leaves it false, so a reader
	// cannot mistake zeroed counters for "this job wrote nothing".
	LogFinal bool `json:"log_final,omitempty"`
	// StreamErrors counts live-chunk appends the store rejected for good. The
	// bytes behind them are missing from the log, so a reader must see the gap
	// as a number instead of trusting log_bytes.
	StreamErrors int `json:"stream_errors,omitempty"`
	// LogTruncated reports that consolidation kept the head and tail of a
	// segment and dropped its middle (the stored document is shorter than the
	// captured stream).
	LogTruncated bool `json:"log_truncated,omitempty"`
	// LogDocHashes has one entry per closed segment, in segment order; an empty
	// entry marks a segment whose consolidation failed (its chunks are the only
	// copy of that output). FinalDocHash is the last non-empty entry.
	LogDocHashes []string `json:"log_doc_hashes,omitempty"`
	FinalDocHash string   `json:"final_doc_hash,omitempty"`

	// OverLimit records that the job was started past a soft concurrency limit
	// with an explicit override. It is kept in the record so `job status` shows
	// the override later instead of hiding it in one call's output.
	OverLimit bool `json:"over_limit,omitempty"`

	SchemaV int `json:"schema_v"`
}

// JobLogChunk is one live-output chunk of a running job. Seq is monotonic per
// job and assigned by the worker (not by OpenSearch), so readers can order and
// detect gaps without trusting index internals.
type JobLogChunk struct {
	JobID   string    `json:"job_id"`
	Segment int       `json:"segment"`
	Seq     int       `json:"seq"`
	Text    string    `json:"text"`
	TS      time.Time `json:"ts"`
}
