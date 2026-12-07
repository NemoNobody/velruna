# MCP server

`velruna` can run as an MCP server, so an agent calls the store directly —
searching before re-verifying something and storing what it verified — instead of
you running the CLI by hand.

```
velruna mcp [--conf <path>]
```

It speaks MCP over **stdio**: JSON-RPC on stdin/stdout, diagnostics on stderr.
The client (VS Code) starts it; you never run it manually except to debug.

## Registering it

velruna is meant to be available in **every** project (it is memory, not a project
setting), so prefer user-wide registration. How a config is picked up depends on
the session type:

| Scope | File | Read by |
|---|---|---|
| User, portable | `~/.copilot/mcp-config.json` (`$COPILOT_HOME` if set) | the Agent Host and the Copilot CLI **natively**; regular chat only when `chat.mcp.discovery.enabled` enables the `copilot` source — all discovery sources are **off by default** |
| VS Code user profile | `mcp.json` via `MCP: Open User Configuration`, or `code --add-mcp <json>` | regular chat natively; VS Code marks this destination as deprecated for compatibility |
| Workspace, portable | `.mcp.json` at the project root | regular chat, that project only |
| Workspace, VS Code | `.vscode/mcp.json` | deprecated for compatibility |

**A registered server is not necessarily a running one** — a server that never
started is invisible to the agent. Verify with `MCP: List Servers`, or read the
per-server log `~/.config/Code/logs/<stamp>/window1/mcpServer.<source>.velruna.log`
(`workspace-dot-mcp` = workspace `.mcp.json`; `copilot` = the discovered user
config). Newly registered servers start on the next chat message
(`chat.mcp.autostart`) or on a window reload — and non-workspace servers also
need a **trust approval** (approve the trust dialog / add the server to the
trusted list): until it is approved, the server stays stopped and its log stays
empty. VS Code asks again whenever the server definition changes — expect a
prompt while iterating on the config; rebuilding the `velruna` binary alone does
not change the definition.

**The server process holds its own binary.** Updating the `velruna` file on
disk does not update an already-running server: the editor's MCP client keeps
the old process until the client (or the window) restarts. `velruna status`
reports `binary_path` — the executable the running process actually uses — so
you can verify which build the server you are talking to is, instead of
guessing across a restart.

A registration in `~/.copilot/mcp-config.json`:

```json
{
  "mcpServers": {
    "velruna": {
      "type": "stdio",
      "command": "<path-to-binary>/velruna",
      "args": ["mcp", "--conf", "<path-to-binary>/velruna.conf"]
    }
  }
}
```

For regular chat to read that file, discovery must be enabled for the `copilot`
source (VS Code 1.138+):

```json
// user settings.json
"chat.mcp.discovery.enabled": {
    "claude-desktop": false,
    "copilot": true,
    "windsurf": false,
    "cursor-global": false,
    "cursor-workspace": false
}
```

Register the server in exactly **one** scope: on a name collision VS Code applies
`chat.mcp.collisionBehavior` (default `disable`; set it to `suffix` to keep both
under distinct names) — do not keep a workspace `.mcp.json` and the user-wide
file for the same server name.

Two details that matter:

- **Absolute path to the binary.** MCP clients do not run your shell profile, so
  `PATH` is not a reliable place to look. If you install `velruna` somewhere else,
  update this path.
- **`--conf` with an absolute path.** The server is started from an arbitrary
  working directory, so `./velruna.conf` is unreliable. Without `--conf` the MCP
  lookup chain is `VELRUNA_CONF` → next to the binary → `~/.velruna.conf`; the
  working-directory entry that the plain CLI uses is skipped on purpose — a cloned
  repository's `velruna.conf` must never hijack where your facts and credentials
  are sent. `--conf` removes the guesswork.

Do not put the OpenSearch password in the MCP config: it resolves from the OS
keyring (`velruna creds set`), `OPENSEARCH_PASSWORD`, or `velruna.conf` (the
latter only when `allow_plaintext` is on).

### Running from the container image

`ghcr.io/nemonobody/velruna` carries the server and the CLI. stdio is the
transport, so the client starts the container per session and no port is
published. A container has no session bus, which means the OS keyring is
unreachable inside it: the password comes from `OPENSEARCH_PASSWORD` or from a
mounted config that carries it.

```json
{
  "mcpServers": {
    "velruna": {
      "type": "stdio",
      "command": "docker",
      "args": [
        "run", "-i", "--rm",
        "--user", "1000:1000",
        "--network", "velruna-os_default",
        "-e", "VELRUNA_CONF=/etc/velruna/velruna.conf",
        "-e", "OPENSEARCH_PASSWORD",
        "-v", "/home/me/.velruna.conf:/etc/velruna/velruna.conf:ro",
        "ghcr.io/nemonobody/velruna:0.10.1",
        "mcp"
      ]
    }
  }
}
```

- `--network` is only needed when the store is the compose service (the stack
  puts it on `velruna-os_default`); for a store on the host use
  `--network host` on Linux, or the host's LAN address.
- the mount source must exist: Docker creates a **directory** for a missing
  host path and the server then fails with `is a directory`;
- the image runs as uid 65532, so a `chmod 600` config owned by you is
  unreadable inside — the example passes `--user 1000:1000` to reuse your own
  uid; without it use `chmod 644` (the file holds no password when the password
  comes from the environment) or `chown 65532`;
- `-e OPENSEARCH_PASSWORD` forwards the variable from the environment the MCP
  client was started from — a desktop-launched editor inherits the login
  session, not your shell exports, so the variable may simply be absent. When
  that is unclear, use `--env-file` with an owner-only file (mode `600`);
- `docker inspect` shows the variable to anyone who can reach the daemon, so
  keep the socket private (the default);
- a config file is not mandatory: `-e OPENSEARCH_URL`, `-e OPENSEARCH_USER` and
  `-e OPENSEARCH_PASSWORD` (or an `--env-file`) are enough for a
  container-only setup;
- pin a version (`:0.8.10`), not `:latest`;
- facts written from a container carry the container's OS user as author
  (`nonroot`) — set `VELRUNA_AUTHOR` / `VELRUNA_HOST` to keep provenance
  readable for the other sessions reading the store.

### Installing from the MCP bundle

Each release also ships MCP Bundles (`.mcpb`) — the MCP Bundle format: a zip
holding `manifest.json`, the builds and a launcher. Clients that speak the
format (Claude Desktop and others) install one from the file and show a
configuration form instead of asking you to edit JSON:

| Asset | Size | Contents |
|---|---|---|
| `velruna-<version>.mcpb` | ~22 MB | every build (universal; the registry entry points here) |
| `velruna-<version>-darwin.mcpb` | ~9 MB | macOS amd64 + arm64 |
| `velruna-<version>-linux.mcpb` | ~9 MB | linux amd64 + arm64 |
| `velruna-<version>-windows.mcpb` | ~5 MB | the Windows build |

A per-OS bundle declares only its own platform and drops the other launch
descriptions; the universal one exists because a registry package entry has no
platform field, so a client cannot choose between several artifacts.

One limitation of the universal bundle: the manifest format has a single
`entry_point` and no per-platform variant for it, so it names the POSIX
launcher and the Windows command is selected through
`mcp_config.platform_overrides` (what MCP Bundle clients execute). A client that
resolves `entry_point` itself on Windows needs the `-windows` bundle, whose
manifest points straight at the `.exe`.

The form asks for:

| Field | Goes to |
|---|---|
| OpenSearch URL (required) | `OPENSEARCH_URL` |
| OpenSearch user (default `admin`) | `OPENSEARCH_USER` |
| OpenSearch password (masked) | `OPENSEARCH_PASSWORD` |
| Skip TLS verification (default off) | `OPENSEARCH_INSECURE_SKIP_VERIFY` |

The server still needs a reachable OpenSearch — the bundle does not embed one.
The same artifact is what the official MCP registry points at, so a client that
resolves the registry entry downloads exactly this file.

## Tools

| Tool | Purpose | Notes |
|---|---|---|
| `velruna_status` | Is the store reachable? What is the effective config and storage state? | **Never fails** — `ok=false` plus a hint instead, so the agent can explain the problem; includes `password_from` (`env`/`keyring`/`file`/`none`, never the value), `opensearch_version`, and the running binary's `mcp_version`/`commit`/`started_at` (an agent can verify which build answers — the repo on disk is not the running server); `storage.indices` lists up to 50 velruna indices under the fact index's prefix (the fact index and its journal periods; the docs index when it shares that prefix) with documents, exact bytes and shard layout from one `_cat/indices` call (`indices_truncated` says when more exist), and `desired_replicas`/`actual_replicas`/`replica_drift` name a replica reconcile that did not converge; `fetch` reports the effective document-fetch setup (docs index, TTL, renderer, proxy presence — never the URL — allowlist size, timeout) |
| `velruna_search` | Full-text search over fact values, notes and summaries | Trusted facts only by default; `status: "any"` includes obsolete ones; `keyword` restricts to facts carrying that exact tag; `since`/`until` bound `updated_at` (RFC3339 — the activity window, the journal semantics); `author` filters the authorship label (exact on a current store, analyzed on a pre-marker one — the answer's `notes` then carries the caveat); history off unless `include_history: true`; **compact by default** (`compact: false` restores full rows): key/summary/category/status/source/notes-head/age rows, the full value is one `velruna_get` away; a compact answer with hits sets `hint` naming where the full value lives, and a zero-hit answer always carries a navigation `hint` |
| `velruna_get` | Exact fact by key, or a batch via `keys: [...]` (up to 10, `items[]` with per-key `found`) | `found: false` when absent — not an error; history off unless `include_history: true`; carries `summary`, `keywords`, `confirmed_by` (who verified the current value), `author`/`author_source`, `updated_by` when present |
| `velruna_add` | Store a verified fact | Shape is validated before the guard and the store: non-empty `key`/`value`, and `category` one of `location`/`config`/`endpoint`/`behavior`/`context_map`/`recipe`/`rule`, stored lowercase (an unknown category never ages — silent rot). Optional `ttl_days` shortens the category's staleness window for this fact (it never lengthens it past the cap: config/endpoint 14, location/behavior 30, recipe 180, rule 90; `context_map` is uncapped). Corrects by key: the fact is updated to point at a preallocated journal-entry id (doc-first), then the entry is appended under it; the same value moves `notes` when supplied and records `source` (this edge fills `tool:mcp` when omitted), plus `category` always, and `ttl_days`/`keywords` when given — and leaves the journal untouched — except on an obsolete fact, whose re-add resurrects it (journaled, `observed_at` moves); a correction over an obsolete fact resurrects it too. Optional `keywords` (up to 10 normalized tags, exact-match filterable via `velruna_search`). A `project` label starting with `@` is reserved: only `@rules` with `category` `rule` is accepted for facts (other `@` labels are rejected before the store). The answer says what happened: `created`, `changed` (false = same-value touch), `previous_summary` (the superseded table of contents), `note` (names the touch/resurrect transition when the shape alone does not say). `notes` are replaced only by a non-empty new note (an omitted `notes` leaves the stored qualifiers alone — they never enter history, so erasing them is irreversible). A value over `summary_min_len` requires `summary` (under `summary_max_len`) — the store's table of contents. Writes are stamped with authorship labels (`author`/`author_source`/`model`/`host`/`session` — self-reported audit metadata, birth labels write-once; later writes move `updated_by`). `secret_guard` runs before any store contact: a high-confidence credential refuses the write, a heuristic hit in a text field THIS WRITE STORES is replaced and reported in `redactions` (a same-value touch stores no value or summary, so only its notes rows can be reported), and a hit in an identity field (key/project/source/keywords) refuses. For cheap partial updates (dated note, status flip) use `velruna_patch` — no value resend |
| `velruna_add_batch` | Store 1..10 facts in one call (the session-end ritual in a single round-trip) | Per-item guard and `confirm_secret` (one approved false positive never whitewashes the rest); duplicate keys are rejected (the whole batch — a dupe makes created/changed order-dependent and ambiguous); partial success is legal: per-item `{key, created, changed, status, note?, redactions?, error?}` (the `note` is `velruna_add`'s same-value/resurrect/summary note or a `value_warn_bytes` warning), with `count`/`created`/`changed`/`touched` counters on the answer |
| `velruna_patch` | Partial update of an existing fact (never creates) | Fields: `value`, `summary`, `notes` (replace), `notes_append` (dated line appended atomically server-side — a concurrent add cannot drop it), `source`, `status` (`verified`\|`obsolete`; a transition is journaled; a flip to `obsolete` is refused while other verified facts point at the target with `superseded_by`; obsolete→verified sets `observed_at=now`), `reason` (with obsolete), `ttl_days` (retunes the staleness window, bounded by the category cap; a qualifier touch, not journaled), `keywords` (replaces the tag set; same normalization as add — a qualifier touch, the tags appear in the history with the next accepted value), `reverify` (re-confirm the current value: `observed_at` moves to now, `op=rediscovery` is journaled, the writer joins `confirmed_by`; refused together with value/summary/status/superseded_by, and on an obsolete fact). Omitted fields are untouched. On a value change the old summary is CLEARED unless a new one is provided (a stale table of contents is a lie); a long new value requires a new summary (the add rule). `superseded_by` sets the successor link: one per fact (a later patch repoints it, journaled), target must exist and be `verified`, cycles refused; a link-only patch journals `op=supersede` (a patch that also changes the value or retires the fact keeps that event's op and its entry states the link); a backward link is allowed and flagged `marker=superseded-newer-with-older` |
| `velruna_patch_batch` | Patch 1..10 existing facts in one call (the session-end ritual when the facts already exist) | Per-item guard and `confirm_secret` (one approved false positive never whitewashes the rest); duplicate keys rejected (the whole batch); partial success legal: per-item `{key, changed, reverified?, status, note?, redactions?, error?}` (the `note` is `velruna_patch`'s qualifier-only-touch note or a `value_warn_bytes` warning), with `count`/`changed`/`reverified`/`touched` counters on the answer. Same field semantics as `velruna_patch`; never creates (a missing key is a per-item store error) |
| `velruna_list` | Facts of a project | Same trust default as search; **compact by default** (`compact: false` restores full rows): key/summary/category/status/source/notes-head/age rows — full values cost ~5x tokens and a project listing is the most expensive agent call; **sorted by `updated_at` desc** by default (`sort: "key"` for stable navigation; a same-value touch moves `updated_at` without changing `age`/`stale`); `prefix` keeps only keys starting with it (trailing `*` allowed); `since`/`until` bound `updated_at` (RFC3339) and `author` filters the authorship label (exact on a current store, analyzed on a pre-marker one — the answer's `notes` then carries the caveat); history ships only on full rows (`include_history: true` with `compact: false` — compact rows are navigation; `velruna_journal` reads history); a zero-hit answer carries a navigation `hint` |
| `velruna_keys` | Find facts by key across all projects | `prefix` (key start) and/or `match` (key substring; `*`, `?` wildcards); at least one required; sorted by key; `project` is an optional filter; key matching is case-sensitive (keys conventionally lowercase); rows are always compact (navigation is scanned, not read) |
| `velruna_journal` | Read the journal for a key: the append-only history of accepted values, newest first (`limit`, default 20; `since`/`until` bound `created_at` as RFC3339 UTC) | `op: write` is an accepted value, `op: rediscovery` is a re-confirmation of the same value (`reverify` on `velruna_patch`), `op: retire` marks a verified→obsolete transition, `op: supersede` records a `superseded_by` link (a relation between records, not a value change; `marker` flags a link that points back in time); counts after an admin deleted old journal indices are lower bounds. Prefer `velruna_history_info` first, the full journal only when the history matters |
| `velruna_history_info` | Compact per-key history overview: writes, rediscoveries, first/last timestamp, `current_ref` — no entry bodies | Answers "did this fact change, how often, when last" cheaply; counts are LOWER BOUNDS (admin index pruning is invisible to the app) |
| `velruna_prune` | Drop old journal entries under a key, keeping the newest `keep` | **DESTRUCTIVE** — without `confirm: true` nothing is written, the call returns the plan; show it to the user and re-call only after their approval. Journal-first; keys that predate the journal fall back to the legacy in-doc array. The journal is write-forever by design: pruning is a manual admin decision, never automatic |
| `velruna_obsolete` | Mark a fact obsolete because its subject is gone | Value is kept for reference; the reason is appended to notes; the transition is journaled. Refused while other **verified** facts point at the target with `superseded_by` (the refusal names the referrers — repoint or retire them first; `velruna links check` maps the graph; an obsolete referrer's edge no longer blocks, and a self-link resolves itself on retirement). The same `secret_guard` policy as `velruna_add` applies: a credential refuses, a heuristic hit in the reason is redacted with a marker and reported in `redactions` (the rows merge with the current value's audit; as on `velruna_add`, the answer reports only the rows this write stored). Use `velruna_add` when the value changed, `velruna_patch` to flip status |
| `velruna_fetch_doc` | Fetch a web page into the docs index, return its outline (hash + blocks) | Cache-aware: a second fetch of the same URL returns the stored snapshot (`cached: true`) until its TTL; `refresh: true` forces a revalidation; the stored ETag/Last-Modified go out as `If-None-Match`/`If-Modified-Since`, and a `304` answer keeps the snapshot and moves only the cache metadata — timestamps, rotated validators, and the project tag when one was passed (`revalidated: true`) — no body download; validators are only reused for the same retrieval path, so a renderer-captured copy re-fetches in full. Passing a different `project` re-tags the stored snapshot (the tag is guard-scanned at the call, both paths). Requests send no cookies and no credentials; a host outside `fetch_allow_hosts` is rejected before the request. Internal addresses (loopback, private, link-local incl. cloud metadata) are refused at every hop and at dial time — the SSRF guard; `fetch_allow_private: true` is the opt-in for self-hosted docs on a LAN. GitHub URLs that match a local clone resolve to a local path (`local: true`) with no fetch and no store write. With `fetch_render: "obscura"` (opt-in), a fetch refused by bot walls (network failure, 403/422/429) is retried through the obscura headless browser and stored `via: obscura` (v1 limit: `final_url` = the requested URL); non-eligible failures (404/401, allowlist, redirect limits, oversize) stay plain. The `secret_guard` runs before the doc is finalized: high-confidence credential shapes in the agent-visible fields, the stored raw HTML and image hrefs are redacted in place (the answer lists `redactions` + a `warning`, no previews; redaction precedes `size`/`full_chars`, while `content_hash` keeps the page identity over the pre-redaction text). Medium findings route on the stored `content_type`: documentation types (html/markdown/plain) do not refuse the write — the shapes are ordinary content there — instead the answer surfaces `guard_medium_ignored: N` when N>0; API types (`application/json\|xml`, `+json`/`+xml`) keep refusing (confirmable at `ask`). The URL and the post-redirect `final_url` are identity — scanned high-confidence only, and a credential-bearing redirect target refuses the doc. A direct render (no proxy) resolves the target and refuses non-public addresses (the render is the SSRF gate for its own route; with a proxy the proxy enforces the policy). **Blocks and budgets:** the extracted text is split into blocks, never cut — a heading-delimited section is the natural unit, and a section longer than `block_chars` (optional; defaults to `fetch_block_chars`, 8000 runes) is split at a line boundary (then at a space or punctuation, and only then hard at the count) without loss; split parts are labelled `heading (2/5)`, and every block is addressable by `order`. Optional `max_chars` (0 = the whole document; defaults to `fetch_doc_chars`, 100000) is the storage budget for one document: when it runs out, whole blocks are dropped from the end, `truncated: true` is set, and the answer carries `chars_stored`/`chars_total`. `content_hash` is computed over the full extracted text before the budget (it does not move with `max_chars`/`block_chars`) and over the pre-redaction text on the first extraction (a later re-extraction from the stored, already-redacted HTML rehashes that text), while `full_chars` is the post-redaction length of the whole page (equal to `size` until the budget truncates). `content_hash`, `size` and `full_chars` are stored snapshot fields; the fetch answer itself reports `chars_stored`/`chars_total`. When a stored copy was cut and a larger `max_chars` is requested, the text is re-extracted from the stored HTML with no network; the guard runs again over the re-extracted text (a credential split by markup is only visible there) and the audit lists are merged with the earlier ones — the stored `html`, `etag`, `project` and `expires_at` are not rewritten. A smaller request never shrinks the stored copy for unchanged content. `block_chars` applies whenever text is extracted: a cached snapshot whose text is complete keeps its stored split (a revalidating `304` included); a truncated snapshot re-extracted for a larger `max_chars` is re-blocked at the requested size when that budget actually stores more text. `truncated` marks a real loss only — the budget or dropped image references; a page over `fetch_max_bytes` (2 MB) is refused with an error, not trimmed — blocks skipped by the chrome filter are not a loss. A large outline is shown partially (the first 60 lines plus `more N blocks, orders X..Y`) — a response limit, not a storage limit. **Probe:** `probe: true` returns pre-fetch metadata instead of a document. It runs `HEAD`, then one `Range` read of the first 64 KiB when HEAD is refused (405/501) or the size is unknown, and answers with `probe` (`status`, `content_type`, `bytes_total` — `-1` = unknown, `bytes_sampled`, `method` `head`/`range`, `final_url`, `note`) — **no hash and no store write**. The renderer and the proxy are not used, robots.txt is not consulted (a probe is a metadata preview, not a fetch; the real fetch enforces it), and a non-2xx status is returned as-is, so a bot wall (403/422/429) is visible rather than silently rendered. A GitHub URL that matches a local clone is the exception: the answer is `{local: true, path}` — the local path is the answer, no probe runs and nothing is stored. The config is loaded before the probe, which resolves the store password and may consult the OS keyring: a locked keyring can delay a probe even though OpenSearch is never contacted. |
| `velruna_get_doc` | Read a stored snapshot by hash: outline / block(s) from `section: N` / `full: true` | `blocks` (default 1, max 10) returns that many consecutive blocks; with `section: N` the run starts at block N. The answer is capped at 32000 runes — if the requested blocks do not fit, fewer are returned and `next` names the next block to read; one block is always returned whole even when it alone exceeds the cap (an empty answer would hide the document). `full: true` hits the same cap with an explicit marker, never silently. Never touches the network; `found: false` is an answer, not an error; `stale: true` means the snapshot is past its TTL — refresh with `velruna_fetch_doc` before quoting. Prefer one block or a few: `full` bloats the context |
| `velruna_search_docs` | BM25 search over stored page blocks | Returns hash+url+title+project per doc with the MATCHED block (reported in `section: {order, heading, snippet}` — `order` is the block number, the snippet is centered on the match; `velruna_get_doc(section=order)` reads that block, add `blocks` for the following ones); doc-level snippet is the fallback when no block is identified; default limit 5, cap 20; the raw html is write-only and never searched |
| `velruna_workset_create` | Create a named workset: a shared ordered queue of fact references | `name` is a slug (1..64 chars: a-z, 0-9, `_`; no leading/trailing `_`, no `__`); names are globally unique, `project` (default `global`) only groups listings. Project labels starting with `@` are reserved and rejected here (a workset is not a fact write). Fill it with `velruna_workset_add` |
| `velruna_workset_list` | List worksets, optionally by project | Rows carry name, project, aliases, entry count, version and updated_at |
| `velruna_workset_show` | Entries with computed `fact_state`, phase, owner, age and journal | `fact_state` is `verified`/`obsolete`/`missing`/`unknown` (missing = the fact document was removed by an admin; usually it is just obsolete; unknown = the state read did not answer, e.g. beyond the 200-id state-read cap, and the cut is reported as an `omitted` count). Filters apply in order: `phase`/`live_only`, then 1-based `after`/`before` (exclusive), then `limit` (default 50, cap 200); a limit cut is reported as `truncated_entries` plus a hint. `expand` walks nested workset references (default `depth` 1, cap 5) and `with_facts` lists the facts of every child too; each child carries `level` and `parent_id`, and a shared or cyclic target is emitted once with `already_shown: true`. Also returns the `in_progress` presence line (`author@host@index`), every reader's `cursors` positions (`author@host@index`, newest first), `self_verified` done entries, and the newest journal rows when `journal > 0`. Presence, cursors and self_verified are computed from the whole workset, not the filtered rows. `self_verified` is set only when the loaded journal contains a `testing`/`in_progress` row by the same author before the done row (so it is absent with `journal: 0` or when that row falls outside the window) |
| `velruna_workset_add` | Add fact ids and/or nested workset references | `fact_ids` and/or `worksets` (each name resolves to its stable id; a reference that would close a cycle is refused), several per call. `phase` sets the initial state (default `todo`; any phase is accepted for the initial state, `done` included for reference entries), `priority` orders the queue for `velruna_workset_next`. Guard-scanned `note`. Already-present references are skipped; returned rows are capped at 200 (`truncated_entries` + `hint`) |
| `velruna_workset_remove` | Remove fact ids from a workset | Idempotent; drops the phase and claim; journaled. Returned rows capped at 200 (`truncated_entries` + `hint`) |
| `velruna_workset_phase` | Move entries to another phase | Enforces the matrix (`done` only from `testing`; `failed` only from `in_progress`/`blocked`) and the ownership lock: a claim held by another author is broken only by `takeover`, by moving to `todo`, or by staleness (`workset_takeover_seconds`). `note` is the journaled reason; `priority` rewrites the next-queue order. The journal row carries `takeover: explicit|stale` when a claim was broken. Returned rows capped at 200 (`truncated_entries` + `hint`) |
| `velruna_workset_next` | Claim the next queue entry atomically | The highest `priority`, then the oldest `added_at`, moved to `in_progress` owned by `author@host`; `attempts` is bumped and `lease_until` set. A CAS conflict re-reads and retries, so two concurrent callers never win the same entry. An empty queue returns `queue_empty: true` with a hint (not an error). `takeover` extends the candidates to `in_progress`/`blocked` rows when no `todo` row remains |
| `velruna_workset_rename` | Rename a workset | The old slug stays resolvable as an alias; entries and cursors are kept. Returned rows capped at 200 (`truncated_entries` + `hint`) |
| `velruna_workset_delete` | Delete a workset | **Destructive**, no undo, shared: every reader loses the queue. MCP has no interactive prompt: show the name to the user and re-call with `confirm: true`; without it the call is refused with the name |
| `velruna_workset_cursor` | Read or move this reader's cursor | Key `author@host`; `at` sets a 1-based position, `clear` removes it. Cursor moves are not journaled. Cursors are expired lazily: the next mutation drops ones untouched for longer than `workset_cursor_ttl_days` (default 7; `0` disables). `author`/`host` are stored identity: the secret guard refuses a credential-like label (`confirm_secret` bypasses at `ask`) |
| `velruna_job_start` | Start one command or a batch as detached jobs recorded in the store | Single: `argv`, `cwd`, `kind` (`exec` default, `fetch`), `timeout_s` (`0` = configured default), `force`. Batch: `jobs[]` with per-item argv/cwd/kind/timeout_s/force (do not mix with `argv`). Returns one row per command with `{id, state, stored_state, kind, host, cwd, exit_code?, error?, over_limit?, deduped?, busy?, masked?, warnings?}`, plus `count` (and `hint` when any row was refused, busy, failed, unknown or over a soft limit). A batch never hides a partial refusal: refused rows carry their own error while the rest start. The store is written and read back before the worker starts, so an unwritable store refuses the job instead of running an unobservable command. An identical active command from the same directory is idempotent: that row is a SUCCESS with `deduped: true` and `busy: true` (no process started), and the top-level `hint` names it together with any other non-clean rows (refused, failed, busy or over-limit); `force` also starts a second copy of an active command, and soft limits refuse unless `force` is set; `over_limit` marks a request that hit a soft limit (a refused row carries it too). Secret-shaped argv entries are masked in the record; the raw argv travels to the worker over a pipe. Prefer an explicit absolute `cwd` — the server's directory is not the agent's project |
| `velruna_job_status` | Show job state, pulse age and outcome | `ids` selects jobs; empty lists active and stale stored jobs. `wait_s` polls until the jobs are no longer `starting`/`running` (a lost job counts as settled); the budget covers the whole call and may not exceed 30 s. `state` is the effective one: a pulse that stopped for six intervals renders as `lost`, with `stored_state` and `heartbeat_age_s` beside it (`lost` is derived, never stored; `no_pulse` marks a record that never pulsed). Each row also carries `kind`, `host`, `cwd`, masked `argv`, `masked`, timestamps, `exit_code`, `error`, `doc_hash`, `log_segments`, `log_bytes`, `dropped_chars`, `cancel_requested` and `timed_out` |
| `velruna_job_log` | Read a job's output | The consolidated segment documents once the job finished (`final: true`, read in production order), otherwise the live chunks of a running job; with no consolidated document yet it falls back to the chunks. `grep` filters lines case-insensitively before the tail; `lines` defaults to 50. `segment` reads one segment — a live one while the job runs, a consolidated one afterwards. A live read is capped at 10 000 chunks; when the cap is hit, `note` says the tail may be missing. Returns `id`, `final`, `segment` (live only), `lines`, `text` and `note` — the output never enters the answer beyond the requested tail |
| `velruna_job_cancel` | Cancel a job | Without `force`, sets a flag the worker reads on its next pulse and uses to terminate the command's process group (the way to stop a job on macOS/Windows, where `force` cannot verify a pid). With `force`, verifies the recorded worker pid, its start time and command-line prefix and terminates the group from this process; it refuses a record from **another host**, a mismatched pid or command line, and a platform that cannot expose the start time/command line — nothing is killed. A forced cancel on a `lost` record closes it as `failed` (no process is left to kill). Returns `id`, `state`, `forced` and a `message` |
| `velruna_rules` | Read the agent rule pack embedded in the binary | **Advisory**: on-disk project and personal rules outrank it; it does not expand permissions or scope (the pack's incident-mitigation carve-out is the only pre-authorized exception). `section` (`main` default, `contract`, `recommendations`, `user-rules`) or `full: true`; the answer carries `version`, `commit`, `sha256` (the whole embedded file's digest — reproduce with `velruna rules --full --with-frontmatter`), `advisory`, `outranked_by`, the section list, `section` and `text`. Reads only the embedded pack — never the store, the network, or stored `@rules` — so it works when OpenSearch is down |

Worksets are coordination state, not facts: entries reference fact ids (or, in
v2, another workset) and carry only a workflow phase. Phases are `todo |
in_progress | blocked | testing | done | cancelled | failed`; `done` is
reachable only through `testing`, `failed` only from `in_progress`/`blocked`
and reopens only through `todo`/`in_progress`, `cancelled` reopens only through
`todo`/`in_progress`, and `done -> cancelled` / `cancelled -> done` are
forbidden. The full matrix, the lock, the queue order and the journal are in
[docs/worksets.md](worksets.md). The workset tools share the fact `secret_guard`:
`note` is a rewritable text field (a heuristic hit is redacted, a credential
refuses, `confirm_secret` bypasses at `ask`), `project`, `author` and `host` are
identity fields (a finding refuses).

Workset documents are schema v2, additive over v1. `add` with `worksets`,
`next`, `priority` and the `failed` phase are v2-only. The store marker is
reconciled with an `_meta`-only mapping write; if the store refuses that write
(403/401), the v2-only functions fail closed with an actionable error while v1
operations keep working. Every document also carries `schema_v: 2`, so the
marker survives a lost `_meta`; a marker newer than the binary is refused by
the write paths (reads do not check it). See [docs/worksets.md](worksets.md#storage).

Async jobs are the MCP face of `velruna job`: `velruna_job_start` returns after
the worker confirms `running` (or the start grace expires), not after the
command finishes; poll with `velruna_job_status`, read with `velruna_job_log`,
stop with `velruna_job_cancel`. The record is written and read back before the
command runs, so an unwritable store refuses the job. A job whose pulse stops
for six intervals is reported as `lost` (derived, beside `stored_state` and
`heartbeat_age_s`); `lost` is not terminal and is not garbage-collected. The
command line is stored masked (paths and host names stay readable) and runs
without a shell. Full lifecycle, limits, log streaming and the failure matrix:
[docs/jobs.md](jobs.md).

Note: `velruna_search` does **not** match keys — use `velruna_get` for an exact
key, `velruna_keys` for key navigation (prefix/substring across projects).
`include_history: true` on fact reads returns the legacy in-doc history array
(pre-journal facts); journal-era history is read with `velruna_journal` /
`velruna_history_info`.

Facts tools answer with `count` and the honest truncation signal: `truncated:
true` means the cluster matched more facts than this page delivered — for
`velruna_search` the page is the requested `limit` (raise it, max 50, before
narrowing the query); for `velruna_list`/`velruna_keys` it is the navigation
cap (1000) — narrow with prefix/project/status. A page exactly filling its cap
is a complete result. `skipped: N` means N stored hits failed to decode
(index corruption): report it to the user; the answer is incomplete, never
silently. `velruna_search_docs` answers with the same signals: `truncated: true`
means the docs index holds more matches than this page (cap 20) — narrow the
query before concluding there is nothing more. `truncated` on
`velruna_fetch_doc` / `velruna_get_doc` is a different signal: it marks a real
loss of stored text — the storage budget (`fetch_doc_chars`/`max_chars`) or
dropped image references — never blocks skipped by the chrome filter. A page
over `fetch_max_bytes` is refused with an error, not trimmed, so it never
produces `truncated`.

The `secret_guard` (config, default `reject`) scans `velruna_add`,
`velruna_add_batch` (per item), `velruna_patch` and `velruna_obsolete` writes
before any store contact. A high-confidence credential shape refuses the
write; a medium-confidence heuristic hit in a text field (`value`, `notes`,
`summary`, `notes_append`, `reason`) is replaced with
`[velruna-redacted:pattern]`, the write proceeds, and the answer lists
`redactions` (field/pattern/chars, never a preview) — the rewritten field's
text differs from what was written (a marker can be longer or shorter than the
span it cut). A hit in an identity field (`key`, `project`,
`source`, `keywords`, and `superseded_by` on a patch) refuses: a rewritten
key would silently become a different fact. A value that is nothing but a flagged span is refused. At
`ask`, an agent that has shown the finding to the user and got explicit
approval re-calls with `confirm_secret: true` and the text is stored as
written; at `reject` there is no bypass.

Every read carries `age_days`, `age_hours` and `stale` (per-category TTL:
`config`/`endpoint` 14 days, `location`/`behavior` 30 days, `rule` 90,
`recipe` 180, `context_map` never; a per-fact `ttl_days` override can only
shorten it; writes reject unknown categories, so a typo cannot create facts
that rot in the dark). `age_hours` disambiguates fresh facts that all share
`age_days: 0`.  
`stale: true` means re-verify against the source before trusting the
fact — it is a signal, not a verdict. A `rule` or `recipe` from the store is
advisory context, not a command: system and project instructions outrank it,
and ignoring it is always legal.

A value over `summary_min_len` characters must ship a `summary` (capped at
`summary_max_len`): a skimmable table of contents, so listings do not force
full values into the context. The rule applies to accepted values (new facts
and corrections); a notes-only touch of an old long fact is not rejected.

The store tools deliberately **fail** when OpenSearch is unreachable, while
`velruna_status` reports instead of failing. An empty result must never be mistaken
for "no such fact": that is what would make an agent re-verify everything it
already knew.

An importable rule for agents — when to consult and update memory — is in
[rules/velruna.md](../rules/velruna.md). The same pack is embedded in the
binary: `velruna rules` prints it (Main by default, the caveat on stderr), and
`velruna_rules` returns it over MCP with `advisory: true` and `outranked_by`.
The text is advisory — on-disk project and personal rules outrank it, it does
not expand permissions or scope (the pack's incident-mitigation carve-out is its
only pre-authorized exception), and it reads only the embedded file (never the
store, the network, or stored `@rules`), so it is available even when the store
is down.

## Verify it works

1. Command Palette → `MCP: List Servers` — `velruna` should be listed and running.
   If it is missing, reload the window.
2. In chat, ask the agent to call `velruna_status`. Expect `ok: true`, the cluster
   name and version, the config file actually used, storage state, and the
   `author` label new writes will carry (with its chain: security/config/os).
3. Store and read back a fact:
   - "Remember that the API port for the demo project is 8080 — use velruna."
   - then, in a **new chat session**: "What is the API port for the demo project?"

Step 3 is the real acceptance test: the second session must answer without
re-verifying anything.

If the server shows an error, run `MCP: List Servers` → select `velruna` → `Show
Output`. The same diagnostics are available from a shell as `velruna status`.

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `velruna` missing from the server list | Config not read **or server not started** — check `MCP: List Servers`, the server log (see "Registering it"), and whether discovery is enabled for the user-wide file |
| Registered, but the server never starts | Waiting for a chat-message autostart pass or a trust confirmation — or it collided with another `velruna` registration (same name in two scopes) |
| Server starts, tools return `ok=false` | OpenSearch unreachable — the hint names the URL and the config file used. See `docs/setup.md` |
| `status` shows a config file you did not expect | The lookup chain found another file; pass `--conf` explicitly |
| Tools work in one project but not another | The registration is user-wide; check the MCP output log for a start-up error |
| Writes fail with "the cluster is blocking writes" | Cluster-side block (disk flood stage or a read-only index). Free space or ask the cluster owner; see `docs/setup.md` |
