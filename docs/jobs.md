# Async jobs

A job is a command started by `velruna job start` that keeps running after the
call that started it returns. Its state, pulse and output live in OpenSearch,
so the command outlives the editor or MCP session that launched it and a later
session can read its log.

This is the asynchronous counterpart of [docs/exec.md](exec.md): exec blocks
until the command finishes and returns a document; a job returns an id as soon
as it is started (with `--wait` it returns when the job is terminal instead),
streams its output into the store while it runs, and is read with `job log`
afterwards. `search`, `get`, `add` and `patch` stay synchronous.

A job is one process lifecycle, not a task queue: there is no scheduler, no
retry, no restart after a reboot and no dependency graph. If a run must be
repeated, start it again.

## Quick start

```bash
velruna job start --cwd /srv/app --timeout 20m -- go test ./...
velruna job start --wait -- go test ./...   # exit status = the job's own
velruna job status
velruna job status <job-id> --wait 30s
velruna job log <job-id> --grep FAIL --lines 40
velruna job log <job-id> --segment 0
velruna job cancel <job-id>
velruna job cancel <job-id> --force
velruna job gc --dry-run
```

`job status` without an id lists the stored jobs that are still `starting` or
`running` (up to 200, newest first); `--all` lists every stored job (the same
200-row cap). MCP exposes start (single or batch), status, log and cancel;
`gc` and the hidden worker entry point are CLI-only:
[`velruna_job_start`](mcp.md).

## Lifecycle

| State | Written by | Meaning |
|---|---|---|
| `starting` | `job start` (parent) | The record exists and was read back; the worker has not confirmed yet |
| `running` | the worker | Written **before** the command is executed |
| `done` | the worker | The command exited with status 0 |
| `failed` | the worker, or `job cancel --force` on a lost record | Non-zero exit, a start failure, a timeout, a lost worker context, or a forced cancel with no process left to kill |
| `cancelled` | the worker or `job cancel --force` | The process group was terminated |
| `lost` | nobody — derived on read | The stored state is `starting`/`running` but the pulse stopped |

The write order is the contract:

1. `job start` writes a `starting` document with `op_type=create` and
   `refresh=wait_for`, then reads it back through the same client. If either
   step fails, the command is **not** started: an unwritable store must not
   produce an unobservable process.
2. The parent spawns `velruna job __run` detached (its own session on Unix,
   `DETACHED_PROCESS` on Windows) and sends it the raw spec (command line,
   directory and the resolved config) over a pipe.
3. The worker writes `running` and only then executes the command.
4. On the way out, the worker writes the terminal state, exit code and log
   counters.

Consequences of that order:

- A stored `running` record means the command may have executed.
- A `starting` record without a pulse means no command was executed: the
  worker either never started or died before its first write.
- `lost` is never stored. A reader derives it, so a stale reader cannot
  overwrite a live job and a recovered store does not preserve a lost flag:
  the state is recomputed from the pulse on every read.

`failed` vs `lost`: `failed` is a terminal outcome the worker recorded; `lost`
means no outcome was recorded at all.

## Liveness

The worker refreshes `heartbeat_at` every `job_heartbeat_seconds` (default 5)
and stores the interval in the document, so a reader can judge staleness
without consulting the writer's config.

- A stored `running` record (or a `starting` one that has already pulsed) is
  **stale** once the pulse is older than six intervals (default 30 s) —
  `state: lost`, with the stored state and `heartbeat_age_s` shown beside it.
- A `starting` record that never pulsed is called `lost` after 60 s. Before
  that, the parent may still be inside its start grace.
- A terminal record stays terminal regardless of its pulse age.
- `lost` is recomputed on every read: if the store was merely unreachable and
  the worker is alive, the next successful pulse brings the state back to
  `running` and the derived `lost` disappears.

A job's liveness is judged only by its pulse — not by a local process probe
and not by a host-side checker. That makes the rules identical on Linux, macOS
and Windows, but it also means a reader **cannot distinguish a dead host from
an unreachable store**. `heartbeat_age_s` is reported so the reader can make
that judgement itself.

## Starting a job

`job start [flags] -- <cmd> [args...]` — the command is argv, not a shell
string. Use `sh -c '...'` explicitly when shell syntax is required. The command
runs with no stdin, stdout and stderr merged, a scrubbed environment (the store
credential is removed) and the invoking user's permissions; velruna adds no
sandbox.

| Flag | Meaning |
|---|---|
| `--cwd PATH` | Working directory; default: the caller's current directory. It is resolved to an absolute, symlink-free path and must exist |
| `--kind exec\|fetch` | Limiter class only, not behavior (default `exec`) |
| `--timeout DURATION` | Kill the job after this long. The flag defaults to `0`, which uses `job_timeout_minutes` (30m); pass a duration to override it |
| `--force` | Start even when a soft concurrency limit is exceeded (**only then** is the record marked `over_limit: true`), **and** start a second copy of an already active identical command instead of returning the existing id |
| `--wait` | Do not return at `running`: poll until the job is terminal (or turns `lost`) and exit with its own code. A dedup hit waits for the active job instead of starting another |
| `--json` | Print the result as JSON |

The start call returns when the worker has confirmed `running`, or after the
start grace (`job_start_grace_ms`, default 500 ms) with a warning. It does not
wait for the command to finish (see `--wait`). A worker that exits before
writing `running` is reported as `failed` in the same call and exits 1 (see
below). If reading the worker's record fails after it exits, the outcome is
unknown (`state: unknown`): the command may have run, so `--wait` keeps polling
and `job status` is the answer.

### Exit status

`job start` is scriptable because the process status distinguishes the
outcomes instead of collapsing them into success/error:

| Exit | Meaning | stdout |
|---|---|---|
| `0` | A new job was created. Normally the worker has already confirmed `running`; after a start-grace timeout the answer is `state: starting` with a warning, so read `state` | a result block containing `id: ...` |
| `2` | **Busy**: the identical command is already active; nothing was started (without `--wait`, which exits with the job's own code instead) | a result block containing the existing `id: ...` |
| `1` | The start failed: store unavailable, record not writable, a refusal, a worker that could not be spawned, a worker that died before running, a command launch that failed and was observed, or an unreadable outcome (`state: unknown` — the command may have run) | for a pre-spawn failure, empty (the reason is on stderr); when the record was created, a result block with the `id` and the `error:` line |

A command that starts and finishes quickly with a non-zero code is still a
`0` start: the job was created and ran, so read `state` and `exit_code` rather
than treating `0` as "the command succeeded". The same can hold for a command
launch that fails: when the start call answered while the record still showed
`running`, it is `0`, and the record turns `failed` without an `exit_code`
moments later — use `--wait` (which then exits `1`) or `job status` when you
need a definite outcome. The stdout column describes the text output; with
`--json` it is one result object instead (parse that, not the human block); a
`--wait` answer that actually waited carries `waited: true` in both the text
block and the JSON.

`2` is the same "findings, not a failure" grammar as `workset check` (0 clean /
2 findings / 1 error). It is deliberately not `75` (`EX_TEMPFAIL`, which invites
a retry into the same active job) and not `1` (which would hide "busy" among real
failures). With `--wait` the status is the job's own instead: its exit code,
`0` for a clean done, `1` for cancelled/lost and for a failed job without a
usable code (clamped to 1..255). Ctrl-C or SIGTERM stops the wait with exit
`130`; the job keeps running and its id is printed.

### Idempotency

The deduplication key is `sha256` over the symlink-resolved working directory
and every argv element, NUL-separated. While an identical command from the
same directory is `starting` or `running`, another start returns that job's id
with `deduped: true` / `busy: true` and exit status `2`, and starts nothing; it
does not consume a second limit slot. Terminal jobs are ignored, so a finished
command can be run again. Pass `--force` (MCP `force=true`) when a second copy
is really wanted: it bypasses the dedup and returns a fresh id with status `0`
(without `--wait`, which instead reports the new job's own code).

The check is a lookup before the write, not a unique index: two starts issued
in the same instant can still both create a job. It is a retry guard, not a
mutual-exclusion primitive.

### Masked command line

The record stores a **masked** argv: entries that look like credentials are
replaced with a `[velruna-redacted:...]` marker, and `masked` counts how many
entries changed. Paths and host names stay readable. The stored command line is
therefore not re-runnable; the raw argv (and the resolved config) travel to the
worker over the stdin pipe and never enter the store.

`job status` prints the stored command as `command: ...`; a marker in it is
expected.

## Concurrency limits

All limits are soft, counted from the store at start time, and shared by every
host that points at the same store.

| Key | Default | Counts |
|---|---|---|
| `job_max_exec` | 2 | Active `exec` jobs |
| `job_max_fetch` | 4 | Active `fetch` jobs |
| `job_max_total` | 6 | All active jobs |
| `job_fetch_per_host` | 2 | Active `fetch` jobs on the starting host |

Zero disables a limit. Exceeding one refuses the start with a message naming
the violated limit; `--force` starts anyway and the record carries
`over_limit: true`. The same `--force` also overrides the idempotency check: one
word means "I know what I am doing" for both gates.

Active means stored `starting` or `running` **with a fresh pulse**: `starting`
inside the 60 s never-started window, `running` while its heartbeat is younger
than six intervals. A record whose pulse stopped (`lost`) stops counting toward
the limits by itself, but it is not garbage-collected — it stays in the index
as the journal of the crashed run (see [Retention](#retention-and-gc)). Remove
it only when you are sure the command is gone. `--force` is the way to start
beside a still-fresh job at the limit.

The counts are read before the write, so two starts racing at the limit
boundary can both observe a free slot.

## Cancelling

```bash
velruna job cancel <id>          # cooperative
velruna job cancel <id> --force  # verify and kill
```

**Cooperative.** `cancel` sets `cancel_requested` on the record. The worker
reads it on its next pulse (within one heartbeat interval), sends SIGTERM to
the command's process group, gives it 5 seconds, sends SIGKILL if needed, and
writes `cancelled`. A cancel on an already-terminal job is refused.

**Forced.** `--force` reads the record and verifies the recorded **worker**
pid, its start time (where the platform exposes one) and that the process is
the `velruna job __run` wrapper. The recorded pid is the wrapper, not the
user's command; the wrapper owns the kill. On a mismatch nothing is killed and
the reason is returned. `--force` also refuses when the record names **another
host**: a pid is only meaningful on the machine that recorded it, and the store
is shared. When the platform cannot expose the process start time or command
line (for example macOS without `/proc`), verification is reported as
unavailable and the forced cancel refuses rather than risk killing an unrelated
pid. After verification the wrapper's process group is
signalled (SIGTERM, then SIGKILL after 10 s), the wrapper forwards the signal
to the command's own process group, and the job is recorded as `cancelled` if
no terminal write landed first.

**Lost records.** If the pulse stopped, there is no process to verify: a forced
cancel closes the record as `failed` and says so. A cooperative cancel on a
lost job only sets the flag — the worker may be gone and may never read it, and
the message says that honestly.

**A command that cannot be killed.** If the command ignores both SIGTERM and
SIGKILL (for example an uninterruptible-sleep process), the wrapper can outlive
the cancel grace. The forced cancel kills the verified wrapper and records
`cancelled`, so the record reads as stopped while the command may survive in
its own process group. Check the process table if the machine still looks busy;
this needs a process the OS refuses to kill, not a normal build.

**Cancel against finish.** This is resolved by the single terminal write:
`FinishJob` is idempotent and refuses to rewrite a terminal record. A
completion that finds `cancel_requested` set records `cancelled` instead of
`done`; a cancel that arrives after the terminal write is refused. A forced
cancel can therefore turn a command that had already exited but had not yet
written its terminal state into `cancelled` — the exit code and timestamps
show what happened.

## Logs

The worker merges stdout and stderr in stream order and stores the text as
live chunks:

| Property | Value |
|---|---|
| Chunk size | 64 KiB (fixed) |
| Live indices | `velruna-joblogs-YYYY.MM.DD`, one per UTC day |
| Chunk id | `<job-id>-<segment>-<seq>`, so a retried append is a no-op |
| Segment rotation | `job_log_segment_bytes`, default 8 MiB; `0` disables rotation |
| Total live budget | `job_log_max_total_bytes`, default 32 MiB; `0` = unlimited |
| Redaction overlap | `job_redact_tail_bytes`, default 8 KiB; live chunks become visible after chunk + overlap (≈72 KiB by default) |

Text is redacted **before** it is chunked. The newest 8 KiB is held back until
the next write (or the final flush), so a credential split across a chunk
boundary is still seen whole; the cut point is also moved back if it would
split a detected span. A secret longer than the overlap window can still be
cut — that residual risk is the reason for the window, not a guarantee.

Because a chunk is emitted only when a full chunk plus the overlap window is
buffered, a running job shows no live lines until roughly **72 KiB** (64 KiB +
8 KiB by default) have been written; `job log` explains that instead of
printing nothing. For shorter output, read after the job finishes (or use
`--wait`).

When the total budget is exhausted, the job keeps running and the remaining
output is discarded; `dropped_chars` reports how many runes were lost. A store
failure during streaming is retried twice and then dropped, leaving a gap in
`seq`; that gap is not counted in `dropped_chars`.

### Consolidation

When the command ends, each closed segment is read back and stored as one
document in the docs index (`exec://job/<id>/<segment>`). The job record keeps
the per-segment hashes in `log_doc_hashes`; `final_doc_hash` (shown as
`doc_hash`) is the last non-empty one. A failed consolidation is reported in
the job's `error`; the chunks are kept, because they are then the only copy.

`job log <id>` reads the consolidated segment documents in production order;
while the job runs it reads live chunks, and with no consolidated document yet
it falls back to them:

| Flag | Meaning |
|---|---|
| `--grep S` | Keep lines containing `S` (case-insensitive) |
| `--lines N` | Last N lines after filtering; default 50, `0` = all |
| `--segment N` | Read one segment: a live segment while the job runs, a consolidated segment document afterwards; omitted reads every segment in order |

Because consolidation is per segment, a multi-segment job (over 8 MiB of
output by default) has several documents; `job log` reads all of them in order,
and `--segment N` selects one. A segment that was never consolidated (its
consolidation failed) is read from its live chunks, and the answer says so in
`note` — the durable document does not exist for it. When a consolidated
document had to keep only its head and tail (`log_truncated`), the answer says
that too, instead of presenting the two halves as the whole log. A live read is
capped at 10 000 chunks; when the cap is hit the answer says the tail may be
missing.

## Retention and GC

```bash
velruna job gc --dry-run   # print the plan
velruna job gc             # delete
```

| Key | Default | Behavior |
|---|---|---|
| `job_keep_days` | 7 | Delete **terminal** job records whose `finished_at` is older; `0` disables |
| `job_log_keep_days` | 3 | Delete daily log indices older than the cutoff; `0` disables this sweep |

Only `done`, `failed` and `cancelled` records are candidates. A `starting` or
`running` record is never removed automatically: it is the journal of work in
flight. A terminal record whose chunks are not fully consolidated is also kept
— it is the proof that those chunks are the only copy of that output. A record
closed by `cancel --force` (or one whose worker vanished before its final
write) reports no log counters of its own, so it is treated as unconsolidated
too: GC never guesses that its chunks are redundant. A `lost`
record stops counting toward the limits once its pulse is stale, but it is not
removed automatically; an administrator deletes it only when the command is
certainly gone.

`job_log_keep_days: 0` has a second meaning: after a successful consolidation
the worker deletes that job's live chunks immediately instead of waiting for a
sweep. Chunks are kept if consolidation failed.

Deleting the job record does not delete its output: consolidated documents
live in the docs index and follow `docs_ttl_days`. A log index is deleted only
when every job with chunks in it has all segments consolidated; that check runs
before records are pruned, so pruning can never turn a partially consolidated
job into an orphaned chunk. A sweep processes at most
1000 records, so run it repeatedly if a large backlog accumulates.

## Platforms

| Platform | Start / detach | Cooperative cancel | `cancel --force` |
|---|---|---|---|
| Linux | Worker in its own session (`setsid`); command in its own process group | Sets the flag; the worker reads it on its pulse and signals the group (SIGTERM, then SIGKILL) | Verified: pid, pid start time, wrapper command line |
| macOS | Worker in its own session (`setsid`); command in its own process group | Sets the flag; the worker reads it on its pulse and signals the group | Refused: there is no procfs, so the pid's start time and command line cannot be checked |
| Windows | Worker detached (`DETACHED_PROCESS`); no process groups | Sets the flag; the worker reads it on its pulse and stops the tree with `taskkill /T` | Refused: start time and command line are not exposed |

Liveness is pulse-based on every platform, so `lost` means the same thing
everywhere. A forced cancel only kills what it can prove is still this wrapper:
where the platform cannot supply a start time and command line (macOS, Windows),
it refuses instead of risking a reused pid. There the cooperative `job cancel`
(the flag the worker reads on its pulse) is the way to stop a job.

## Failure matrix

| Failure | Stored state | What a reader sees | Recovery |
|---|---|---|---|
| Store not writable before start | no record (or a `starting` row if the create succeeded but the read-back failed) | `refused`, no process ran; a preflight failure says the job was NOT started | Fix the store and retry. A leftover `starting` row becomes `lost` after 60 s |
| Store fails after `running` | `running`, pulse stops | log chunks may have `seq` gaps; `heartbeat_age_s` grows; after six intervals `lost` | The command keeps running; nothing retries the log. New output is dropped and counted in `dropped_chars` when the writer queue fills, so the command itself is not blocked. If the store returns before exit, the pulse resumes and `lost` disappears |
| Store fails at finish | `running`; the terminal write never landed | `lost`; no exit code; `doc_hash` may be empty | Nothing retries it. Consolidated documents may exist, but the record does not name them; chunks are kept |
| Log consolidation fails | Terminal state from the exit code; `error` names the consolidation failure | Exit code present; `doc_hash` points at the last successful segment | Chunks are kept even with `job_log_keep_days: 0`; `job log` reads the unconsolidated segment from its live chunks and says so; the record is not pruned until every segment is consolidated. Re-run or consolidate manually |
| Worker killed with SIGKILL | `running`, pulse stops | `lost`, no exit code | The command is in its own process group and may keep running orphaned. While the record still has a fresh pulse, `cancel --force` refuses (it cannot verify a dead pid); once the record renders `lost`, a forced cancel closes it as `failed` (there is no process left to kill) and says so |
| Host reboot | `running` | `lost`; the command is gone | The record stops counting toward limits once the pulse is stale; it is not pruned automatically, so remove it when you are sure the command is gone |
| Cancel against finish | Whichever terminal write lands first | `cancelled` if the flag was seen before `FinishJob`; otherwise `done`/`failed` | Check `exit_code` and `finished_at`; a forced cancel can win the race |
| Duplicate start | The existing active row | `deduped: true` + `busy: true`, same id, CLI exit `2` (without `--wait`), no new process or slot | `--wait` to get the result, `--force` to start a second copy; after the job is terminal a new start creates a new job |
| Spawn fails | `failed` with `error: spawn: ...` (worker not started) or `error: start "...": ...` (worker could not launch the command; no `exit_code`) | No command ran | Fix the executable or permissions and retry; with `--wait` both answer exit 1 |
| Log budget reached | Job state unaffected | `dropped_chars` > 0 | Raise `job_log_max_total_bytes` or read the earlier segment documents |

## Storage

| Index | Content | Notes |
|---|---|---|
| `velruna-jobs` (`jobs_index_name`) | One document per job | Created on first use; transitions are compare-and-swap writes on `_seq_no`/`_primary_term`; the schema marker is `_meta.velruna_jobs_schema` |
| `velruna-joblogs-YYYY.MM.DD` (`job_logs_index_prefix`) | Live output chunks | One index per UTC day, refresh interval 1s; reads use the `<prefix>-*` pattern so a job that crosses midnight is one stream |
| docs index (`docs_index_name`) | One consolidated document per closed segment | Shared with fetched pages and exec captures; TTL is `docs_ttl_days` |

The store user needs write access to the jobs and job-log indices, plus read
access to the docs index for log consolidation. Replica counts follow
`index_replicas` like every other velruna index.

`velruna job __run <job-id>` is the worker entry point. It is hidden, spawned by
`job start`, and reads its spec from stdin (never argv or the environment, which
would leak the command line into `ps`). The id in argv lets a forced cancel
prove the pid still belongs to this wrapper. It is not a public interface and
refuses an empty, malformed or oversized (over 64 KiB) payload.

## Configuration

All keys are config-file keys; there are no environment-variable overrides for
them. `0` is a deliberate "off" where the table says so, not a missing value.

| Key | Default | Meaning |
|---|---|---|
| `jobs_index_name` | `velruna-jobs` | Job record index |
| `job_logs_index_prefix` | `velruna-joblogs` | Prefix of the daily live-log indices |
| `job_keep_days` | 7 | Retention of terminal job records; `0` disables |
| `job_log_keep_days` | 3 | Retention of daily log indices; `0` disables the sweep and deletes chunks right after consolidation |
| `job_log_segment_bytes` | 8388608 (8 MiB) | Segment rotation threshold; `0` disables rotation; otherwise at least 64 KiB |
| `job_log_max_total_bytes` | 33554432 (32 MiB) | Cap on all live chunks of one job; `0` = unlimited |
| `job_heartbeat_seconds` | 5 | Pulse interval; at least 1; six missed pulses render `lost` |
| `job_start_grace_ms` | 500 | How long `start` waits for `running`; `0` keeps the default |
| `job_timeout_minutes` | 30 | Default timeout; at least 1. The CLI `--timeout` flag defaults to `0` = use this key (MCP `timeout_s: 0` does the same) |
| `job_max_exec` | 2 | Soft limit on active `exec` jobs |
| `job_max_fetch` | 4 | Soft limit on active `fetch` jobs |
| `job_max_total` | 6 | Soft limit on all active jobs |
| `job_fetch_per_host` | 2 | Soft limit on active `fetch` jobs per host |
| `job_redact_tail_bytes` | 8192 | Redaction overlap window; `0` keeps the default |

The same defaults are listed in [docs/setup.md](setup.md#async-jobs-and-worksets).

## Known limits

- No restart, retry or supervision after the worker dies. A job is one
  process lifecycle.
- A forced cancel verifies and signals the wrapper on the **recording host**;
  it refuses a foreign host and refuses when the platform cannot expose the pid
  start time/command line. A wrapper killed with SIGKILL cannot be cancelled; a
  forced cancel on its `lost` record closes the record as `failed` without
  killing anything.
- A `lost` record stops counting toward the limits once its pulse is stale, but
  it is not garbage-collected; remove it when the command is certainly gone.
  The same applies to a record closed by `cancel --force`: it carries no log
  counters of its own, so GC keeps it (and any log index it points into) until
  an administrator removes it.
- The idempotency check is not atomic; two simultaneous starts of the same
  command can both run.
- Output longer than one segment is split into several documents; `job log`
  reads all of them in order, and a live read is capped at 10 000 chunks (the
  answer says when the tail may be missing).
- A segment holding 10 000 or more live chunks hits the consolidation read cap
  (also the OpenSearch result window) and is **not** consolidated: the worker
  records the failure and keeps the chunks, so nothing is lost, but the
  document is not durable. This needs a segment far larger than the 8 MiB
  default (rotation off plus a very large `job_log_max_total_bytes`); lower
  `job_log_segment_bytes` so each segment holds fewer chunks.
