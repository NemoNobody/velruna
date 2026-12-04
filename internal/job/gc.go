package job

import (
	"context"
	"fmt"
	"time"

	"github.com/NemoNobody/velruna/internal/config"
)

// GCStore is the slice of the job store a sweep needs. It is deliberately
// narrow: the sweep decides the thresholds, the store does the deletion, so a
// test fake is a few slices instead of an OpenSearch server.
type GCStore interface {
	PruneTerminalJobs(ctx context.Context, olderThan time.Time, dryRun bool) ([]string, error)
	DeleteJobLogIndicesBefore(ctx context.Context, cutoff time.Time) (deleted, skipped []string, err error)
}

// jobLogIndexLister is an optional capability of a GCStore: list the indices a
// sweep would remove without removing them. Without it a dry run can only stay
// silent about indices (deleting during a dry run would be far worse than an
// empty plan), so the client implements it and the sweep uses it when present.
type jobLogIndexLister interface {
	JobLogIndicesBefore(ctx context.Context, cutoff time.Time) (deletable, skipped []string, err error)
}

// GCReport is the plan a sweep executed (or, in a dry run, would execute).
// LogIndicesSkipped names the indices that were left in place because their
// chunks are still the only copy of some job's output; they are not a failure,
// they are the safety rule doing its job.
type GCReport struct {
	Jobs              []string
	LogIndices        []string
	LogIndicesSkipped []string
	DryRun            bool
}

// Sweep retires old terminal job records and old live-log indices according to
// the configured retention. Zero means "keep forever" for both knobs: a zero
// must never be read as "clean everything now". The immediate chunk cleanup
// after a successful consolidation belongs to the worker, not to a sweep.
func Sweep(ctx context.Context, store GCStore, cfg *config.Config, now time.Time, dryRun bool) (GCReport, error) {
	report := GCReport{DryRun: dryRun}
	if store == nil {
		return report, fmt.Errorf("job gc: nil store")
	}
	if cfg == nil {
		return report, fmt.Errorf("job gc: nil config")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()

	// Index safety is computed BEFORE terminal records are pruned. The check
	// reads each job record (GetJob) to prove its chunks are redundant; if the
	// records were pruned first, a partially consolidated job would read as
	// "not found" and its chunks — the only copy of the unconsolidated
	// segments — would be deleted in the same run.
	if cfg.JobLogKeepDays > 0 {
		cutoff := now.AddDate(0, 0, -cfg.JobLogKeepDays)
		if dryRun {
			if lister, ok := store.(jobLogIndexLister); ok {
				deletable, skipped, err := lister.JobLogIndicesBefore(ctx, cutoff)
				if err != nil {
					return report, fmt.Errorf("job gc: plan job log indices: %w", err)
				}
				report.LogIndices = deletable
				report.LogIndicesSkipped = skipped
			}
		} else {
			deleted, skipped, err := store.DeleteJobLogIndicesBefore(ctx, cutoff)
			if err != nil {
				return report, fmt.Errorf("job gc: delete job log indices: %w", err)
			}
			report.LogIndices = deleted
			report.LogIndicesSkipped = skipped
		}
	}

	if cfg.JobKeepDays > 0 {
		cutoff := now.AddDate(0, 0, -cfg.JobKeepDays)
		jobs, err := store.PruneTerminalJobs(ctx, cutoff, dryRun)
		if err != nil {
			return report, fmt.Errorf("job gc: prune terminal jobs: %w", err)
		}
		report.Jobs = jobs
	}

	return report, nil
}
