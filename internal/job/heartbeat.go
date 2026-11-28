package job

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/model"
)

// Heartbeater is the slice of *client.Client the pulse needs. Narrow so a test
// can answer with a scripted sequence of records.
type Heartbeater interface {
	HeartbeatJob(ctx context.Context, id string, at time.Time) (*model.Job, error)
}

// HeartbeatOptions configures a Heartbeat. Ticks and Now are test hooks; a
// production worker leaves them nil.
type HeartbeatOptions struct {
	JobID    string
	Interval time.Duration // pulse period; default model.DefaultJobHeartbeatInterval
	Beater   Heartbeater
	Now      func() time.Time
	Ticks    <-chan time.Time
}

// Heartbeat refreshes the job's pulse until it ends. The pulse is also the
// worker's only cancel channel: a cancel is a flag the worker reads from the
// store, never a signal delivered to a pid.
type Heartbeat struct {
	opts HeartbeatOptions

	canceled chan struct{}
	once     sync.Once

	mu   sync.Mutex
	last *model.Job
	err  error
}

// NewHeartbeat returns a pulse driver for one job.
func NewHeartbeat(opts HeartbeatOptions) *Heartbeat {
	return &Heartbeat{opts: opts, canceled: make(chan struct{})}
}

// Canceled is closed once the store reports CancelRequested. The worker selects
// on it and terminates the command's process group.
func (h *Heartbeat) Canceled() <-chan struct{} { return h.canceled }

// Last is the most recent record the store returned, or nil before the first
// successful pulse.
func (h *Heartbeat) Last() *model.Job {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}

// Err is the last pulse error the loop tolerated.
func (h *Heartbeat) Err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

// Run blocks until the job is terminal, canceled, gone, or ctx ends. A store
// error does not stop the pulse: a transient outage must not look like a
// finished job, so it is recorded and the next tick retries.
func (h *Heartbeat) Run(ctx context.Context) {
	ticks := h.opts.Ticks
	if ticks == nil {
		t := time.NewTicker(h.interval())
		defer t.Stop()
		ticks = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			job, err := h.opts.Beater.HeartbeatJob(ctx, h.opts.JobID, h.now())
			if err != nil {
				h.setErr(err)
				if errors.Is(err, client.ErrJobFinished) || errors.Is(err, client.ErrJobNotFound) {
					// Someone else already wrote the terminal state, or the
					// record is gone: there is nothing left to refresh.
					return
				}
				continue
			}
			h.setLast(job)
			if job.CancelRequested {
				h.fireCancel()
				return
			}
			if model.TerminalJobState(job.State) {
				return
			}
		}
	}
}

func (h *Heartbeat) interval() time.Duration {
	if h.opts.Interval > 0 {
		return h.opts.Interval
	}
	return model.DefaultJobHeartbeatInterval
}

func (h *Heartbeat) now() time.Time {
	if h.opts.Now != nil {
		return h.opts.Now()
	}
	return time.Now().UTC()
}

func (h *Heartbeat) setLast(job *model.Job) {
	h.mu.Lock()
	h.last = job
	h.mu.Unlock()
}

func (h *Heartbeat) setErr(err error) {
	h.mu.Lock()
	h.err = err
	h.mu.Unlock()
}

func (h *Heartbeat) fireCancel() {
	h.once.Do(func() { close(h.canceled) })
}
