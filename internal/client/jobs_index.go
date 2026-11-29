package client

import (
	"context"
	"fmt"
	"time"
)

// Job store layout.
//
// Two families, both separate from facts/docs/worksets because they have their
// own lifecycle:
//
//   - velruna-jobs — one document per job. It is the source of truth for
//     state, liveness and I/O counters; every transition is a CAS write.
//   - velruna-joblogs-YYYY.MM.DD — live output chunks of running jobs. Chunks
//     exist so a reader can see progress and grep partial output; they are
//     deleted after the consolidated document is written.
//
// The split mirrors the worksets journal split: a high-churn, short-lived row
// family never shares a mapping (or a retention story) with the durable one.
const (
	jobsIndexDefault          = "velruna-jobs"
	jobLogsIndexPrefixDefault = "velruna-joblogs"

	jobsSchemaKey    = "velruna_jobs_schema"
	jobLogsSchemaKey = "velruna_joblogs_schema"

	jobsSchemaVersion    = 1
	jobLogsSchemaVersion = 1

	// jobListSizeCap bounds an unfiltered listing: jobs are ephemeral by
	// design, so this is a runaway guard, not paging.
	jobListSizeCap = 200
)

// jobsIndex is the jobs index name, with the documented default.
func (c *Client) jobsIndex() string {
	if c.cfg.JobsIndexName != "" {
		return c.cfg.JobsIndexName
	}
	return jobsIndexDefault
}

// jobLogsIndexPrefix is the live-log index prefix (a date suffix follows).
func (c *Client) jobLogsIndexPrefix() string {
	if c.cfg.JobLogsIndexPrefix != "" {
		return c.cfg.JobLogsIndexPrefix
	}
	return jobLogsIndexPrefixDefault
}

// jobLogsIndexFor names the log index for the day a chunk was produced. A job
// that runs across midnight writes into two indices; reads use the wildcard
// prefix, so nothing is lost at the boundary.
func (c *Client) jobLogsIndexFor(t time.Time) string {
	return c.jobLogsIndexPrefix() + "-" + t.UTC().Format("2006.01.02")
}

// jobLogsIndexPattern is the read side: every day's chunks.
func (c *Client) jobLogsIndexPattern() string {
	return c.jobLogsIndexPrefix() + "-*"
}

// buildJobsIndexBody creates the jobs index. The refresh interval is short
// because two readers depend on freshness: the concurrency-limit count and
// `job status` from another session. Volume is tiny (one doc per job), so a
// second of visibility delay is the right trade.
func buildJobsIndexBody(replicas int) map[string]interface{} {
	return map[string]interface{}{
		"settings": map[string]interface{}{
			"index.number_of_replicas": replicas,
			"index.refresh_interval":   "1s",
		},
		"mappings": map[string]interface{}{
			"properties": buildJobsProperties(),
			"_meta":      map[string]interface{}{jobsSchemaKey: jobsSchemaVersion},
		},
	}
}

// buildJobsProperties is the single field catalog for job documents.
func buildJobsProperties() map[string]interface{} {
	return map[string]interface{}{
		"job_id":             map[string]interface{}{"type": "keyword"},
		"key_hash":           map[string]interface{}{"type": "keyword"},
		"cwd":                map[string]interface{}{"type": "keyword"},
		"argv":               map[string]interface{}{"type": "keyword"},
		"masked":             map[string]interface{}{"type": "integer"},
		"cmd_prefix":         map[string]interface{}{"type": "keyword"},
		"state":              map[string]interface{}{"type": "keyword"},
		"limiter":            map[string]interface{}{"type": "keyword"},
		"host":               map[string]interface{}{"type": "keyword"},
		"pid":                map[string]interface{}{"type": "long"},
		"pid_start_time":     map[string]interface{}{"type": "long"},
		"heartbeat_at":       map[string]interface{}{"type": "date"},
		"heartbeat_interval": map[string]interface{}{"type": "integer"},
		"cancel_requested":   map[string]interface{}{"type": "boolean"},
		"over_limit":         map[string]interface{}{"type": "boolean"},
		"created_at":         map[string]interface{}{"type": "date"},
		"started_at":         map[string]interface{}{"type": "date"},
		"finished_at":        map[string]interface{}{"type": "date"},
		"exit_code":          map[string]interface{}{"type": "integer"},
		"error":              map[string]interface{}{"type": "text"},
		"timed_out":          map[string]interface{}{"type": "boolean"},
		"log_segments":       map[string]interface{}{"type": "integer"},
		"log_bytes":          map[string]interface{}{"type": "long"},
		"dropped_chars":      map[string]interface{}{"type": "long"},
		"log_doc_hashes":     map[string]interface{}{"type": "keyword"},
		"final_doc_hash":     map[string]interface{}{"type": "keyword"},
		"schema_v":           map[string]interface{}{"type": "integer"},
	}
}

// buildJobLogsIndexBody creates one day of live-log chunks.
func buildJobLogsIndexBody(replicas int) map[string]interface{} {
	return map[string]interface{}{
		"settings": map[string]interface{}{
			"index.number_of_replicas": replicas,
			"index.refresh_interval":   "1s",
		},
		"mappings": map[string]interface{}{
			"properties": map[string]interface{}{
				"job_id":  map[string]interface{}{"type": "keyword"},
				"segment": map[string]interface{}{"type": "integer"},
				"seq":     map[string]interface{}{"type": "integer"},
				"text":    map[string]interface{}{"type": "text"},
				"ts":      map[string]interface{}{"type": "date"},
			},
			"_meta": map[string]interface{}{jobLogsSchemaKey: jobLogsSchemaVersion},
		},
	}
}

// EnsureJobsIndexes creates the jobs index when missing. It never rewrites an
// existing mapping (same rule as every other index here: a store written by a
// newer binary must not be downgraded).
func (c *Client) EnsureJobsIndexes(ctx context.Context) error {
	return c.ensureIndexWithBody(ctx, c.jobsIndex(), buildJobsIndexBody(c.indexReplicas(ctx)), "ensure jobs index")
}

// ensureJobLogsIndex prepares one day's chunk index before the first write of
// that day. Without it the index would be auto-created with dynamic mappings.
func (c *Client) ensureJobLogsIndex(ctx context.Context, index string) error {
	return c.ensureIndexWithBody(ctx, index, buildJobLogsIndexBody(c.indexReplicas(ctx)), "ensure job logs index")
}

// jobsSchemaRefusal is the shared "newer binary wrote this store" answer; it
// exists so the message stays identical wherever the check runs.
func jobsSchemaRefusal(endpoint string) error {
	return contractErrorf("the jobs store at %s was written by a newer velruna (schema %d): upgrade the binary before using this store",
		endpoint, jobsSchemaVersion)
}

// jobStoreKey is the process-wide gate key for the jobs indexes.
func (c *Client) jobStoreKey() string {
	return fmt.Sprintf("jobs|%s|%s", c.storeKey(), c.jobsIndex())
}
