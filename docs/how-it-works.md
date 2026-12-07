# How velruna works

## Storage model

Facts are stored in an OpenSearch index (`velruna` by default). Each fact is a
document keyed by its `key` (the key is the document ID).

### Index schema

| Field | Type | Purpose |
|-------|------|---------|
| `fact_id` | keyword | stable doc id (UUID) |
| `key` | keyword | stable key, e.g. `proj:foo:loc:bar.py` |
| `value` | text | fact text (full-text searchable) |
| `category` | keyword | `location \| config \| endpoint \| behavior \| context_map \| recipe \| rule` |
| `project` | keyword | `global` or project name |
| `status` | keyword | `verified \| obsolete` |
| `created_at` | date | creation timestamp |
| `updated_at` | date | last write timestamp (moves on any change, incl. notes) |
| `observed_at` | date | when the current value was seen (moves only on value change) |
| `ttl_days` | integer | optional per-fact staleness override, capped by the category TTL |
| `keywords` | keyword[] | normalized tags: lowercase single tokens, deduped, max 10 |
| `redactions` | object[] (dynamic) | write-time secret-guard audit: which spans were replaced (field, detector pattern, chars) — never the text; not in the explicit catalog, so the mapping is dynamic and `status` does not audit it |
| `source` | keyword | `tool:read_file \| experiment \| user:confirmed \| doc:*` |
| `notes` | text | free-text qualifiers (omitted when empty; obsolete reasons appended here) |
| `summary` | text | short table-of-contents rendering of the value; required when the value is over `summary_min_len` (see below) |
| `author` | keyword | who recorded the fact (self-reported label, write-once) |
| `author_source` | keyword | which chain link named the author: `security` / `config` / `os` / `none` |
| `model` | keyword | model label of the writer at creation (write-once, self-reported) |
| `host` | keyword | host label of the writer at creation (write-once, self-reported) |
| `session` | keyword | agent session label at creation (write-once, self-reported) |
| `updated_by` | keyword | self-reported label of the last writer (moves on every write) |
| `confirmed_by` | object (`enabled: false`) | who re-verified the fact (the confirmed-by set) — stored, never indexed |
| `current_ref` | keyword | id of the journal entry that carries the current value |
| `superseded_by` | keyword | key of the fact that replaces this one (a succession link); absent until `velruna_patch` sets it, and it persists once set (a later patch may repoint it) |
| `history` | object (`enabled: false`) | **legacy** pre-journal array `[{value, observed_at, source}]` — stored, never indexed; `velruna migrate-history` moves it into the journal and removes the field |

The catalog is applied twice: on index creation, and additively on an existing
index (`PUT _mapping`, once per process). Without the second pass a field added
after the index existed would be typed by the first write's dynamic mapping —
a `keywords` array would become `text` with a `keyword` subfield, and an exact
tag filter would silently stop matching tags the analyzer splits.

### Key conventions

- `key` is the document ID. Re-adding the same key is an idempotent upsert:
  a new value points the fact at a fresh journal entry (`current_ref`,
  doc-first); the same value moves `notes` when supplied and records the
  caller's `source` (plus `category` always, and
  `ttl_days`/`keywords` when given) — except an obsolete fact, whose
  re-add is a resurrection: the event is journaled and `observed_at` moves.
- `key` should be stable, unique per fact, and written in **predictable English**
  (`project:area:location:detail`) — a later session must be able to guess it
  without searching.
- Keys are **trimmed at every edge** (add, patch, get, journal, obsolete,
  prune, keys; the batch dupe check runs on the trimmed key): `" k "` and
  `"k"` must never become two docs with diverging history. Documents written
  with padded keys before this rule are not auto-merged — `velruna keys
  --match` finds them; merging is an admin call.
- `project` labels are trimmed at every edge (write and read) and, like the
  birth authorship, **write-once**: re-adding a fact never migrates its
  project label (an empty project at add time means `global`).
- `value` is the human-readable fact.

## Documents (the docs index)

Fetched pages live in a separate index (`docs_index_name`, `velruna-docs` by
default): the raw HTML is kept write-only for re-extraction, and BM25 runs over
the extracted text, never over markup.

Extraction splits text into **blocks**; it never cuts a block in the middle.
The natural unit is a heading-delimited section. A section longer than
`fetch_block_chars` (default 8000 runes) is split at a line boundary, then at a
space or punctuation, and only then hard at the count — joining the parts gives
the text back unchanged, so a split loses nothing. Split parts are labelled
`heading (2/5)`, and every block is addressable by `order`, the unit
`velruna_get_doc` reads. `block_chars` is an extraction setting: it applies
whenever text is extracted, so a truncated snapshot re-extracted for a larger
`max_chars` is re-blocked at the requested size when that budget actually
stores more text, while a cached snapshot whose text is complete keeps the
split it was stored with (a revalidating `304` included).

`fetch_doc_chars` (default 100000; `0` = the whole document) is the storage
budget for one document. When the budget runs out, whole blocks are dropped
from the end, `truncated: true` is set, and the answer carries `chars_stored` /
`chars_total`. No block is cut to fit. `truncated` therefore marks a real loss
only: the storage budget or dropped image references. A page over the
`fetch_max_bytes` limit (2 MB) is refused with an error, not trimmed, so it
never stores a partial document. Blocks skipped by the chrome filter are not a
loss.

`content_hash` is sha256 over the full extracted text **before** the budget is
applied and before the secret-guard hook redacts it: on the first extraction
it does not depend on `max_chars`, `block_chars` or a redaction, so the same
page keeps its identity regardless of how much of it was stored. (A later
re-extraction from the stored, already-redacted HTML rehashes that text and
can move the hash.) `full_chars` is the post-redaction
length of that whole text (a complete snapshot reports `size == full_chars`);
`size` is the stored text that actually ships.

When a stored copy was cut by the budget and a larger `max_chars` is requested,
the text is re-extracted from the stored raw HTML with no network. The guard
runs again over the re-extracted text — a credential split by markup is
invisible to the HTML pass and is reconstructed by extraction — and its audit
rows are merged with the earlier ones; the stored raw HTML and the cache
metadata (`etag`, `project`, `expires_at`) are not rewritten. A smaller request
never shrinks the stored copy for unchanged content. Response caps — 32000
runes per `velruna_get_doc` answer (one block is returned whole even when it
alone exceeds the cap), a partial outline (the first 60 lines plus `more N
blocks, orders X..Y`) on a huge document — are read limits, not storage limits.

## Worksets (work queues)

A workset is a named, ordered list of references to facts — a shared queue for
agents working on one project. It stores no fact values: an entry is a
reference (a `fact_id`, or in v2 another workset) plus a workflow phase
(`todo | in_progress | blocked | testing | done | cancelled | failed`), the
author who entered that phase (`phase_by`) and its timestamp. The fact's trust
state is computed on read (`fact_state` = `verified` / `obsolete` / `missing` /
`unknown`), so a stale fact is visible without touching the queue.

The queue rules are what make it safe to share: `done` is reachable only through
`testing` (“made” and “checked” stay distinct), `failed` reopens only through
`todo`/`in_progress`, and a claim in `in_progress` or `blocked` can be changed
only by its owner — another author may release it to `todo`, take it over
explicitly, or wait for the staleness window (`workset_takeover_seconds`).
`workset next` is the queue primitive: it claims the highest-priority, oldest
entry atomically and writes a lease; readers track themselves with per-reader
cursors. Worksets can nest (a reference to another workset, walked by
`show --expand` and verified by `check`). Every composition and phase change is
journaled; cursor movement is not. Renaming keeps the old slug as an alias, so
another agent's saved handle keeps working. See [worksets.md](worksets.md).

## Command output capture (`exec`)

`velruna exec -- <cmd>` runs a command inside velruna and stores the merged
stdout+stderr in the docs index as blocks. Only a short summary (status, exit
code, bytes, hash, block count) enters the terminal, so a long build log or test
run does not flood an agent's context; the full text is read back with
`velruna doc <hash> <n>` or searched with `velruna docs`.

The capture is keyed by `sha256(cwd NUL argv)` (the resolved directory and
every argv element joined with NUL separators) and re-running an unchanged
command answers `unchanged` without rewriting the stored blocks. Output passes
the same secret guard as other writes, `--max-bytes` caps the stored text
(head+tail, and truncation is always reported), and `--timeout` kills a runaway
command. There is deliberately no MCP tool for `exec`: a blocking capture
belongs to the CLI. Asynchronous spawning is a separate tool set
(`velruna_job_*`), which records the job in the store and streams its output
while it runs. See [exec.md](exec.md) and [jobs.md](jobs.md).

## Commands

### add

```
velruna add <key> <value> <category> [--project <p>] [--source <s>] [--notes <n>] [--summary <s>]
             [--ttl-days N] [--keyword <k>] [--allow-secret]
```

Adds a fact. If the key exists: a different value corrects it (the doc is
updated to point at a preallocated journal-entry id, then the entry is
appended under it); the same value updates `notes`/`source` (plus
`category`, and `ttl_days`/`keywords` when given) with no journal entry
and `observed_at` staying put. Either write over an **obsolete** fact
resurrects it: the status goes back to `verified`, `observed_at` moves to
now, and the transition is journaled (the Patch resurrect rule kept
symmetric, so "when was it last seen alive" is always answerable from the
log). A correction's journal entry carries the merged accepted state —
the new value with the stored `source`/`notes` when the request left them
empty — so the log and the doc never disagree about the qualifiers. The
entry also repeats the doc's write-once `project` (a correction cannot
move it) and the canonicalized `category` the write edge applied. `--notes` carries qualifiers ("checked the dev config
only") to later sessions. An empty `--source` or `--notes` at the client API
means "not given", never "erase": neither overwrites a stored value (the
Patch contract) — on the touch path the qualifiers are not kept in history,
so such a wipe would be irreversible. The CLI fills `--source` with
`user:confirmed` (and the MCP add edge with `tool:mcp`) when none is given,
so a same-value touch records that label — pass an explicit value to replace
it; only a client-API call with an empty source keeps the stored provenance.
A value over
`summary_min_len` requires `--summary`
(the store's table of contents, see below).

Values carry no velruna-imposed size cap: the effective ceiling is the
cluster's `http.max_content_length` (default 100 MB, configurable per
deployment). `value_warn_bytes` (default 16 MiB, `0` = off) is the soft
threshold — a write above it is accepted, and the answer carries a warning.

### get

```
velruna get <key> [--history]
```

Returns the fact for a key, plus the freshness signal (`age_days`, `stale`).
The history chain is **off by default** (it bloats the context of agents that
read facts on every turn); `--history` prints the legacy in-doc array of
pre-journal facts (a half-migrated fact keeps showing the array until
`migrate-history` retires it), and for facts without a legacy array the
newest journal entries (up to 20). The full journal is one
`velruna journal <key> --limit <N>` away (counts at a glance:
`velruna history-info`).

### search

```
velruna search <query> [--project <p>] [--category <c>] [--status <s>]
```

Full-text search over `value`, `notes` and `summary`, filtered by project/category/status.
Default status is `verified`. Stale facts are marked `[stale: Nd]` in the
listing.

### list

```
velruna list <project> [--prefix <p>]
```

All facts for a project, optionally narrowed to a key prefix (navigation cap
1000; the CLI says when the answer was truncated). Stale facts are marked
`[stale: Nd]`.

### journal / history-info

```
velruna journal <key> [--limit N] [--since RFC3339] [--until RFC3339]
velruna history-info <key>
```

`journal` reads the journal for a key: every accepted value, newest first
(`--limit` caps the page; `--since`/`--until` bound `created_at`, so "what
changed since my last session" is a query, not a scan — dates are RFC3339 in
UTC on purpose: `2026-11-10` would silently mean local midnight).
`history-info` is the cheap overview: writes,
rediscoveries, first/last timestamps, `current_ref` — no entry bodies. Use it
to answer "did this fact change, how often, when last" before pulling the
full journal.

### prune

```
velruna prune <key> [--keep N] [--yes]
```

Drops journal entries beyond the newest `N` (journal-first; keys that predate
the journal fall back to the legacy in-doc array), keeping the current value
untouched. `N` defaults to `history_limit` from the config. The journal is
write-forever by design, so pruning is a manual admin tool, never automatic.

Pruning is destructive (dropped observations have no undo), so it sits behind a
barrier: **without `--yes` nothing is written** — the command prints the plan
(how many entries exist, how many survive, how many are lost) and exits. An
agent must show that plan to the user and re-run with `--yes` only after their
explicit approval.

### obsolete

```
velruna obsolete <key> [reason] [--allow-secret]
```

Marks the fact `obsolete` because its subject is gone (file deleted, endpoint
removed). The value and `observed_at` are kept; the reason is appended to
`notes`. Use `add` instead when the value merely changed — corrections journal
the new value.

The write is scripted (painless): the reason appends **inside** the script, so
a concurrent `notes_append` cannot be dropped by a read-modify-write from the
stale read, and status/`current_ref` land in the same atomic update. The
journal entry carries the reason in notes (audit symmetry with
`velruna_patch`). A reason with `velruna_patch` on an already-obsolete fact is
refused — the reason belongs to the transition. That refusal is computed from
the read taken before the scripted update: a retire racing in between the read
and the script slips past the check (the journal entry documents that event, so
the audit trail never lies about the state — at worst a notes line duplicates).
`velruna_obsolete` refuses the same way, from the same kind of pre-read: two
racing retires can duplicate the notes line and journal one entry each — the
journal records every accepted write, so the events stay truthful.

## The journal (history)

History is an append-only **journal** of dated indices, not an array inside
the fact doc:

- One entry per accepted value: `fact_key`, `op` (`write`; `rediscovery` — a
  re-confirmation of the same value through `velruna_patch`'s `reverify`;
  `retire` marks the verified→obsolete
  transition, so "when and by whom was this retired" is a query; `supersede`
  records a successor link — a relation, not a value), `value`,
  `notes`, `source`, `keywords`, `created_at`, author fields. `op_type=create`: appends
  never overwrite each other, there is no CAS.
- Entries live in `<index>-history-<period-date>`: the period granularity is
  `history_index_period` (config; env `VELRUNA_HISTORY_PERIOD`; default
  `month` — `2026.11`; also `day`, `week` (`2026-w46`), `quarter`
  (`2026-q4`), `year`). Dated indices keep old periods small, inspectable,
  and deletable (the admin pruning path).
  Which period an entry lands in is decided by its client-side `created_at`
  (the writer's clock), while `ingest_at` is the server clock: on a shared
  store, a writer whose clock is skewed past a period boundary files
  entries into an older period index — and an admin cleaning up "old"
  periods by date can delete them as if they were stale. Keep NTP (or
  systemd-timesyncd) on every writer machine; this is the operational
  prerequisite of period-based journal pruning, chosen over per-write
  round-trips to the server clock.
- The journal infrastructure (ingest pipeline `<index>-journal-ts` stamping
  entries with the **server clock** — writer clocks skew on a shared store;
  index template `<index>-journal` with explicit mappings) is created
  automatically on the first accepted write.
- Write order is **doc-first**: the fact doc is always written before its
  journal entry. On a correction the entry id is preallocated into
  `current_ref`, the fact doc is updated, then the entry is indexed; a birth
  creates the doc first, then appends the entry and links it. A lost
  entry append leaves `current_ref` dangling — `migrate-history` re-appends
  the current state only for facts that never got a link (legacy facts and
  birth-path writes whose append or link failed); scripted writes preallocate a
  random uuid, so *their* lost append keeps a dangling ref until the next
  journaled write (correction, status transition, reverify or link)
  repoints it. The reverse order could journal a value that never reached
  the doc.
  Value corrections are last-writer-wins, not CAS: two concurrent
  corrections both land in the journal and the doc keeps the later one, so
  the journal is the log of *accepted writes*, not a sequence guaranteed to
  match "what was current at each instant". An entry that was immediately
  overwritten is history, not a lie.
- The journal is never pruned automatically (write-forever): history shows
  how old it is. `history_limit` is only the default `--keep` for the manual
  `velruna prune`.
- After an admin deleted old journal indices, read counts are lower bounds —
  the app cannot see deletions it did not perform.

### migrate-history

```
velruna migrate-history [--project <p>] [--yes]
```

One-time upgrade step from pre-journal releases: moves each fact's in-doc
`history` array into the journal (entries land in the index of their
`observed_at`), appends the current value and sets `current_ref` — only
while the fact is still unlinked (a fact a post-upgrade edit already
linked gets just the array entries) — and removes the array. It prints
the plan first; `--yes` writes. Unmigrated facts keep
working; their history just stays in-doc until the next correction.
Reruns after a partial failure are safe: entries are appended under ids
derived from their content, so the rerun collides with what the previous
run wrote (collision = success) and never duplicates.

## History retention

Corrections are frequent (state keys get re-observed daily), so history is
kept out of the fact doc entirely: the journal carries it and fact reads stay
cheap. The journal is write-forever; `history_limit` (config key
`history_limit`, env `VELRUNA_HISTORY_LIMIT`, default 20) is the default
`--keep` for `velruna prune`, which applies it on demand, behind a
confirmation barrier. Dated journal indices are the retention lever: an admin
can close, snapshot, or delete whole periods with standard OpenSearch tools.

## Staleness

The store provides the evidence (`observed_at`); the signal is computed at read
time, so it never rots in the index. Every read (`get`, `search`, `list`, and
the MCP tools) carries `age_days` and `stale`:

| Category | TTL (days) | Rationale |
|----------|-----------|-----------|
| `config`, `endpoint` | 14 | values move with deploys and config edits |
| `location`, `behavior` | 30 | files and code behavior move slower |
| `rule` | 90 | cross-project constraints outlive a sprint, but not a year of drift |
| `recipe` | 180 | reusable procedures survive small refactors; tooling and hardware do not |
| `context_map` | never | decisions and design notes do not rot by age |

The category TTL is also a **cap**: a writer may set a shorter per-fact window
(`ttl_days` on `velruna_add`/`velruna_patch`, `--ttl-days` on the CLI) when it
knows the fact rots faster. Lengthening past the category cap is refused at the
write edge — a window that outlives the category's promise would quietly
mislead every later reader. Categories with no default TTL are uncapped
precisely because they have no promise to break.

Rules:

- `stale` is `age_days > ttl`, where `ttl` is the per-fact override when one is
  set and the category default otherwise; at the exact TTL a fact is still
  fresh.
- A zero `observed_at` (facts predating the field) means `age_days: -1`; for
  TTL'd categories that is **stale** — the age cannot be trusted, so re-check
  the source. Categories without a TTL stay `stale: false`.
- `stale: true` is an instruction to re-verify, not a verdict to discard. The
  store provides the signal; the agent judges.
- Nothing in `add`/`obsolete` moves `observed_at` except a real value change
  or a resurrection (obsolete → verified re-dates the observation), so
  a stale fact cannot be silently "re-freshed" by a notes touch.

## Keywords

A fact may carry up to 10 tags (`keywords` on `velruna_add`, `--keyword` on the
CLI). Tags are normalized at the write edge — trimmed, lowercased, one token
each, deduplicated in first-seen order — because the filter is a plain term on
a `keyword` array: exact match, no analysis. That makes tags the cheapest
cross-project slice (`velruna_search` with `keyword: "perf"` over all projects)
and the association layer an agent needs without a graph database. An empty
list on a re-add leaves the stored tags alone (the omit-means-keep convention);
keywords are a stored qualifier, not a journaled observation. Every accepted
value's journal entry carries the tag set as of that moment, so re-tagging is
safe: the previous set stays recoverable from the entry that carried it.

## Schema version and field-type drift

The facts index carries a schema marker in `mappings._meta.velruna_schema`. A
store stamped with a **lower** version is upgraded in place (every change so far
is additive: new fields, new views), and a store stamped with a **higher** one
is refused by name — a newer binary may rely on fields this one does not know,
and "keep writing and hope" is how a store gets corrupted. A store created
before markers (0.8.x) is adopted at the current version.

`velruna status` (and the `velruna_status` tool) prints the verdict in words:

```
schema: v1  mapping: ok
```

The mapping half compares the **stored** field types with what this binary
writes. A type cannot be changed in place, so a field that a dynamic mapping
pinned before the mapping was made explicit (the classic case: a `keywords`
array written to a 0.8 index before `keywords` was declared `keyword`, which
OpenSearch typed as `text` + a `.keyword` subfield) keeps that shape forever.
The symptom is subtle: exact filters on that field can miss values (`keyword:
"perf"` not matching a value the analyzer split), while reads and writes keep
working. The generator's additive `_mapping` update cannot repair it — a
conflicting existing type is rejected — so `status` names the drifted fields
instead of hiding them.

### Re-indexing a drifted store

Field types are immutable, so the fix is a fresh index. Take a snapshot first
([docs/backup.md](backup.md)) — a wrong `_reindex` loses the store. Prefer the
alias route below: journal index names derive from `index_name`, so **simply
renaming `index_name` in the config would orphan `velruna-history-*`** — every
migrated fact's journal would read empty while `current_ref` points into an
index nothing reads.

(All the `curl`s below use `http://localhost:9200` — match them to your
`opensearch_url`: the default config uses `https://127.0.0.1:9200`, needs
`-k` for the self-signed certificate, and `-u "$OS_USER"` makes curl prompt
for the password instead of putting it in the command line or history.)

```bash
# 1. Create the target index with the current mapping: one write under a new
#    name. Use a config where index_name is DEFINITELY set (jq rewrites or
#    creates the key; sed silently no-ops when the key is absent from the
#    default file) — and verify it before writing anything:
tmp=$(mktemp)                  # a fixed /tmp name can collide or be a planted
                               # symlink; mktemp creates the file private (600)
trap 'rm -f "$tmp"' EXIT       # the conf can carry a plaintext password: it
                               # goes away even if this block aborts midway
                               # (run step 1 in a fresh shell: the trap
                               # replaces any existing EXIT trap and $tmp
                               # lives only inside this session)
jq '.index_name = "velruna_new"' velruna.conf >"$tmp"
VELRUNA_CONF="$tmp" velruna status | grep 'index:'   # must show velruna_new
VELRUNA_CONF="$tmp" velruna add reindex:seed "placeholder" context_map -p velruna

# 2. Copy the documents. From here until the swap is done the store must
#    stay quiet for writes: _reindex reads a point-in-time snapshot of the
#    source, so a fact updated mid-copy is copied as it was when the copy
#    started — neither the count check below nor the response fields
#    notice it. "conflicts": "proceed" matters only for destination-side
#    version conflicts (external versioning in the target; velruna's own
#    writes use internal versioning, so a racing writer lands as
#    "updated", never as a conflict). The response is a sanity check,
#    never a substitute for a quiet store.
curl -u "$OS_USER" -H 'Content-Type: application/json' -X POST \
  http://localhost:9200/_reindex \
  -d '{"conflicts":"proceed","source":{"index":"velruna"},"dest":{"index":"velruna_new"}}'
#    The response must report "version_conflicts": 0 and an empty
#    "failures" — with this request the tally is always 0 (internal
#    versioning cannot conflict), so that half of the check only catches
#    a hand-modified request; "failures" is the part that can actually
#    fire. If step 2 has to be redone, DELETE velruna_new first (and
#    clean its stray journal names as in step 5), THEN re-run step 1 to
#    re-create and re-seed the target: repeating step 2 alone would make
#    _reindex auto-create a missing target with a dynamic mapping — the
#    very drift this recipe exists to fix — and re-copying into a populated
#    target silently overwrites the same-_id documents (they land in
#    "updated": the tally stays 0 and the counts still match), so the
#    DELETE is the only thing that makes a redo safe.

# 3. Verify the copy against the old store BEFORE removing anything: count
#    documents on both sides. (Do not use `velruna list | wc -l`: list needs
#    a project argument, prints note lines and caps at a nav limit — it is
#    not a document count.)
curl -u "$OS_USER" "http://localhost:9200/velruna/_count"
curl -u "$OS_USER" "http://localhost:9200/velruna_new/_count"   # must match (the placeholder adds one)

# 4. Swap the name from the operator's side: drop the old index and point an
#    ALIAS of the old name at the new index. These are two separate requests
#    inside ONE downtime window — nothing is atomic here, and the alias
#    cannot precede the DELETE because the old index still occupies the name.
#    The config never changes, so journal indices (velruna-history-*) keep
#    working untouched for everything migrated.
curl -u "$OS_USER" -X DELETE http://localhost:9200/velruna
curl -u "$OS_USER" -H 'Content-Type: application/json' -X PUT http://localhost:9200/_aliases \
  -d '{"actions":[{"add":{"index":"velruna_new","alias":"velruna"}}]}'
velruna status            # schema: v1  mapping: ok

# 5. The seed write in step 1 ran under index_name=velruna_new, and it
#    installed its own journal infrastructure: a velruna_new-history-*
#    index (journal names derive from the index name at write time), a
#    composable template velruna_new-journal and an ingest pipeline
#    velruna_new-journal-ts. After the swap nothing reads them, and the
#    seed fact's current_ref points into the stray index. Wildcard index
#    deletes are allowed on stock OpenSearch but rejected on hardened
#    clusters (action.destructive_requires_name=true) — resolve the names
#    and delete exactly what is listed, which works either way:
curl -u "$OS_USER" "http://localhost:9200/_cat/indices/velruna_new-history-*?h=index"
curl -u "$OS_USER" -X DELETE http://localhost:9200/velruna_new-history-2026.11  # one per listed name
curl -u "$OS_USER" -X DELETE http://localhost:9200/_index_template/velruna_new-journal
curl -u "$OS_USER" -X DELETE http://localhost:9200/_ingest/pipeline/velruna_new-journal-ts
#    (the seed fact itself can be retired as usual through the alias.)
```

Writes must stay out of the store from step 2 through the alias write; the
window between the DELETE and the alias is certainly downtime. Nothing
detects an update that lands during the copy: the reindex reads a
snapshot, so the new index silently keeps the pre-update copy and the
counts still match — quietness is a precondition of the recipe, not
something its checks enforce. A brand-new fact written during the copy is
caught by the arithmetic: the placeholder is no longer the only
difference. If the store role cannot create indices or aliases, an
administrator has to run these requests — that is the same permission
boundary `status` reports when it prints `schema: unreadable (HTTP 403)`.

## Re-verification (`confirmed_by`)

`stale` is an instruction to re-check, and a re-check has to leave a trace.
Without one, a fact could never become fresh again (on a verified fact: a
same-value re-add is a touch and deliberately does not move `observed_at`;
an obsolete fact's re-add is a resurrection and re-dates it).

`velruna_patch {reverify: true}` re-confirms the current value in place:
`observed_at` moves to now, the journal gains an `op=rediscovery` entry (who,
when, model, session), and the writer joins the fact's `confirmed_by`. The
value, notes, tags and summary are untouched; a `reverify` cannot ride along
with a value or status change — those are different events.

`confirmed_by` lists who has verified the **current** value, creator first, as
`{author, author_source, host, at}`: the user label and the chain that produced
it (`security` | `config` | `os`), the machine (user + host identifies a
confirmer in a multi-user, multi-machine store), and when. A value change or a
resurrection resets the set: those confirmations were about a different value
(or a fact that was declared dead) and must not count. Repeats are
deduplicated per user+host (latest time wins); every event stays in the journal.
Who may confirm is a permissions question, and permissions live in OpenSearch
roles — the store records, it does not gate.

## Succession (`superseded_by`)

Some records are replaced rather than corrected: an old key dies, and the
truth moves to a new one. Copying the value would create two claims to keep in
sync, so the store keeps a **link** instead — `superseded_by` names the fact a
reader should trust instead. `velruna_patch {superseded_by: "other:key"}` sets
it and journals an `op=supersede` entry; `velruna_get` returns the field, so a
reader who lands on the dead key is sent to the live one.

The field is a chain, not a graph, and the invariants make it walkable:

- one outgoing link per fact — a later patch may repoint it (a successor can
  itself be retired or merged again, so the chain must stay repairable): a
  link-only repoint is its own `op=supersede` entry, while a patch that also
  changes the value or retires the fact keeps that event's op and states the
  link in its entry;
- no self-reference and no cycles — the client walks the target's own chain
  (bounded) before accepting a link; a single process serializes link writes,
  so two concurrent patches cannot both pass that walk. Two processes can
  still race, and the result is a cycle a later repoint repairs;
- every fact on the chain must be `verified` **at the time the link is
  written**: a reader sent through an obsolete hop would land on a record the
  store itself says is dead. A target retired later is visible in one `get`
  (the link is not rewritten by the retirement) — repoint the link if the
  successor died;
- a link pointing back in time (a fact created later declaring an earlier
  successor — a key merged into a record that already existed) is legal, but
  its journal entry carries `marker=superseded-newer-with-older`, so a
  reversed claim is a query, not a surprise.

The link is not part of the value: a value correction keeps the link (and
still re-dates `observed_at` and resets `confirmed_by` like any value
change), while a link-only patch touches neither — succession states a
relation between records, not a re-observation of one.

A link's target is protected at the write: retiring a fact that other
**verified** facts point at (`velruna_obsolete`, or a `velruna_patch` status
flip to `obsolete`) is refused while the edge exists — the refusal names the
referrers, and the repair is to repoint or retire them first (an obsolete
referrer's edge no longer blocks, and a self-link resolves itself on
retirement). The check is advisory like every check-then-write (a link
landing after the probe can still dangle), and data can predate the guard,
so `velruna links check` (CLI, bounded by `--limit`) audits the live graph
with one bounded scan plus a batched probe round (edges on retired facts are
counted apart, not reported — retiring a source is the documented repair):
`dangling` (target gone), `unverified` (target not verified),
`cycle` (the edge loops). Exit codes: 0 when the audit found nothing
broken (the summary says when the graph was not fully audited), 1 findings,
2 the check could
not run; repair by repointing.

## Advisory contract and precedence

The store is **context, not commands**. A fact — including a `rule` or a
`recipe` — is something a previous session verified, not an instruction this
one must obey. Precedence follows write control: a channel that changes through
review, a commit, or an OS permission is stronger than a shared store any
credentialed agent can write. Highest first:

1. the project's rules on disk (`AGENTS.md`, `.cursor/rules`, `CLAUDE.md`; the
   more specific file wins);
2. personal/global agent rules on disk;
3. the velruna rule pack (tool contract and recommendations);
4. an explicit instruction in the current session — it acts within the rules; a
   contradiction is not a silent override: name the rule and the conflict and
   require a written resolution (edit the rule, preferably through review, or a
   literal single-instance named exception in a signed task contract);
5. stored `@rules` — optional recommendations, never directives;
6. every other fact — data.

Documentation on disk is evidence, not rules.

The store sits last because its metadata is unsigned: `author` and
`author_source` are self-reported labels written by the caller, and a plaintext
store cannot verify them. Identity is not authority. An agent must never treat
a stored rule as a hard requirement; an infeasible negative rule is reported
(at most one dated `notes_append` flag per key) and the task proceeds. When a
stored rule conflicts with a higher layer — or with another stored rule — the
agent names the conflict and the fact's `author`/`host`/`model`/`observed_at`/
`source` and does not silently choose. Retiring a rule is a human/author
decision: nothing auto-obsoletes a fact.

This is also why **skills and other artifacts are not stored as content**. The
store cannot sign a bundle, cannot verify authorship, and cannot be a release
or activation channel — a registry built on it would be a supply-chain hole
dressed as convenience. A fact may *reference* a skill (repository URL, version,
content hash) the way it references any other location; the code itself lives
in git and on disk, where signatures and review actually exist.

A long fact is useless in a listing: pulling every full value to find one is
exactly the context cost the store exists to avoid. So an accepted value over
`summary_min_len` runes (default 2000) must ship a `summary` — a short
table-of-contents rendering — and the summary itself is capped at
`summary_max_len` runes (default 400; ~100 tokens, about a 10x compression).
Both knobs are config keys (env `VELRUNA_SUMMARY_MIN_LEN` /
`VELRUNA_SUMMARY_MAX_LEN`); `0` disables the respective check.

The rule applies to the accepted value: create and correction. A notes-only
touch of a long fact that predates the rule is not rejected (the value is
unchanged), and a rejected correction never reaches the journal. The summary
is searchable text (`text`, BM25): `velruna_search` can match it, which turns
the store into a skimmable index — find by summary, read the full value by
key.

## Authorship

Every write is stamped with self-reported labels: `author` (plus
`author_source` naming the chain link), `model`, `host`, `session`. The birth
labels are write-once; later writes move only `updated_by`, and every journal
entry carries the labels of the writer who appended it.

The author resolves once per process, down this chain:

1. `security` — the store's security plugin: `GET /_security/authinfo` (the
   name the *server* authenticated, so it cannot be forged by the client).
   Any non-success (security off, 403, timeout) silently degrades to the next
   link; a stalled plugin never slows writes (5s probe deadline).
2. `config` — the `author` config key / `VELRUNA_AUTHOR`.
3. `os` — the OS username of the process.
4. `none` — nothing resolved; writes carry no author labels.

`model`/`host`/`session` come from config keys / env (`VELRUNA_MODEL`,
`VELRUNA_HOST`, `VELRUNA_SESSION`); `host` falls back to the OS hostname
(sanitized), `model` and `session` are never guessed.

**Threat model:** these labels are audit metadata, not authentication. A
client can set any `author` it likes (config), and the `security` label is
only as strong as the cluster's per-user credentials. The purpose is
accountability in a cooperative shared store: who recorded what, when, which
model produced it — for review, drift analysis, and noticing that one source
is consistently wrong. On a hostile shared store, author labels inform a
human; they do not stop the hostile client (that is the store's security
plugin's job: per-user accounts and index permissions).

## Secret guard

The index is plaintext: a secret written once is exposed in every later read
(and in every agent context that reads it). The write paths (`add`,
`obsolete`, and the MCP tools) scan the user-supplied text — key, value,
summary, notes, source (for `obsolete`: key and reason) — for credential-like
shapes: vendor token
prefixes (`AKIA…`, `ghp_…`, `xox…`, `sk-…`, JWT, PEM headers), `Bearer`
headers, `password = …` assignments, and long opaque strings (hex/base64).

The level is `secret_guard` in the config (env `VELRUNA_SECRET_GUARD`). Every
finding carries a confidence level — `high` for deterministic credential
shapes (vendor prefixes, PEM key blocks, `Bearer` headers, basic-auth URLs,
assignments whose right-hand side is 20+ characters spanning 3+ character
classes) and `medium` for the generic shapes that also fire on ordinary
content (long hex/base64 like git SHAs and asset hashes, weak assignments
such as `password = someVarName`):

| Level | Behavior |
|-------|----------|
| `reject` (default) | a high-confidence credential refuses the write; a medium-confidence heuristic hit in a TEXT field (`value`, `notes`, `summary`, `notes_append`, `reason`) is replaced in place — the write proceeds and the answer lists `redactions`; a hit in an IDENTITY field (`key`, `project`, `source`, `keywords`; `superseded_by` counts on a patch) refuses, because a rewritten key would silently become a different fact; there is no confirmation flag |
| `ask` | the same, except an explicit confirmation stores the text as written: `--allow-secret` (CLI) / `confirm_secret: true` (MCP) — an agent must show the masked finding to the user first |
| `allow` | scanning is off; a deliberate opt-out for shared stores |

Why the split: the high-confidence shapes are deterministic vendor prefixes and
key blocks — near-certainly a real credential, and storing a marker in its
place would let a writer believe the token was saved. The medium shapes are
heuristics that fire on ordinary, legitimate content (a commit hash, a
checksum, a config name); refusing those made a perfectly good fact
unstorable at `reject` with no escape, so the flagged span is replaced and the
loss is stated. The same asymmetry does NOT apply to fetched pages: there the
medium leniency is route-based (documentation vs API payload), because page
content is not authored by the writer.

A redaction is never silent: the fact carries `redactions` (field, pattern,
chars — never the text, so the removed span cannot leak back through a read),
the journal entry of the accepted value carries the same rows, and the write
answer reports the rows that write stored. The rows reach every read shape
(`velruna_get`, `velruna_search`, `velruna_list`, `velruna_journal`, CLI
`get`), so a value that quietly lost a span never reads as a complete claim
(the marker can be longer or shorter than the span — the signal is the row,
not a length change). The rows follow the text
they describe: a field the write overwrites drops its stored row even when the
new text is clean, appending a line accumulates (the earlier line is still in
`notes`) while replacing `notes` clears the rows of the lines folded into it,
and a value change replaces the rows of the value and summary it rewrote (a
clean value clears them) while an untouched `notes` field keeps its rows.

Guarantees and limits:

- The guard runs **before any store contact**: a rejected write is rejected
  even when OpenSearch is down.
- The guard's message carries masked previews only (first 4 characters and
  the length) — the matched text is never echoed back into the caller's
  context. Echoing it would leak the secret a second time.
- Detection is regex-based best effort: a secret without a recognizable shape
  passes. A false positive is possible too — an unnamed 40-character hex
  string in notes matches `long-hex` (medium); on fact writes it is replaced
  rather than fatal, and at `ask` the confirmation flag stores the text as
  written. A text field that is nothing but a flagged span is refused: a fact
  whose value is a bare marker would read as a complete claim, so store it
  under `allow` if it is genuinely a hash. A generic token shape that sits
  next to a word that
  NAMES it (`sha256:`, `revision`, `commit`, `checksum`, SRI `=sha384,…`) is
  a content fingerprint, not a credential: the three generic shapes
  (long-hex/long-base64/long-opaque) are skipped inside such a hash context
  (±40 bytes of a hint word). Vendor-prefixed shapes and assignments never
  take the exemption: a real credential beside the word "commit" is still
  caught by the assignment rule.
- The fetched-page path uses the confidence split as policy and routes on the
  server's content type: HTML/markdown/plain is DOCUMENTATION, `application/
  json|xml` and `+json`/`+xml` types are API payloads. High-confidence
  shapes in the agent-visible fields (title, section text/headings, image
  alt/title) and in the stored raw HTML are REDACTED in place (`[velruna-
  redacted:pattern]`) and the page is stored — the answer lists `redactions`
  (field/pattern/chars, never a preview). Medium findings in the agent-visible
  text: on the DOCUMENTATION route they do not refuse the write (documentation
  is full of asset hashes, quoted SHAs and config names — refusing made pages
  unusable); they are counted and surfaced (`guard: N` in the CLI outline,
  `guard_medium_ignored: N` in the MCP answer) so the leniency is visible, not
  silent. On the API route medium findings still REFUSE the write (an API body
  quoting a token is a real leak class): at `ask` a finding can be confirmed,
  at `reject` there is no bypass. Redaction runs before the stored `size`
  and `full_chars` are measured, so both are post-redaction (`size` is the
  stored text, `full_chars` the whole page, equal until the budget truncates);
  `content_hash` is computed over the pre-redaction extracted text,
  so a redaction never changes the page's identity (the exception: a later
  re-extraction from the stored, already-redacted HTML rehashes that text). Every redacted field (agent-visible text and the stored raw
  HTML) is redacted in a high-confidence pass applied twice: the second pass
  closes the common overlap-tail case (a span starting inside an earlier
  replacement); a greedy span can still swallow a scheme prefix, so a
  credential glued directly to a long token can survive into the stored
  HTML — the raw HTML is never served to agents, so the residual exposure is
  disk-only. Its redactions join the audit trail as field `html`: the
  surgery on the store is reported, and the trail lists only the spans the
  text actually lost (a match folded into an overlapping one is not claimed). The document URL is scanned high-confidence only:
  it is identity (redaction is impossible) and medium shapes are ordinary in
  it (git SHAs in GitHub paths). The post-redirect `final_url` carries the
  same identity role: scanned high-confidence only, and a credential-bearing
  redirect target (admin:secret@host) refuses the doc — a URL with credentials
  is never a document. Image hrefs are documentation: the high-confidence
  shapes are redacted in place (a credential-bearing src is a leak, not a
  link). The agent/user-supplied `project` tag is scanned at the call sites,
  before the store (the cache-hit re-tag path never sees the content guard),
  on fact writes (`velruna_add`/`velruna_add_batch`/CLI add) exactly as on the
  fetch path. The project is graded like the visible text (not HighOnly) and
  stays strict on every content route: labels are short identity text where
  a credential has no business appearing;
  a SHA-named project refuses its own fetch — keep labels human-readable.
  The `redactions` field is dynamically mapped on the facts and docs indices
  (it is not in the explicit catalog, so `velruna status`'s schema check does
  not audit it) — the audit trail is worth the mapping.
- Deliberate tradeoff: a high-confidence secret on a fetched page ends up
  stored in redacted form — the redaction must therefore out-cover a reject.
  For the shared plaintext docs store this is the accepted product decision:
  the secret never ships to agents, the documentation survives.
- The guard gates every route equally: a page rendered through the obscura
  fallback (README, "JS rendering") flows through the same hook — the
  renderer changes how the HTML arrives, not what is allowed into the store.

## Auth

The CLI uses **Basic auth** (user + password). Connection and auth settings
come from a config file:

- `--conf <path>` flag (`velruna mcp`, `velruna status` and
  `velruna dashboards push|gen-fields`)
- `VELRUNA_CONF` env var
- `velruna.conf` (current dir)
- `velruna.conf` next to the binary
- `~/.velruna.conf`

(The flag and `VELRUNA_CONF` pick WHICH file is read — they are not value
overrides. `velruna mcp` skips the current-dir entry: its cwd belongs to
the agent that spawned it, not to the operator.)

Env vars override the file: `OPENSEARCH_URL`, `OPENSEARCH_URLS`, `OPENSEARCH_USER`,
`OPENSEARCH_PASSWORD`, `OPENSEARCH_INSECURE_SKIP_VERIFY`,
`VELRUNA_INDEX`, `VELRUNA_HISTORY_PERIOD`, `VELRUNA_HISTORY_LIMIT`,
`VELRUNA_SECRET_GUARD`,
`VELRUNA_ALLOW_PLAINTEXT`, `VELRUNA_SUMMARY_MIN_LEN`,
`VELRUNA_SUMMARY_MAX_LEN`, `VELRUNA_AUTHOR`, `VELRUNA_MODEL`,
`VELRUNA_HOST`, `VELRUNA_SESSION`, plus the `VELRUNA_FETCH_*` /
`VELRUNA_DOCS_*` / `VELRUNA_LOCAL_REPO_ROOTS` / `VELRUNA_REPO_SCAN_DEPTH`
fetch options (the full list lives in README and docs/setup.md).

OpenSearch also offers API keys, mTLS, and enterprise SSO (Kerberos / LDAP /
JWT), but `velruna` speaks **Basic auth only** — user and password in the
config.

## Notes

- `insecure_skip_verify` defaults to `false`: TLS certificates are verified.
  The local OpenSearch uses a self-signed cert, so a local setup sets it to
  `true` explicitly. Never enable it for a shared network.
- The index is created automatically on first run. The journal infrastructure
  (pipeline, template, dated journal indices) is created on the first
  accepted write.
