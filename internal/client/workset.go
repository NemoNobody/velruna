package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/NemoNobody/velruna/internal/model"

	"github.com/google/uuid"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
)

// Workset client surface. A workset is a named, shared queue of facts with a
// per-entry phase; this file holds the CRUD paths and the journal append.
//
// Every mutation follows the same shape as the fact writes: read the document
// with its version pair, compute the new state in Go, write it back with
// if_seq_no/if_primary_term, then append the journal entry. The CAS condition
// is what turns "two agents moved the same entry" into an honest
// ErrWorksetConflict ("re-read and retry") instead of a silent clobber. The
// document is written before its journal entry, so a lagging journal is
// reported as such and never claims a change that did not land.

// FactState is the fact's state as seen from a workset: the facts index only
// distinguishes verified from obsolete; a fact id that is not there at all is
// missing, which is what an entry pointing at a deleted fact looks like.
type FactState string

const (
	FactStateVerified FactState = "verified"
	FactStateObsolete FactState = "obsolete"
	FactStateMissing  FactState = "missing"
)

var (
	// ErrWorksetNotFound reports that no workset answers to the given name or
	// alias.
	ErrWorksetNotFound = errors.New("workset not found")
	// ErrWorksetExists reports that a name or alias already names another
	// workset (create and rename both enforce uniqueness).
	ErrWorksetExists = errors.New("workset already exists")
	// ErrWorksetConflict reports a CAS failure: a concurrent writer changed the
	// workset between this call's read and its conditional write. The caller
	// re-reads and retries.
	ErrWorksetConflict = errors.New("workset changed under this write")
	// ErrWorksetLocked reports that an entry is claimed by another author and
	// the requested transition is refused by the ownership lock.
	ErrWorksetLocked = errors.New("workset entry is claimed by another author")
	// ErrWorksetEmpty reports an empty queue for workset next. It is not a
	// failure: the caller renders "queue empty" and exits successfully.
	ErrWorksetEmpty = errors.New("workset queue is empty")
	// ErrWorksetV2 reports that the store refused the schema v2 marker, so the
	// v2-only fields must not be written. v1 commands keep working.
	ErrWorksetV2 = errors.New("worksets store does not accept schema v2")
)

// WorksetCreate is the input of CreateWorkset.
type WorksetCreate struct {
	Name    string
	Project string
	By      string
}

// WorksetAdd is the input of AddEntries. A zero Phase means model.PhaseTodo.
// The input carries no author: the writer is the client's resolved identity
// (see resolveAuthor), exactly like the fact write paths. WorksetNames are
// resolved to stable workset ids and stored as nested references (v2).
type WorksetAdd struct {
	FactIDs      []string
	WorksetNames []string
	Note         string
	Phase        model.Phase
	// Priority orders the added entries for workset next; nil keeps the
	// existing (zero) priority.
	Priority *int
}

// WorksetPhaseChange is the input of SetPhases (and the takeover case).
type WorksetPhaseChange struct {
	FactIDs  []string
	To       model.Phase
	Note     string
	By       string
	Takeover bool
	// Priority, when non-nil, rewrites the entry's next-queue priority in the
	// same CAS write (nil leaves it untouched).
	Priority *int
}

// CursorInput is the input of SetCursor. Clear removes the reader's cursor;
// otherwise At is stored with UpdatedAt=now.
type CursorInput struct {
	Author string
	Host   string
	At     int
	Clear  bool
}

// CreateWorkset creates a workset. The name (and, after renames, every alias)
// must be unique: the search-then-create check is not atomic with the create,
// but the create itself is op_type=create on a fresh id, so a lost race here
// yields a duplicate workset only in the (unlikely) window between the check
// and the write — acceptable for a human-facing handle, and journals name both
// documents.
func (c *Client) CreateWorkset(ctx context.Context, in WorksetCreate) (*model.Workset, error) {
	name, err := model.NormalizeName(in.Name)
	if err != nil {
		return nil, contractErrorf("create workset: %v", err)
	}
	project := in.Project
	if project == "" {
		project = model.DefaultProject
	}
	if _, _, _, rerr := c.resolveWorkset(ctx, name); rerr == nil {
		return nil, fmt.Errorf("%w: %q", ErrWorksetExists, name)
	} else if !errors.Is(rerr, ErrWorksetNotFound) {
		return nil, rerr
	}

	now := time.Now().UTC()
	ws := &model.Workset{
		SchemaV:   worksetSchemaVersion,
		ID:        uuid.New().String(),
		Name:      name,
		Project:   project,
		Entries:   []model.Entry{},
		CreatedAt: now,
		UpdatedAt: now,
		CreatedBy: in.By,
		UpdatedBy: in.By,
		Version:   1,
	}
	body, _ := json.Marshal(ws)
	if _, err := c.api.Index(ctx, opensearchapi.IndexReq{
		Index:      c.worksetsIndex(),
		DocumentID: ws.ID,
		Body:       bytes.NewReader(body),
		Params:     opensearchapi.IndexParams{Refresh: "wait_for", OpType: "create"},
	}); err != nil {
		if isVersionConflict(err) {
			// The only colliding key is the fresh uuid (the name race is
			// handled above): treat it as the same "already exists" answer.
			return nil, fmt.Errorf("%w: %q", ErrWorksetExists, name)
		}
		return nil, wrapWriteError("create workset", err)
	}
	if jerr := c.appendWorksetJournal(ctx, model.WorksetJournalEntry{
		WorksetID: ws.ID,
		Workset:   ws.Name,
		Op:        "create",
		By:        in.By,
		At:        now,
	}); jerr != nil {
		return ws, fmt.Errorf("create workset: %q was created, the journal entry lagged: %w", name, jerr)
	}
	return ws, nil
}

// GetWorkset resolves a name or alias to the workset document. The search
// answers "which document", the realtime GET that follows answers "what is in
// it, at which version" — a search alone lags the refresh window.
func (c *Client) GetWorkset(ctx context.Context, nameOrAlias string) (*model.Workset, error) {
	ws, _, _, err := c.resolveWorkset(ctx, nameOrAlias)
	return ws, err
}

// ListWorksets lists worksets, optionally narrowed to one project. The list is
// ordered by name so two runs render the same page.
func (c *Client) ListWorksets(ctx context.Context, project string) ([]*model.Workset, error) {
	resp, err := c.worksetSearch(ctx, buildListWorksetsBody(project))
	if err != nil {
		return nil, err
	}
	out := make([]*model.Workset, 0, len(resp.Hits.Hits))
	for _, hit := range resp.Hits.Hits {
		var ws model.Workset
		if err := json.Unmarshal(hit.Source, &ws); err != nil {
			return nil, fmt.Errorf("list worksets: decode %q: %w", hit.ID, err)
		}
		if ws.ID == "" {
			ws.ID = hit.ID
		}
		out = append(out, &ws)
	}
	return out, nil
}

// AddEntries appends references to a workset. It is idempotent: a reference
// already in the workset is skipped and never re-phased (a re-add is a retry,
// not a claim). New entries start in the requested phase (todo by default) and
// are owned by the client's resolved author.
//
// WorksetNames create nested references (v2): each name resolves to a stable
// workset id, and a reference that would close a cycle is refused before any
// write. The pre-write check is check-then-act, so a concurrent add of the
// reverse edge can slip in and close a cycle; the write is therefore re-checked
// afterwards and the whole add rolled back when one formed. A mixed
// batch (facts and worksets) is one CAS write, like a batch of facts.
//
// A CAS conflict re-reads and recomputes the batch (three retries, like
// SetPhases): adding is idempotent, so a concurrent writer must not turn a
// legal batch into an error.
func (c *Client) AddEntries(ctx context.Context, name string, in WorksetAdd) (*model.Workset, error) {
	phase := in.Phase
	if phase == "" {
		phase = model.PhaseTodo
	}
	if !model.ValidPhase(phase) {
		return nil, contractErrorf("add entries: unknown phase %q", phase)
	}
	// Nesting, priority and failed are v2 fields: on a store that refused the
	// v2 marker they must fail closed instead of writing a document v1 cannot
	// use. failed is v1-unknown too even though it is seeded as an initial phase.
	if len(in.WorksetNames) > 0 || in.Priority != nil || phase == model.PhaseFailed {
		if err := c.RequireWorksetV2(ctx); err != nil {
			return nil, err
		}
	}
	const retries = 3
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		ws, seqNo, primaryTerm, err := c.resolveWorkset(ctx, name)
		if err != nil {
			return nil, err
		}
		by := c.resolveAuthor(ctx).Author
		now := time.Now().UTC()

		// Resolve nested worksets to ids and reject a cycle before touching the
		// document: a cycle would make show --expand and check unreadable forever.
		type childRef struct{ id, name string }
		children := make([]childRef, 0, len(in.WorksetNames))
		seenChild := make(map[string]struct{}, len(in.WorksetNames))
		for _, raw := range in.WorksetNames {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			child, _, _, rerr := c.resolveWorkset(ctx, raw)
			if rerr != nil {
				return nil, fmt.Errorf("add entries: workset %q: %w", raw, rerr)
			}
			if _, dup := seenChild[child.ID]; dup {
				continue
			}
			seenChild[child.ID] = struct{}{}
			chain, cyclic, cerr := c.reachesWorkset(ctx, child.ID, ws.ID)
			if cerr != nil {
				return nil, fmt.Errorf("add entries: cycle check for %q: %w", child.Name, cerr)
			}
			if cyclic {
				closed := append(chain, ws.Name)
				return nil, contractErrorf("add entries: workset %q -> %q would create a cycle (%s): break it by removing one of those references first",
					ws.Name, child.Name, strings.Join(closed, " -> "))
			}
			children = append(children, childRef{id: child.ID, name: child.Name})
		}

		present := make(map[string]struct{}, len(ws.Entries))
		for _, e := range ws.Entries {
			present[entryRefKey(e)] = struct{}{}
		}
		var added []model.Entry
		var journal []model.WorksetJournalEntry
		seen := make(map[string]struct{}, len(in.FactIDs)+len(children))
		queue := func(e model.Entry, refID string) {
			key := entryRefKey(e)
			if _, dup := seen[key]; dup {
				return
			}
			seen[key] = struct{}{}
			if _, exists := present[key]; exists {
				return
			}
			if in.Priority != nil {
				e.Priority = *in.Priority
			}
			added = append(added, e)
			journal = append(journal, model.WorksetJournalEntry{
				WorksetID: ws.ID,
				Workset:   ws.Name,
				Op:        "add",
				FactID:    refID,
				To:        phase,
				Note:      in.Note,
				By:        by,
				At:        now,
			})
		}
		for _, id := range in.FactIDs {
			if id == "" {
				continue
			}
			queue(model.Entry{
				FactID:  id,
				Note:    in.Note,
				Phase:   phase,
				PhaseBy: by,
				PhaseAt: now,
				AddedAt: now,
				AddedBy: by,
			}, id)
		}
		for _, ch := range children {
			queue(model.Entry{
				Kind:      model.KindWorkset,
				WorksetID: ch.id,
				Note:      in.Note,
				Phase:     phase,
				PhaseBy:   by,
				PhaseAt:   now,
				AddedAt:   now,
				AddedBy:   by,
			}, ch.id)
		}
		if len(added) == 0 {
			// Every reference was already there: no document write, no journal rows.
			// Cursors are pruned lazily on an effective document change, so a no-op
			// add skips pruning too (the next real write picks it up).
			return ws, nil
		}
		ws.Entries = append(ws.Entries, added...)
		ws.UpdatedAt = now
		ws.UpdatedBy = by
		ws.Version++
		model.PruneCursors(ws.Cursors, now, c.worksetCursorTTL())
		model.EvictCursors(ws.Cursors, model.MaxCursors)
		if err := c.putWorksetCAS(ctx, ws, seqNo, primaryTerm, "add entries"); err != nil {
			if !errors.Is(err, ErrWorksetConflict) {
				return nil, err
			}
			lastErr = err
			continue
		}
		// The pre-write cycle check is check-then-act: two concurrent adds
		// (W -> C and C -> W) can both pass it and both commit, closing a cycle.
		// Re-validate after the write and roll the just-added reference back when
		// the reverse edge landed in between. The rollback is itself a CAS write,
		// so a writer that slips in after it can still close a cycle — this
		// narrows the race rather than eliminating it.
		var cycleRefs []string
		var cycleChain []string
		for _, e := range added {
			if e.EffectiveKind() != model.KindWorkset || e.WorksetID == "" {
				continue
			}
			chain, cyclic, cerr := c.reachesWorkset(ctx, e.WorksetID, ws.ID)
			if cerr != nil {
				return ws, fmt.Errorf("add entries: post-write cycle check for %q: %w", e.WorksetID, cerr)
			}
			if cyclic {
				cycleRefs = append(cycleRefs, e.WorksetID)
				if cycleChain == nil {
					cycleChain = append(chain, ws.Name)
				}
			}
		}
		if len(cycleRefs) > 0 {
			// Roll back the WHOLE batch, not just the cyclic links: the facts and
			// non-cyclic worksets added by this call would otherwise stay in the
			// document with no journal row (this path returns before the journal
			// write), and a half-applied add that also errors is the worst of both.
			if rerr := c.rollbackAddedEntries(ctx, ws.ID, added); rerr != nil {
				return ws, fmt.Errorf("add entries: workset %q formed a cycle with a concurrent add and the rollback failed: %w", ws.Name, rerr)
			}
			return ws, contractErrorf("add entries: workset %q would create a cycle (%s): a concurrent writer added the reverse edge, so the whole add was rolled back",
				ws.Name, strings.Join(cycleChain, " -> "))
		}
		if jerr := c.appendWorksetJournals(ctx, journal); jerr != nil {
			return ws, fmt.Errorf("add entries: workset %q was updated, the journal entry lagged: %w", ws.Name, jerr)
		}
		return ws, nil
	}
	return nil, lastErr
}

// rollbackAddedEntries removes the entries this call just appended after a
// post-write cycle re-check found a cycle. It is a best-effort CAS write (a
// concurrent writer may change the document again), so it re-reads and retries
// like the other mutations. Entries are matched on kind+reference id, and only
// the references in `added` are dropped: an entry another writer added between
// our write and this rollback with the same reference is the one exception, and
// it is indistinguishable from ours by design (a reference is unique per
// workset).
func (c *Client) rollbackAddedEntries(ctx context.Context, wsID string, added []model.Entry) error {
	drop := make(map[string]struct{}, len(added))
	for _, e := range added {
		drop[string(e.EffectiveKind())+"|"+e.RefID()] = struct{}{}
	}
	const retries = 3
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		cur, seqNo, primaryTerm, err := c.getWorksetVersion(ctx, wsID)
		if err != nil {
			return err
		}
		kept := make([]model.Entry, 0, len(cur.Entries))
		removed := false
		for _, e := range cur.Entries {
			if _, ok := drop[string(e.EffectiveKind())+"|"+e.RefID()]; ok {
				removed = true
				continue
			}
			kept = append(kept, e)
		}
		if !removed {
			// Already gone (a concurrent rollback or removal): nothing to undo.
			return nil
		}
		cur.Entries = kept
		now := time.Now().UTC()
		cur.UpdatedAt = now
		cur.Version++
		model.PruneCursors(cur.Cursors, now, c.worksetCursorTTL())
		model.EvictCursors(cur.Cursors, model.MaxCursors)
		if err := c.putWorksetCAS(ctx, cur, seqNo, primaryTerm, "rollback cycle add"); err != nil {
			if !errors.Is(err, ErrWorksetConflict) {
				return err
			}
			lastErr = err
			continue
		}
		return nil
	}
	return lastErr
}

// RemoveEntries drops facts from a workset. Absent fact ids are skipped, so a
// retry is a no-op; each removed fact leaves an op=remove journal row. A CAS
// conflict re-reads and recomputes the removed set (three retries, like
// SetPhases), because dropping an already-absent id is harmless.
func (c *Client) RemoveEntries(ctx context.Context, name string, factIDs []string, by string) (*model.Workset, error) {
	drop := make(map[string]struct{}, len(factIDs))
	for _, id := range factIDs {
		drop[id] = struct{}{}
	}
	const retries = 3
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		ws, seqNo, primaryTerm, err := c.resolveWorkset(ctx, name)
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		kept := make([]model.Entry, 0, len(ws.Entries))
		var removed []model.Entry
		for _, e := range ws.Entries {
			// A nested reference is addressed by its workset id; a plain one by its
			// fact id. RefID is exactly that identity, so one flag removes both.
			if _, ok := drop[e.RefID()]; ok {
				removed = append(removed, e)
				continue
			}
			kept = append(kept, e)
		}
		if len(removed) == 0 {
			return ws, nil
		}
		ws.Entries = kept
		ws.UpdatedAt = now
		if by != "" {
			ws.UpdatedBy = by
		}
		ws.Version++
		model.PruneCursors(ws.Cursors, now, c.worksetCursorTTL())
		model.EvictCursors(ws.Cursors, model.MaxCursors)
		if err := c.putWorksetCAS(ctx, ws, seqNo, primaryTerm, "remove entries"); err != nil {
			if !errors.Is(err, ErrWorksetConflict) {
				return nil, err
			}
			lastErr = err
			continue
		}
		journal := make([]model.WorksetJournalEntry, 0, len(removed))
		for _, e := range removed {
			journal = append(journal, model.WorksetJournalEntry{
				WorksetID: ws.ID,
				Workset:   ws.Name,
				Op:        "remove",
				FactID:    e.RefID(),
				From:      e.Phase,
				By:        by,
				At:        now,
			})
		}
		if jerr := c.appendWorksetJournals(ctx, journal); jerr != nil {
			return ws, fmt.Errorf("remove entries: workset %q was updated, the journal entry lagged: %w", ws.Name, jerr)
		}
		return ws, nil
	}
	return nil, lastErr
}

// SetPhases moves entries to a new phase. All fact ids are validated before
// anything is written, so a bad id in the batch leaves the workset untouched.
// The ownership rule itself is model.TransitionAllowed; this method only
// decides between the lock diagnosis and the generic structural refusal, and
// records whether an explicit takeover was what admitted the move.
//
// A CAS conflict is retried from a fresh read (three retries, like SetCursor):
// the move is computed against the new snapshot, so a concurrent writer does
// not turn a legal move into noise.
func (c *Client) SetPhases(ctx context.Context, name string, in WorksetPhaseChange) (*model.Workset, error) {
	if !model.ValidPhase(in.To) {
		return nil, contractErrorf("set phase: unknown phase %q", in.To)
	}
	// failed and priority are v2 fields: fail closed instead of writing them
	// into a store that refused the v2 marker.
	if in.To == model.PhaseFailed || in.Priority != nil {
		if err := c.RequireWorksetV2(ctx); err != nil {
			return nil, err
		}
	}
	const retries = 3
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		ws, seqNo, primaryTerm, err := c.resolveWorkset(ctx, name)
		if err != nil {
			return nil, err
		}
		index := make(map[string]int, len(ws.Entries))
		for i := range ws.Entries {
			index[ws.Entries[i].RefID()] = i
			if ws.Entries[i].FactID != "" {
				// A nested reference is addressed by its workset id; a phase call
				// may still pass the fact id of a plain entry.
				index[ws.Entries[i].FactID] = i
			}
		}
		now := time.Now().UTC()
		takeoverAfter := time.Duration(c.cfg.WorksetTakeoverSeconds) * time.Second

		// Pass 1: validate every id and every transition without mutating.
		type planItem struct {
			idx              int
			from             model.Phase
			takeoverRequired bool
			takeover         string // "explicit" | "stale" | ""
			phaseChange      bool
		}
		plan := make([]planItem, 0, len(in.FactIDs))
		seen := make(map[string]struct{}, len(in.FactIDs))
		for _, id := range in.FactIDs {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			idx, ok := index[id]
			if !ok {
				return nil, fmt.Errorf("set phase: workset %q has no entry for %q: add it first", ws.Name, id)
			}
			e := &ws.Entries[idx]
			// A claim written by next is author@host; the same author without the
			// host still owns it for phase changes.
			lockOwner := claimOwnerFor(e.PhaseBy, in.By)
			// A lease is an absolute deadline: staleness runs from lease_until
			// (not phase_at plus the window again), so the claim is held for one
			// takeover window, not two.
			staleAt, staleGrace := e.StaleAfter(takeoverAfter)
			if e.Phase == in.To && !model.ClaimHeld(e.Phase, lockOwner, in.By) {
				// Repeating the same phase is a no-op: a retry for the owner, and an
				// unlocked phase (todo/testing/done/cancelled/failed) has no claim to
				// move. A non-empty note or priority on an unchanged phase is an
				// attribute update, not a workflow change: journal it instead of
				// dropping it silently.
				if in.Note == "" && in.Priority == nil {
					continue
				}
				plan = append(plan, planItem{idx: idx, from: e.Phase, phaseChange: false})
				continue
			}
			if !model.TransitionAllowed(e.Phase, in.To, lockOwner, in.By, staleAt, now, staleGrace, in.Takeover) {
				if model.Locked(e.Phase, in.To, lockOwner, in.By, staleAt, now, staleGrace) {
					lease := ""
					if e.LeaseUntil != nil {
						lease = " lease_until=" + e.LeaseUntil.UTC().Format(time.RFC3339)
					}
					return nil, fmt.Errorf("%w: workset %q fact %q: phase_by=%q phase_at=%s%s (phase %q): use --takeover or move to todo first",
						ErrWorksetLocked, ws.Name, id, e.PhaseBy, e.PhaseAt.UTC().Format(time.RFC3339), lease, e.Phase)
				}
				return nil, fmt.Errorf("set phase: workset %q fact %q cannot move from %q to %q", ws.Name, id, e.Phase, in.To)
			}
			// takeoverRequired marks the moves admitted ONLY by the explicit flag:
			// the strict rule (staleness included) refuses them. A claim crossed
			// without the flag is a stale takeover: the holder went quiet past the
			// window and the move needed neither the flag nor a release to todo.
			takeoverRequired := !model.TransitionAllowed(e.Phase, in.To, lockOwner, in.By, staleAt, now, staleGrace, false)
			takeover := ""
			if model.ClaimHeld(e.Phase, lockOwner, in.By) && in.To != model.PhaseTodo {
				if takeoverRequired {
					takeover = "explicit"
				} else {
					takeover = "stale"
				}
			}
			plan = append(plan, planItem{idx: idx, from: e.Phase, takeoverRequired: takeoverRequired, takeover: takeover, phaseChange: true})
		}
		if len(plan) == 0 {
			return ws, nil
		}

		// Pass 2: apply. Nothing above this point touched the document.
		var journal []model.WorksetJournalEntry
		for _, p := range plan {
			e := &ws.Entries[p.idx]
			if p.phaseChange {
				e.Phase = in.To
				e.PhaseBy = in.By
				e.PhaseAt = now
				if p.from == model.PhaseInProgress || p.from == model.PhaseBlocked {
					// The lease belongs to the queue claim being left. Keeping it would
					// leave a todo entry with a future deadline that no claim answers.
					e.LeaseUntil = nil
				}
			}
			if in.Priority != nil {
				e.Priority = *in.Priority
			}
			if in.Note != "" {
				e.Note = in.Note
			}
			if p.phaseChange {
				// From/To describe a movement. A note/priority update leaves the phase
				// where it was, and writing from==to would read as a real transition in
				// the audit.
				op := "phase"
				if p.takeoverRequired {
					op = "takeover"
				}
				journal = append(journal, model.WorksetJournalEntry{
					WorksetID: ws.ID,
					Workset:   ws.Name,
					Op:        op,
					Takeover:  p.takeover,
					FactID:    e.RefID(),
					From:      p.from,
					To:        in.To,
					Note:      in.Note,
					By:        in.By,
					At:        now,
				})
				continue
			}
			// An attribute update on an unchanged phase: note and priority are
			// distinct facts, so a call that changes both journals both rows instead
			// of letting the note row hide the priority change.
			if in.Note != "" {
				journal = append(journal, model.WorksetJournalEntry{
					WorksetID: ws.ID,
					Workset:   ws.Name,
					Op:        "note",
					FactID:    e.RefID(),
					Note:      in.Note,
					By:        in.By,
					At:        now,
				})
			}
			if in.Priority != nil {
				journal = append(journal, model.WorksetJournalEntry{
					WorksetID: ws.ID,
					Workset:   ws.Name,
					Op:        "priority",
					FactID:    e.RefID(),
					By:        in.By,
					At:        now,
				})
			}
		}
		ws.UpdatedAt = now
		if in.By != "" {
			ws.UpdatedBy = in.By
		}
		ws.Version++
		model.PruneCursors(ws.Cursors, now, c.worksetCursorTTL())
		model.EvictCursors(ws.Cursors, model.MaxCursors)
		if err := c.putWorksetCAS(ctx, ws, seqNo, primaryTerm, "set phase"); err != nil {
			if !errors.Is(err, ErrWorksetConflict) {
				return nil, err
			}
			lastErr = err
			continue
		}
		if jerr := c.appendWorksetJournals(ctx, journal); jerr != nil {
			return ws, fmt.Errorf("set phase: workset %q was updated, the journal entry lagged: %w", ws.Name, jerr)
		}
		return ws, nil
	}
	return nil, lastErr
}

// RenameWorkset changes the handle of a workset. The old name becomes an alias
// so references to it (notes, running agents) keep resolving; the target name
// is dropped from the alias list if it was there. A target already held by
// another workset is refused — but a target that resolves back to THIS
// document (it is already one of its aliases) is fine.
//
// A CAS conflict re-reads and re-applies the rename (three retries, like
// SetPhases): the target availability is re-checked against the fresh state, so
// a concurrent rename cannot be silently overwritten.
func (c *Client) RenameWorkset(ctx context.Context, name, newName, by string) (*model.Workset, error) {
	target, err := model.NormalizeName(newName)
	if err != nil {
		return nil, contractErrorf("rename workset: %v", err)
	}
	const retries = 3
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		ws, seqNo, primaryTerm, err := c.resolveWorkset(ctx, name)
		if err != nil {
			return nil, err
		}
		if target == ws.Name {
			return ws, nil
		}
		existing, _, _, rerr := c.resolveWorkset(ctx, target)
		switch {
		case rerr == nil:
			if existing.ID != ws.ID {
				return nil, fmt.Errorf("%w: %q is already used by workset %q (id %s): choose another name",
					ErrWorksetExists, target, existing.Name, existing.ID)
			}
		case errors.Is(rerr, ErrWorksetNotFound):
			// Free: proceed.
		default:
			return nil, rerr
		}

		now := time.Now().UTC()
		oldName := ws.Name
		ws.Aliases = appendWorksetAlias(ws.Aliases, oldName, target)
		ws.Name = target
		model.PruneCursors(ws.Cursors, now, c.worksetCursorTTL())
		model.EvictCursors(ws.Cursors, model.MaxCursors)
		ws.UpdatedAt = now
		if by != "" {
			ws.UpdatedBy = by
		}
		ws.Version++
		if err := c.putWorksetCAS(ctx, ws, seqNo, primaryTerm, "rename workset"); err != nil {
			if !errors.Is(err, ErrWorksetConflict) {
				return nil, err
			}
			lastErr = err
			continue
		}
		if jerr := c.appendWorksetJournal(ctx, model.WorksetJournalEntry{
			WorksetID: ws.ID,
			Workset:   ws.Name,
			Op:        "rename",
			Note:      "from " + oldName,
			By:        by,
			At:        now,
		}); jerr != nil {
			return ws, fmt.Errorf("rename workset: renamed %q to %q, the journal entry lagged: %w", oldName, target, jerr)
		}
		return ws, nil
	}
	return nil, lastErr
}

// DeleteWorkset removes a workset by id, CAS-conditioned on the read that
// produced the journal row. The op=delete journal entry is appended after the
// delete: the document is already gone, so a journal failure is surfaced but
// the operation stands.
func (c *Client) DeleteWorkset(ctx context.Context, name, by string) error {
	ws, seqNo, primaryTerm, err := c.resolveWorkset(ctx, name)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if _, derr := c.api.Document.Delete(ctx, opensearchapi.DocumentDeleteReq{
		Index:      c.worksetsIndex(),
		DocumentID: ws.ID,
		Params: opensearchapi.DocumentDeleteParams{
			Refresh:       "wait_for",
			IfSeqNo:       &seqNo,
			IfPrimaryTerm: &primaryTerm,
		},
	}); derr != nil {
		if isVersionConflict(derr) {
			return worksetConflict("delete workset", ws.Name, derr)
		}
		if isNotFound(derr) {
			return fmt.Errorf("%w: %q", ErrWorksetNotFound, name)
		}
		return wrapWriteError("delete workset", derr)
	}
	if jerr := c.appendWorksetJournal(ctx, model.WorksetJournalEntry{
		WorksetID: ws.ID,
		Workset:   ws.Name,
		Op:        "delete",
		By:        by,
		At:        now,
	}); jerr != nil {
		return fmt.Errorf("delete workset: %q was deleted, the journal entry lagged: %w", ws.Name, jerr)
	}
	return nil
}

// SetCursor records a reader's position in a workset. Cursors are bounded by
// model.MaxCursors and evicted oldest-first; they are navigation state, so the
// change is NOT journaled (the journal records work, not where people are
// looking).
//
// A cursor move is idempotent, so a CAS race with a concurrent phase or entry
// write is retried: the whole document is CAS-written, and refusing a harmless
// cursor move because somebody else changed a phase would be noise. Three
// retries cover a burst; after that the conflict is returned honestly.
func (c *Client) SetCursor(ctx context.Context, name string, in CursorInput) (*model.Workset, error) {
	key := model.CursorKey(in.Author, in.Host)
	if key == "" {
		return nil, contractErrorf("set cursor: author is empty: a cursor names the reader it belongs to")
	}
	const retries = 3
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		ws, seqNo, primaryTerm, err := c.resolveWorkset(ctx, name)
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		changed := false
		if in.Clear {
			if _, ok := ws.Cursors[key]; ok {
				delete(ws.Cursors, key)
				changed = true
			}
		} else {
			if ws.Cursors == nil {
				ws.Cursors = make(map[string]model.Cursor)
			}
			ws.Cursors[key] = model.Cursor{At: in.At, UpdatedAt: now}
			changed = true
		}
		if !changed {
			// A clear of an already-absent cursor writes nothing, so cursor pruning
			// (which is lazy, piggy-backed on an effective change) waits for the
			// next real cursor move.
			return ws, nil
		}
		model.PruneCursors(ws.Cursors, now, c.worksetCursorTTL())
		model.EvictCursors(ws.Cursors, model.MaxCursors)
		ws.UpdatedAt = now
		if in.Author != "" {
			ws.UpdatedBy = in.Author
		}
		ws.Version++
		if err := c.putWorksetCAS(ctx, ws, seqNo, primaryTerm, "set workset cursor"); err != nil {
			if !errors.Is(err, ErrWorksetConflict) {
				return nil, err
			}
			lastErr = err
			continue
		}
		return ws, nil
	}
	return nil, lastErr
}

// NextEntry claims the first queue entry atomically: it picks the highest
// priority, then the oldest added_at, and CAS-writes the move to in_progress
// owned by author@host. A CAS conflict re-reads and picks again, so two
// concurrent callers cannot both win the same entry; the loser moves on to the
// next entry or reports an empty queue.
//
// takeover extends the candidate set to in_progress/blocked entries when no
// todo row remains: that is the repair hatch for a queue wedged behind a
// vanished claim. Attempts is bumped and lease_until is set on every claim.
func (c *Client) NextEntry(ctx context.Context, name, by, host string, takeover bool) (*model.Workset, *model.Entry, error) {
	owner := model.CursorKey(by, host)
	if owner == "" {
		return nil, nil, contractErrorf("next: author is empty: a claim names the reader it belongs to")
	}
	// The stored claim is author@host (the queue's identity: two machines under
	// one author label must not share a claim). The same author without the host
	// still owns it for the phase command, see claimOwnerFor.
	claimBy := owner
	if err := c.RequireWorksetV2(ctx); err != nil {
		return nil, nil, err
	}
	const retries = 3
	window := time.Duration(c.cfg.WorksetTakeoverSeconds) * time.Second
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		ws, seqNo, primaryTerm, err := c.resolveWorkset(ctx, name)
		if err != nil {
			return nil, nil, err
		}
		now := time.Now().UTC()
		cands := make([]int, 0, len(ws.Entries))
		for i := range ws.Entries {
			if ws.Entries[i].Phase == model.PhaseTodo {
				cands = append(cands, i)
			}
		}
		if len(cands) == 0 && takeover {
			// The repair hatch: no todo row remains, so reclaim an in_progress or
			// blocked entry (the explicit flag admits it even against a fresh
			// claim; staleness would admit it anyway).
			for i := range ws.Entries {
				e := ws.Entries[i]
				if e.Phase == model.PhaseInProgress || e.Phase == model.PhaseBlocked {
					cands = append(cands, i)
				}
			}
		}
		if len(cands) == 0 {
			return ws, nil, fmt.Errorf("%w: workset %q has no todo entry", ErrWorksetEmpty, ws.Name)
		}
		sort.SliceStable(cands, func(i, j int) bool {
			a, b := ws.Entries[cands[i]], ws.Entries[cands[j]]
			if a.Priority != b.Priority {
				return a.Priority > b.Priority
			}
			if !a.AddedAt.Equal(b.AddedAt) {
				return a.AddedAt.Before(b.AddedAt)
			}
			return cands[i] < cands[j]
		})
		idx := cands[0]
		e := &ws.Entries[idx]
		from, oldOwner := e.Phase, e.PhaseBy
		lockOwner := claimOwnerFor(oldOwner, by)
		// A lease is an absolute deadline: staleness runs from lease_until (not
		// phase_at plus the window again), so the claim is held for one takeover
		// window, not two.
		staleAt, staleGrace := e.StaleAfter(window)
		if !model.TransitionAllowed(from, model.PhaseInProgress, lockOwner, by, staleAt, now, staleGrace, takeover) {
			return nil, nil, fmt.Errorf("%w: workset %q ref %q: phase_by=%q phase_at=%s: use --takeover to break the claim",
				ErrWorksetLocked, ws.Name, e.RefID(), oldOwner, e.PhaseAt.UTC().Format(time.RFC3339))
		}
		takeoverRequired := !model.TransitionAllowed(from, model.PhaseInProgress, lockOwner, by, staleAt, now, staleGrace, false)
		e.Phase = model.PhaseInProgress
		e.PhaseBy = claimBy
		e.PhaseAt = now
		e.Attempts++
		if window > 0 {
			lease := now.Add(window)
			e.LeaseUntil = &lease
		} else {
			// No lease window: a stale lease from an earlier claim must not
			// survive into this one.
			e.LeaseUntil = nil
		}
		ws.UpdatedAt = now
		ws.UpdatedBy = by
		ws.Version++
		model.PruneCursors(ws.Cursors, now, c.worksetCursorTTL())
		model.EvictCursors(ws.Cursors, model.MaxCursors)
		if err := c.putWorksetCAS(ctx, ws, seqNo, primaryTerm, "next entry"); err != nil {
			if !errors.Is(err, ErrWorksetConflict) {
				return nil, nil, err
			}
			lastErr = err
			continue
		}
		takeoverLabel := ""
		if (from == model.PhaseInProgress || from == model.PhaseBlocked) && lockOwner != "" && lockOwner != by {
			if takeoverRequired {
				takeoverLabel = "explicit"
			} else {
				takeoverLabel = "stale"
			}
		}
		op := "phase"
		if takeoverRequired {
			op = "takeover"
		}
		claimed := *e
		if jerr := c.appendWorksetJournal(ctx, model.WorksetJournalEntry{
			WorksetID: ws.ID,
			Workset:   ws.Name,
			Op:        op,
			Takeover:  takeoverLabel,
			FactID:    e.RefID(),
			From:      from,
			To:        model.PhaseInProgress,
			By:        claimBy,
			At:        now,
		}); jerr != nil {
			return ws, &claimed, fmt.Errorf("next entry: workset %q was claimed, the journal entry lagged: %w", ws.Name, jerr)
		}
		return ws, &claimed, nil
	}
	return nil, nil, lastErr
}

// FactStates reports the facts index state of each id: verified, obsolete, or
// missing. One terms query answers the whole batch; ids the store did not
// return are missing (the entry points at a fact that was never there or was
// hard-deleted).
//
// This reads with a plain search, not the realtime GET: facts are written by
// other commands, so a stale-by-one-refresh answer is the normal contract for a
// cross-document read here, and the batch is the point. (Refresh=wait_for is a
// WRITE concern, used by this file's mutations so a following search sees the
// workset they just wrote.)
func (c *Client) FactStates(ctx context.Context, factIDs []string) (map[string]FactState, error) {
	out := make(map[string]FactState, len(factIDs))
	if len(factIDs) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(factIDs))
	seen := make(map[string]struct{}, len(factIDs))
	for _, id := range factIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
		out[id] = FactStateMissing
	}
	body := map[string]interface{}{
		"query": map[string]interface{}{
			"bool": map[string]interface{}{
				"filter": []map[string]interface{}{
					{"terms": map[string]interface{}{"fact_id": ids}},
				},
			},
		},
		"size":    len(ids),
		"_source": []string{"fact_id", "status"},
	}
	data, _ := json.Marshal(body)
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.cfg.IndexName},
		Body:    bytes.NewReader(data),
	})
	if err != nil {
		if isNotFound(err) {
			// No facts index: every requested id is missing, not an error.
			return out, nil
		}
		return nil, fmt.Errorf("fact states: %w", err)
	}
	for _, hit := range resp.Hits.Hits {
		var doc struct {
			FactID string `json:"fact_id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(hit.Source, &doc); err != nil || doc.FactID == "" {
			continue
		}
		if doc.Status == "obsolete" {
			out[doc.FactID] = FactStateObsolete
		} else {
			out[doc.FactID] = FactStateVerified
		}
	}
	return out, nil
}

// WorksetStates resolves nested workset references: verified when the
// referenced document exists, missing when it was deleted. It mirrors
// FactStates so show/check can render one fact_state column for both kinds.
func (c *Client) WorksetStates(ctx context.Context, ids []string) (map[string]FactState, error) {
	out := make(map[string]FactState, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
		out[id] = FactStateMissing
	}
	if len(unique) == 0 {
		return out, nil
	}
	body := map[string]interface{}{
		"query": map[string]interface{}{
			"bool": map[string]interface{}{
				"filter": []map[string]interface{}{
					{"terms": map[string]interface{}{"id": unique}},
				},
			},
		},
		"size":    len(unique),
		"_source": []string{"id"},
	}
	data, _ := json.Marshal(body)
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.worksetsIndex()},
		Body:    bytes.NewReader(data),
	})
	if err != nil {
		if isNotFound(err) {
			return out, nil
		}
		return nil, fmt.Errorf("workset states: %w", err)
	}
	for _, hit := range resp.Hits.Hits {
		id := hit.ID
		if id == "" {
			var doc struct {
				ID string `json:"id"`
			}
			if uerr := json.Unmarshal(hit.Source, &doc); uerr == nil {
				id = doc.ID
			}
		}
		if id != "" {
			out[id] = FactStateVerified
		}
	}
	return out, nil
}

// GetWorksetByID reads one workset by its stable id (nested references store
// the id, so resolving them for display must not go through a mutable name).
func (c *Client) GetWorksetByID(ctx context.Context, id string) (*model.Workset, error) {
	ws, _, _, err := c.getWorksetVersion(ctx, id)
	return ws, err
}

// WorksetCheckFinding is one problem found by CheckWorkset.
type WorksetCheckFinding struct {
	// Kind is cycle | dangling_workset | missing_fact | duplicate |
	// empty_reference | invalid_kind.
	Kind   string
	Parent string   // workset that owns the broken or duplicated reference
	Ref    string   // reference label (fact id, workset id or workset name)
	Chain  []string // path from the checked root to the finding
	Detail string
}

// WorksetCheckReport is the read-only result of CheckWorkset.
type WorksetCheckReport struct {
	Worksets int
	Entries  int
	Findings []WorksetCheckFinding
}

// Clean reports whether the walked graph has no findings.
func (r *WorksetCheckReport) Clean() bool { return r != nil && len(r.Findings) == 0 }

// CheckWorkset walks a workset and its nested workset references read-only and
// reports cycles, dangling workset links, references to missing facts,
// duplicate references, entries that carry no reference id at all, and entries
// with an unknown reference kind. The walk is a DFS with a visited set (a DAG
// node is inspected once) and an on-path set
// (a back edge is a cycle, and the finding names the closed chain and the
// workset that owns it).
func (c *Client) CheckWorkset(ctx context.Context, name string) (*WorksetCheckReport, error) {
	root, err := c.GetWorkset(ctx, name)
	if err != nil {
		return nil, err
	}
	rep := &WorksetCheckReport{}
	type factRef struct {
		parent string
		id     string
		chain  []string
	}
	var facts []factRef
	visited := make(map[string]bool)
	onPath := make(map[string]int)
	var walk func(ws *model.Workset, chain []string) error
	walk = func(ws *model.Workset, chain []string) error {
		if visited[ws.ID] {
			return nil
		}
		visited[ws.ID] = true
		rep.Worksets++
		chain = appendPath(chain, ws.Name)
		seen := make(map[string]int, len(ws.Entries))
		for _, e := range ws.Entries {
			rep.Entries++
			if !model.ValidKind(e.Kind) {
				// A non-empty kind that is neither fact nor workset decodes as a fact
				// with an empty id, so report the real cause instead of misreading it
				// as a dangling reference.
				ref := e.WorksetID
				if ref == "" {
					ref = e.FactID
				}
				rep.Findings = append(rep.Findings, WorksetCheckFinding{
					Kind: "invalid_kind", Parent: ws.Name, Ref: ref, Chain: appendPath(nil, chain...),
					Detail: fmt.Sprintf("the entry carries an unknown reference kind %q (want fact or workset): re-add the entry", e.Kind),
				})
				continue
			}
			if e.RefID() == "" {
				// No id: the reference cannot be resolved or followed. This is the
				// signature of a v2 entry rewritten by an older binary, which drops
				// kind/workset_id; report it instead of skipping the row silently.
				rep.Findings = append(rep.Findings, WorksetCheckFinding{
					Kind: "empty_reference", Parent: ws.Name, Ref: refLabel(e), Chain: appendPath(nil, chain...),
					Detail: "the reference carries no id (a pre-v2 writer may have dropped kind/workset_id): re-add the entry",
				})
				continue
			}
			key := entryRefKey(e)
			seen[key]++
			if seen[key] == 2 {
				rep.Findings = append(rep.Findings, WorksetCheckFinding{
					Kind: "duplicate", Parent: ws.Name, Ref: refLabel(e), Chain: appendPath(nil, chain...),
					Detail: "the same reference appears more than once in this workset",
				})
			}
			if e.EffectiveKind() == model.KindWorkset {
				child, _, _, derr := c.getWorksetVersion(ctx, e.WorksetID)
				if derr != nil {
					if errors.Is(derr, ErrWorksetNotFound) {
						rep.Findings = append(rep.Findings, WorksetCheckFinding{
							Kind: "dangling_workset", Parent: ws.Name, Ref: e.WorksetID, Chain: appendPath(nil, chain...),
							Detail: "the referenced workset no longer exists",
						})
						continue
					}
					return derr
				}
				if idx, on := onPath[child.ID]; on {
					closed := appendPath(chain[idx:], child.Name)
					rep.Findings = append(rep.Findings, WorksetCheckFinding{
						Kind: "cycle", Parent: ws.Name, Ref: child.Name, Chain: closed,
						Detail: "the workset graph closes on itself",
					})
					continue
				}
				onPath[child.ID] = len(chain)
				if werr := walk(child, chain); werr != nil {
					return werr
				}
				delete(onPath, child.ID)
				continue
			}
			if e.FactID != "" {
				facts = append(facts, factRef{parent: ws.Name, id: e.FactID, chain: appendPath(nil, chain...)})
			}
		}
		return nil
	}
	onPath[root.ID] = 0
	if err := walk(root, nil); err != nil {
		return nil, err
	}
	if len(facts) > 0 {
		ids := make([]string, 0, len(facts))
		for _, f := range facts {
			ids = append(ids, f.id)
		}
		states, serr := c.FactStates(ctx, ids)
		if serr != nil {
			return nil, serr
		}
		for _, f := range facts {
			if states[f.id] == FactStateMissing {
				rep.Findings = append(rep.Findings, WorksetCheckFinding{
					Kind: "missing_fact", Parent: f.parent, Ref: f.id, Chain: f.chain,
					Detail: "the referenced fact document no longer exists",
				})
			}
		}
	}
	return rep, nil
}

// reachesWorkset reports whether startID can reach targetID by following
// nested workset references, and returns the names on the path when it can.
// It is the add-time cycle test: adding root -> start is legal only when start
// cannot already reach root.
func (c *Client) reachesWorkset(ctx context.Context, startID, targetID string) ([]string, bool, error) {
	type node struct {
		id   string
		path []string
	}
	stack := []node{{id: startID}}
	visited := make(map[string]bool)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n.id == targetID {
			return n.path, true, nil
		}
		if visited[n.id] {
			continue
		}
		visited[n.id] = true
		ws, _, _, err := c.getWorksetVersion(ctx, n.id)
		if err != nil {
			if errors.Is(err, ErrWorksetNotFound) {
				continue
			}
			return nil, false, err
		}
		next := appendPath(n.path, ws.Name)
		if len(next) > 200 {
			return nil, false, fmt.Errorf("workset graph is deeper than 200 nodes: refusing to walk further")
		}
		for _, e := range ws.Entries {
			if e.EffectiveKind() != model.KindWorkset || e.WorksetID == "" {
				continue
			}
			stack = append(stack, node{id: e.WorksetID, path: next})
		}
	}
	return nil, false, nil
}

// WorksetJournal reads the newest journal rows for a workset, resolved through
// its current name or any alias. Rows are ordered by the store-stamped
// ingest_at first (the writer clocks skew, and `at` is the client clock),
// falling back to the stored `at` for rows written before the ingest pipeline
// existed. The read tolerates deleted old period indices.
func (c *Client) WorksetJournal(ctx context.Context, name string, limit int) ([]model.WorksetJournalEntry, error) {
	ws, _, _, err := c.resolveWorkset(ctx, name)
	if err != nil {
		return nil, err
	}
	size := limit
	if size <= 0 || size > NavSizeCap {
		size = NavSizeCap
	}
	body := map[string]interface{}{
		"query": map[string]interface{}{
			"bool": map[string]interface{}{
				"must": []map[string]interface{}{
					{"term": map[string]interface{}{"workset_id": ws.ID}},
				},
			},
		},
		"sort": []map[string]interface{}{
			{"ingest_at": map[string]interface{}{"order": "desc", "missing": "_last"}},
			{"at": map[string]interface{}{"order": "desc"}},
		},
		"size": size,
	}
	data, _ := json.Marshal(body)
	yes := true
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.worksetsHistoryWildcard()},
		Body:    bytes.NewReader(data),
		Params: opensearchapi.SearchParams{
			IgnoreUnavailable: &yes,
			AllowNoIndices:    &yes,
		},
	})
	if err != nil {
		if isNotFound(err) {
			return []model.WorksetJournalEntry{}, nil
		}
		return nil, fmt.Errorf("workset journal read: %w", err)
	}
	entries := make([]model.WorksetJournalEntry, 0, len(resp.Hits.Hits))
	for _, hit := range resp.Hits.Hits {
		var e model.WorksetJournalEntry
		if err := json.Unmarshal(hit.Source, &e); err != nil {
			continue
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// resolveWorkset maps a name or alias to its document. The search answers
// which document; the realtime GET that follows returns the version pair a
// conditional write needs (and a search cannot provide).
func (c *Client) resolveWorkset(ctx context.Context, nameOrAlias string) (*model.Workset, int, int, error) {
	name, err := model.NormalizeName(nameOrAlias)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("%w: %q: %v", ErrWorksetNotFound, nameOrAlias, err)
	}
	resp, err := c.worksetSearch(ctx, buildResolveWorksetBody(name))
	if err != nil {
		return nil, 0, 0, err
	}
	if len(resp.Hits.Hits) == 0 {
		return nil, 0, 0, fmt.Errorf("%w: %q", ErrWorksetNotFound, name)
	}
	id := resp.Hits.Hits[0].ID
	if id == "" {
		var doc struct {
			ID string `json:"id"`
		}
		if uerr := json.Unmarshal(resp.Hits.Hits[0].Source, &doc); uerr != nil || doc.ID == "" {
			return nil, 0, 0, fmt.Errorf("resolve workset %q: search hit carries no document id", name)
		}
		id = doc.ID
	}
	return c.getWorksetVersion(ctx, id)
}

// getWorksetVersion reads one workset by id with its version pair.
func (c *Client) getWorksetVersion(ctx context.Context, id string) (*model.Workset, int, int, error) {
	resp, err := c.api.Document.Get(ctx, opensearchapi.DocumentGetReq{
		Index:      c.worksetsIndex(),
		DocumentID: id,
	})
	if err != nil {
		if isNotFound(err) {
			return nil, 0, 0, fmt.Errorf("%w: %q", ErrWorksetNotFound, id)
		}
		return nil, 0, 0, fmt.Errorf("get workset: %w", err)
	}
	if !resp.Found {
		return nil, 0, 0, fmt.Errorf("%w: %q", ErrWorksetNotFound, id)
	}
	var ws model.Workset
	if err := json.Unmarshal(resp.Source, &ws); err != nil {
		return nil, 0, 0, fmt.Errorf("get workset: decode %q: %w", id, err)
	}
	if ws.ID == "" {
		ws.ID = id
	}
	return &ws, resp.SeqNo, resp.PrimaryTerm, nil
}

// worksetSearch runs a search over the worksets index. A 404 (the index does
// not exist yet) means "no worksets", not an error: readers may run before the
// first create.
func (c *Client) worksetSearch(ctx context.Context, body map[string]interface{}) (*opensearchapi.SearchResp, error) {
	data, _ := json.Marshal(body)
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.worksetsIndex()},
		Body:    bytes.NewReader(data),
	})
	if err != nil {
		if isNotFound(err) {
			return &opensearchapi.SearchResp{}, nil
		}
		return nil, fmt.Errorf("worksets read: %w", err)
	}
	return resp, nil
}

// putWorksetCAS writes a whole workset document back, conditioned on the
// version pair from the read that produced it. A mismatch is the honest
// "another writer won" answer, never a silent overwrite. A zero pair is a
// caller bug, not a licence to write unconditionally: without the condition a
// concurrent change would be clobbered, which is exactly what the CAS exists
// to prevent.
func (c *Client) putWorksetCAS(ctx context.Context, ws *model.Workset, seqNo, primaryTerm int, op string) error {
	if seqNo == 0 && primaryTerm == 0 {
		return fmt.Errorf("%s: internal: missing version pair for workset %q (seq_no=%d primary_term=%d): refusing an unconditional write",
			op, ws.Name, seqNo, primaryTerm)
	}
	// Every document written by this binary carries the v2 marker, so a lost
	// index _meta does not make the document look older than it is.
	ws.SchemaV = worksetSchemaVersion
	body, _ := json.Marshal(ws)
	params := opensearchapi.IndexParams{
		Refresh:       "wait_for",
		IfSeqNo:       &seqNo,
		IfPrimaryTerm: &primaryTerm,
	}
	_, err := c.api.Index(ctx, opensearchapi.IndexReq{
		Index:      c.worksetsIndex(),
		DocumentID: ws.ID,
		Body:       bytes.NewReader(body),
		Params:     params,
	})
	if err != nil {
		if isVersionConflict(err) {
			return worksetConflict(op, ws.Name, err)
		}
		return wrapWriteError(op, err)
	}
	return nil
}

// worksetConflict names a CAS failure as what it is: a valid operation over a
// stale snapshot, with the re-read first because that is the whole remedy.
func worksetConflict(op, name string, err error) error {
	return fmt.Errorf("%s: workset %q changed under this write (a concurrent writer won the race): re-read and retry: %w; store: %w",
		op, name, ErrWorksetConflict, err)
}

// appendWorksetJournals appends a batch in order, reporting the first failure.
func (c *Client) appendWorksetJournals(ctx context.Context, entries []model.WorksetJournalEntry) error {
	for _, e := range entries {
		if err := c.appendWorksetJournal(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

// appendWorksetJournal writes one immutable journal row (op_type=create, auto
// id) into the period index. A following search sees it (wait_for), matching
// the fact journal contract.
func (c *Client) appendWorksetJournal(ctx context.Context, e model.WorksetJournalEntry) error {
	at := e.At
	if at.IsZero() {
		at = time.Now().UTC()
		e.At = at
	}
	index := c.worksetsHistoryIndexAt(at)
	if err := c.ensureWorksetHistoryIndex(ctx, index); err != nil {
		return err
	}
	body, _ := json.Marshal(e)
	if _, err := c.api.Index(ctx, opensearchapi.IndexReq{
		Index: index,
		Body:  bytes.NewReader(body),
		Params: opensearchapi.IndexParams{
			Refresh: "wait_for",
			OpType:  "create",
		},
	}); err != nil {
		return wrapWriteError("workset journal append", err)
	}
	return nil
}

// buildResolveWorksetBody is the name-or-alias lookup: a bool should over the
// name and the aliases, one hit. The sort makes a create race deterministic:
// when two documents briefly answer one name, the reader always picks the same
// one (the older document, then the id) instead of whatever the shards happen
// to return first.
func buildResolveWorksetBody(name string) map[string]interface{} {
	return map[string]interface{}{
		"query": map[string]interface{}{
			"bool": map[string]interface{}{
				"should": []map[string]interface{}{
					{"term": map[string]interface{}{"name": name}},
					{"term": map[string]interface{}{"aliases": name}},
				},
				"minimum_should_match": 1,
			},
		},
		"sort": []map[string]interface{}{
			{"created_at": map[string]interface{}{"order": "asc", "missing": "_last"}},
			{"id": map[string]interface{}{"order": "asc"}},
		},
		"_source": []string{"id"},
		"size":    1,
	}
}

// buildListWorksetsBody lists worksets, filtered to a project when one is
// given, ordered by name.
func buildListWorksetsBody(project string) map[string]interface{} {
	body := map[string]interface{}{
		"sort":             []map[string]interface{}{{"name": map[string]interface{}{"order": "asc"}}},
		"size":             worksetListSizeCap,
		"track_total_hits": true,
	}
	if project != "" {
		body["query"] = map[string]interface{}{
			"bool": map[string]interface{}{
				"filter": []map[string]interface{}{
					{"term": map[string]interface{}{"project": project}},
				},
			},
		}
	}
	return body
}

// claimOwnerFor normalizes a stored claim for a lock comparison. A claim
// written by workset next carries author@host; the same author on any host
// still holds it for the phase command, because the host separates queue
// claims, not a reader's authority over their own work. A claim written by the
// older paths carries the bare author and matches exactly.
func claimOwnerFor(owner, by string) string {
	if at := strings.IndexByte(owner, '@'); at > 0 && owner[:at] == by {
		return by
	}
	return owner
}

// worksetCursorTTL is the configured cursor lifetime (0 = no expiry).
func (c *Client) worksetCursorTTL() time.Duration {
	if c.cfg.WorksetCursorTTLDays <= 0 {
		return 0
	}
	return time.Duration(c.cfg.WorksetCursorTTLDays) * 24 * time.Hour
}

// entryRefKey is the dedupe identity of an entry: the kind plus the stable ref
// id, so a nested reference and a fact with the same string cannot collide.
func entryRefKey(e model.Entry) string {
	return string(e.EffectiveKind()) + ":" + e.RefID()
}

// refLabel renders a reference for findings and tables: a bare fact id or a
// workset: prefix that tells the two kinds apart.
func refLabel(e model.Entry) string {
	if e.EffectiveKind() == model.KindWorkset {
		if e.WorksetID == "" {
			return "workset:(empty)"
		}
		return "workset:" + e.WorksetID
	}
	return e.FactID
}

// appendPath returns a fresh slice with extra appended, so a path shared by
// sibling DFS frames cannot be mutated under another frame.
func appendPath(dst []string, extra ...string) []string {
	out := make([]string, 0, len(dst)+len(extra))
	out = append(out, dst...)
	out = append(out, extra...)
	return out
}

// appendWorksetAlias returns aliases (deduped) with add appended when it is
// not present, and drop removed. Order of surviving aliases is preserved.
func appendWorksetAlias(aliases []string, add, drop string) []string {
	out := make([]string, 0, len(aliases)+1)
	seen := make(map[string]struct{}, len(aliases)+1)
	for _, a := range aliases {
		if a == drop {
			continue
		}
		if _, dup := seen[a]; dup {
			continue
		}
		seen[a] = struct{}{}
		out = append(out, a)
	}
	if add != drop && add != "" {
		if _, dup := seen[add]; !dup {
			out = append(out, add)
		}
	}
	return out
}
