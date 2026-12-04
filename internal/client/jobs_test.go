package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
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
		// Return the active documents as real hits: the liveness readers
		// (CountActiveJobs, FindActiveJobByKey) decode sources and apply the
		// freshness rule in Go, so a bare total would not exercise them.
		var hits []string
		for _, raw := range f.docs {
			var job model.Job
			_ = json.Unmarshal(raw, &job)
			if model.ActiveJobState(job.State) {
				hits = append(hits, fmt.Sprintf(`{"_index":"velruna-jobs","_id":%q,"_source":%s}`, job.ID, string(raw)))
			}
		}
		return http.StatusOK, fmt.Sprintf(`{"hits":{"total":{"value":%d,"relation":"eq"},"hits":[%s]}}`,
			len(hits), strings.Join(hits, ","))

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
	got, err := c.FinishJob(context.Background(), "j1", JobFinish{
		State:        model.JobDone,
		ExitCode:     &exit,
		FinalDocHash: "doc1",
		At:           time.Now().UTC(),
	})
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
	got, err := c.FinishJob(context.Background(), "j1", JobFinish{
		State:    model.JobFailed,
		ExitCode: &exit,
		Error:    "late",
		At:       time.Now().UTC(),
	})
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

// TestFinishJobRecordsLogCounters pins that what the streamer knows lands in
// the job document: a reader must learn how much output it did not get without
// re-reading the log indices.
func TestFinishJobRecordsLogCounters(t *testing.T) {
	job := startingJob("j1", "k1")
	job.State = model.JobRunning
	store := newFakeJobs(job)
	c := newJobsTestClient(t, store)

	exit := 0
	hashes := []string{"doc-a", "doc-b"}
	if _, err := c.FinishJob(context.Background(), "j1", JobFinish{
		State:        model.JobDone,
		ExitCode:     &exit,
		StatsKnown:   true,
		FinalDocHash: "doc-b",
		LogSegments:  2,
		LogBytes:     12345,
		DroppedChars: 7,
		StreamErrors: 3,
		LogTruncated: true,
		LogDocHashes: hashes,
		At:           time.Now().UTC(),
	}); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}

	stored, err := c.GetJob(context.Background(), "j1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if stored.LogSegments != 2 || stored.LogBytes != 12345 || stored.DroppedChars != 7 {
		t.Errorf("counters = %d/%d/%d, want 2/12345/7",
			stored.LogSegments, stored.LogBytes, stored.DroppedChars)
	}
	if stored.StreamErrors != 3 || !stored.LogTruncated {
		t.Errorf("stream_errors/log_truncated = %d/%v, want 3/true (a reader must see lost chunks and a cut middle)",
			stored.StreamErrors, stored.LogTruncated)
	}
	if strings.Join(stored.LogDocHashes, ",") != "doc-a,doc-b" {
		t.Errorf("log_doc_hashes = %v, want [doc-a doc-b]", stored.LogDocHashes)
	}
	if stored.FinalDocHash != "doc-b" {
		t.Errorf("final_doc_hash = %q, want doc-b", stored.FinalDocHash)
	}
	if !stored.LogFinal {
		t.Error("log_final = false: the worker's own finish must mark the counters authoritative")
	}
}

// TestFinishJobWithoutStatsKeepsTheRecord pins the safety rule behind a forced
// cancel: a caller that does not know the log counters must not zero another
// writer's numbers or claim the job wrote nothing.
func TestFinishJobWithoutStatsKeepsTheRecord(t *testing.T) {
	job := startingJob("j1", "k1")
	job.State = model.JobRunning
	job.LogSegments = 2
	job.LogBytes = 4096
	job.StreamErrors = 1
	job.LogDocHashes = []string{"doc-a"}
	job.LogFinal = true
	store := newFakeJobs(job)
	c := newJobsTestClient(t, store)

	if _, err := c.FinishJob(context.Background(), "j1", JobFinish{
		State: model.JobCancelled,
		Error: "canceled with --force",
		At:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}
	stored, err := c.GetJob(context.Background(), "j1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if stored.LogSegments != 2 || stored.LogBytes != 4096 || stored.StreamErrors != 1 {
		t.Errorf("counters were zeroed by a stats-less finish: %+v", stored)
	}
	if stored.LogConsolidated() {
		t.Error("the preserved counters say a partially consolidated job is safe to prune; the chunks would be lost")
	}
}

func TestDeleteJobLogChunksUsesDeleteByQuery(t *testing.T) {
	c, fake := newFakeClient(t, func(r recordedRequest) (int, string) {
		if r.Method == http.MethodPost && r.Path == "/velruna-joblogs-*/_delete_by_query" {
			return http.StatusOK, `{"deleted":4,"failures":[]}`
		}
		return http.StatusInternalServerError, `{"error":"unexpected request: ` + r.Method + ` ` + r.Path + `"}`
	})

	n, err := c.DeleteJobLogChunks(context.Background(), "j1")
	if err != nil {
		t.Fatalf("DeleteJobLogChunks: %v", err)
	}
	if n != 4 {
		t.Errorf("deleted = %d, want 4", n)
	}
	reqs := fake.requestsFor(http.MethodPost, "/velruna-joblogs-*/_delete_by_query")
	if len(reqs) != 1 {
		t.Fatalf("delete-by-query requests = %d, want 1", len(reqs))
	}
	if got := reqs[0].Query.Get("refresh"); got != "true" {
		t.Errorf("refresh = %q, want true", got)
	}
	if !strings.Contains(reqs[0].Body, `"job_id":"j1"`) {
		t.Errorf("body does not scope the delete to the job: %s", reqs[0].Body)
	}
}

func TestDeleteJobLogChunksMissingIndicesIsZero(t *testing.T) {
	c, _ := newFakeClient(t, func(r recordedRequest) (int, string) {
		return http.StatusNotFound, `{"status":404,"error":{"type":"index_not_found_exception","reason":"no such index"}}`
	})

	n, err := c.DeleteJobLogChunks(context.Background(), "j1")
	if err != nil {
		t.Fatalf("a missing log index must be zero chunks, got error: %v", err)
	}
	if n != 0 {
		t.Errorf("deleted = %d, want 0", n)
	}
}

func TestDeleteJobLogIndicesBeforeDeletesOnlyOldDays(t *testing.T) {
	c, fake := newFakeClient(t, func(r recordedRequest) (int, string) {
		switch {
		case r.Method == http.MethodGet && r.Path == "/velruna-joblogs-*/_settings":
			return http.StatusOK, `{
				"velruna-joblogs-2026.11.01":{"settings":{}},
				"velruna-joblogs-2026.11.05":{"settings":{}},
				"velruna-joblogs-not-a-day":{"settings":{}},
				"velruna-joblogs-2026.01.20-extra":{"settings":{}},
				"other-index-2020.01.01":{"settings":{}}
			}`
		case r.Method == http.MethodPost && r.Path == "/velruna-joblogs-2026.11.01/_search":
			// One consolidated job: its chunks are redundant.
			return http.StatusOK, `{"hits":{"total":{"value":1},"hits":[]},"aggregations":{"jobs":{"sum_other_doc_count":0,"buckets":[{"key":"j-old","doc_count":3}]}}}`
		case r.Method == http.MethodGet && r.Path == "/velruna-jobs/_doc/j-old":
			return http.StatusOK, `{"_index":"velruna-jobs","_id":"j-old","found":true,"_source":{"job_id":"j-old","state":"done","final_doc_hash":"h1"}}`
		case r.Method == http.MethodDelete && strings.HasPrefix(r.Path, "/velruna-joblogs-"):
			return http.StatusOK, `{"acknowledged":true}`
		}
		return http.StatusInternalServerError, `{"error":"unexpected request: ` + r.Method + ` ` + r.Path + `"}`
	})

	cutoff := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	deleted, skipped, err := c.DeleteJobLogIndicesBefore(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("DeleteJobLogIndicesBefore: %v", err)
	}
	if strings.Join(deleted, ",") != "velruna-joblogs-2026.11.01" {
		t.Fatalf("deleted indices = %v, want only the day older than the cutoff", deleted)
	}
	if len(skipped) != 0 {
		t.Errorf("skipped = %v, want none (the only old index is consolidated)", skipped)
	}
	deletes := fake.requestsFor(http.MethodDelete, "/velruna-joblogs-2026.11.01")
	if len(deletes) != 1 {
		t.Fatalf("delete requests = %d, want 1", len(deletes))
	}
	if got := deletes[0].Query.Get("ignore_unavailable"); got != "true" {
		t.Errorf("ignore_unavailable = %q, want true", got)
	}
}

// TestDeleteJobLogIndicesBeforeKeepsUnconsolidated pins the blocker: an index
// holding chunks of a job with no final document is the only copy of that
// output and must survive the sweep.
func TestDeleteJobLogIndicesBeforeKeepsUnconsolidated(t *testing.T) {
	c, fake := newFakeClient(t, func(r recordedRequest) (int, string) {
		switch {
		case r.Method == http.MethodGet && r.Path == "/velruna-joblogs-*/_settings":
			return http.StatusOK, `{"velruna-joblogs-2026.11.01":{"settings":{}}}`
		case r.Method == http.MethodPost && r.Path == "/velruna-joblogs-2026.11.01/_search":
			return http.StatusOK, `{"hits":{"total":{"value":2},"hits":[]},"aggregations":{"jobs":{"sum_other_doc_count":0,"buckets":[{"key":"j-ok","doc_count":2},{"key":"j-bad","doc_count":1}]}}}`
		case r.Method == http.MethodGet && r.Path == "/velruna-jobs/_doc/j-ok":
			return http.StatusOK, `{"_index":"velruna-jobs","_id":"j-ok","found":true,"_source":{"job_id":"j-ok","state":"done","final_doc_hash":"h1"}}`
		case r.Method == http.MethodGet && r.Path == "/velruna-jobs/_doc/j-bad":
			return http.StatusOK, `{"_index":"velruna-jobs","_id":"j-bad","found":true,"_source":{"job_id":"j-bad","state":"failed","log_segments":1,"log_doc_hashes":[]}}`
		}
		return http.StatusInternalServerError, `{"error":"unexpected request: ` + r.Method + ` ` + r.Path + `"}`
	})

	cutoff := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	deleted, skipped, err := c.DeleteJobLogIndicesBefore(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("DeleteJobLogIndicesBefore: %v", err)
	}
	if len(deleted) != 0 {
		t.Errorf("deleted = %v, want none: the index holds an unconsolidated job", deleted)
	}
	if strings.Join(skipped, ",") != "velruna-joblogs-2026.11.01" {
		t.Errorf("skipped = %v, want the index with j-bad", skipped)
	}
	if len(fake.requestsFor(http.MethodDelete, "/velruna-joblogs-")) != 0 {
		t.Error("the sweep deleted an index it could not prove redundant")
	}
}

// TestDeleteJobLogIndicesBeforeKeepsPartiallyConsolidated pins the segment-level
// safety rule: a job whose FinalDocHash is set but whose LogDocHashes cover
// fewer segments than LogSegments records is only partially consolidated. Its
// chunks are still the only copy of the missing segments, so the index must
// survive. Checking only FinalDocHash would wrongly delete it.
func TestDeleteJobLogIndicesBeforeKeepsPartiallyConsolidated(t *testing.T) {
	c, fake := newFakeClient(t, func(r recordedRequest) (int, string) {
		switch {
		case r.Method == http.MethodGet && r.Path == "/velruna-joblogs-*/_settings":
			return http.StatusOK, `{"velruna-joblogs-2026.11.01":{"settings":{}}}`
		case r.Method == http.MethodPost && r.Path == "/velruna-joblogs-2026.11.01/_search":
			return http.StatusOK, `{"hits":{"total":{"value":1},"hits":[]},"aggregations":{"jobs":{"sum_other_doc_count":0,"buckets":[{"key":"j-partial","doc_count":3}]}}}`
		case r.Method == http.MethodGet && r.Path == "/velruna-jobs/_doc/j-partial":
			// Three closed segments, but only two consolidated documents: the
			// third segment's chunks are the only copy of its output.
			return http.StatusOK, `{"_index":"velruna-jobs","_id":"j-partial","found":true,"_source":{"job_id":"j-partial","state":"done","log_segments":3,"log_doc_hashes":["h1","h2"],"final_doc_hash":"h2"}}`
		}
		return http.StatusInternalServerError, `{"error":"unexpected request: ` + r.Method + ` ` + r.Path + `"}`
	})

	cutoff := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	deleted, skipped, err := c.DeleteJobLogIndicesBefore(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("DeleteJobLogIndicesBefore: %v", err)
	}
	if len(deleted) != 0 {
		t.Errorf("deleted = %v, want none: the index holds a partially consolidated job", deleted)
	}
	if strings.Join(skipped, ",") != "velruna-joblogs-2026.11.01" {
		t.Errorf("skipped = %v, want the index with the partially consolidated job", skipped)
	}
	if len(fake.requestsFor(http.MethodDelete, "/velruna-joblogs-")) != 0 {
		t.Error("the sweep deleted an index whose chunks are still the only copy of a segment")
	}
}

// TestDeleteJobLogIndicesBeforeKeepsForcedCancelRecord pins the other half of
// the blocker: a record closed by `cancel --force` carries zeroed log counters
// and no log_final, because that writer never measured the stream. Zero
// counters must not be read as "this job wrote nothing", or the index holding
// a killed worker's chunks would be deleted.
func TestDeleteJobLogIndicesBeforeKeepsForcedCancelRecord(t *testing.T) {
	c, fake := newFakeClient(t, func(r recordedRequest) (int, string) {
		switch {
		case r.Method == http.MethodGet && r.Path == "/velruna-joblogs-*/_settings":
			return http.StatusOK, `{"velruna-joblogs-2026.11.01":{"settings":{}}}`
		case r.Method == http.MethodPost && r.Path == "/velruna-joblogs-2026.11.01/_search":
			return http.StatusOK, `{"hits":{"total":{"value":1},"hits":[]},"aggregations":{"jobs":{"sum_other_doc_count":0,"buckets":[{"key":"j-forced","doc_count":3}]}}}`
		case r.Method == http.MethodGet && r.Path == "/velruna-jobs/_doc/j-forced":
			return http.StatusOK, `{"_index":"velruna-jobs","_id":"j-forced","found":true,"_source":{"job_id":"j-forced","state":"cancelled"}}`
		}
		return http.StatusInternalServerError, `{"error":"unexpected request: ` + r.Method + ` ` + r.Path + `"}`
	})

	cutoff := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	deleted, skipped, err := c.DeleteJobLogIndicesBefore(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("DeleteJobLogIndicesBefore: %v", err)
	}
	if len(deleted) != 0 {
		t.Errorf("deleted = %v, want none: a forced cancel cannot prove the chunks redundant", deleted)
	}
	if strings.Join(skipped, ",") != "velruna-joblogs-2026.11.01" {
		t.Errorf("skipped = %v, want the index with the forced-cancel record", skipped)
	}
	if len(fake.requestsFor(http.MethodDelete, "/velruna-joblogs-")) != 0 {
		t.Error("the sweep deleted an index whose job never reported its log counters")
	}
}

// pruneHits deliberately includes records the query should have filtered out
// (running, starting, recent): the state whitelist and the cutoff must hold in
// code even if the store returns them.
const pruneHits = `{"hits":{"total":{"value":6},"hits":[
	{"_index":"velruna-jobs","_id":"old-done","_seq_no":1,"_primary_term":1,"_source":{"job_id":"old-done","state":"done","log_final":true,"finished_at":"2026-11-01T00:00:00Z"}},
	{"_index":"velruna-jobs","_id":"old-failed","_seq_no":2,"_primary_term":1,"_source":{"job_id":"old-failed","state":"failed","log_final":true,"finished_at":"2026-11-02T00:00:00Z"}},
	{"_index":"velruna-jobs","_id":"old-cancelled","_seq_no":3,"_primary_term":1,"_source":{"job_id":"old-cancelled","state":"cancelled","log_final":true,"finished_at":"2026-11-01T12:00:00Z"}},
	{"_index":"velruna-jobs","_id":"old-running","_seq_no":4,"_primary_term":1,"_source":{"job_id":"old-running","state":"running","finished_at":"2026-11-01T00:00:00Z"}},
	{"_index":"velruna-jobs","_id":"old-starting","_seq_no":5,"_primary_term":1,"_source":{"job_id":"old-starting","state":"starting"}},
	{"_index":"velruna-jobs","_id":"recent-done","_seq_no":6,"_primary_term":1,"_source":{"job_id":"recent-done","state":"done","finished_at":"2026-11-04T12:00:00Z"}}
]}}`

func pruneResponder(conflict map[string]bool) func(recordedRequest) (int, string) {
	return func(r recordedRequest) (int, string) {
		switch {
		case r.Method == http.MethodPost && r.Path == "/velruna-jobs/_search":
			return http.StatusOK, pruneHits
		case r.Method == http.MethodDelete && strings.HasPrefix(r.Path, "/velruna-jobs/_doc/"):
			id := strings.TrimPrefix(r.Path, "/velruna-jobs/_doc/")
			if conflict[id] {
				return http.StatusConflict, `{"status":409,"error":{"type":"version_conflict_engine_exception","reason":"version conflict"}}`
			}
			return http.StatusOK, `{"result":"deleted"}`
		}
		return http.StatusInternalServerError, `{"error":"unexpected request: ` + r.Method + ` ` + r.Path + `"}`
	}
}

func pruneDeletedIDs(f *fakeOpenSearch) []string {
	var out []string
	for _, r := range f.requests {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.Path, "/velruna-jobs/_doc/") {
			out = append(out, strings.TrimPrefix(r.Path, "/velruna-jobs/_doc/"))
		}
	}
	sort.Strings(out)
	return out
}

func TestPruneTerminalJobsDeletesOnlyTerminalOlderThanCutoff(t *testing.T) {
	c, fake := newFakeClient(t, pruneResponder(nil))
	cutoff := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

	got, err := c.PruneTerminalJobs(context.Background(), cutoff, false)
	if err != nil {
		t.Fatalf("PruneTerminalJobs: %v", err)
	}
	sort.Strings(got)
	want := []string{"old-cancelled", "old-done", "old-failed"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("pruned = %v, want %v (active/stale and recent records must stay)", got, want)
	}
	if deleted := pruneDeletedIDs(fake); strings.Join(deleted, ",") != strings.Join(want, ",") {
		t.Errorf("deleted documents = %v, want %v", deleted, want)
	}

	search := fake.requestsFor(http.MethodPost, "/velruna-jobs/_search")
	if len(search) != 1 {
		t.Fatalf("search requests = %d, want 1", len(search))
	}
	if got := search[0].Query.Get("seq_no_primary_term"); got != "true" {
		t.Errorf("seq_no_primary_term = %q, want true (CAS needs the version pair)", got)
	}
	for _, want := range []string{`"done"`, `"failed"`, `"cancelled"`, `"2026-11-03T00:00:00Z"`} {
		if !strings.Contains(search[0].Body, want) {
			t.Errorf("search body misses %s: %s", want, search[0].Body)
		}
	}
}

func TestPruneTerminalJobsSkipsCASConflict(t *testing.T) {
	c, fake := newFakeClient(t, pruneResponder(map[string]bool{"old-done": true}))
	cutoff := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

	got, err := c.PruneTerminalJobs(context.Background(), cutoff, false)
	if err != nil {
		t.Fatalf("a CAS conflict must be skipped, not fail the sweep: %v", err)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "old-cancelled,old-failed" {
		t.Errorf("pruned = %v, want [old-cancelled old-failed]", got)
	}
	if deleted := pruneDeletedIDs(fake); strings.Join(deleted, ",") != "old-cancelled,old-done,old-failed" {
		t.Errorf("delete attempts = %v, want all three attempted", deleted)
	}
}

func TestPruneTerminalJobsDryRunDoesNotDelete(t *testing.T) {
	c, fake := newFakeClient(t, pruneResponder(nil))
	cutoff := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

	got, err := c.PruneTerminalJobs(context.Background(), cutoff, true)
	if err != nil {
		t.Fatalf("PruneTerminalJobs dry run: %v", err)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "old-cancelled,old-done,old-failed" {
		t.Errorf("plan = %v, want the three old terminal records", got)
	}
	if deleted := pruneDeletedIDs(fake); len(deleted) != 0 {
		t.Errorf("dry run deleted %v", deleted)
	}
}

func TestPruneTerminalJobsRefusesZeroCutoff(t *testing.T) {
	c, fake := newFakeClient(t, pruneResponder(nil))
	if _, err := c.PruneTerminalJobs(context.Background(), time.Time{}, false); err == nil {
		t.Fatal("a zero cutoff must be refused: it would mean every finished record")
	}
	if len(fake.requests) != 0 {
		t.Errorf("a refused prune must not touch the store, saw %d requests", len(fake.requests))
	}
}

func TestCountActiveJobs(t *testing.T) {
	active := startingJob("j1", "k1")
	active.State = model.JobRunning
	active.HeartbeatAt = time.Now().UTC()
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

// TestCountActiveJobsIgnoresStaleSlots pins the freshness rule: a crashed
// host must not block every future start for the whole retention window, while
// a document that declares a slower pulse is still counted at its own cadence.
func TestCountActiveJobsIgnoresStaleSlots(t *testing.T) {
	now := time.Now().UTC()

	fresh := startingJob("fresh", "k1")
	fresh.State = model.JobRunning
	fresh.HeartbeatAt = now

	stale := startingJob("stale", "k2")
	stale.State = model.JobRunning
	stale.HeartbeatAt = now.Add(-2 * time.Minute)

	slow := startingJob("slow", "k3")
	slow.State = model.JobRunning
	slow.HeartbeatInterval = 60 // 6*60s grace: still fresh at 2m
	slow.HeartbeatAt = now.Add(-2 * time.Minute)

	old := startingJob("old-start", "k4")
	old.CreatedAt = now.Add(-2 * time.Minute) // starting past the 60s grace

	store := newFakeJobs(fresh, stale, slow, old)
	c := newJobsTestClient(t, store)

	n, err := c.CountActiveJobs(context.Background(), "", "")
	if err != nil {
		t.Fatalf("CountActiveJobs: %v", err)
	}
	if n != 2 {
		t.Errorf("active = %d, want 2 (fresh + slow-cadence; a stale pulse and an old starting row hold no slot)", n)
	}
}

// TestFindActiveJobByKeyUsesFreshness pins the idempotency fix: a stale active
// record must not answer dedupe forever, while a fresh one still does.
func TestFindActiveJobByKeyUsesFreshness(t *testing.T) {
	now := time.Now().UTC()

	stale := startingJob("stale", "kh")
	stale.State = model.JobRunning
	stale.HeartbeatAt = now.Add(-2 * time.Minute)
	c := newJobsTestClient(t, newFakeJobs(stale))

	got, err := c.FindActiveJobByKey(context.Background(), "kh")
	if err != nil {
		t.Fatalf("FindActiveJobByKey(stale): %v", err)
	}
	if got != nil {
		t.Fatalf("a stale record answered dedupe: %+v", got)
	}

	fresh := startingJob("fresh", "kh")
	fresh.State = model.JobRunning
	fresh.HeartbeatAt = now
	c = newJobsTestClient(t, newFakeJobs(fresh))

	got, err = c.FindActiveJobByKey(context.Background(), "kh")
	if err != nil {
		t.Fatalf("FindActiveJobByKey(fresh): %v", err)
	}
	if got == nil || got.ID != "fresh" {
		t.Fatalf("fresh record = %+v, want fresh", got)
	}
}
