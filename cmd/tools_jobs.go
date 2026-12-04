package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NemoNobody/velruna/internal/config"
	"github.com/NemoNobody/velruna/internal/model"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The job MCP surface mirrors the CLI: an agent starts a command, polls it,
// reads its tail and cancels it. A job is the answer to "this output is too
// long and too slow for one tool call": the call returns an id, the log stays
// in the store, and the agent reads only the lines it needs.

type jobStartItemInput struct {
	Argv     []string `json:"argv" jsonschema:"command and arguments (no shell; required)"`
	Cwd      string   `json:"cwd,omitempty" jsonschema:"working directory (default: the velruna server's directory; prefer an explicit absolute path)"`
	Kind     string   `json:"kind,omitempty" jsonschema:"limiter class: exec (default) or fetch"`
	TimeoutS int      `json:"timeout_s,omitempty" jsonschema:"kill the job after this many seconds (0 = the configured default)"`
	Force    bool     `json:"force,omitempty" jsonschema:"start even when a soft concurrency limit is exceeded, and start a second copy of an already active command (over_limit only when a limit was exceeded)"`
}

type jobStartInput struct {
	Argv     []string            `json:"argv,omitempty" jsonschema:"a single command: command and arguments (no shell)"`
	Cwd      string              `json:"cwd,omitempty" jsonschema:"working directory for the single command"`
	Kind     string              `json:"kind,omitempty" jsonschema:"limiter class for the single command: exec (default) or fetch"`
	TimeoutS int                 `json:"timeout_s,omitempty" jsonschema:"timeout for the single command, in seconds (0 = default)"`
	Force    bool                `json:"force,omitempty" jsonschema:"force the single command past a soft limit and start a second copy of an already active command"`
	Jobs     []jobStartItemInput `json:"jobs,omitempty" jsonschema:"a batch of commands; each item is answered separately, including refusals (do not mix with argv)"`
}

type jobStartOutput struct {
	Jobs  []jobStartResult `json:"jobs" jsonschema:"one result per requested command, in request order"`
	Count int              `json:"count" jsonschema:"number of results"`
	Hint  string           `json:"hint,omitempty" jsonschema:"next right move (partial refusal, busy, failed, over-limit start)"`
}

type jobStatusInput struct {
	IDs   []string `json:"ids,omitempty" jsonschema:"job ids to inspect; empty lists active and stale jobs"`
	WaitS int      `json:"wait_s,omitempty" jsonschema:"poll until the jobs are terminal; the budget covers the whole call and may not exceed 30 seconds"`
}

type jobLogInput struct {
	ID      string `json:"id" jsonschema:"job id"`
	Grep    string `json:"grep,omitempty" jsonschema:"only lines containing this text (case-insensitive), applied before the tail"`
	Lines   int    `json:"lines,omitempty" jsonschema:"print only the last N matching lines (default 50)"`
	Segment *int   `json:"segment,omitempty" jsonschema:"read one live segment; omitted reads every segment (or the consolidated final document)"`
}

type jobLogOutput struct {
	ID      string `json:"id" jsonschema:"job id"`
	Final   bool   `json:"final" jsonschema:"true when the text came from the consolidated segment documents instead of live chunks"`
	Segment *int   `json:"segment,omitempty" jsonschema:"segment that was read (a live one while the job runs, a consolidated one afterwards)"`
	Lines   int    `json:"lines" jsonschema:"number of lines in text"`
	Text    string `json:"text" jsonschema:"the requested tail (possibly filtered)"`
	Note    string `json:"note,omitempty" jsonschema:"why text is empty or short: the live stream is still buffering its redaction window, a live read hit the chunk cap, or a segment was never consolidated and its text came from live chunks"`
}

type jobCancelInput struct {
	ID    string `json:"id" jsonschema:"job id"`
	Force bool   `json:"force,omitempty" jsonschema:"verify the recorded pid/start time/command line and kill the process group; without it the cancel is a flag the worker reads on its next pulse"`
}

// jobStartRequests normalizes the single-or-batch input into one request list.
func jobStartRequests(in jobStartInput) ([]jobStartRequest, error) {
	if len(in.Argv) > 0 && len(in.Jobs) > 0 {
		return nil, errors.New("pass either argv (one command) or jobs (a batch), not both")
	}
	if len(in.Jobs) > 0 {
		out := make([]jobStartRequest, 0, len(in.Jobs))
		for i, item := range in.Jobs {
			if len(item.Argv) == 0 {
				return nil, fmt.Errorf("jobs[%d]: argv is required", i)
			}
			cwd := item.Cwd
			if cwd == "" {
				cwd = in.Cwd
			}
			out = append(out, jobStartRequest{
				Argv:           item.Argv,
				Cwd:            cwd,
				Kind:           item.Kind,
				TimeoutSeconds: item.TimeoutS,
				Force:          item.Force || in.Force,
			})
		}
		return out, nil
	}
	if len(in.Argv) == 0 {
		return nil, errors.New("argv or jobs is required")
	}
	return []jobStartRequest{{
		Argv:           in.Argv,
		Cwd:            in.Cwd,
		Kind:           in.Kind,
		TimeoutSeconds: in.TimeoutS,
		Force:          in.Force,
	}}, nil
}

// startJobBatch answers every request separately: a refusal (a soft limit, a
// bad directory, a store write failure) is a per-item error and never hides
// the jobs that did start.
func startJobBatch(ctx context.Context, api jobAPI, cfg *config.Config, reqs []jobStartRequest, spawn jobSpawnFunc) jobStartOutput {
	out := jobStartOutput{Jobs: make([]jobStartResult, 0, len(reqs))}
	var total jobStartRowCounts
	for _, req := range reqs {
		res, err := startJob(ctx, api, cfg, req, spawn)
		if err != nil {
			if res.Error == "" {
				res.Error = err.Error()
			}
			if res.State == "" || res.State == string(model.JobStarting) {
				res.State = "refused"
			}
		}
		c := jobStartRowCountsOf(res, err)
		total.refused += c.refused
		total.busy += c.busy
		total.over += c.over
		total.failed += c.failed
		total.unknown += c.unknown
		out.Jobs = append(out.Jobs, res)
	}
	out.Count = len(out.Jobs)
	out.Hint = jobStartBatchHint(total, out.Count)
	return out
}

// jobStartRowCounts is the bucket one row falls into. The buckets are mutually
// exclusive except `over`, which describes a slot, not an outcome: a forced
// start that died before running gets `failed`, not `over`, and an unreadable
// outcome is `unknown` (the command may have run).
type jobStartRowCounts struct {
	refused int
	busy    int
	over    int
	failed  int
	unknown int
}

func jobStartRowCountsOf(res jobStartResult, err error) jobStartRowCounts {
	var c jobStartRowCounts
	switch {
	case err != nil:
		// A refusal never created a record; a spawn failure did (it
		// carries the id), and --wait can still follow it.
		if res.ID != "" {
			c.failed++
		} else {
			c.refused++
		}
	case res.Busy:
		c.busy++
	case res.State == jobStartStateUnknown:
		c.unknown++
	case res.State == string(model.JobFailed) && !res.started:
		c.failed++
	}
	if err == nil && res.OverLimit && res.State != jobStartStateUnknown &&
		!(res.State == string(model.JobFailed) && !res.started) {
		c.over++
	}
	return c
}

// jobStartBatchHint names every non-clean outcome in the batch: a mixed answer
// must not hide the busy rows behind the refused ones (or the other way round).
func jobStartBatchHint(c jobStartRowCounts, count int) string {
	var parts []string
	if c.refused > 0 {
		if count == 1 {
			parts = append(parts, "the job was refused and did not start; its row carries the error. "+
				"Fix the cause (or pass force=true for a soft limit) and retry")
		} else {
			parts = append(parts, fmt.Sprintf("refused: %d of %d (each row carries its own error; "+
				"fix the cause, or pass force=true for a soft limit, and retry those rows)", c.refused, count))
		}
	}
	if c.busy > 0 {
		if count == 1 {
			parts = append(parts, "the command is already active (busy=true, deduped=true); "+
				"poll it with velruna_job_status or pass force=true to start another copy")
		} else {
			parts = append(parts, fmt.Sprintf("busy: %d of %d (already active, busy=true, deduped=true; "+
				"poll them with velruna_job_status or pass force=true to start another copy)", c.busy, count))
		}
	}
	if c.failed > 0 {
		if count == 1 {
			parts = append(parts, "the job did not run (see its row's error; check job status for the final state)")
		} else {
			parts = append(parts, fmt.Sprintf("failed: %d of %d (see each row's error; "+
				"check job status for the final state)", c.failed, count))
		}
	}
	if c.unknown > 0 {
		if count == 1 {
			parts = append(parts, "the job's outcome could not be read; the command may have run — check job status")
		} else {
			parts = append(parts, fmt.Sprintf("unknown: %d of %d (outcome could not be read; "+
				"the command may have run — check job status)", c.unknown, count))
		}
	}
	if c.over > 0 {
		if count == 1 {
			parts = append(parts, "the job started over a soft limit (over_limit=true)")
		} else {
			parts = append(parts, fmt.Sprintf("over limit: %d of %d (started over a soft limit, over_limit=true)", c.over, count))
		}
	}
	return strings.Join(parts, " ")
}

// normalizeJobWait rejects a wait budget the client cannot honour. The budget
// is shared by the whole call (contract criterion 19), not per id.
func normalizeJobWait(waitS int) (int, error) {
	if waitS < 0 {
		return 0, fmt.Errorf("wait_s must be 0 or greater, got %d", waitS)
	}
	if time.Duration(waitS)*time.Second > jobWaitMax {
		return 0, fmt.Errorf("wait_s=%d exceeds the %s budget per call", waitS, jobWaitMax)
	}
	return waitS, nil
}

func (s *mcpServer) jobStart(ctx context.Context, req *mcp.CallToolRequest, in jobStartInput) (*mcp.CallToolResult, jobStartOutput, error) {
	const op = "velruna_job_start"
	reqs, err := jobStartRequests(in)
	if err != nil {
		return nil, jobStartOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	cfg, err := s.loadConfig()
	if err != nil {
		return nil, jobStartOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	if cfg.OpenSearchPassword == "" {
		return nil, jobStartOutput{}, fmt.Errorf("%s: OpenSearch credentials are unresolved; "+
			"run 'velruna creds set' or export OPENSEARCH_PASSWORD", op)
	}
	c, err := s.clientFromConfig(ctx, cfg)
	if err != nil {
		return nil, jobStartOutput{}, storeError(op, err)
	}
	out := startJobBatch(ctx, c, cfg, reqs, spawnJobProcess)
	return nil, out, nil
}

func (s *mcpServer) jobStatus(ctx context.Context, req *mcp.CallToolRequest, in jobStatusInput) (*mcp.CallToolResult, jobStatusOutput, error) {
	const op = "velruna_job_status"
	waitS, err := normalizeJobWait(in.WaitS)
	if err != nil {
		return nil, jobStatusOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	cfg, err := s.loadConfig()
	if err != nil {
		return nil, jobStatusOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	c, err := s.clientFromConfig(ctx, cfg)
	if err != nil {
		return nil, jobStatusOutput{}, storeError(op, err)
	}
	views, err := loadJobViews(ctx, c, in.IDs, false)
	if err != nil {
		return nil, jobStatusOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	if waitS > 0 {
		views, err = waitForJobViews(ctx, c, in.IDs, false, time.Duration(waitS)*time.Second)
		if err != nil {
			return nil, jobStatusOutput{}, fmt.Errorf("%s: %w", op, err)
		}
	}
	out := jobStatusOutput{Jobs: views, Count: len(views)}
	if len(views) == 0 {
		out.Hint = "no active or stale jobs; start one with velruna_job_start"
	}
	return nil, out, nil
}

func (s *mcpServer) jobLog(ctx context.Context, req *mcp.CallToolRequest, in jobLogInput) (*mcp.CallToolResult, jobLogOutput, error) {
	const op = "velruna_job_log"
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, jobLogOutput{}, fmt.Errorf("%s: id is required", op)
	}
	lines := in.Lines
	if lines <= 0 {
		lines = jobDefaultLogLines
	}
	segment := -1
	if in.Segment != nil {
		segment = *in.Segment
	}
	cfg, err := s.loadConfig()
	if err != nil {
		return nil, jobLogOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	c, err := s.clientFromConfig(ctx, cfg)
	if err != nil {
		return nil, jobLogOutput{}, storeError(op, err)
	}
	text, final, note, err := readJobLogText(ctx, c, cfg, id, segment, in.Grep, lines)
	if err != nil {
		return nil, jobLogOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	out := jobLogOutput{ID: id, Final: final, Lines: countJobLines(text), Text: text, Note: note}
	if !final && in.Segment != nil {
		out.Segment = in.Segment
	}
	return nil, out, nil
}

func countJobLines(text string) int {
	trimmed := strings.TrimSuffix(text, "\n")
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "\n") + 1
}

func (s *mcpServer) jobCancel(ctx context.Context, req *mcp.CallToolRequest, in jobCancelInput) (*mcp.CallToolResult, jobCancelResult, error) {
	const op = "velruna_job_cancel"
	if strings.TrimSpace(in.ID) == "" {
		return nil, jobCancelResult{}, fmt.Errorf("%s: id is required", op)
	}
	cfg, err := s.loadConfig()
	if err != nil {
		return nil, jobCancelResult{}, fmt.Errorf("%s: %w", op, err)
	}
	c, err := s.clientFromConfig(ctx, cfg)
	if err != nil {
		return nil, jobCancelResult{}, storeError(op, err)
	}
	res, err := cancelJob(ctx, c, in.ID, in.Force)
	if err != nil {
		return nil, jobCancelResult{}, fmt.Errorf("%s: %w", op, err)
	}
	return nil, res, nil
}

// registerJobTools advertises the four async-job tools next to the workset
// ones. The description names the masking rule: argv is stored redacted
// (credential shapes only; paths and host names stay readable), so the agent
// is not surprised when job status shows a masked command line.
func registerJobTools(srv *mcp.Server, s *mcpServer) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_job_start",
		Description: "Start one command (argv) or a batch (jobs[]) as detached jobs " +
			"recorded in the store. Returns one row per command with {id, state, " +
			"exit_code?, error?, over_limit?, deduped?, busy?, masked?}. A batch never hides " +
			"a partial refusal: the refused rows carry their own error while the rest " +
			"start. The same command from the same directory is idempotent while it " +
			"is active: that row is a SUCCESS with deduped=true and busy=true (nothing " +
			"was started), and the top-level hint says so — poll it instead of retrying. " +
			"A batch also hints failed rows (a created record whose worker did not reach " +
			"the command or whose outcome could not be read). Soft concurrency limits " +
			"(job_max_exec/fetch/total, fetch per host) refuse the start unless " +
			"force=true, which also starts a second copy of an active command; a forced " +
			"start is marked over_limit. Secret-shaped argv " +
			"entries are stored masked (paths and host names stay readable); raw " +
			"argv travels to the worker over a pipe. The store is written and read " +
			"back before the command starts, so an unwritable store refuses the job " +
			"instead of running an unobservable command. Prefer an explicit absolute " +
			"cwd: the server's own directory is not the agent's project.",
	}, s.jobStart)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_job_status",
		Description: "Show job state, pulse age and outcome; empty ids lists active and " +
			"stale jobs. state is the EFFECTIVE one: a pulse that stopped for six " +
			"intervals renders as 'lost', with stored_state and heartbeat_age_s " +
			"beside it (lost is derived, never stored). wait_s polls until the jobs " +
			"are terminal; the budget covers the whole call and may not exceed 30 " +
			"seconds. Each row carries doc_hash, exit_code, error, masked and the " +
			"log counters.",
	}, s.jobStatus)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_job_log",
		Description: "Read a job's output: the consolidated segment documents once it " +
			"finished (final=true), otherwise the live chunks of a running job. " +
			"grep filters lines case-insensitively before the tail is taken; lines " +
			"defaults to 50. segment reads one segment (a live one while the job runs, " +
			"a consolidated one afterwards). A live read is capped at 10000 chunks; " +
			"when the cap is hit, note says the tail may be missing. The output never " +
			"enters the tool answer beyond the requested tail.",
	}, s.jobLog)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_job_cancel",
		Description: "Cancel a job. Without force this sets a flag the worker reads on " +
			"its next pulse and uses to terminate the command's process group. With " +
			"force it verifies the recorded pid, pid start time and command-line " +
			"prefix and terminates the group from this process; it refuses a record " +
			"from another host, a mismatched pid or command line, and a platform that " +
			"cannot expose the start time/command line (nothing is killed). A forced " +
			"cancel on a lost record closes it as failed.",
	}, s.jobCancel)
}
