package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/config"
	"github.com/NemoNobody/velruna/internal/job"
	"github.com/NemoNobody/velruna/internal/model"
)

// fakeJobAPI is an in-memory stand-in for the job slice of *client.Client.
// The commands only need these ten calls, and a map keeps the tests hermetic.
type fakeJobAPI struct {
	mu sync.Mutex

	jobs      map[string]*model.Job
	createErr error
	ensureErr error

	// runningOnGet makes GetJob advance a `starting` row to `running`, which
	// is what a real worker does milliseconds after the spawn.
	runningOnGet bool

	// find is what FindActiveJobByKey answers (the idempotency fixture).
	find *model.Job

	// getFailures makes the next N GetJob calls fail with a transient error.
	getFailures int

	counts     map[model.JobLimiter]int
	hostCounts map[string]int
	countFn    func(limiter model.JobLimiter, host string) int

	chunks      []model.JobLogChunk
	doc         *model.Doc
	lastFinish  *client.JobFinish
	createdJobs int
}

func newFakeJobAPI() *fakeJobAPI {
	return &fakeJobAPI{
		jobs:       map[string]*model.Job{},
		counts:     map[model.JobLimiter]int{},
		hostCounts: map[string]int{},
	}
}

func (f *fakeJobAPI) EnsureJobsIndexes(ctx context.Context) error { return f.ensureErr }

func (f *fakeJobAPI) CreateJob(ctx context.Context, j *model.Job) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return f.createErr
	}
	if j == nil || j.ID == "" {
		return errors.New("fake: empty job id")
	}
	cp := *j
	f.jobs[j.ID] = &cp
	f.createdJobs++
	return nil
}

func (f *fakeJobAPI) GetJob(ctx context.Context, id string) (*model.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getFailures > 0 {
		f.getFailures--
		return nil, errors.New("fake: transient store failure")
	}
	j, ok := f.jobs[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", client.ErrJobNotFound, id)
	}
	cp := *j
	if f.runningOnGet && cp.State == model.JobStarting {
		cp.State = model.JobRunning
		cp.HeartbeatAt = time.Now().UTC()
	}
	return &cp, nil
}

func (f *fakeJobAPI) ListJobs(ctx context.Context, filter client.JobFilter) ([]*model.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*model.Job, 0, len(f.jobs))
	for _, j := range f.jobs {
		if len(filter.States) > 0 {
			ok := false
			for _, s := range filter.States {
				if j.State == s {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		cp := *j
		out = append(out, &cp)
	}
	return out, nil
}

func (f *fakeJobAPI) CountActiveJobs(ctx context.Context, limiter model.JobLimiter, host string) (int, error) {
	f.mu.Lock()
	fn := f.countFn
	static := f.counts[limiter]
	hostStatic := f.hostCounts[host]
	total := 0
	for _, n := range f.counts {
		total += n
	}
	f.mu.Unlock()
	if fn != nil {
		return fn(limiter, host), nil
	}
	if host != "" {
		return hostStatic, nil
	}
	if limiter == "" {
		return total, nil
	}
	return static, nil
}

func (f *fakeJobAPI) FindActiveJobByKey(ctx context.Context, keyHash string) (*model.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.find == nil {
		return nil, nil
	}
	cp := *f.find
	return &cp, nil
}

func (f *fakeJobAPI) RequestJobCancel(ctx context.Context, id string) (*model.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", client.ErrJobNotFound, id)
	}
	j.CancelRequested = true
	cp := *j
	return &cp, nil
}

func (f *fakeJobAPI) FinishJob(ctx context.Context, id string, fin client.JobFinish) (*model.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", client.ErrJobNotFound, id)
	}
	j.State = fin.State
	j.ExitCode = fin.ExitCode
	j.Error = fin.Error
	j.FinalDocHash = fin.FinalDocHash
	j.LogSegments = fin.LogSegments
	j.LogBytes = fin.LogBytes
	j.DroppedChars = fin.DroppedChars
	j.StreamErrors = fin.StreamErrors
	j.LogTruncated = fin.LogTruncated
	j.FinishedAt = &fin.At
	cp := *j
	f.lastFinish = &fin
	return &cp, nil
}

func (f *fakeJobAPI) ReadJobLogChunks(ctx context.Context, jobID string, segment, limit int) ([]model.JobLogChunk, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if segment < 0 {
		return append([]model.JobLogChunk(nil), f.chunks...), nil
	}
	var out []model.JobLogChunk
	for _, c := range f.chunks {
		if c.Segment == segment {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeJobAPI) GetDocByHash(ctx context.Context, hash string) (*model.Doc, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.doc == nil {
		return nil, errors.New("fake: no doc")
	}
	return f.doc, nil
}

func testJobConfig() *config.Config {
	return &config.Config{
		OpenSearchPassword:  "testpw",
		JobStartGraceMS:     50,
		JobHeartbeatSeconds: 5,
	}
}

func noSpawn(t *testing.T) (jobSpawnFunc, *int) {
	t.Helper()
	calls := 0
	return func(spec *job.Spec) (<-chan error, error) {
		calls++
		return make(chan error), nil
	}, &calls
}

func TestStartJobPreflightFailureDoesNotSpawn(t *testing.T) {
	api := newFakeJobAPI()
	api.createErr = fmt.Errorf("%w: cluster is read-only", client.ErrJobStoreUnwritable)
	spawn, calls := noSpawn(t)

	res, err := startJob(context.Background(), api, testJobConfig(), jobStartRequest{
		Argv: []string{"sleep", "1"},
		Cwd:  t.TempDir(),
	}, spawn)
	if err == nil {
		t.Fatal("a failed preflight must return an error")
	}
	if *calls != 0 {
		t.Fatalf("spawn was called %d time(s) after a failed preflight", *calls)
	}
	if res.State != "refused" {
		t.Errorf("state = %q, want refused", res.State)
	}
	if api.createdJobs != 0 {
		t.Errorf("fake recorded %d created job(s), want 0", api.createdJobs)
	}
	if !strings.Contains(err.Error(), "NOT started") {
		t.Errorf("error does not say the job did not start: %v", err)
	}
}

func TestStartJobIdempotent(t *testing.T) {
	api := newFakeJobAPI()
	api.find = &model.Job{
		ID:          "existing-id",
		State:       model.JobRunning,
		Limiter:     model.JobLimiterExec,
		HeartbeatAt: time.Now().UTC(),
		CreatedAt:   time.Now().Add(-time.Minute).UTC(),
	}
	spawn, calls := noSpawn(t)

	res, err := startJob(context.Background(), api, testJobConfig(), jobStartRequest{
		Argv: []string{"go", "test", "./..."},
		Cwd:  t.TempDir(),
	}, spawn)
	if err != nil {
		t.Fatalf("startJob: %v", err)
	}
	if !res.Deduped {
		t.Error("deduped = false, want true")
	}
	if !res.Busy {
		t.Error("busy = false, want true for a dedup hit")
	}
	if res.ID != "existing-id" {
		t.Errorf("id = %q, want existing-id", res.ID)
	}
	if *calls != 0 {
		t.Errorf("spawn was called %d time(s) for an already active job", *calls)
	}
	if api.createdJobs != 0 {
		t.Errorf("a dedup hit created %d job(s), want 0", api.createdJobs)
	}
}

// TestStartJobForceBypassesDedup pins the AMEND-8 reading of --force: the word
// that overrides a soft limit also overrides the idempotency check, so the
// caller gets a second copy instead of the existing id.
func TestStartJobForceBypassesDedup(t *testing.T) {
	api := newFakeJobAPI()
	api.runningOnGet = true
	api.find = &model.Job{
		ID:          "existing-id",
		State:       model.JobRunning,
		Limiter:     model.JobLimiterExec,
		HeartbeatAt: time.Now().UTC(),
		CreatedAt:   time.Now().Add(-time.Minute).UTC(),
	}
	spawn, calls := noSpawn(t)

	res, err := startJob(context.Background(), api, testJobConfig(), jobStartRequest{
		Argv:  []string{"go", "test", "./..."},
		Cwd:   t.TempDir(),
		Force: true,
	}, spawn)
	if err != nil {
		t.Fatalf("forced start: %v", err)
	}
	if res.Deduped || res.Busy {
		t.Errorf("forced start was deduplicated: %+v", res)
	}
	if res.ID == "" || res.ID == "existing-id" {
		t.Errorf("id = %q, want a fresh id", res.ID)
	}
	if *calls != 1 {
		t.Errorf("spawn called %d time(s), want 1", *calls)
	}
	if api.createdJobs != 1 {
		t.Errorf("created %d job(s), want 1", api.createdJobs)
	}
}

// TestJobStartExitCodes pins the process-status contract: only a start that
// reached the command is 0, a dedup hit is 2 (busy), and a worker that died
// before running (or failed to exec) is 1 — nothing ran. A wrapper script must
// be able to tell "already running" from "the store is down".
func TestJobStartExitCodes(t *testing.T) {
	intPtr := func(n int) *int { return &n }
	tests := []struct {
		name string
		res  jobStartResult
		err  error
		want int
	}{
		{"created", jobStartResult{ID: "new", State: "running", started: true}, nil, 0},
		{"grace timeout, not confirmed", jobStartResult{ID: "new", State: "starting"}, nil, 0},
		{"dedup hit", jobStartResult{ID: "old", State: "running", started: true, Deduped: true, Busy: true}, nil, 2},
		{"refused", jobStartResult{State: "refused"}, errors.New("store down"), 1},
		{"worker died before running", jobStartResult{ID: "new", State: "failed"}, nil, 1},
		{"unreadable outcome", jobStartResult{ID: "new", State: "unknown", unknown: true}, nil, 1},
		{"exec failed after running was recorded", jobStartResult{ID: "new", State: "failed", started: true}, nil, 1},
		{"quick command failed after running", jobStartResult{ID: "new", State: "failed", started: true, ExitCode: intPtr(7)}, nil, 0},
		{"quick command done", jobStartResult{ID: "new", State: "done", started: true, ExitCode: intPtr(0)}, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobStartExitCode(tt.res, tt.err); got != tt.want {
				t.Errorf("jobStartExitCode = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestJobTerminalExitCode pins the --wait status: the job's own code, 0 for a
// clean done, and 1 for anything that did not finish cleanly. A signal-killed
// process reports -1 in Go and must not wrap os.Exit into a success.
// TestJobStartWritesStdout pins the stream contract: a failure with no created
// record must stay clean on stdout, while a created record keeps its id.
func TestJobStartWritesStdout(t *testing.T) {
	if jobStartWritesStdout(jobStartResult{State: "refused"}, errors.New("refused")) {
		t.Error("a refusal without a record must not write stdout")
	}
	if !jobStartWritesStdout(jobStartResult{ID: "id1", State: "failed"}, errors.New("spawn")) {
		t.Error("a created record must print its id even on a failed start")
	}
	if !jobStartWritesStdout(jobStartResult{ID: "id1", State: "running"}, nil) {
		t.Error("a successful start must write stdout")
	}
}

// TestJobStartCanWait pins the wait decision: a known dead start is not polled
// (it would stall for the never-started timeout), an unreadable one is.
func TestJobStartCanWait(t *testing.T) {
	tests := []struct {
		name string
		res  jobStartResult
		err  error
		want bool
	}{
		{"running", jobStartResult{State: "running", started: true}, nil, true},
		{"gracious starting", jobStartResult{State: "starting"}, nil, true},
		{"died before running", jobStartResult{State: "failed"}, nil, false},
		{"outcome unreadable", jobStartResult{State: "unknown", unknown: true}, nil, true},
		{"start error", jobStartResult{State: "refused"}, errors.New("store down"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobStartCanWait(tt.res, tt.err); got != tt.want {
				t.Errorf("jobStartCanWait = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestJobTerminalExitCode(t *testing.T) {
	code := func(n int) *int { return &n }
	tests := []struct {
		name string
		job  *model.Job
		want int
	}{
		{"done clean", &model.Job{State: model.JobDone, ExitCode: code(0)}, 0},
		{"done without a code", &model.Job{State: model.JobDone}, 0},
		{"done with a signal code", &model.Job{State: model.JobDone, ExitCode: code(-1)}, 1},
		{"failed with a code", &model.Job{State: model.JobFailed, ExitCode: code(7)}, 7},
		{"failed without a code", &model.Job{State: model.JobFailed}, 1},
		{"failed by signal", &model.Job{State: model.JobFailed, ExitCode: code(-1)}, 1},
		{"cancelled", &model.Job{State: model.JobCancelled, ExitCode: code(0)}, 1},
		{"lost", &model.Job{State: model.JobLost}, 1},
		{"nil record", nil, 1},
		{"code over 255", &model.Job{State: model.JobFailed, ExitCode: code(300)}, 255},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobTerminalExitCode(tt.job); got != tt.want {
				t.Errorf("jobTerminalExitCode = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestAwaitJobTerminalFollowsTheJobToItsEnd proves --wait polls instead of
// reading one snapshot: the record turns done while the waiter is running.
func TestAwaitJobTerminalFollowsTheJobToItsEnd(t *testing.T) {
	api := newFakeJobAPI()
	api.jobs["j1"] = &model.Job{ID: "j1", State: model.JobRunning, HeartbeatAt: time.Now().UTC()}

	go func() {
		time.Sleep(20 * time.Millisecond)
		code := 3
		api.mu.Lock()
		api.jobs["j1"].State = model.JobFailed
		api.jobs["j1"].ExitCode = &code
		api.mu.Unlock()
	}()

	j, err := awaitJobTerminal(context.Background(), api, "j1")
	if err != nil {
		t.Fatalf("awaitJobTerminal: %v", err)
	}
	if j.State != model.JobFailed {
		t.Errorf("state = %q, want failed", j.State)
	}
	if got := jobTerminalExitCode(j); got != 3 {
		t.Errorf("wait exit code = %d, want 3", got)
	}
}

// TestAwaitJobTerminalReportsAVanishedJob pins that a job removed mid-wait is
// an honest error, not a silent hang: --wait must terminate even when gc won
// the race.
func TestAwaitJobTerminalReportsAVanishedJob(t *testing.T) {
	api := newFakeJobAPI()
	if _, err := awaitJobTerminal(context.Background(), api, "gone"); err == nil {
		t.Fatal("awaitJobTerminal on a missing job must return an error")
	} else if !strings.Contains(err.Error(), "disappeared") {
		t.Errorf("error = %v, want the disappeared-job wording", err)
	}
}

// TestAwaitJobTerminalToleratesTransientReadErrors pins that a long --wait
// survives a blip instead of failing on the first read error.
func TestAwaitJobTerminalToleratesTransientReadErrors(t *testing.T) {
	api := newFakeJobAPI()
	api.jobs["j5"] = &model.Job{ID: "j5", State: model.JobDone}
	api.getFailures = 2

	j, err := awaitJobTerminal(context.Background(), api, "j5")
	if err != nil {
		t.Fatalf("awaitJobTerminal: %v", err)
	}
	if j.State != model.JobDone {
		t.Errorf("state = %q, want done", j.State)
	}
}

// TestAwaitJobTerminalGivesUpOnPersistentReadErrors pins that a dead store
// still ends the wait: retries are bounded.
func TestAwaitJobTerminalGivesUpOnPersistentReadErrors(t *testing.T) {
	api := newFakeJobAPI()
	api.jobs["j6"] = &model.Job{ID: "j6", State: model.JobRunning, HeartbeatAt: time.Now().UTC()}
	api.getFailures = 100

	if _, err := awaitJobTerminal(context.Background(), api, "j6"); err == nil {
		t.Fatal("awaitJobTerminal must give up after the retry budget")
	}
}

// TestAwaitJobTerminalStopsOnLost pins that a job whose pulse stopped is not
// waited for forever: it never finishes, and the shell must get an answer.
func TestAwaitJobTerminalStopsOnLost(t *testing.T) {
	api := newFakeJobAPI()
	api.jobs["j2"] = &model.Job{
		ID:                "j2",
		State:             model.JobRunning,
		HeartbeatInterval: 5,
		HeartbeatAt:       time.Now().Add(-time.Minute).UTC(),
	}
	started := time.Now()
	j, err := awaitJobTerminal(context.Background(), api, "j2")
	if err != nil {
		t.Fatalf("awaitJobTerminal: %v", err)
	}
	if j.State != model.JobRunning {
		t.Errorf("stored state = %q, want running (lost is derived)", j.State)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("waited %s for a lost job, want an immediate answer", elapsed)
	}
	if got := jobTerminalExitCode(j); got != 1 {
		t.Errorf("lost exit code = %d, want 1", got)
	}
}

func TestStartJobLimitRefusal(t *testing.T) {
	api := newFakeJobAPI()
	api.counts[model.JobLimiterExec] = 2
	cfg := testJobConfig()
	cfg.JobMaxExec = 2
	spawn, calls := noSpawn(t)

	res, err := startJob(context.Background(), api, cfg, jobStartRequest{
		Argv: []string{"make", "build"},
		Cwd:  t.TempDir(),
	}, spawn)
	if err == nil {
		t.Fatal("exceeding the exec limit without --force must refuse")
	}
	var lim *jobLimitError
	if !errors.As(err, &lim) {
		t.Fatalf("error is %T, want *jobLimitError", err)
	}
	if !strings.Contains(err.Error(), "running 2/2 (exec)") {
		t.Errorf("message lacks the limit wording: %v", err)
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Errorf("message lacks the --force hint: %v", err)
	}
	if !res.OverLimit {
		t.Error("over_limit = false, want true")
	}
	if res.State != "refused" {
		t.Errorf("state = %q, want refused", res.State)
	}
	if *calls != 0 {
		t.Errorf("spawn was called %d time(s) after a limit refusal", *calls)
	}
	if api.createdJobs != 0 {
		t.Errorf("a refused start created %d job(s)", api.createdJobs)
	}
}

func TestStartJobLimitForce(t *testing.T) {
	api := newFakeJobAPI()
	api.counts[model.JobLimiterExec] = 2
	api.runningOnGet = true
	cfg := testJobConfig()
	cfg.JobMaxExec = 2
	spawn, calls := noSpawn(t)

	res, err := startJob(context.Background(), api, cfg, jobStartRequest{
		Argv:  []string{"make", "build"},
		Cwd:   t.TempDir(),
		Force: true,
	}, spawn)
	if err != nil {
		t.Fatalf("forced start: %v", err)
	}
	if *calls != 1 {
		t.Errorf("spawn called %d time(s), want 1", *calls)
	}
	if !res.OverLimit {
		t.Error("over_limit = false, want true")
	}
	if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, " "), "over limit (forced)") {
		t.Errorf("warnings = %v, want an over-limit warning", res.Warnings)
	}
	if res.State != string(model.JobRunning) {
		t.Errorf("state = %q, want running", res.State)
	}
}

func TestStartJobMaskedArgvReachesTheStoreAndRawSpecReachesTheWorker(t *testing.T) {
	api := newFakeJobAPI()
	api.runningOnGet = true
	var gotSpec *job.Spec
	spawn := func(spec *job.Spec) (<-chan error, error) {
		gotSpec = spec
		return make(chan error), nil
	}

	argv := []string{"curl", "--password=hunter2", "https://example.com"}
	if _, err := startJob(context.Background(), api, testJobConfig(), jobStartRequest{
		Argv: argv,
		Cwd:  t.TempDir(),
	}, spawn); err != nil {
		t.Fatalf("startJob: %v", err)
	}
	stored := api.jobs[gotSpec.JobID]
	if stored == nil {
		t.Fatal("no job was stored")
	}
	if stored.Masked == 0 {
		t.Error("stored argv was not masked")
	}
	if strings.Contains(strings.Join(stored.Argv, " "), "hunter2") {
		t.Errorf("the stored argv leaked the password: %v", stored.Argv)
	}
	if gotSpec.Argv[1] != argv[1] {
		t.Errorf("worker spec argv = %q, want the RAW %q", gotSpec.Argv[1], argv[1])
	}
	if len(stored.CmdPrefix) == 0 {
		t.Error("the record carries no command-line prefix for cancel --force")
	}
}

func TestJobStatusViewLost(t *testing.T) {
	now := time.Now().UTC()
	j := &model.Job{
		ID:                "j1",
		State:             model.JobRunning,
		Limiter:           model.JobLimiterExec,
		Host:              "dev",
		HeartbeatAt:       now.Add(-2 * time.Minute),
		HeartbeatInterval: 5,
		CreatedAt:         now.Add(-10 * time.Minute),
	}
	v := jobStatusViewOf(j, now)
	if v.State != string(model.JobLost) {
		t.Errorf("state = %q, want lost", v.State)
	}
	if v.StoredState != string(model.JobRunning) {
		t.Errorf("stored_state = %q, want running", v.StoredState)
	}
	if v.HeartbeatAgeS == nil || *v.HeartbeatAgeS != 120 {
		t.Errorf("heartbeat_age_s = %v, want 120", v.HeartbeatAgeS)
	}
	if !v.Stale {
		t.Error("stale = false, want true")
	}

	var buf bytes.Buffer
	if err := writeJobStatuses(&buf, []jobStatusView{v}); err != nil {
		t.Fatal(err)
	}
	rendered := buf.String()
	if !strings.Contains(rendered, "state: lost (stored: running)") {
		t.Errorf("render lacks the lost/stored pair:\n%s", rendered)
	}
	if !strings.Contains(rendered, "pulse not refreshed for 2m0s") {
		t.Errorf("render lacks the pulse age:\n%s", rendered)
	}
}

// TestJobStatusViewSurfacesLogFailures pins that a reader learns the log has
// gaps and was cut, not just how many bytes were stored.
func TestJobStatusViewSurfacesLogFailures(t *testing.T) {
	now := time.Now().UTC()
	j := &model.Job{
		ID:           "j1",
		State:        model.JobDone,
		LogBytes:     4096,
		StreamErrors: 2,
		LogTruncated: true,
	}
	v := jobStatusViewOf(j, now)
	if v.StreamErrors != 2 || !v.LogTruncated {
		t.Fatalf("view = %+v, want stream_errors=2 and log_truncated", v)
	}

	var buf bytes.Buffer
	if err := writeJobStatuses(&buf, []jobStatusView{v}); err != nil {
		t.Fatal(err)
	}
	rendered := buf.String()
	if !strings.Contains(rendered, "stream_errors: 2") {
		t.Errorf("render lacks the stream-error count:\n%s", rendered)
	}
	if !strings.Contains(rendered, "log_truncated: true") {
		t.Errorf("render lacks the truncation warning:\n%s", rendered)
	}
}

func TestJobStatusViewFreshStartingHasNoPulse(t *testing.T) {
	now := time.Now().UTC()
	j := &model.Job{
		ID:                "j2",
		State:             model.JobStarting,
		HeartbeatInterval: 5,
		CreatedAt:         now.Add(-10 * time.Second),
	}
	v := jobStatusViewOf(j, now)
	if v.State != string(model.JobStarting) {
		t.Errorf("state = %q, want starting (inside the 60s never-started window)", v.State)
	}
	if !v.NoPulse {
		t.Error("no_pulse = false, want true")
	}
	var buf bytes.Buffer
	if err := writeJobStatuses(&buf, []jobStatusView{v}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "heartbeat: no pulse yet") {
		t.Errorf("render lacks the no-pulse line:\n%s", buf.String())
	}
}

func TestJobStatusViewTerminalIsNotStale(t *testing.T) {
	now := time.Now().UTC()
	j := &model.Job{
		ID:                "j1",
		State:             model.JobDone,
		HeartbeatAt:       now.Add(-time.Hour),
		HeartbeatInterval: 5,
		CreatedAt:         now.Add(-2 * time.Hour),
	}
	v := jobStatusViewOf(j, now)
	if v.Stale {
		t.Error("a terminal job must not be reported stale")
	}
	if v.NoPulse {
		t.Error("a terminal job must not report no_pulse")
	}
	if v.HeartbeatAgeS == nil || *v.HeartbeatAgeS != 3600 {
		t.Errorf("heartbeat_age_s = %v, want 3600 (the pulse age is still reported)", v.HeartbeatAgeS)
	}
}

func TestCancelForceRefusesForeignHost(t *testing.T) {
	api := newFakeJobAPI()
	api.jobs["j1"] = &model.Job{
		ID:          "j1",
		State:       model.JobRunning,
		Host:        "another-machine",
		HeartbeatAt: time.Now().UTC(),
		CreatedAt:   time.Now().UTC(),
	}
	res, err := cancelJob(context.Background(), api, "j1", true)
	if err == nil {
		t.Fatal("a foreign-host job must be refused, not reported as a successful kill")
	}
	if !strings.Contains(err.Error(), "another-machine") {
		t.Errorf("error = %v, want the offending host in the message", err)
	}
	if res.ID != "" {
		t.Errorf("refusal result carries id %q, want an empty result", res.ID)
	}
}

func TestCancelCooperativeLostIsHonest(t *testing.T) {
	api := newFakeJobAPI()
	now := time.Now().UTC()
	api.jobs["j1"] = &model.Job{
		ID:                "j1",
		State:             model.JobRunning,
		HeartbeatAt:       now.Add(-2 * time.Minute),
		HeartbeatInterval: 5,
		CreatedAt:         now.Add(-10 * time.Minute),
	}
	res, err := cancelJob(context.Background(), api, "j1", false)
	if err != nil {
		t.Fatalf("cancelJob: %v", err)
	}
	if res.State != string(model.JobLost) {
		t.Errorf("state = %q, want lost", res.State)
	}
	if !strings.Contains(res.Message, "lost") {
		t.Errorf("message = %q, want an honest lost wording", res.Message)
	}
}

func TestReadJobLogTextTruncationNote(t *testing.T) {
	api := newFakeJobAPI()
	api.jobs["j5"] = &model.Job{ID: "j5", State: model.JobRunning}
	api.chunks = make([]model.JobLogChunk, jobLogChunkReadLimit)
	for i := range api.chunks {
		api.chunks[i] = model.JobLogChunk{JobID: "j5", Seq: i + 1, Text: "line\n"}
	}

	text, final, note, err := readJobLogText(context.Background(), api, &config.Config{}, "j5", -1, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if final {
		t.Error("final = true, want false for a live job")
	}
	if text == "" {
		t.Fatal("text is empty")
	}
	if !strings.Contains(note, "longer than") {
		t.Errorf("note = %q, want a truncation note", note)
	}
}

func TestFilterJobLogLines(t *testing.T) {
	text := "alpha\nBeta\ngamma\n"
	if got := filterJobLogLines(text, "bet", 10); got != "Beta\n" {
		t.Errorf("grep = %q, want %q", got, "Beta\n")
	}
	if got := filterJobLogLines(text, "", 1); got != "gamma\n" {
		t.Errorf("tail = %q, want gamma", got)
	}
	if got := filterJobLogLines(text, "", 0); got != text {
		t.Errorf("tail 0 = %q, want all", got)
	}
	if got := filterJobLogLines(text, "nothing-matches", 50); got != "" {
		t.Errorf("no match = %q, want empty", got)
	}
}

func TestNormalizeJobKind(t *testing.T) {
	for _, in := range []string{"", "exec", "EXEC", " fetch "} {
		if _, err := normalizeJobKind(in); err != nil {
			t.Errorf("normalizeJobKind(%q): %v", in, err)
		}
	}
	if _, err := normalizeJobKind("compile"); err == nil {
		t.Error("an unknown kind must be rejected")
	}
}

func TestReadJobLogTextPrefersFinalDoc(t *testing.T) {
	api := newFakeJobAPI()
	api.jobs["j3"] = &model.Job{ID: "j3", State: model.JobDone, FinalDocHash: "hash1"}
	api.doc = &model.Doc{Sections: []model.Section{
		{Order: 0, Text: "first line\nsecond line"},
		{Order: 1, Text: "third line"},
	}}
	api.chunks = []model.JobLogChunk{{JobID: "j3", Text: "LIVE CHUNK"}}

	text, final, _, err := readJobLogText(context.Background(), api, &config.Config{}, "j3", -1, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !final {
		t.Error("final = false, want true when FinalDocHash is set")
	}
	if strings.Contains(text, "LIVE CHUNK") {
		t.Errorf("live chunks leaked into a consolidated read: %q", text)
	}
	for _, want := range []string{"first line", "second line", "third line"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q: %q", want, text)
		}
	}
}

// TestReadJobLogTextReadsUnconsolidatedSegment pins the fallback for a gap in
// the MIDDLE: LogDocHashes is indexed by segment number, so segment 1's chunks
// are read while the documents of segments 0 and 2 are not shifted or reused.
func TestReadJobLogTextReadsUnconsolidatedSegment(t *testing.T) {
	api := newFakeJobAPI()
	api.jobs["j6"] = &model.Job{
		ID: "j6", State: model.JobDone,
		FinalDocHash: "h3", LogSegments: 3, LogDocHashes: []string{"h1", "", "h3"},
	}
	api.doc = &model.Doc{Sections: []model.Section{{Order: 0, Text: "doc\n"}}}
	api.chunks = []model.JobLogChunk{
		{JobID: "j6", Segment: 0, Text: "dup0"},
		{JobID: "j6", Segment: 1, Text: "only-chunk\n"},
		{JobID: "j6", Segment: 2, Text: "dup2"},
	}

	text, final, note, err := readJobLogText(context.Background(), api, &config.Config{}, "j6", -1, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !final {
		t.Error("final = false, want true (the job has consolidated documents)")
	}
	if !strings.Contains(text, "only-chunk") {
		t.Errorf("the unconsolidated segment was not read: %q", text)
	}
	if strings.Contains(text, "dup0") || strings.Contains(text, "dup2") {
		t.Errorf("chunks of already-consolidated segments leaked in: %q", text)
	}
	if !strings.Contains(note, "never consolidated") {
		t.Errorf("note = %q, want a partial-consolidation warning", note)
	}
	if !strings.Contains(note, "1") {
		t.Errorf("note = %q, want the segment number", note)
	}
}

func TestReadJobLogTextLiveChunks(t *testing.T) {
	api := newFakeJobAPI()
	api.jobs["j4"] = &model.Job{ID: "j4", State: model.JobRunning}
	api.chunks = []model.JobLogChunk{
		{JobID: "j4", Text: "build ok\n"},
		{JobID: "j4", Text: "tests ok\n"},
	}
	text, final, _, err := readJobLogText(context.Background(), api, &config.Config{}, "j4", -1, "tests", 50)
	if err != nil {
		t.Fatal(err)
	}
	if final {
		t.Error("final = true, want false for a live job")
	}
	if text != "tests ok\n" {
		t.Errorf("text = %q, want the filtered chunk", text)
	}
}

// TestJobLogNoteExplainsEmptyAnswers pins the "do not print silence" rule: an
// empty log must say why — a live job is still buffering its redaction window,
// a finished one wrote nothing, or the grep matched nothing.
func TestJobLogNoteExplainsEmptyAnswers(t *testing.T) {
	now := time.Now().UTC()
	cfg := &config.Config{JobRedactTailBytes: 8 << 10}
	running := &model.Job{State: model.JobRunning, HeartbeatInterval: 5, HeartbeatAt: now.Add(-2 * time.Second)}

	note := jobLogNote(running, cfg, false, 0, nil, 0, "", now)
	if !strings.Contains(note, "no output yet") || !strings.Contains(note, "72.0 KiB") {
		t.Errorf("running job note = %q, want the chunk-plus-window threshold", note)
	}

	if note := jobLogNote(running, &config.Config{}, false, 0, nil, 0, "", now); !strings.Contains(note, "retry in a moment") {
		t.Errorf("window-off note = %q, want a plain retry hint", note)
	}

	done := &model.Job{State: model.JobDone}
	if note := jobLogNote(done, cfg, false, 0, nil, 0, "", now); !strings.Contains(note, "no output was recorded") {
		t.Errorf("finished-empty note = %q, want the honest wrote-nothing answer", note)
	}

	chunks := []model.JobLogChunk{{Text: "aaa"}}
	if note := jobLogNote(done, cfg, false, 0, chunks, 3, "zzz", now); !strings.Contains(note, "no lines match") {
		t.Errorf("grep note = %q, want a no-match explanation", note)
	}
	if note := jobLogNote(done, cfg, true, 2, nil, 0, "zzz", now); !strings.Contains(note, "consolidated output") {
		t.Errorf("final-doc grep note = %q, want a consolidated-output hint", note)
	}
	if note := jobLogNote(done, cfg, false, 0, chunks, 3, "", now); !strings.Contains(note, "streamed output is empty") {
		t.Errorf("empty-stream note = %q", note)
	}
}

// TestWorkerCommandDoesNotInheritStdio pins the isolation the MCP server
// depends on: a worker that inherits the parent's stdout would corrupt the
// JSON-RPC stream with a single stray write.
func TestWorkerCommandDoesNotInheritStdio(t *testing.T) {
	cmd := newWorkerCmd("velruna", "j1")
	if cmd.Stdout != nil || cmd.Stderr != nil {
		t.Fatalf("worker inherits parent stdio: stdout=%v stderr=%v", cmd.Stdout, cmd.Stderr)
	}
	if len(cmd.Args) != 4 || cmd.Args[1] != "job" || cmd.Args[2] != "__run" || cmd.Args[3] != "j1" {
		t.Fatalf("worker args = %v, want <exe> job __run j1", cmd.Args)
	}
	if runtime.GOOS != "windows" {
		v := reflect.ValueOf(cmd.SysProcAttr).Elem().FieldByName("Setsid")
		if !v.IsValid() || !v.Bool() {
			t.Error("the worker must be detached into its own session on unix")
		}
	}
}

// TestWorkerSpawnError pins the deferred-spawn error folding: a clean exit is
// not an error, the worker's captured stderr names the pre-running reason, and
// a spec-write failure is surfaced rather than hidden behind a bare exit code.
func TestWorkerSpawnError(t *testing.T) {
	if err := workerSpawnError(nil, nil, nil, "ignored"); err != nil {
		t.Fatalf("a clean exit must not be an error: %v", err)
	}
	err := workerSpawnError(nil, nil, errors.New("exit status 1"), "velruna job __run: read job spec: empty payload")
	if err == nil || !strings.Contains(err.Error(), "read job spec") {
		t.Errorf("the worker's stderr reason was lost: %v", err)
	}
	if err := workerSpawnError(errors.New("pipe closed"), nil, nil, ""); err == nil || !strings.Contains(err.Error(), "write spec") {
		t.Errorf("a spec write failure must surface: %v", err)
	}
}

// jobDedupStore answers just enough of the store for `job start` to reach the
// idempotency check and find one active identical job. Nothing is ever created:
// a dedup hit must stay a read-only answer. The optional mode makes the stored
// job answer GET as a terminal one ("done" or "failed" with exit 5), which is
// what `--wait` polls for.
func jobDedupStore(t *testing.T, mode ...string) string {
	t.Helper()
	url, _ := jobDedupStoreCounted(t, mode...)
	return url
}

// jobDedupStoreCounted also reports how many GETs the stored job received, so a
// test can wait until the CLI is really inside its poll loop.
func jobDedupStoreCounted(t *testing.T, mode ...string) (string, *int32) {
	t.Helper()
	final := ""
	if len(mode) > 0 {
		final = mode[0]
	}
	var gets int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Fresh per request: the binary build can outlive a heartbeat baked in
		// at server startup, and a stale active job would not dedupe.
		now := time.Now().UTC().Format(time.RFC3339Nano)
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/_security/authinfo":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"status":404}`)
		case strings.HasPrefix(r.URL.Path, "/_ingest/pipeline/"):
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"status":404}`)
				return
			}
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		case strings.HasSuffix(r.URL.Path, "/_mapping"):
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodPost && r.URL.Path == "/velruna-jobs/_search":
			_, _ = io.WriteString(w, `{"hits":{"total":{"value":1,"relation":"eq"},"hits":[{"_index":"velruna-jobs","_id":"existing-job",`+
				`"_source":{"job_id":"existing-job","key_hash":"k","cwd":"/tmp","argv":["echo","hi"],`+
				`"state":"running","limiter":"exec","host":"fake","heartbeat_at":"`+now+`",`+
				`"heartbeat_interval":5,"created_at":"`+now+`"}}]}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/velruna-jobs/_doc/existing-job":
			atomic.AddInt32(&gets, 1)
			switch final {
			case "done":
				_, _ = io.WriteString(w, `{"_index":"velruna-jobs","_id":"existing-job","found":true,"_source":{`+
					`"job_id":"existing-job","state":"done","limiter":"exec","host":"fake",`+
					`"started_at":"`+now+`","created_at":"`+now+`","exit_code":0}}`)
			case "failed":
				_, _ = io.WriteString(w, `{"_index":"velruna-jobs","_id":"existing-job","found":true,"_source":{`+
					`"job_id":"existing-job","state":"failed","limiter":"exec","host":"fake",`+
					`"started_at":"`+now+`","created_at":"`+now+`","exit_code":5,"error":"exit status 5"}}`)
			case "hang":
				_, _ = io.WriteString(w, `{"_index":"velruna-jobs","_id":"existing-job","found":true,"_source":{`+
					`"job_id":"existing-job","state":"running","limiter":"exec","host":"fake",`+
					`"heartbeat_at":"`+now+`","heartbeat_interval":5,"created_at":"`+now+`"}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"found":false}`)
			}
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &gets
}

type cliRun struct {
	stdout string
	stderr string
	code   int
}

// runJobCLI runs the real binary with stdout and stderr kept apart: the tests
// assert what a script sees on each stream, not a merged log. The context
// budget turns a hung `--wait` into a named failure instead of a test timeout.
func runJobCLI(t *testing.T, fakeURL string, args ...string) cliRun {
	t.Helper()
	exe := cliTrimBinary(t)
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = dir
	cmd.Env = childEnv([]string{
		"HOME=" + dir,
		"VELRUNA_CONF=",
		"VELRUNA_ALLOW_PLAINTEXT=1",
		"OPENSEARCH_URL=" + fakeURL,
		"OPENSEARCH_USER=testuser",
		"OPENSEARCH_PASSWORD=testpw",
	})
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ctx.Err() != nil {
			t.Fatalf("run %v timed out; stdout: %s; stderr: %s", args, stdout.String(), stderr.String())
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run %v: %v", args, err)
		}
		code = ee.ExitCode()
	}
	return cliRun{stdout: stdout.String(), stderr: stderr.String(), code: code}
}

// TestJobStartDedupExitCodeOnRealProcess pins criterion 25 on the real binary:
// a duplicate of an active job answers exit 2 with the existing id on stdout
// (stderr stays empty), so a script can tell "busy" from "started" (0) and
// from "store down" (1).
func TestJobStartDedupExitCodeOnRealProcess(t *testing.T) {
	out := runJobCLI(t, jobDedupStore(t), "job", "start", "--", "echo", "hi")
	if out.code != 2 {
		t.Fatalf("job start on an active duplicate exited %d, want 2; stdout: %s; stderr: %s", out.code, out.stdout, out.stderr)
	}
	if !strings.Contains(out.stdout, "existing-job") {
		t.Errorf("stdout does not carry the existing id: %s", out.stdout)
	}
	if !strings.Contains(out.stdout, "deduplicated") {
		t.Errorf("stdout does not say the start was deduplicated: %s", out.stdout)
	}
	if out.stderr != "" {
		t.Errorf("a busy answer must not write to stderr: %s", out.stderr)
	}
}

// TestJobStartWaitOnDuplicate pins the --wait wiring end to end: the dedup hit
// is waited out and the process exits with the existing job's own code.
func TestJobStartWaitOnDuplicate(t *testing.T) {
	t.Run("done exits 0", func(t *testing.T) {
		out := runJobCLI(t, jobDedupStore(t, "done"), "job", "start", "--wait", "--", "echo", "hi")
		if out.code != 0 {
			t.Fatalf("exit = %d, want 0; stdout: %s; stderr: %s", out.code, out.stdout, out.stderr)
		}
		if !strings.Contains(out.stdout, "state: done") {
			t.Errorf("stdout lacks the final state: %s", out.stdout)
		}
		if !strings.Contains(out.stdout, "waited for the already active job") {
			t.Errorf("stdout does not say the existing job was waited out: %s", out.stdout)
		}
		if !strings.Contains(out.stdout, "waited: true") {
			t.Errorf("stdout lacks the waited marker: %s", out.stdout)
		}
	})
	t.Run("failed returns the job code", func(t *testing.T) {
		out := runJobCLI(t, jobDedupStore(t, "failed"), "job", "start", "--wait", "--", "echo", "hi")
		if out.code != 5 {
			t.Fatalf("exit = %d, want the job's code 5; stdout: %s; stderr: %s", out.code, out.stdout, out.stderr)
		}
		if !strings.Contains(out.stdout, "exit_code: 5") {
			t.Errorf("stdout lacks the job exit code: %s", out.stdout)
		}
	})
}

// TestJobStartWaitKeepsTheIDOnFailure pins the A1 fix: when waiting fails, the
// already created job's id is still printed (with a warning) and the exit is 1.
func TestJobStartWaitKeepsTheIDOnFailure(t *testing.T) {
	// No terminal mode: the search hit dedupes, then GET answers 404 — the job
	// disappeared mid-wait.
	out := runJobCLI(t, jobDedupStore(t), "job", "start", "--wait", "--", "echo", "hi")
	if out.code != 1 {
		t.Fatalf("exit = %d, want 1; stdout: %s; stderr: %s", out.code, out.stdout, out.stderr)
	}
	if !strings.Contains(out.stdout, "existing-job") {
		t.Errorf("stdout lost the created id: %s", out.stdout)
	}
	if !strings.Contains(out.stdout, "wait failed") {
		t.Errorf("stdout lacks the wait-failure warning: %s", out.stdout)
	}
	if !strings.Contains(out.stderr, "disappeared") {
		t.Errorf("stderr does not say the job disappeared: %s", out.stderr)
	}
	if out.stderr == "" {
		t.Error("stderr must carry the wait error")
	}
}

// TestJobStartWaitInterruptKeepsTheJob pins the interrupt contract: SIGINT
// stops the wait, prints the id and exits 130; the job is left running.
func TestJobStartWaitInterruptKeepsTheJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Interrupt cannot be sent to a child process on Windows")
	}
	exe := cliTrimBinary(t)
	dir := t.TempDir()
	url, gets := jobDedupStoreCounted(t, "hang")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "job", "start", "--wait", "--", "echo", "hi")
	cmd.Dir = dir
	cmd.Env = childEnv([]string{
		"HOME=" + dir,
		"VELRUNA_CONF=",
		"VELRUNA_ALLOW_PLAINTEXT=1",
		"OPENSEARCH_URL=" + url,
		"OPENSEARCH_USER=testuser",
		"OPENSEARCH_PASSWORD=testpw",
	})
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	// A GET of the stored job proves the CLI is inside its poll loop, i.e. the
	// interrupt handler is installed: no sleep-based race.
	deadline := time.Now().Add(10 * time.Second)
	for atomic.LoadInt32(gets) == 0 {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("the CLI never polled the job; stdout: %s; stderr: %s", stdout.String(), stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal: %v", err)
	}
	err := cmd.Wait()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("wait: %v", err)
		}
		code = ee.ExitCode()
	}
	if code != 130 {
		t.Fatalf("exit = %d, want 130; stdout: %s; stderr: %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "existing-job") {
		t.Errorf("stdout lost the job id on interrupt: %s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "keeps running") {
		t.Errorf("stderr does not say the job keeps running: %s", stderr.String())
	}
}

// TestJobStartFailureExitCodeOnRealProcess pins the other half of the split:
// an unreachable store is a failure (1) with nothing on stdout, never a busy
// answer.
func TestJobStartFailureExitCodeOnRealProcess(t *testing.T) {
	out := runJobCLI(t, "http://127.0.0.1:9", "job", "start", "--", "echo", "hi")
	if out.code != 1 {
		t.Fatalf("job start against a dead store exited %d, want 1; stdout: %s; stderr: %s", out.code, out.stdout, out.stderr)
	}
	if out.stdout != "" {
		t.Errorf("a failed start must not claim a result on stdout: %s", out.stdout)
	}
	if out.stderr == "" {
		t.Error("a failed start must say why on stderr")
	}
}
