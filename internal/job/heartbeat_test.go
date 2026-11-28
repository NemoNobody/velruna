package job

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/model"
)

// scriptedBeater answers from a fixed script. Errors win over jobs at the same
// index, so one script can model "a store hiccup, then a cancel".
type scriptedBeater struct {
	mu    sync.Mutex
	jobs  []*model.Job
	errs  []error
	calls int
	at    time.Time
}

func (b *scriptedBeater) HeartbeatJob(ctx context.Context, id string, at time.Time) (*model.Job, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := b.calls
	b.calls++
	b.at = at
	if i < len(b.errs) && b.errs[i] != nil {
		return nil, b.errs[i]
	}
	if len(b.jobs) == 0 {
		return nil, errors.New("no jobs scripted")
	}
	if i >= len(b.jobs) {
		i = len(b.jobs) - 1
	}
	return b.jobs[i], nil
}

// runHeartbeat starts Run and returns a stop-waiting helper.
func runHeartbeat(t *testing.T, hb *Heartbeat, ticks chan time.Time, n int) chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		hb.Run(context.Background())
		close(done)
	}()
	for i := 0; i < n; i++ {
		select {
		case ticks <- time.Now():
		case <-time.After(time.Second):
			t.Fatalf("Run stopped before tick %d", i+1)
		}
	}
	return done
}

func TestHeartbeatSignalsCancel(t *testing.T) {
	beater := &scriptedBeater{jobs: []*model.Job{{
		ID:              "j1",
		State:           model.JobRunning,
		CancelRequested: true,
	}}}
	ticks := make(chan time.Time, 1)
	hb := NewHeartbeat(HeartbeatOptions{JobID: "j1", Interval: time.Hour, Beater: beater, Ticks: ticks})
	done := runHeartbeat(t, hb, ticks, 1)

	select {
	case <-hb.Canceled():
	case <-time.After(time.Second):
		t.Fatal("the cancel flag did not fire the signal")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop after signaling cancel")
	}
}

func TestHeartbeatStopsOnTerminalState(t *testing.T) {
	beater := &scriptedBeater{jobs: []*model.Job{{ID: "j1", State: model.JobDone}}}
	ticks := make(chan time.Time, 1)
	hb := NewHeartbeat(HeartbeatOptions{JobID: "j1", Interval: time.Hour, Beater: beater, Ticks: ticks})
	done := runHeartbeat(t, hb, ticks, 1)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop on a terminal state")
	}
	select {
	case <-hb.Canceled():
		t.Fatal("a terminal state must not look like a cancel")
	default:
	}
}

func TestHeartbeatToleratesTransientErrors(t *testing.T) {
	beater := &scriptedBeater{
		errs: []error{errors.New("temporary outage"), nil},
		jobs: []*model.Job{
			{ID: "j1", State: model.JobRunning},
			{ID: "j1", State: model.JobRunning, CancelRequested: true},
		},
	}
	ticks := make(chan time.Time, 2)
	hb := NewHeartbeat(HeartbeatOptions{JobID: "j1", Interval: time.Hour, Beater: beater, Ticks: ticks})
	done := runHeartbeat(t, hb, ticks, 2)

	select {
	case <-hb.Canceled():
	case <-time.After(time.Second):
		t.Fatal("the pulse stopped after a transient store error")
	}
	<-done
	if hb.Err() == nil {
		t.Error("the tolerated error was not recorded")
	}
}

func TestHeartbeatStopsWhenJobIsGone(t *testing.T) {
	beater := &scriptedBeater{errs: []error{client.ErrJobFinished}}
	ticks := make(chan time.Time, 1)
	hb := NewHeartbeat(HeartbeatOptions{JobID: "j1", Interval: time.Hour, Beater: beater, Ticks: ticks})
	done := runHeartbeat(t, hb, ticks, 1)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop when the job was already terminal")
	}
	if !errors.Is(hb.Err(), client.ErrJobFinished) {
		t.Errorf("Err = %v, want ErrJobFinished", hb.Err())
	}
}

func TestHeartbeatUsesInjectedClock(t *testing.T) {
	fixed := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	beater := &scriptedBeater{jobs: []*model.Job{{ID: "j1", State: model.JobDone}}}
	ticks := make(chan time.Time, 1)
	hb := NewHeartbeat(HeartbeatOptions{
		JobID:    "j1",
		Interval: time.Hour,
		Beater:   beater,
		Ticks:    ticks,
		Now:      func() time.Time { return fixed },
	})
	done := runHeartbeat(t, hb, ticks, 1)
	<-done

	beater.mu.Lock()
	got := beater.at
	beater.mu.Unlock()
	if !got.Equal(fixed) {
		t.Errorf("pulse timestamp = %s, want the injected %s", got, fixed)
	}
}
