# Worksets

A workset is a **named, ordered list of references to verified facts**, shared
between agents working on one project. It answers "what is the current line of
work on this project, in what order, who holds which item" — and nothing else.
It is deliberately **not a tracker**: no deadlines, no comment threads, no
per-user assignment. The work units are facts the store already carries (with
their own status, age and history); a workset only orders them, marks where
each one stands, and says who moved it last. v2 adds a queue priority and
nested workset references (a workset can list another workset), still as
ordering metadata, not as a task hierarchy with its own lifecycle.

Because it stores references, not copies, it stays cheap: a fact correction
never has to touch the worksets that list it.

## The model

One document per workset, in the worksets index:

| Field | Purpose |
|---|---|
| `id` | stable UUID |
| `schema_v` | document schema stamp (`2` from this binary); it survives a lost index `_meta` marker |
| `name` | unique slug — the handle the CLI and MCP tools use; names are **globally unique** (the project is a label, not a namespace) |
| `aliases` | former names, collected by `rename` — a session holding the old handle still finds the workset |
| `project` | label, default `global` |
| `entries` | the ordered list (below); order is the reading order |
| `cursors` | per-reader reading positions (below); at most 20, lazily expired after `workset_cursor_ttl_days` |
| `created_at` / `updated_at` | timestamps |
| `created_by` / `updated_by` | authorship labels — the same self-reported audit metadata facts carry |
| `version` | human-readable write counter; the compare-and-swap itself is conditioned on `_seq_no`/`_primary_term` |

## Entries

An entry is a reference to one fact — or, in v2, to another workset — plus its
work state:

| Field | Purpose |
|---|---|
| `kind` | `fact \| workset`; **empty means `fact`**, so pre-v2 documents read without a migration |
| `fact_id` | the fact's stable id (UUID); empty for a workset reference |
| `workset_id` | the referenced workset's stable id (v2); stored by id, so a rename never breaks the link |
| `note` | optional free text for the entry — why it is here, how to approach it |
| `phase` | `todo \| in_progress \| blocked \| testing \| done \| cancelled \| failed` |
| `phase_by` | who set the current phase (the owner while a lock is held) |
| `phase_at` | when the phase was set |
| `added_at` / `added_by` | when and by whom the entry was added |
| `priority` | v2 queue priority: larger is claimed first by `workset next`; `added_at` breaks ties |
| `attempts` | v2 claim counter, bumped by `workset next` |
| `lease_until` | v2 claim deadline written by `workset next` (`phase_at + workset_takeover_seconds`); a live lease is an **absolute** staleness deadline (no second grace window), and leaving `in_progress`/`blocked` clears it |

### Nested worksets

`add --workset <name>` stores a reference to another workset by its **stable
id**. `workset check` walks the graph and reports a cycle, a dangling
workset, a missing fact, a duplicate reference, an `empty_reference` (a row
with no reference id — the signature of a v2 entry rewritten by an older
binary) or an `invalid_kind` (an entry whose `kind` is neither `fact` nor
`workset`); `add` refuses a reference that would close a cycle before writing
anything, and re-checks after the write. If a concurrent add closed a cycle in
between, the whole add is rolled back (not just the cyclic link) — the rollback
is itself a CAS write, so it narrows the race rather than eliminating it.
`show --expand` prints the child worksets
(name, project, id, entry and phase counters), `--depth` bounds the walk
(default 1, cap 5) and a shared visited set stops a cycle from looping: a
child seen before prints as `already shown` instead of being dropped. The MCP
`velruna_workset_show` carries the same tree with `level`, `parent_id` and an
`already_shown` flag. A cycle can still come from an older or hand-edited
document, or from a concurrent pair of adds whose rollback lost its own CAS
race; `add` never writes one deliberately.

### fact_state

At read time every entry resolves its fact against the store and carries
`fact_state`: `verified | obsolete | missing | unknown`. It is **computed,
never stored** — a fact's own status moves independently of the workset, and a
copy in the entry would only be a stale lie.

`missing` means the referenced document itself is gone — fact documents are
deleted by an admin, nothing else removes them; a workset document is removed
by `workset delete`. When an entry stops resolving to a live fact, the usual
case is simply that the fact went `obsolete`; treat `missing` as "someone
deleted the record", not as a broken reference.
`unknown` means the state read did not answer for that id: a partial store
answer, or a reference beyond the per-call state-read cap (200 distinct
references). It is never treated as `verified`; `--live-only` drops it. The cut
is never silent: a plain `show` reads state only for the window it renders, but
`--live-only` must resolve every phase-surviving reference to know what
survives, so there the cap applies to that whole set; when it is hit, `show`
reports an `omitted` count and tells you to narrow with `--phase` or drop
`--live-only` to see those entries.
A **workset reference** resolves against the worksets index instead: `verified`
when the referenced workset exists, `missing` when it was deleted.
`velruna workset show --live-only` hides entries whose reference is not
`verified` — what is usually wanted when a new session re-reads a workset.

## Phases

| Phase | Meaning |
|---|---|
| `todo` | not started |
| `in_progress` | actively worked; `phase_by` owns it |
| `blocked` | cannot continue until an external condition clears |
| `testing` | declared done and under verification |
| `done` | verified and accepted |
| `cancelled` | closed without a result — not needed, duplicate, withdrawn |
| `failed` | attempted and could not continue; not a verification, so it reopens only through `todo`/`in_progress` |

### Transitions

| from \ to | todo | in_progress | blocked | testing | done | cancelled | failed |
|---|---|---|---|---|---|---|---|
| todo | no-op | yes | yes | yes | no | yes | no |
| in_progress | yes | takeover/no-op | yes | yes | no | yes | yes |
| blocked | yes | yes | no-op | yes | no | yes | yes |
| testing | yes | yes | yes | no-op | yes | yes | no |
| done | yes | yes | no | yes | no-op | no | no |
| cancelled | yes | yes | no | no | no | no-op | no |
| failed | yes | yes | no | no | no | no | no-op |

The rules the matrix encodes:

- **`done` is reachable only from `testing`.** Nobody jumps to done: the
  `testing` phase is the verification step, and skipping it is the whole
  failure mode this state machine exists to prevent.
- **`failed` is reached only from `in_progress`/`blocked`.** It is not a
  verification: from `failed` only `todo` and `in_progress` reopen the item,
  so a failed attempt cannot be marked done directly.
- **A `cancelled` item reopens only through `todo`/`in_progress`** — back
  through the queue, not straight into work.
- **`done -> cancelled` and `cancelled -> done` are forbidden.** A finished
  item that turns out to be wrong reopens to `testing` (or `todo`); the
  path keeps the audit honest about what happened.
- **Self-transition is a no-op.** Re-applying a phase is idempotent, so
  retrying a rejected call is safe.
- `in_progress -> in_progress` by the same author is a no-op; by another
  author it is a **takeover** (see Ownership).

### Ownership

While an entry is `in_progress` or `blocked`, its phase is locked to
`phase_by`: only the owner may change it. Another author may always move it
to `todo` (handing it back to the queue) or take it explicitly with
`--takeover`.

The lock is not a reservation: it **expires after `workset_takeover_seconds`**
(default 3600) without a phase change. A `workset next` claim also carries a
`lease_until` deadline (`phase_at + workset_takeover_seconds`); while that lease
is in the future it **is** the deadline — the claim is stale right after it, with
no second window added on top. An absent or already-expired lease falls back to
`phase_at + workset_takeover_seconds`.
Leaving `in_progress`/`blocked` clears the lease (a `todo` row must not carry a
future deadline). A takeover after expiry is journaled
with `takeover: stale` — the holder went silent, and that is the expected, not
an error. A move that needed the explicit flag is journaled with
`takeover: explicit` (see Audit).

`testing`, `done` and `cancelled` do not lock: they are claims and handovers,
not an exclusive hold on the work.

## Cursors and presence

Each author has a **reading position** in the ordered list, keyed by
`author@host` (the author label is self-reported; the host separates two
machines under one label). An empty author names no reader and is refused.
At most 20 cursors per workset, least-recently-used evicted. A cursor is
**expired lazily**: the next mutation of the workset (`add`, `remove`,
`phase`, `cursor`) drops cursors untouched for longer than
`workset_cursor_ttl_days` (default 7; `0` disables the expiry). The expiry is
not journaled — cursors are navigation state, not work.

Cursor moves are **never journaled** — that would drown the audit in traffic;
phase changes and composition changes (add/remove/rename/create/delete) are.

`show` draws two separate lines:

- `in_progress: ...` — the **claims**: which entry each author currently owns,
  rendered from the entry's `phase_by` as `author@host@index`;
- `cursors: ...` — the per-reader **positions** recorded by
  `workset cursor --at N`, rendered `author@host@N`, newest first.

```
in_progress: codex@server@4, me@laptop@7
cursors: codex@server@4, me@laptop@1
```

Cursors answer "what has already been looked at"; the in_progress line answers
"who is on what right now" and whether two agents are about to start the same
entry. Both describe the whole workset even when the table is filtered by
`--phase`/`--live-only`.

## Audit

An append-only journal (one entry per event, never rewritten) records:

```
create | add | remove | rename | delete | phase | takeover | note | priority
```

`next` claims are journaled as `phase` (or `takeover` when the explicit flag was
required). `priority` records a priority-only change.

each with the author, the time and an optional note. Rows are ordered by the
store-stamped ingest time (`ingest_at`), not the writer clock; the entry's own
`at` is the fallback for rows written before the pipeline existed. A row that
broke another author's claim also carries a `takeover` field:

- `takeover: explicit` (op `takeover`) — the move needed `--takeover`;
- `takeover: stale` (op stays `phase`) — the claim had gone quiet longer than
  `workset_takeover_seconds`, so no flag was needed.
- `op: note` — the entry note changed **and the phase did not**; the reason is
  recorded instead of being dropped silently. When both the note and the
  priority change on an unchanged phase, two rows are written (`note` and
  `priority`), one per attribute. A move that changes the phase carries its
  note on the `phase`/`takeover` row and does **not** write a separate
  `priority` row even when the priority was set in the same call. A note-only or
  priority-only row carries **no `from`/`to`**: it is an attribute update, not a
  transition, and writing `from == to` would read as a move in the audit.

Every other row has no `takeover` field. `workset show --journal N` flags an
entry **`self_verified`** when the same author moved it through
`in_progress`/`testing` and `done`: the "verified and accepted" verdict was
never checked by anyone else. The marker is computed only from the loaded
journal rows, and only when a `testing` (or `in_progress`) row by that author
was recorded before the `done` transition. It is therefore absent with
`--journal 0`, and absent when the proving row falls outside the `N`-row
window: a missing row proves nothing, so it is never guessed from the live
document. It is a reading aid, not a verdict — solo work is legal — but the
next session should know the `done` is one agent's word.

## CLI

```
velruna workset create <name> [--project <p>]
velruna workset list [--project <p>]
velruna workset show <name> [--after N] [--before N] [--limit N] [--phase <p>,...] [--live-only] [--journal N] [--expand [--depth N] [--with-facts]]
velruna workset add <name> [<fact-id>...] [--fact <id>]... [--workset <name>]... [--phase <p>] [--note <s>] [--priority N]
velruna workset remove <name> <fact-id>...
velruna workset phase <name> <fact-id>... --to <p> [--note <s>] [--priority N] [--takeover] [--takeover-after 90s]
velruna workset next <name> [--takeover]
velruna workset check <name>
velruna workset rename <name> <new-name>
velruna workset delete <name> --yes
velruna workset cursor <name> [--at N | --clear] [--author A] [--host H]
```

`add`, `remove` and `phase` accept several references in one call, so a batch
composition change is one document write, not N. `delete` refuses without
`--yes`; `cursor` without `--at`/`--clear` only prints the current position.

`--takeover-after` overrides the staleness window for one call (whole seconds).
Omit it to use `workset_takeover_seconds`; an explicit `0` is a real zero
window (any timestamp in the past is stale), not "use the config".

`next` is the queue primitive: it claims the highest `priority`, then the
oldest `added_at`, moves it to `in_progress` owned by `author@host`, and bumps
`attempts`/`lease_until`. Two concurrent calls never win the same entry; the
loser gets the next one or `queue empty` (exit 0). `--takeover` extends the
candidates to `in_progress`/`blocked` rows when no `todo` row remains.

`check` is read-only: it walks nested references and reports cycles, dangling
worksets, missing facts, duplicates and `empty_reference` rows, with the chain
and the parent that owns the broken link. Exit codes: **2** when anything is
found, **1** when the check could not run (unknown workset or store failure),
**0** on a clean workset. A script can therefore tell "problems found" from
"could not check", and neither reads as clean.

A new entry starts at `todo`. **`add --phase` accepts every phase**
(`todo | in_progress | blocked | testing | done | cancelled | failed`): it is
the entry's initial state, so the transition matrix does not apply to it. The
`done` case is a documented exception to the testing-only entry rule: it is
for reference-only links — facts that belong on the list for orientation but
need no work here, so they never pass through `testing` on this workset.
`failed` (like `--workset`, `--priority` and `next`) is a **v2 field**: on a
store that refused the v2 schema marker `add --phase failed` fails closed.

```bash
velruna workset create checkout-flow --project store
velruna workset add checkout-flow <fact-id> <fact-id> --note "queue for review"
velruna workset add checkout-flow --workset review-backlog --priority 5
velruna workset next checkout-flow
velruna workset phase checkout-flow <fact-id> --to in_progress
velruna workset cursor checkout-flow --at 3
velruna workset show checkout-flow --live-only --journal 20 --expand --depth 2
velruna workset check checkout-flow
velruna workset delete checkout-flow --yes
```

## MCP tools

| Tool | Purpose |
|---|---|
| `velruna_workset_create` | Create a workset |
| `velruna_workset_list` | List worksets (by name/project) |
| `velruna_workset_show` | Read one workset: entries, computed `fact_state`, phases, cursors; `expand`/`depth`/`with_facts` walk nested worksets |
| `velruna_workset_add` | Add fact ids and/or nested `worksets` (several per call; optional `phase`, `priority`) |
| `velruna_workset_remove` | Remove references |
| `velruna_workset_phase` | Move an entry's phase (`takeover` when required; `priority` update) |
| `velruna_workset_next` | Claim the next queue entry atomically (`takeover`, `queue_empty`) |
| `velruna_workset_rename` | Rename (old name goes to `aliases`) |
| `velruna_workset_delete` | Delete a workset (requires `confirm: true`) |
| `velruna_workset_cursor` | Set the calling author's reading position |

Registration and general MCP behavior: [docs/mcp.md](mcp.md).

## Config

| Key | Default | Purpose |
|---|---|---|
| `worksets_index_name` | `velruna-worksets` | The workset documents index |
| `worksets_history_index_period` | *(empty — inherits `history_index_period`)* | Journal granularity (`day\|week\|month\|quarter\|year`); one setting aligns every journal by default, a dedicated value may differ |
| `workset_takeover_seconds` | `3600` | Ownership-lock lifetime; must be > 0 (a zero window would defeat the lock entirely) |
| `workset_cursor_ttl_days` | `7` | Lazy cursor expiry in days; `0` disables it, a negative value is refused |

## Storage

Two indices, same shape as the facts journal: `velruna-worksets` holds the
workset documents, `velruna-worksets-history-<period>` holds the audit journal
(one index per period, e.g. `...-history-2026-11`).

The documents are **schema v2** and additive for **reading**: an older document
reads without a migration (`kind` empty means fact, `entries`/`cursors` stay
stored-only objects). The index `_meta` marker is reconciled only with a `PUT /<index>/_mapping`
whose body carries **only `_meta`** — no fields are added on a read path. Reads
do not touch the marker at all: `list`, `show`, `check` and a cursor read use a
setup-free client, so a read-only `check` on a shared store can never upgrade it
and lock out older binaries. If that
write is refused (403/401), v2-only commands (`add --workset`, `add --phase failed`,
`next`, `priority`, `failed`) **fail closed** with an actionable error — grant
mapping write / check the role, or, when the cluster is deliberately read-only,
clear the block or use a writable store — while v1 commands keep working; every
document also carries `schema_v: 2`, so the marker survives a lost `_meta`. A
marker *newer* than this binary is refused by every command that reconciles the
schema (the write paths); reads do not check it and keep returning the
documents.

**The schema is additive only in the read direction.** An older binary that
WRITES a v2 document decodes it into its pre-v2 struct and writes it back,
**dropping** `kind`, `workset_id`, `priority`, `attempts` and `lease_until`: a
nested reference becomes a row with no id at all, and `workset check` reports
it as `empty_reference`. Upgrade the binary before writing a shared workset
queue. Once any v2-capable write has raised the index `_meta` marker to 2, an
older binary refuses **every** workset command against that store — its read
path also ensures the index, so it stops at the marker check and reports
"written by a newer velruna". The documents are not damaged; only that binary is
locked out. `schema_v` lets a reader see that a document was last written by
v2 even when the index `_meta` marker is lost.

Every write to a workset document is a **compare-and-swap conditioned on
`_seq_no` and `_primary_term`** (the pair read with the document; `version` is
only a human-readable counter): two agents editing the same workset do not
silently overwrite each other. The losing write is refused and the conflict
names the other writer — re-read the fresh document and re-apply. Cursor moves
are retried up to three times because they are idempotent. Fact documents and
workset documents are never written in each other's paths: a workset does not
own the facts it references.

Storage model background: [docs/how-it-works.md](how-it-works.md).
