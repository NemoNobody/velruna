package job

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NemoNobody/velruna/internal/config"
	"github.com/NemoNobody/velruna/internal/model"
)

var errSweepTest = errors.New("sweep test error")

// fakeGCStore records the thresholds and dry-run flag a sweep passed down. It
// also implements the optional list-only capability, so a dry run can be
// checked against both branches.
type fakeGCStore struct {
	jobs    []string
	indices []string
	skipped []string

	pruneErr error
	indexErr error

	pruneCalls  int
	deleteCalls int
	listCalls   int

	// calls records the method order so a test can pin "index safety before
	// pruning records".
	calls []string

	jobCutoff   time.Time
	indexCutoff time.Time
	jobDryRun   bool
}

func (f *fakeGCStore) PruneTerminalJobs(_ context.Context, olderThan time.Time, dryRun bool) ([]string, error) {
	f.pruneCalls++
	f.calls = append(f.calls, "prune")
	f.jobCutoff = olderThan
	f.jobDryRun = dryRun
	if f.pruneErr != nil {
		return nil, f.pruneErr
	}
	return f.jobs, nil
}

func (f *fakeGCStore) DeleteJobLogIndicesBefore(_ context.Context, cutoff time.Time) ([]string, []string, error) {
	f.deleteCalls++
	f.calls = append(f.calls, "delete")
	f.indexCutoff = cutoff
	if f.indexErr != nil {
		return nil, nil, f.indexErr
	}
	return f.indices, f.skipped, nil
}

func (f *fakeGCStore) JobLogIndicesBefore(_ context.Context, cutoff time.Time) ([]string, []string, error) {
	f.listCalls++
	f.calls = append(f.calls, "list")
	f.indexCutoff = cutoff
	if f.indexErr != nil {
		return nil, nil, f.indexErr
	}
	return f.indices, f.skipped, nil
}

// plainGCStore has no list-only capability: the dry-run index branch must skip
// the deletion rather than fall back to it.
type plainGCStore struct {
	deleteCalls int
}

func (f *plainGCStore) PruneTerminalJobs(context.Context, time.Time, bool) ([]string, error) {
	return nil, nil
}

func (f *plainGCStore) DeleteJobLogIndicesBefore(context.Context, time.Time) ([]string, []string, error) {
	f.deleteCalls++
	return nil, nil, nil
}

func TestSweepUsesBothThresholds(t *testing.T) {
	store := &fakeGCStore{jobs: []string{"j1"}, indices: []string{"velruna-joblogs-2026.11.01"}, skipped: []string{"velruna-joblogs-2026.10.30"}}
	cfg := &config.Config{JobKeepDays: 7, JobLogKeepDays: 3}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	report, err := Sweep(context.Background(), store, cfg, now, false)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if store.pruneCalls != 1 || store.deleteCalls != 1 {
		t.Errorf("calls prune/delete = %d/%d, want 1/1", store.pruneCalls, store.deleteCalls)
	}
	if store.listCalls != 0 {
		t.Errorf("list calls = %d, want 0 outside a dry run", store.listCalls)
	}
	if !store.jobCutoff.Equal(now.AddDate(0, 0, -7)) {
		t.Errorf("job cutoff = %s, want %s", store.jobCutoff, now.AddDate(0, 0, -7))
	}
	if !store.indexCutoff.Equal(now.AddDate(0, 0, -3)) {
		t.Errorf("index cutoff = %s, want %s", store.indexCutoff, now.AddDate(0, 0, -3))
	}
	if store.jobDryRun {
		t.Error("the sweep passed dryRun=true for a real run")
	}
	if len(report.Jobs) != 1 || len(report.LogIndices) != 1 || report.DryRun {
		t.Errorf("report = %+v, want both lists and DryRun=false", report)
	}
	if len(report.LogIndicesSkipped) != 1 || report.LogIndicesSkipped[0] != "velruna-joblogs-2026.10.30" {
		t.Errorf("skipped = %v, want the unfenced index the store refused to delete", report.LogIndicesSkipped)
	}
}

// TestSweepChecksIndicesBeforePruning pins the ordering fix: the log-index
// safety check reads job records, so it must run before any terminal record is
// pruned. If pruning ran first, a partially consolidated record would read as
// "not found" and its chunks — the only copy of the missing segments — would
// be deleted in the same sweep.
func TestSweepChecksIndicesBeforePruning(t *testing.T) {
	store := &fakeGCStore{jobs: []string{"j1"}, indices: []string{"velruna-joblogs-2026.11.01"}}
	cfg := &config.Config{JobKeepDays: 7, JobLogKeepDays: 3}
	if _, err := Sweep(context.Background(), store, cfg, time.Now().UTC(), false); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(store.calls) != 2 || store.calls[0] != "delete" || store.calls[1] != "prune" {
		t.Fatalf("call order = %v, want [delete prune]", store.calls)
	}
}

func TestSweepDryRunListsBeforePruning(t *testing.T) {
	store := &fakeGCStore{jobs: []string{"j1"}, indices: []string{"velruna-joblogs-2026.11.01"}}
	cfg := &config.Config{JobKeepDays: 7, JobLogKeepDays: 3}
	if _, err := Sweep(context.Background(), store, cfg, time.Now().UTC(), true); err != nil {
		t.Fatalf("Sweep dry run: %v", err)
	}
	if len(store.calls) != 2 || store.calls[0] != "list" || store.calls[1] != "prune" {
		t.Fatalf("call order = %v, want [list prune]", store.calls)
	}
}

func TestSweepZeroDisablesCleanup(t *testing.T) {
	store := &fakeGCStore{jobs: []string{"j1"}, indices: []string{"old"}}
	cfg := &config.Config{JobKeepDays: 0, JobLogKeepDays: 0}

	report, err := Sweep(context.Background(), store, cfg, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if store.pruneCalls != 0 || store.deleteCalls != 0 || store.listCalls != 0 {
		t.Errorf("zero retention touched the store: prune=%d delete=%d list=%d",
			store.pruneCalls, store.deleteCalls, store.listCalls)
	}
	if len(report.Jobs) != 0 || len(report.LogIndices) != 0 {
		t.Errorf("report = %+v, want an empty plan", report)
	}
}

func TestSweepNegativeIsOffToo(t *testing.T) {
	store := &fakeGCStore{}
	cfg := &config.Config{JobKeepDays: -1, JobLogKeepDays: -1}
	if _, err := Sweep(context.Background(), store, cfg, time.Now().UTC(), false); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if store.pruneCalls != 0 || store.deleteCalls != 0 {
		t.Errorf("negative retention touched the store: prune=%d delete=%d", store.pruneCalls, store.deleteCalls)
	}
}

func TestSweepJobCleanupIndependentOfLogCleanup(t *testing.T) {
	store := &fakeGCStore{jobs: []string{"j1"}}
	cfg := &config.Config{JobKeepDays: 7, JobLogKeepDays: 0}

	if _, err := Sweep(context.Background(), store, cfg, time.Now().UTC(), false); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if store.pruneCalls != 1 {
		t.Errorf("prune calls = %d, want 1", store.pruneCalls)
	}
	if store.deleteCalls != 0 || store.listCalls != 0 {
		t.Errorf("log retention was off but the sweep touched indices: delete=%d list=%d",
			store.deleteCalls, store.listCalls)
	}
}

func TestSweepDryRunListsWithoutDeleting(t *testing.T) {
	store := &fakeGCStore{jobs: []string{"j1"}, indices: []string{"velruna-joblogs-2026.11.01"}, skipped: []string{"velruna-joblogs-2026.10.30"}}
	cfg := &config.Config{JobKeepDays: 7, JobLogKeepDays: 3}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	report, err := Sweep(context.Background(), store, cfg, now, true)
	if err != nil {
		t.Fatalf("Sweep dry run: %v", err)
	}
	if !store.jobDryRun {
		t.Error("the dry-run flag did not reach PruneTerminalJobs")
	}
	if store.deleteCalls != 0 {
		t.Errorf("a dry run deleted %d index set(s)", store.deleteCalls)
	}
	if store.listCalls != 1 {
		t.Errorf("list calls = %d, want 1 (the plan)", store.listCalls)
	}
	if !report.DryRun || len(report.Jobs) != 1 || len(report.LogIndices) != 1 {
		t.Errorf("report = %+v, want the plan with DryRun=true", report)
	}
	if len(report.LogIndicesSkipped) != 1 {
		t.Errorf("dry run must report the indices it would keep: %v", report.LogIndicesSkipped)
	}
}

func TestSweepDryRunWithoutListerDoesNotDelete(t *testing.T) {
	store := &plainGCStore{}
	cfg := &config.Config{JobKeepDays: 7, JobLogKeepDays: 3}

	report, err := Sweep(context.Background(), store, cfg, time.Now().UTC(), true)
	if err != nil {
		t.Fatalf("Sweep dry run: %v", err)
	}
	if store.deleteCalls != 0 {
		t.Errorf("a dry run without a lister fell back to deletion (%d calls)", store.deleteCalls)
	}
	if len(report.LogIndices) != 0 {
		t.Errorf("report lists indices without a lister: %v", report.LogIndices)
	}
}

func TestSweepPropagatesErrors(t *testing.T) {
	cfg := &config.Config{JobKeepDays: 7, JobLogKeepDays: 3}

	pruneFail := &fakeGCStore{pruneErr: errSweepTest}
	if _, err := Sweep(context.Background(), pruneFail, cfg, time.Now().UTC(), false); err == nil {
		t.Error("a prune error must be returned")
	}

	indexFail := &fakeGCStore{indexErr: errSweepTest}
	if _, err := Sweep(context.Background(), indexFail, cfg, time.Now().UTC(), false); err == nil {
		t.Error("an index-delete error must be returned")
	}
}

func TestSweepRejectsMissingInputs(t *testing.T) {
	if _, err := Sweep(context.Background(), nil, &config.Config{JobKeepDays: 1}, time.Now(), false); err == nil {
		t.Error("a nil store must be refused")
	}
	if _, err := Sweep(context.Background(), &fakeGCStore{}, nil, time.Now(), false); err == nil {
		t.Error("a nil config must be refused")
	}
}

// TestTerminateKillsGrandchild pins the platform process-group helper: the
// command starts in its own group (setProcessGroup), so the wrapper's group
// signal reaches a background child, not only the direct child.
func TestTerminateKillsGrandchild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups are a POSIX concept; Windows stops the tree with taskkill /T")
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command("sh", "-c", `sleep 30 & echo $! > "$1"; wait`, "sh", pidFile)
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the process group: %v", err)
	}
	// Reap the leader: an unreaped zombie would blur the liveness check.
	waitDone := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waitDone) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-waitDone
	})

	pid := cmd.Process.Pid
	grandchild := readPID(t, pidFile)
	if grandchild <= 0 {
		t.Fatalf("the grandchild pid was never written to %s", pidFile)
	}
	if !ProcessAlive(pid) || !ProcessAlive(grandchild) {
		t.Fatalf("expected both pids alive before Terminate: leader=%v grandchild=%v",
			ProcessAlive(pid), ProcessAlive(grandchild))
	}

	start, err := ProcessStartTime(pid)
	if err != nil {
		start = 0
	}
	argv, err := ProcessCmdline(pid)
	if err != nil {
		t.Fatalf("ProcessCmdline: %v", err)
	}
	job := &model.Job{Pid: pid, PidStartTime: start, CmdPrefix: argv}

	if err := Terminate(job, 500*time.Millisecond); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	waitGone(t, pid)
	waitGone(t, grandchild)
}

// readPID waits briefly for the shell to publish the background pid.
func readPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			if v, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && v > 0 {
				return v
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !ProcessAlive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("pid %d survived the group signal", pid)
}
