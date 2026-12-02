package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/NemoNobody/velruna/internal/model"
)

func TestJobStartRequestsSingle(t *testing.T) {
	reqs, err := jobStartRequests(jobStartInput{Argv: []string{"go", "test", "./..."}, Cwd: "/tmp/x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 1 || reqs[0].Argv[0] != "go" || reqs[0].Cwd != "/tmp/x" {
		t.Fatalf("unexpected requests: %+v", reqs)
	}
}

func TestJobStartRequestsBatchInheritsCwdAndForce(t *testing.T) {
	reqs, err := jobStartRequests(jobStartInput{
		Cwd:   "/base",
		Force: true,
		Jobs: []jobStartItemInput{
			{Argv: []string{"a"}},
			{Argv: []string{"b"}, Cwd: "/own", Kind: "fetch", TimeoutS: 5},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 2 {
		t.Fatalf("got %d requests, want 2", len(reqs))
	}
	if reqs[0].Cwd != "/base" || !reqs[0].Force {
		t.Errorf("first request did not inherit cwd/force: %+v", reqs[0])
	}
	if reqs[1].Cwd != "/own" || reqs[1].Kind != "fetch" || reqs[1].TimeoutSeconds != 5 || !reqs[1].Force {
		t.Errorf("second request lost its own fields: %+v", reqs[1])
	}
}

func TestJobStartRequestsRejectsBothShapes(t *testing.T) {
	_, err := jobStartRequests(jobStartInput{
		Argv: []string{"a"},
		Jobs: []jobStartItemInput{{Argv: []string{"b"}}},
	})
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("error = %v, want the argv/jobs exclusivity message", err)
	}
	if _, err := jobStartRequests(jobStartInput{}); err == nil {
		t.Error("an empty input must be rejected")
	}
	if _, err := jobStartRequests(jobStartInput{Jobs: []jobStartItemInput{{}}}); err == nil {
		t.Error("a batch item without argv must be rejected")
	}
}

// TestStartJobBatchBusyHint pins the MCP shape of a dedup hit: the row is a
// success (busy=true, deduped=true, no error), and the top-level hint tells the
// agent to poll or force instead of retrying the same call.
func TestStartJobBatchBusyHint(t *testing.T) {
	api := newFakeJobAPI()
	api.find = &model.Job{
		ID:          "existing-id",
		State:       model.JobRunning,
		Limiter:     model.JobLimiterExec,
		HeartbeatAt: time.Now().UTC(),
		CreatedAt:   time.Now().Add(-time.Minute).UTC(),
	}
	spawn, calls := noSpawn(t)

	out := startJobBatch(context.Background(), api, testJobConfig(), []jobStartRequest{
		{Argv: []string{"go", "build", "./..."}, Cwd: t.TempDir()},
	}, spawn)

	if out.Count != 1 {
		t.Fatalf("count = %d, want 1", out.Count)
	}
	row := out.Jobs[0]
	if !row.Busy || !row.Deduped {
		t.Errorf("row = %+v, want busy+deduped", row)
	}
	if row.Error != "" || row.State == "refused" {
		t.Errorf("a busy row is not a failure: %+v", row)
	}
	if row.ID != "existing-id" {
		t.Errorf("id = %q, want existing-id", row.ID)
	}
	if !strings.Contains(out.Hint, "already active") || !strings.Contains(out.Hint, "force=true") {
		t.Errorf("hint = %q, want the busy explanation", out.Hint)
	}
	if *calls != 0 {
		t.Errorf("spawn called %d time(s) for a busy row", *calls)
	}
}

// TestJobStartBatchHintComposesOutcomes pins that a mixed batch names every
// non-clean outcome: a busy row must not be hidden behind a refusal (or the
// other way round).
func TestJobStartBatchHintComposesOutcomes(t *testing.T) {
	h := jobStartBatchHint(jobStartRowCounts{refused: 1, busy: 1, over: 1}, 3)
	for _, want := range []string{"refused", "already active", "over_limit"} {
		if !strings.Contains(h, want) {
			t.Errorf("hint lacks %q: %q", want, h)
		}
	}
	if got := jobStartBatchHint(jobStartRowCounts{}, 2); got != "" {
		t.Errorf("a clean batch must carry no hint, got %q", got)
	}
	if h := jobStartBatchHint(jobStartRowCounts{busy: 1}, 1); !strings.Contains(h, "already active") {
		t.Errorf("a busy-only batch must explain busy: %q", h)
	}
	if h := jobStartBatchHint(jobStartRowCounts{refused: 1}, 1); strings.Contains(h, "started over") || !strings.Contains(h, "refused") {
		t.Errorf("a single refusal must be described as a refusal only: %q", h)
	}
	if h := jobStartBatchHint(jobStartRowCounts{failed: 1}, 1); !strings.Contains(h, "check job status") {
		t.Errorf("a failed row must point at job status: %q", h)
	}
	if h := jobStartBatchHint(jobStartRowCounts{unknown: 1}, 1); !strings.Contains(h, "may have run") {
		t.Errorf("an unknown outcome must say the command may have run: %q", h)
	}
}

// TestJobStartRowCounts pins the bucket each start outcome falls into, and the
// two rules that are easy to get wrong: a command that ran and failed is not a
// failed start, and a forced over-limit start that died before running is not
// a start over a limit.
func TestJobStartRowCounts(t *testing.T) {
	code := func(n int) *int { return &n }
	tests := []struct {
		name string
		res  jobStartResult
		err  error
		want jobStartRowCounts
	}{
		{"refused", jobStartResult{State: "refused"}, errors.New("limit"), jobStartRowCounts{refused: 1}},
		{"spawn failure", jobStartResult{ID: "id", State: "failed"}, errors.New("spawn"), jobStartRowCounts{failed: 1}},
		{"dedup", jobStartResult{ID: "id", State: "running", Busy: true}, nil, jobStartRowCounts{busy: 1}},
		{"running", jobStartResult{ID: "id", State: "running", started: true}, nil, jobStartRowCounts{}},
		{"forced over limit, running", jobStartResult{ID: "id", State: "running", started: true, OverLimit: true}, nil, jobStartRowCounts{over: 1}},
		{"ran and failed", jobStartResult{ID: "id", State: "failed", started: true, ExitCode: code(7)}, nil, jobStartRowCounts{}},
		{"died before running", jobStartResult{ID: "id", State: "failed"}, nil, jobStartRowCounts{failed: 1}},
		{"unknown outcome", jobStartResult{ID: "id", State: "unknown", unknown: true}, nil, jobStartRowCounts{unknown: 1}},
		{"forced over limit, unknown", jobStartResult{ID: "id", State: "unknown", unknown: true, OverLimit: true}, nil, jobStartRowCounts{unknown: 1}},
		{"forced over limit, died before running", jobStartResult{ID: "id", State: "failed", OverLimit: true}, nil, jobStartRowCounts{failed: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobStartRowCountsOf(tt.res, tt.err); got != tt.want {
				t.Errorf("counts = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestStartJobBatchPartialRefusal(t *testing.T) {
	api := newFakeJobAPI()
	api.runningOnGet = true
	// Total limit 1: the first start succeeds, the second sees the first row
	// and is refused. The batch must keep both rows.
	api.countFn = func(limiter model.JobLimiter, host string) int {
		api.mu.Lock()
		defer api.mu.Unlock()
		active := 0
		for _, j := range api.jobs {
			if model.ActiveJobState(j.State) {
				active++
			}
		}
		return active
	}
	cfg := testJobConfig()
	cfg.JobMaxTotal = 1
	spawn, calls := noSpawn(t)

	out := startJobBatch(context.Background(), api, cfg, []jobStartRequest{
		{Argv: []string{"go", "test", "./a"}, Cwd: t.TempDir()},
		{Argv: []string{"go", "test", "./b"}, Cwd: t.TempDir()},
	}, spawn)

	if out.Count != 2 || len(out.Jobs) != 2 {
		t.Fatalf("count = %d, rows = %d, want 2/2", out.Count, len(out.Jobs))
	}
	if out.Jobs[0].ID == "" || out.Jobs[0].Error != "" {
		t.Errorf("first row should have started: %+v", out.Jobs[0])
	}
	if out.Jobs[1].ID != "" {
		t.Errorf("second row got an id (%q) despite being refused", out.Jobs[1].ID)
	}
	if out.Jobs[1].State != "refused" || !out.Jobs[1].OverLimit {
		t.Errorf("second row = %+v, want refused+over_limit", out.Jobs[1])
	}
	if !strings.Contains(out.Jobs[1].Error, "running 1/1 (total)") {
		t.Errorf("second row error = %q, want the limit wording", out.Jobs[1].Error)
	}
	if *calls != 1 {
		t.Errorf("spawn called %d time(s), want 1 (only the accepted row)", *calls)
	}
	if !strings.Contains(out.Hint, "refused") {
		t.Errorf("hint = %q, want a partial-refusal hint", out.Hint)
	}
	if strings.Contains(out.Hint, "started over a soft limit") {
		t.Errorf("a refused row must not be reported as a start over a limit: %q", out.Hint)
	}
}

func TestNormalizeJobWait(t *testing.T) {
	if _, err := normalizeJobWait(30); err != nil {
		t.Errorf("wait_s=30 rejected: %v", err)
	}
	if _, err := normalizeJobWait(31); err == nil {
		t.Error("wait_s=31 must be rejected (budget is 30s per call)")
	}
	if _, err := normalizeJobWait(-1); err == nil {
		t.Error("a negative wait_s must be rejected")
	}
}

func TestJobStartResultJSONKeys(t *testing.T) {
	code := 2
	raw, err := json.Marshal(jobStartResult{
		ID:        "abc",
		State:     "failed",
		ExitCode:  &code,
		Error:     "boom",
		OverLimit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "state", "exit_code", "error", "over_limit"} {
		if _, ok := m[key]; !ok {
			t.Errorf("start result lacks %q: %s", key, raw)
		}
	}
}

// TestJobStartResultJSONBusy pins the MCP field a dedup hit must carry: an
// agent has to see "busy" as structured data, not as a prose warning.
func TestJobStartResultJSONBusy(t *testing.T) {
	raw, err := json.Marshal(jobStartResult{ID: "id1", State: "running", Deduped: true, Busy: true})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["busy"] != true || m["deduped"] != true {
		t.Errorf("busy/deduped missing from a dedup hit: %s", raw)
	}
	if _, ok := m["error"]; ok {
		t.Errorf("a busy row must not carry an error: %s", raw)
	}
}

func TestJobStatusViewJSONKeys(t *testing.T) {
	now := time.Now().UTC()
	j := &model.Job{
		ID:                "j1",
		State:             model.JobRunning,
		Limiter:           model.JobLimiterExec,
		HeartbeatAt:       now.Add(-time.Minute),
		HeartbeatInterval: 5,
		CreatedAt:         now.Add(-5 * time.Minute),
		StreamErrors:      1,
		LogTruncated:      true,
	}
	raw, err := json.Marshal(jobStatusViewOf(j, now))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "state", "stored_state", "heartbeat_age_s", "stale", "stream_errors", "log_truncated"} {
		if _, ok := m[key]; !ok {
			t.Errorf("status row lacks %q: %s", key, raw)
		}
	}
	if m["state"] != "lost" {
		t.Errorf("state = %v, want lost", m["state"])
	}
}

func TestJobLogOutputJSONKeys(t *testing.T) {
	raw, err := json.Marshal(jobLogOutput{ID: "j1", Final: true, Lines: 1, Text: "ok\n"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "final", "lines", "text"} {
		if _, ok := m[key]; !ok {
			t.Errorf("log answer lacks %q: %s", key, raw)
		}
	}
	if _, ok := m["segment"]; ok {
		t.Errorf("a consolidated read must not claim a live segment: %s", raw)
	}
}

func TestCountJobLines(t *testing.T) {
	if got := countJobLines(""); got != 0 {
		t.Errorf("empty = %d, want 0", got)
	}
	if got := countJobLines("a\n"); got != 1 {
		t.Errorf("single = %d, want 1", got)
	}
	if got := countJobLines("a\nb"); got != 2 {
		t.Errorf("two = %d, want 2", got)
	}
}
