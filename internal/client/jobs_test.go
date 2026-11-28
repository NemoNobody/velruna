package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NemoNobody/velruna/internal/model"
)

// fakeJobs is a stateful stand-in for the jobs index: it keeps documents and
// their version pairs, honours op_type=create and if_seq_no, and can be told
// to fail writes or hide the read-back. Lifecycle rules (preflight, CAS
// retry, cancel-wins-finish) are about the sequence of HTTP calls, so a canned
// responder cannot pin them.
type fakeJobs struct {
	mu        sync.Mutex
	docs      map[string][]byte
	seq       map[string]int
	nextSeq   int
	readOnly  bool
	hideRead  bool
	conflicts int // upcoming CAS writes answered with 409
}

func newFakeJobs(docs ...*model.Job) *fakeJobs {
	f := &fakeJobs{docs: map[string][]byte{}, seq: map[string]int{}, nextSeq: 1}
	for _, d := range docs {
		raw, _ := json.Marshal(d)
		f.docs[d.ID] = raw
		f.seq[d.ID] = f.nextSeq
		f.nextSeq++
	}
	return f
}

func (f *fakeJobs) handle(r recordedRequest) (int, string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := r.Path

	switch {
	case strings.HasSuffix(path, "/_search"):
		active := 0
		for _, raw := range f.docs {
			var job model.Job
			_ = json.Unmarshal(raw, &job)
			if model.ActiveJobState(job.State) {
				active++
			}
		}
		return http.StatusOK, fmt.Sprintf(`{"hits":{"total":{"value":%d,"relation":"eq"},"hits":[]}}`, active)

	case strings.Contains(path, "/_create/"):
		if f.readOnly {
			return http.StatusForbidden, `{"error":{"type":"cluster_block_exception","reason":"index [velruna-jobs] blocked by: [FORBIDDEN/12/index read-only / allow delete (api)]"}}`
		}
		id := path[strings.LastIndex(path, "/")+1:]
		if _, ok := f.docs[id]; ok {
			return http.StatusConflict, `{"error":{"type":"version_conflict_engine_exception","reason":"document already exists"},"status":409}`
		}
		f.docs[id] = []byte(r.Body)
		f.seq[id] = f.nextSeq
		f.nextSeq++
		return http.StatusCreated, `{"result":"created"}`

	case strings.Contains(path, "/_doc/"):
		id := path[strings.LastIndex(path, "/")+1:]
		raw, ok := f.docs[id]
		if r.Method == http.MethodGet {
			if !ok || f.hideRead {
				return http.StatusNotFound, `{"found":false}`
			}
			return http.StatusOK, fmt.Sprintf(`{"_index":"velruna-jobs","_id":%q,"found":true,"_seq_no":%d,"_primary_term":1,"_source":%s}`,
				id, f.seq[id], string(raw))
		}
		// A write: honour op_type=create and the conditional version.
		if r.Query.Get("op_type") == "create" {
			if ok {
				return http.StatusConflict, `{"error":{"type":"version_conflict_engine_exception","reason":"document already exists"},"status":409}`
			}
		}
		if f.readOnly {
			return http.StatusForbidden, `{"error":{"type":"cluster_block_exception","reason":"index [velruna-jobs] blocked by: [FORBIDDEN/12/index read-only / allow delete (api)]"}}`
		}
		if r.Query.Get("if_seq_no") != "" {
			if f.conflicts > 0 {
				f.conflicts--
				return http.StatusConflict, `{"error":{"type":"version_conflict_engine_exception","reason":"version conflict"},"status":409}`
			}
			want := r.Query.Get("if_seq_no")
			if fmt.Sprint(f.seq[id]) != want {
				return http.StatusConflict, `{"error":{"type":"version_conflict_engine_exception","reason":"version conflict"},"status":409}`
			}
		}
		f.docs[id] = []byte(r.Body)
		f.seq[id] = f.nextSeq
		f.nextSeq++
		return http.StatusOK, `{"result":"updated"}`

	case r.Method == http.MethodHead:
		return http.StatusOK, ""
	case r.Method == http.MethodPut || r.Method == http.MethodPost:
		// index creation / settings
		return http.StatusOK, `{"acknowledged":true}`
	}
	return http.StatusOK, `{}`
}

func newJobsTestClient(t *testing.T, store *fakeJobs) *Client {
	t.Helper()
	c, _ := newFakeClient(t, func(r recordedRequest) (int, string) { return store.handle(r) })
	return c
}

func startingJob(id, key string) *model.Job {
	return &model.Job{
		ID:                id,
		KeyHash:           key,
		Cwd:               "/tmp/work",
		Argv:              []string{"sleep", "5"},
		State:             model.JobStarting,
		Limiter:           model.JobLimiterExec,
		Host:              "test-host",
		CreatedAt:         time.Now().UTC(),
		HeartbeatInterval: 5,
	}
}

// TestCreateJobRequiresReadBack pins the preflight: an accepted write that
// cannot be read back is not a usable job store, and the caller must not spawn
// anything.
func TestCreateJobRequiresReadBack(t *testing.T) {
	store := newFakeJobs()
	store.hideRead = true
	c := newJobsTestClient(t, store)

	err := c.CreateJob(context.Background(), startingJob("j1", "k1"))
	if !errors.Is(err, ErrJobStoreUnwritable) {
		t.Fatalf("CreateJob = %v, want ErrJobStoreUnwritable", err)
	}
}

// TestCreateJobRefusesReadOnlyCluster pins that a blocked cluster fails the
// preflight instead of letting a worker run blind.
func TestCreateJobRefusesReadOnlyCluster(t *testing.T) {
	store := newFakeJobs()
	store.readOnly = true
	c := newJobsTestClient(t, store)

	err := c.CreateJob(context.Background(), startingJob("j1", "k1"))
	if !errors.Is(err, ErrJobStoreUnwritable) {
		t.Fatalf("CreateJob = %v, want ErrJobStoreUnwritable", err)
	}
	if _, ok := store.docs["j1"]; ok {
		t.Error("a rejected preflight must not leave a job document behind")
	}
}

func TestCreateJobWritesCreateWithRefresh(t *testing.T) {
	store := newFakeJobs()
	c, fake := newFakeClient(t, func(r recordedRequest) (int, string) { return store.handle(r) })

	if err := c.CreateJob(context.Background(), startingJob("j1", "k1")); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	reqs := fake.requestsFor(http.MethodPut, "/velruna-jobs/_doc/j1")
	var create *recordedRequest
	for i := range reqs {
		if reqs[i].Query.Get("op_type") == "create" {
			create = &reqs[i]
		}
	}
	if create == nil {
		t.Fatalf("no op_type=create request for j1; saw %d writes", len(reqs))
	}
	if got := create.Query.Get("refresh"); got != "wait_for" {
		t.Errorf("refresh = %q, want wait_for", got)
	}
}

// TestMarkJobRunningWritesBeforeExec pins the write order invariant through the
// document: the worker's first CAS moves starting→running and records pid and
// the pulse, and a 409 is retried rather than surfaced.
func TestMarkJobRunningWritesBeforeExec(t *testing.T) {
	job := startingJob("j1", "k1")
	store := newFakeJobs(job)
	store.conflicts = 1 // one lost CAS race, then success
	c := newJobsTestClient(t, store)

	now := time.Now().UTC()
	got, err := c.MarkJobRunning(context.Background(), "j1", 4242, 777, now)
	if err != nil {
		t.Fatalf("MarkJobRunning: %v", err)
	}
	if got.State != model.JobRunning {
		t.Errorf("state = %q, want running", got.State)
	}
	if got.Pid != 4242 || got.PidStartTime != 777 {
		t.Errorf("pid/start = %d/%d, want 4242/777", got.Pid, got.PidStartTime)
	}
	if got.HeartbeatAt.IsZero() {
		t.Error("marking running must set the first pulse")
	}

	stored, err := c.GetJob(context.Background(), "j1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if stored.State != model.JobRunning || stored.Pid != 4242 {
		t.Errorf("stored job = %+v, want the running transition persisted", stored)
	}
}

// TestFinishJobCancelWins pins the race resolution: a completion that found
// the cancel flag set becomes cancelled, never done — one writer, one winner.
func TestFinishJobCancelWins(t *testing.T) {
	job := startingJob("j1", "k1")
	job.State = model.JobRunning
	job.CancelRequested = true
	store := newFakeJobs(job)
	c := newJobsTestClient(t, store)

	exit := 0
	got, err := c.FinishJob(context.Background(), "j1", model.JobDone, &exit, "", "doc1", false, time.Now().UTC())
	if err != nil {
		t.Fatalf("FinishJob: %v", err)
	}
	if got.State != model.JobCancelled {
		t.Fatalf("state = %q, want cancelled (cancel requested before finish)", got.State)
	}
}

func TestFinishJobIsIdempotent(t *testing.T) {
	job := startingJob("j1", "k1")
	job.State = model.JobDone
	store := newFakeJobs(job)
	c := newJobsTestClient(t, store)

	exit := 3
	got, err := c.FinishJob(context.Background(), "j1", model.JobFailed, &exit, "late", "", false, time.Now().UTC())
	if err != nil {
		t.Fatalf("FinishJob on terminal job: %v", err)
	}
	if got.State != model.JobDone || got.ExitCode != nil {
		t.Errorf("a retried finish rewrote a terminal record: %+v", got)
	}
}

func TestRequestJobCancelRefusesTerminal(t *testing.T) {
	job := startingJob("j1", "k1")
	job.State = model.JobCancelled
	store := newFakeJobs(job)
	c := newJobsTestClient(t, store)

	if _, err := c.RequestJobCancel(context.Background(), "j1"); !errors.Is(err, ErrJobFinished) {
		t.Fatalf("RequestJobCancel = %v, want ErrJobFinished", err)
	}
}

func TestHeartbeatRefreshesPulseAndSurfacesCancel(t *testing.T) {
	job := startingJob("j1", "k1")
	job.State = model.JobRunning
	job.CancelRequested = true
	store := newFakeJobs(job)
	c := newJobsTestClient(t, store)

	now := time.Now().UTC()
	got, err := c.HeartbeatJob(context.Background(), "j1", now)
	if err != nil {
		t.Fatalf("HeartbeatJob: %v", err)
	}
	if !got.HeartbeatAt.Equal(now) {
		t.Errorf("heartbeat_at = %s, want %s", got.HeartbeatAt, now)
	}
	if !got.CancelRequested {
		t.Error("the pulse response must carry the cancel flag for the worker")
	}
}

func TestAppendJobLogChunkIsIdempotent(t *testing.T) {
	store := newFakeJobs()
	c := newJobsTestClient(t, store)

	chunk := &model.JobLogChunk{JobID: "j1", Segment: 0, Seq: 1, Text: "hello", TS: time.Now().UTC()}
	if err := c.AppendJobLogChunk(context.Background(), chunk); err != nil {
		t.Fatalf("first append: %v", err)
	}
	// A retried append hits op_type=create on the same deterministic id and
	// must be swallowed, not reported.
	if err := c.AppendJobLogChunk(context.Background(), chunk); err != nil {
		t.Fatalf("retried append: %v", err)
	}
}

func TestCountActiveJobs(t *testing.T) {
	active := startingJob("j1", "k1")
	active.State = model.JobRunning
	done := startingJob("j2", "k2")
	done.State = model.JobDone
	start := startingJob("j3", "k3")

	store := newFakeJobs(active, done, start)
	c := newJobsTestClient(t, store)

	n, err := c.CountActiveJobs(context.Background(), "", "")
	if err != nil {
		t.Fatalf("CountActiveJobs: %v", err)
	}
	if n != 2 {
		t.Errorf("active = %d, want 2 (running + starting, not done)", n)
	}
}
