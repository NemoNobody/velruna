package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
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
	if res.ID != "existing-id" {
		t.Errorf("id = %q, want existing-id", res.ID)
	}
	if *calls != 0 {
		t.Errorf("spawn was called %d time(s) for an already active job", *calls)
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
	if !strings.Contains(note, "no output yet") || !strings.Contains(note, "8.0 KiB") {
		t.Errorf("running job note = %q, want the buffered-window explanation", note)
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
	cmd := newWorkerCmd("velruna")
	if cmd.Stdout != nil || cmd.Stderr != nil {
		t.Fatalf("worker inherits parent stdio: stdout=%v stderr=%v", cmd.Stdout, cmd.Stderr)
	}
	if len(cmd.Args) < 3 || cmd.Args[1] != "job" || cmd.Args[2] != "__run" {
		t.Fatalf("worker args = %v, want <exe> job __run", cmd.Args)
	}
	if runtime.GOOS != "windows" {
		v := reflect.ValueOf(cmd.SysProcAttr).Elem().FieldByName("Setsid")
		if !v.IsValid() || !v.Bool() {
			t.Error("the worker must be detached into its own session on unix")
		}
	}
}
