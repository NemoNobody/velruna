package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/NemoNobody/velruna/internal/model"

	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
)

// Job lifecycle errors. They are distinct because the edges answer them
// differently: a conflict means "re-read and retry", a finished job means
// "nothing to cancel", an unwritable store means "do not start anything".
var (
	// ErrJobNotFound is a job id that names no document.
	ErrJobNotFound = errors.New("job not found")

	// ErrJobConflict reports a CAS failure: another writer changed the job
	// between this call's read and its conditional write.
	ErrJobConflict = errors.New("job changed under this write")

	// ErrJobFinished reports an operation on a terminal job.
	ErrJobFinished = errors.New("job already finished")

	// ErrJobStoreUnwritable reports that the preflight could not prove the
	// store accepts and returns job records. The caller must NOT spawn a
	// worker: a job nobody can observe is worse than no job.
	ErrJobStoreUnwritable = errors.New("job store is not writable")
)

// jobRetries covers a burst of concurrent writers. The routines here are
// idempotent (heartbeat, cancel flag, finish), so retrying is always safe.
const jobRetries = 3

// finishJobRetries is larger than jobRetries on purpose: the terminal write
// races the in-flight heartbeat, so a finish is the write most likely to lose a
// burst of CAS races. Losing it leaves a job that already exited stuck in
// `running` until its pulse ages out.
const finishJobRetries = 6

// CreateJob writes the `starting` record and proves it is readable.
//
// This is the preflight the whole design hangs on: a job must not begin
// executing before its record exists in the store, and the only honest proof
// that the store will accept the writes the worker depends on is a write
// followed by a read-back through the same path.
func (c *Client) CreateJob(ctx context.Context, job *model.Job) error {
	switch {
	case job == nil:
		return contractErrorf("create job: nil record")
	case job.ID == "":
		return contractErrorf("create job: empty job id")
	case job.State != model.JobStarting:
		return contractErrorf("create job: state must be %q, got %q", model.JobStarting, job.State)
	case !model.ValidJobLimiter(job.Limiter):
		return contractErrorf("create job: unknown limiter %q", job.Limiter)
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = time.Now().UTC()
	}
	if job.SchemaV == 0 {
		job.SchemaV = jobsSchemaVersion
	}

	body, _ := json.Marshal(job)
	_, err := c.api.Index(ctx, opensearchapi.IndexReq{
		Index:      c.jobsIndex(),
		DocumentID: job.ID,
		Body:       bytes.NewReader(body),
		Params: opensearchapi.IndexParams{
			Refresh: "wait_for",
			OpType:  "create",
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrJobStoreUnwritable, wrapWriteError("create job", err))
	}

	got, rerr := c.GetJob(ctx, job.ID)
	if rerr != nil {
		return fmt.Errorf("%w: the job record was accepted but is not readable back: %v", ErrJobStoreUnwritable, rerr)
	}
	if got.State != model.JobStarting {
		return fmt.Errorf("%w: read-back sees state %q instead of %q", ErrJobStoreUnwritable, got.State, model.JobStarting)
	}
	return nil
}

// GetJob reads one job by id.
func (c *Client) GetJob(ctx context.Context, id string) (*model.Job, error) {
	job, _, _, err := c.getJobVersion(ctx, id)
	return job, err
}

// getJobVersion reads one job with the version pair a CAS write needs.
func (c *Client) getJobVersion(ctx context.Context, id string) (*model.Job, int, int, error) {
	resp, err := c.api.Document.Get(ctx, opensearchapi.DocumentGetReq{
		Index:      c.jobsIndex(),
		DocumentID: id,
	})
	if err != nil {
		if isNotFound(err) {
			return nil, 0, 0, fmt.Errorf("%w: %q", ErrJobNotFound, id)
		}
		return nil, 0, 0, fmt.Errorf("get job: %w", err)
	}
	if !resp.Found {
		return nil, 0, 0, fmt.Errorf("%w: %q", ErrJobNotFound, id)
	}
	var job model.Job
	if err := json.Unmarshal(resp.Source, &job); err != nil {
		return nil, 0, 0, fmt.Errorf("get job: decode %q: %w", id, err)
	}
	if job.ID == "" {
		job.ID = id
	}
	return &job, resp.SeqNo, resp.PrimaryTerm, nil
}

// putJobCAS writes the whole job document back, conditioned on the version
// pair from the read that produced it. A zero pair is a caller bug, not a
// licence to write unconditionally.
func (c *Client) putJobCAS(ctx context.Context, job *model.Job, seqNo, primaryTerm int, op string) error {
	if seqNo == 0 && primaryTerm == 0 {
		return fmt.Errorf("%s: internal: missing version pair for job %q: refusing an unconditional write", op, job.ID)
	}
	body, _ := json.Marshal(job)
	_, err := c.api.Index(ctx, opensearchapi.IndexReq{
		Index:      c.jobsIndex(),
		DocumentID: job.ID,
		Body:       bytes.NewReader(body),
		Params: opensearchapi.IndexParams{
			Refresh:       "wait_for",
			IfSeqNo:       &seqNo,
			IfPrimaryTerm: &primaryTerm,
		},
	})
	if err != nil {
		if isVersionConflict(err) {
			return fmt.Errorf("%w: %s %q", ErrJobConflict, op, job.ID)
		}
		return wrapWriteError(op, err)
	}
	return nil
}

// MarkJobRunning records the worker's first act: it is written BEFORE the
// command executes, which is what makes "ran without a record" impossible.
func (c *Client) MarkJobRunning(ctx context.Context, id string, pid int, pidStartTime uint64, at time.Time) (*model.Job, error) {
	if pid <= 0 {
		return nil, contractErrorf("mark job running: pid must be positive, got %d", pid)
	}
	var lastErr error
	for attempt := 0; attempt <= jobRetries; attempt++ {
		job, seqNo, primaryTerm, err := c.getJobVersion(ctx, id)
		if err != nil {
			return nil, err
		}
		if job.State != model.JobStarting {
			return nil, fmt.Errorf("%w: %s is %q, not %q", ErrJobFinished, id, job.State, model.JobStarting)
		}
		job.State = model.JobRunning
		job.Pid = pid
		job.PidStartTime = pidStartTime
		job.StartedAt = jobTimePtr(at)
		job.HeartbeatAt = at
		if err := c.putJobCAS(ctx, job, seqNo, primaryTerm, "mark job running"); err != nil {
			lastErr = err
			if errors.Is(err, ErrJobConflict) {
				continue
			}
			return nil, err
		}
		return job, nil
	}
	return nil, fmt.Errorf("%w: mark job running %s after %d attempts", lastErr, id, jobRetries)
}

// HeartbeatJob refreshes the pulse and returns the fresh record, so the worker
// also learns about a cancel request placed from any session or host.
func (c *Client) HeartbeatJob(ctx context.Context, id string, at time.Time) (*model.Job, error) {
	return c.updateJob(ctx, id, "job heartbeat", jobRetries, func(job *model.Job) error {
		if !model.ActiveJobState(job.State) {
			return fmt.Errorf("%w: heartbeat on %q job %s", ErrJobFinished, job.State, id)
		}
		job.HeartbeatAt = at
		return nil
	})
}

// RequestJobCancel sets the desired-state flag. The worker owns the kill: it
// sees the flag on its next pulse and terminates the process group, then
// records the terminal state. A cancel racing completion is resolved by the
// single-writer rule in FinishJob.
func (c *Client) RequestJobCancel(ctx context.Context, id string) (*model.Job, error) {
	return c.updateJob(ctx, id, "request job cancel", jobRetries, func(job *model.Job) error {
		if model.TerminalJobState(job.State) {
			return fmt.Errorf("%w: job %s is already %q", ErrJobFinished, id, job.State)
		}
		job.CancelRequested = true
		return nil
	})
}

// JobFinish is the terminal outcome of one job. It is a struct rather than a
// widening positional argument list: the worker reports several independent
// counters, and a future field must not force every caller to re-read the
// argument order.
//
// LogDocHashes has one entry per closed segment, indexed by segment number,
// with an empty string marking a segment whose consolidation failed (its chunks
// are the only copy of that output). FinalDocHash is the last non-empty entry
// (empty output has none); the reader maps segment -> document by index, so a
// compacted list would mis-address every segment after a gap.
type JobFinish struct {
	State    model.JobState
	ExitCode *int
	Error    string
	// StatsKnown says this caller is the worker and the log counters below are
	// its own measurement. A caller that does not know them (a forced cancel)
	// leaves it false: the counters already in the record are then preserved
	// and the record is not mistaken for a job that wrote nothing.
	StatsKnown   bool
	FinalDocHash string
	LogSegments  int
	LogBytes     int64
	DroppedChars int64
	StreamErrors int
	LogTruncated bool
	LogDocHashes []string
	TimedOut     bool
	At           time.Time
}

// FinishJob writes the terminal state and the I/O counters. It is the worker's
// last write, and it resolves the cancel/complete race in one place: a
// completion that found the cancel flag set becomes `cancelled`, never `done`.
func (c *Client) FinishJob(ctx context.Context, id string, f JobFinish) (*model.Job, error) {
	if !model.TerminalJobState(f.State) {
		return nil, contractErrorf("finish job: %q is not a terminal state", f.State)
	}
	return c.updateJob(ctx, id, "finish job", finishJobRetries, func(job *model.Job) error {
		if model.TerminalJobState(job.State) {
			// Idempotent: a retried finish must not rewrite a terminal record.
			return errJobAlreadyTerminal
		}
		state := f.State
		if state == model.JobDone && job.CancelRequested {
			state = model.JobCancelled
		}
		job.State = state
		job.ExitCode = f.ExitCode
		job.Error = f.Error
		job.TimedOut = f.TimedOut
		if f.StatsKnown {
			// The worker's own measurement: replace whatever an older (or
			// foreign) finish left behind.
			job.LogFinal = true
			job.FinalDocHash = f.FinalDocHash
			job.LogSegments = f.LogSegments
			job.LogBytes = f.LogBytes
			job.DroppedChars = f.DroppedChars
			job.StreamErrors = f.StreamErrors
			job.LogTruncated = f.LogTruncated
			job.LogDocHashes = f.LogDocHashes
		}
		job.FinishedAt = jobTimePtr(f.At)
		job.HeartbeatAt = f.At
		return nil
	})
}

// errJobAlreadyTerminal is the updateJob sentinel for "nothing to change".
var errJobAlreadyTerminal = errors.New("job already terminal")

// updateJob is the CAS retry loop shared by the idempotent mutators. retries
// bounds the loop: most writers pass jobRetries, finish passes more because it
// races the pulse.
func (c *Client) updateJob(ctx context.Context, id, op string, retries int, mutate func(*model.Job) error) (*model.Job, error) {
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		job, seqNo, primaryTerm, err := c.getJobVersion(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := mutate(job); err != nil {
			if errors.Is(err, errJobAlreadyTerminal) {
				return job, nil
			}
			return nil, err
		}
		if err := c.putJobCAS(ctx, job, seqNo, primaryTerm, op); err != nil {
			lastErr = err
			if errors.Is(err, ErrJobConflict) {
				continue
			}
			return nil, err
		}
		return job, nil
	}
	return nil, fmt.Errorf("%w: %s %s after %d attempts", lastErr, op, id, retries)
}

// JobFilter narrows a listing.
type JobFilter struct {
	States  []model.JobState
	Limiter model.JobLimiter
	Host    string
	Limit   int
}

// ListJobs returns jobs matching the filter, newest first.
func (c *Client) ListJobs(ctx context.Context, f JobFilter) ([]*model.Job, error) {
	body := buildListJobsBody(f)
	data, _ := json.Marshal(body)
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.jobsIndex()},
		Body:    bytes.NewReader(data),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	out := make([]*model.Job, 0, len(resp.Hits.Hits))
	for _, hit := range resp.Hits.Hits {
		var job model.Job
		if err := json.Unmarshal(hit.Source, &job); err != nil {
			return nil, fmt.Errorf("list jobs: decode hit: %w", err)
		}
		if job.ID == "" {
			job.ID = hit.ID
		}
		out = append(out, &job)
	}
	return out, nil
}

func buildListJobsBody(f JobFilter) map[string]interface{} {
	limit := f.Limit
	if limit <= 0 || limit > jobListSizeCap {
		limit = jobListSizeCap
	}
	filters := make([]map[string]interface{}, 0, 3)
	if len(f.States) > 0 {
		states := make([]string, 0, len(f.States))
		for _, s := range f.States {
			states = append(states, string(s))
		}
		filters = append(filters, map[string]interface{}{"terms": map[string]interface{}{"state": states}})
	}
	if f.Limiter != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"limiter": string(f.Limiter)}})
	}
	if f.Host != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"host": f.Host}})
	}
	body := map[string]interface{}{
		"sort": []map[string]interface{}{
			{"created_at": map[string]interface{}{"order": "desc", "missing": "_last"}},
			{"job_id": map[string]interface{}{"order": "asc"}},
		},
		"size": limit,
	}
	if len(filters) > 0 {
		body["query"] = map[string]interface{}{
			"bool": map[string]interface{}{"filter": filters},
		}
	}
	return body
}

// activeJobScanCap bounds the active-job scan both liveness readers do. Soft
// limits are single digits, so a store with more active rows than this is
// already far outside the tool's design; the cap keeps one check cheap.
const activeJobScanCap = 1000

// activeJobsScopeFilter is the query half of "the same job is still active"
// shared by CountActiveJobs and FindActiveJobByKey. It pins the states and the
// optional scope; the freshness half is jobActiveNow, deliberately in Go: the
// staleness threshold depends on each document's declared heartbeat_interval,
// which a plain range query cannot read and a painless script would tie every
// job start to cluster scripting.
func activeJobsScopeFilter(limiter model.JobLimiter, host, keyHash string) []map[string]interface{} {
	filters := []map[string]interface{}{
		{"terms": map[string]interface{}{"state": []string{string(model.JobStarting), string(model.JobRunning)}}},
	}
	if keyHash != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"key_hash": keyHash}})
	}
	if limiter != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"limiter": string(limiter)}})
	}
	if host != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"host": host}})
	}
	return filters
}

// jobActiveNow reports whether a record still holds a concurrency slot right
// now. A crashed host must not block every future start for the whole
// retention window, so a `running` row must have a fresh pulse and a
// `starting` row must still be inside its start grace.
//
// The staleness threshold is max(configured interval, the document's own
// heartbeat_interval): a job written by a client that pulses more slowly than
// this one must not be declared dead at this one's shorter cadence.
func (c *Client) jobActiveNow(j *model.Job, now time.Time) bool {
	switch j.State {
	case model.JobStarting:
		return now.Sub(j.CreatedAt) <= model.JobStartingTimeout
	case model.JobRunning:
		interval := c.jobHeartbeatInterval()
		if j.HeartbeatInterval > 0 {
			if d := time.Duration(j.HeartbeatInterval) * time.Second; d > interval {
				interval = d
			}
		}
		return j.HeartbeatAge(now) <= time.Duration(model.JobStaleFactor)*interval
	}
	return false
}

// CountActiveJobs counts jobs that occupy a concurrency slot. The soft limits
// are enforced from the store (not from local files), so two agents on two
// hosts see the same number.
func (c *Client) CountActiveJobs(ctx context.Context, limiter model.JobLimiter, host string) (int, error) {
	now := time.Now().UTC()
	body := map[string]interface{}{
		"size": activeJobScanCap,
		"query": map[string]interface{}{
			"bool": map[string]interface{}{"filter": activeJobsScopeFilter(limiter, host, "")},
		},
	}
	data, _ := json.Marshal(body)
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.jobsIndex()},
		Body:    bytes.NewReader(data),
	})
	if err != nil {
		if isNotFound(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("count active jobs: %w", err)
	}
	count := 0
	for _, hit := range resp.Hits.Hits {
		var job model.Job
		if err := json.Unmarshal(hit.Source, &job); err != nil {
			// An unreadable row must not block every start; counting it as
			// inactive is the softer failure, and the document is still visible
			// to `job status` through its own path.
			continue
		}
		if c.jobActiveNow(&job, now) {
			count++
		}
	}
	return count, nil
}

// jobHeartbeatInterval is the configured pulse period, with the model default
// for a hand-built config.
func (c *Client) jobHeartbeatInterval() time.Duration {
	if c.cfg.JobHeartbeatSeconds > 0 {
		return time.Duration(c.cfg.JobHeartbeatSeconds) * time.Second
	}
	return model.DefaultJobHeartbeatInterval
}

// FindActiveJobByKey is the idempotency guard: the same command from the same
// directory must not start twice while the first run is still active. Terminal
// jobs are ignored on purpose — a job that finished must not block a re-run.
//
// A record whose pulse stopped is not active either: without this check a
// crashed worker's leftover row would answer `deduped` forever and the command
// could never be started again.
func (c *Client) FindActiveJobByKey(ctx context.Context, keyHash string) (*model.Job, error) {
	if keyHash == "" {
		return nil, contractErrorf("find active job: empty key hash")
	}
	now := time.Now().UTC()
	// Newest first and a small page: a stale older row must not shadow a fresh
	// newer one, and the caller only needs one live match.
	body := map[string]interface{}{
		"size": 10,
		"sort": []map[string]interface{}{{"created_at": map[string]interface{}{"order": "desc", "missing": "_last"}}},
		"query": map[string]interface{}{
			"bool": map[string]interface{}{"filter": activeJobsScopeFilter("", "", keyHash)},
		},
	}
	data, _ := json.Marshal(body)
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.jobsIndex()},
		Body:    bytes.NewReader(data),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("find active job: %w", err)
	}
	for _, hit := range resp.Hits.Hits {
		var job model.Job
		if err := json.Unmarshal(hit.Source, &job); err != nil {
			return nil, fmt.Errorf("find active job: decode hit: %w", err)
		}
		if job.ID == "" {
			job.ID = hit.ID
		}
		if !c.jobActiveNow(&job, now) {
			continue
		}
		return &job, nil
	}
	return nil, nil
}

// AppendJobLogChunk writes one live-output chunk. The document id is derived
// from (job, segment, seq), so a retried append is a no-op instead of a
// duplicate: the worker may legitimately retry after a network failure.
func (c *Client) AppendJobLogChunk(ctx context.Context, chunk *model.JobLogChunk) error {
	if chunk == nil || chunk.JobID == "" {
		return contractErrorf("append job log chunk: empty job id")
	}
	if chunk.TS.IsZero() {
		chunk.TS = time.Now().UTC()
	}
	index := c.jobLogsIndexFor(chunk.TS)
	if err := c.ensureJobLogsIndex(ctx, index); err != nil {
		return err
	}
	body, _ := json.Marshal(chunk)
	id := fmt.Sprintf("%s-%d-%06d", chunk.JobID, chunk.Segment, chunk.Seq)
	_, err := c.api.Index(ctx, opensearchapi.IndexReq{
		Index:      index,
		DocumentID: id,
		Body:       bytes.NewReader(body),
		Params: opensearchapi.IndexParams{
			OpType: "create",
			// wait_for, not fire-and-forget: consolidation reads the chunks the
			// moment the command exits, and live `job log` must not lie about a
			// chunk that was already accepted. Chunks are large (64 KiB), so the
			// refresh cost is paid once per chunk, not per line.
			Refresh: "wait_for",
		},
	})
	if err != nil {
		if isVersionConflict(err) {
			return nil // already written by a previous attempt
		}
		return wrapWriteError("append job log chunk", err)
	}
	return nil
}

// ReadJobLogChunks returns the live chunks of one job (optionally one
// segment), ordered by segment and seq. Reads span every day's index, so a job
// that crossed midnight is still one stream.
func (c *Client) ReadJobLogChunks(ctx context.Context, jobID string, segment, limit int) ([]model.JobLogChunk, error) {
	if jobID == "" {
		return nil, contractErrorf("read job log: empty job id")
	}
	if limit <= 0 {
		limit = jobListSizeCap
	}
	filters := []map[string]interface{}{
		{"term": map[string]interface{}{"job_id": jobID}},
	}
	if segment >= 0 {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"segment": segment}})
	}
	body := map[string]interface{}{
		"size": limit,
		"sort": []map[string]interface{}{
			{"segment": map[string]interface{}{"order": "asc"}},
			{"seq": map[string]interface{}{"order": "asc"}},
		},
		"query": map[string]interface{}{"bool": map[string]interface{}{"filter": filters}},
	}
	data, _ := json.Marshal(body)
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.jobLogsIndexPattern()},
		Body:    bytes.NewReader(data),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read job log: %w", err)
	}
	out := make([]model.JobLogChunk, 0, len(resp.Hits.Hits))
	for _, hit := range resp.Hits.Hits {
		var chunk model.JobLogChunk
		if err := json.Unmarshal(hit.Source, &chunk); err != nil {
			return nil, fmt.Errorf("read job log: decode hit: %w", err)
		}
		out = append(out, chunk)
	}
	return out, nil
}

// DeleteJobLogChunks removes the live chunks of one job from every day's log
// index. It is called only after the consolidated documents are durable: the
// chunks are then a redundant copy, and removing them is what keeps a chatty
// job from staying in the store until the index retention age.
//
// A 404 (no log index exists yet) is zero chunks, not an error.
func (c *Client) DeleteJobLogChunks(ctx context.Context, jobID string) (int, error) {
	if jobID == "" {
		return 0, contractErrorf("delete job log chunks: empty job id")
	}
	body, _ := json.Marshal(map[string]interface{}{
		"query": map[string]interface{}{
			"term": map[string]interface{}{"job_id": jobID},
		},
	})
	refresh := true
	resp, err := c.api.Document.DeleteByQuery(ctx, opensearchapi.DocumentDeleteByQueryReq{
		Indices: []string{c.jobLogsIndexPattern()},
		Body:    bytes.NewReader(body),
		Params:  opensearchapi.DocumentDeleteByQueryParams{Refresh: &refresh},
	})
	if err != nil {
		if isNotFound(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("delete job log chunks: %w", err)
	}
	if len(resp.Failures) > 0 {
		return resp.Deleted, fmt.Errorf("delete job log chunks: %d deleted, first failure in %q (status %d)",
			resp.Deleted, resp.Failures[0].Index, resp.Failures[0].Status)
	}
	return resp.Deleted, nil
}

// jobLogIndexJobIDCap bounds the distinct job ids one index check reads. A
// bucket overflow means the index holds more jobs than were inspected, so its
// safety cannot be proven and it must stay.
const jobLogIndexJobIDCap = 500

// jobLogIndicesByDayBefore lists the daily log indices older than cutoff by
// name. The date lives in the index name (YYYY.MM.DD), so this needs no index
// metadata: a name that does not parse as a date is left alone, never guessed
// at.
func (c *Client) jobLogIndicesByDayBefore(ctx context.Context, cutoff time.Time) ([]string, error) {
	cutoff = cutoff.UTC()
	resp, err := c.api.Indices.Settings.Get(ctx, &opensearchapi.SettingsGetReq{
		Indices: []string{c.jobLogsIndexPattern()},
	})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list job log indices: %w", err)
	}
	var out []string
	for name := range resp.GetIndices() {
		day, ok := c.jobLogIndexDay(name)
		if !ok || !day.Before(cutoff) {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// jobLogIndexJobIDs returns the distinct job ids whose chunks live in one log
// index, plus whether the aggregation covered every one of them. A bucket
// overflow means the caller cannot prove the index is safe.
func (c *Client) jobLogIndexJobIDs(ctx context.Context, index string) (ids []string, complete bool, err error) {
	body := map[string]interface{}{
		"size": 0,
		"aggs": map[string]interface{}{
			"jobs": map[string]interface{}{
				"terms": map[string]interface{}{"field": "job_id", "size": jobLogIndexJobIDCap},
			},
		},
	}
	data, _ := json.Marshal(body)
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{index},
		Body:    bytes.NewReader(data),
	})
	if err != nil {
		if isNotFound(err) {
			// The index vanished under the sweep; there is nothing to protect.
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("list job ids of %s: %w", index, err)
	}
	var aggs map[string]struct {
		SumOtherDocCount int `json:"sum_other_doc_count"`
		Buckets          []struct {
			Key string `json:"key"`
		} `json:"buckets"`
	}
	if len(resp.Aggregations) > 0 {
		if err := json.Unmarshal(resp.Aggregations, &aggs); err != nil {
			return nil, false, fmt.Errorf("list job ids of %s: decode aggregations: %w", index, err)
		}
	}
	terms := aggs["jobs"]
	for _, b := range terms.Buckets {
		ids = append(ids, b.Key)
	}
	return ids, terms.SumOtherDocCount == 0, nil
}

// logIndexDeletable reports whether every job represented in one log index has
// a durable consolidated document. If any job is still active, or is terminal
// without a final document, its chunks are the only copy of the output and the
// index must stay.
func (c *Client) logIndexDeletable(ctx context.Context, index string) (bool, error) {
	ids, complete, err := c.jobLogIndexJobIDs(ctx, index)
	if err != nil {
		return false, err
	}
	if !complete {
		return false, nil
	}
	for _, id := range ids {
		job, err := c.GetJob(ctx, id)
		if err != nil {
			if errors.Is(err, ErrJobNotFound) {
				// The record is already pruned; it can no longer be active, so the
				// chunks are the leftover of a job whose terminal record is gone.
				continue
			}
			return false, err
		}
		if model.ActiveJobState(job.State) || !job.LogConsolidated() {
			return false, nil
		}
	}
	return true, nil
}

// splitSafeLogIndices runs the "chunks are not the only copy" check over the
// dated indices. A failed check skips the index instead of aborting the sweep:
// one unreadable job record must not make every later index undeletable.
func (c *Client) splitSafeLogIndices(ctx context.Context, names []string) (safe, skipped []string) {
	for _, name := range names {
		ok, err := c.logIndexDeletable(ctx, name)
		if err != nil || !ok {
			skipped = append(skipped, name)
			continue
		}
		safe = append(safe, name)
	}
	return safe, skipped
}

// JobLogIndicesBefore lists the daily log indices older than cutoff that a
// sweep could remove, without deleting anything. An index is only listed when
// every job in it is consolidated; the rest come back as skipped.
func (c *Client) JobLogIndicesBefore(ctx context.Context, cutoff time.Time) (deletable, skipped []string, err error) {
	names, err := c.jobLogIndicesByDayBefore(ctx, cutoff)
	if err != nil {
		return nil, nil, err
	}
	deletable, skipped = c.splitSafeLogIndices(ctx, names)
	return deletable, skipped, nil
}

// jobLogIndexDay parses the day out of a log index name. The prefix carries a
// dash and the suffix is the only date-shaped part, so an unrelated index that
// happens to share the prefix is refused rather than retired.
func (c *Client) jobLogIndexDay(name string) (time.Time, bool) {
	prefix := c.jobLogsIndexPrefix() + "-"
	if !strings.HasPrefix(name, prefix) {
		return time.Time{}, false
	}
	day, err := time.Parse("2006.01.02", strings.TrimPrefix(name, prefix))
	if err != nil {
		return time.Time{}, false
	}
	return day, true
}

// DeleteJobLogIndicesBefore deletes the daily log indices older than cutoff
// whose chunks are not the only copy of some job's output, and returns the
// deleted names plus the ones it left in place. An index with a job that is
// still active, or terminal without a final document, is skipped: deleting it
// would erase the only remaining output. A concurrent delete (404) is success:
// the goal is that the indices are gone.
func (c *Client) DeleteJobLogIndicesBefore(ctx context.Context, cutoff time.Time) (deleted, skipped []string, err error) {
	names, err := c.jobLogIndicesByDayBefore(ctx, cutoff)
	if err != nil {
		return nil, nil, err
	}
	if len(names) == 0 {
		return nil, nil, nil
	}
	safe, skipped := c.splitSafeLogIndices(ctx, names)
	if len(safe) == 0 {
		return nil, skipped, nil
	}
	ignore := true
	if _, err := c.api.Indices.Delete(ctx, opensearchapi.IndicesDeleteReq{
		Indices: safe,
		Params:  opensearchapi.IndicesDeleteParams{IgnoreUnavailable: &ignore},
	}); err != nil {
		if isNotFound(err) {
			return safe, skipped, nil
		}
		return nil, skipped, fmt.Errorf("delete job log indices: %w", err)
	}
	return safe, skipped, nil
}

// jobPruneBatch bounds one prune pass. GC is a maintenance command run
// repeatedly, so a bounded batch is enough and keeps a single request cheap.
const jobPruneBatch = 1000

// PruneTerminalJobs deletes terminal job documents whose finished_at is older
// than olderThan. The state whitelist lives HERE, not in the caller: no
// argument can make it remove a starting or running record, because an
// unfinished record is the journal of work in flight.
//
// Each delete is conditioned on the _seq_no/_primary_term pair read by the
// search, so a record rewritten after the read (a late finish) is skipped
// instead of being removed from underneath its writer. A dry run returns the
// ids without deleting anything.
func (c *Client) PruneTerminalJobs(ctx context.Context, olderThan time.Time, dryRun bool) ([]string, error) {
	if olderThan.IsZero() {
		return nil, contractErrorf("prune terminal jobs: zero cutoff would remove every finished job record")
	}
	cutoff := olderThan.UTC().Format(time.RFC3339)
	body, _ := json.Marshal(map[string]interface{}{
		"size": jobPruneBatch,
		"sort": []map[string]interface{}{{"finished_at": map[string]interface{}{"order": "asc"}}},
		"query": map[string]interface{}{
			"bool": map[string]interface{}{
				"filter": []map[string]interface{}{
					{"terms": map[string]interface{}{"state": []string{
						string(model.JobDone), string(model.JobFailed), string(model.JobCancelled),
					}}},
					{"range": map[string]interface{}{"finished_at": map[string]interface{}{"lt": cutoff}}},
				},
			},
		},
	})
	seqNoPrimaryTerm := true
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.jobsIndex()},
		Body:    bytes.NewReader(body),
		Params:  opensearchapi.SearchParams{SeqNoPrimaryTerm: &seqNoPrimaryTerm},
	})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("prune terminal jobs: %w", err)
	}
	var out []string
	for _, hit := range resp.Hits.Hits {
		var job model.Job
		if err := json.Unmarshal(hit.Source, &job); err != nil {
			return nil, fmt.Errorf("prune terminal jobs: decode hit: %w", err)
		}
		if !model.TerminalJobState(job.State) {
			continue
		}
		if job.FinishedAt == nil || !job.FinishedAt.Before(olderThan) {
			continue
		}
		// The record is the proof that its chunks are redundant. Pruning a
		// partially consolidated job would leave the unconsolidated segment's
		// chunks as the only copy, with nothing left to point at them.
		if !job.LogConsolidated() {
			continue
		}
		id := hit.ID
		if id == "" {
			id = job.ID
		}
		if id == "" {
			continue
		}
		if dryRun {
			out = append(out, id)
			continue
		}
		if hit.SeqNo == nil || hit.PrimaryTerm == nil {
			// Without the version pair the delete could race a rewrite; skip the
			// record and let the next sweep try again.
			continue
		}
		if _, derr := c.api.Document.Delete(ctx, opensearchapi.DocumentDeleteReq{
			Index:      c.jobsIndex(),
			DocumentID: id,
			Params: opensearchapi.DocumentDeleteParams{
				Refresh:       "wait_for",
				IfSeqNo:       hit.SeqNo,
				IfPrimaryTerm: hit.PrimaryTerm,
			},
		}); derr != nil {
			if isVersionConflict(derr) || isNotFound(derr) {
				// Another writer changed or already removed it: not ours to touch.
				continue
			}
			return nil, wrapWriteError("prune terminal jobs", derr)
		}
		out = append(out, id)
	}
	return out, nil
}

// jobTimePtr returns a pointer to t for the optional timestamp fields.
func jobTimePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}
