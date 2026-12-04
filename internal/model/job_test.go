package model

import (
	"testing"
	"time"
)

func TestJobStatePredicates(t *testing.T) {
	cases := []struct {
		state    JobState
		valid    bool
		terminal bool
		active   bool
	}{
		{JobStarting, true, false, true},
		{JobRunning, true, false, true},
		{JobDone, true, true, false},
		{JobFailed, true, true, false},
		{JobCancelled, true, true, false},
		// Derived, never stored: it must not pass ValidJobState, otherwise a
		// write path could persist a state the store can never resolve.
		{JobLost, false, false, false},
		{JobState("bogus"), false, false, false},
	}
	for _, c := range cases {
		if got := ValidJobState(c.state); got != c.valid {
			t.Errorf("ValidJobState(%q) = %v, want %v", c.state, got, c.valid)
		}
		if got := TerminalJobState(c.state); got != c.terminal {
			t.Errorf("TerminalJobState(%q) = %v, want %v", c.state, got, c.terminal)
		}
		if got := ActiveJobState(c.state); got != c.active {
			t.Errorf("ActiveJobState(%q) = %v, want %v", c.state, got, c.active)
		}
	}
}

func TestJobStaleBoundaries(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	job := &Job{HeartbeatInterval: 5}

	cases := []struct {
		ago   time.Duration
		stale bool
	}{
		{0, false},
		{29 * time.Second, false},
		{30 * time.Second, false}, // strictly greater than 6 intervals
		{31 * time.Second, true},
	}
	for _, c := range cases {
		job.HeartbeatAt = now.Add(-c.ago)
		if got := job.Stale(now); got != c.stale {
			t.Errorf("age %s: Stale = %v, want %v", c.ago, got, c.stale)
		}
	}
}

func TestJobStaleDefaultsAndZeroPulse(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	// A record without the interval field uses the documented default.
	noInterval := &Job{}
	if got := noInterval.HeartbeatIntervalOrDefault(); got != DefaultJobHeartbeatInterval {
		t.Fatalf("default interval = %s, want %s", got, DefaultJobHeartbeatInterval)
	}
	noInterval.HeartbeatAt = now.Add(-31 * time.Second)
	if !noInterval.Stale(now) {
		t.Error("31s without a pulse under the default interval must be stale")
	}

	// An absent pulse is stale, never "fresh".
	zero := &Job{}
	if !zero.Stale(now) {
		t.Error("a record with no pulse at all must count as stale")
	}
}

func TestJobOrphan(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	job := &Job{HeartbeatInterval: 5}

	job.HeartbeatAt = now.Add(-3 * time.Minute)
	if job.Orphan(now) {
		t.Error("3 minutes of silence is stale but not orphaned yet")
	}

	job.HeartbeatAt = now.Add(-6 * time.Minute)
	if !job.Orphan(now) {
		t.Error("6 minutes of silence on a 5s interval must be an orphan")
	}
}

func TestJobNeverStarted(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	fresh := &Job{State: JobStarting, CreatedAt: now.Add(-10 * time.Second)}
	if fresh.NeverStarted(now) {
		t.Error("a starting record inside the timeout is still being started")
	}

	old := &Job{State: JobStarting, CreatedAt: now.Add(-61 * time.Second)}
	if !old.NeverStarted(now) {
		t.Error("a starting record past the timeout without a pulse never ran")
	}

	pulsed := &Job{State: JobStarting, CreatedAt: now.Add(-time.Hour), HeartbeatAt: now}
	if pulsed.NeverStarted(now) {
		t.Error("a pulsed record did start, whatever its created_at says")
	}

	running := &Job{State: JobRunning, CreatedAt: now.Add(-time.Hour)}
	if running.NeverStarted(now) {
		t.Error("NeverStarted is about starting records only")
	}
}

func TestJobLogConsolidated(t *testing.T) {
	cases := []struct {
		name string
		job  Job
		want bool
	}{
		{"no output", Job{LogFinal: true}, true},
		{"no output but a stream error", Job{LogFinal: true, StreamErrors: 1}, false},
		{"counters zeroed by a forced cancel prove nothing", Job{LogFinal: false}, false},
		{"single segment consolidated (legacy final hash)", Job{FinalDocHash: "h1"}, true},
		{"all segments consolidated", Job{LogSegments: 3, LogDocHashes: []string{"h1", "h2", "h3"}}, true},
		{"partial consolidation fails safety", Job{LogSegments: 3, LogDocHashes: []string{"h1", "h2"}, FinalDocHash: "h2"}, false},
		{"a gap in the middle fails safety", Job{LogSegments: 3, LogDocHashes: []string{"h1", "", "h3"}, FinalDocHash: "h3"}, false},
		{"no segments recorded but a final doc written", Job{LogSegments: 0, FinalDocHash: "h1"}, true},
	}
	for _, c := range cases {
		if got := c.job.LogConsolidated(); got != c.want {
			t.Errorf("%s: LogConsolidated = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestJobEffectiveState(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		job  Job
		want JobState
	}{
		{"fresh running", Job{State: JobRunning, HeartbeatInterval: 5, HeartbeatAt: now.Add(-2 * time.Second)}, JobRunning},
		{"stale running", Job{State: JobRunning, HeartbeatInterval: 5, HeartbeatAt: now.Add(-time.Minute)}, JobLost},
		{"fresh starting", Job{State: JobStarting, CreatedAt: now.Add(-5 * time.Second)}, JobStarting},
		{"never started", Job{State: JobStarting, CreatedAt: now.Add(-2 * time.Minute)}, JobLost},
		{"done stays done", Job{State: JobDone, HeartbeatInterval: 5, HeartbeatAt: now.Add(-time.Hour)}, JobDone},
		{"cancelled stays cancelled", Job{State: JobCancelled, HeartbeatInterval: 5, HeartbeatAt: now.Add(-time.Hour)}, JobCancelled},
	}
	for _, c := range cases {
		if got := c.job.EffectiveState(now); got != c.want {
			t.Errorf("%s: EffectiveState = %q, want %q", c.name, got, c.want)
		}
	}
}
