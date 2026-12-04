package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/config"
	"github.com/NemoNobody/velruna/internal/model"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The workset MCP surface mirrors the CLI one-for-one: a queue is coordinated
// by agents, so every CLI operation has an agent-callable equivalent.

type worksetCreateInput struct {
	Name          string `json:"name" jsonschema:"workset slug: 1..64 characters from a-z, 0-9 and '_' (no leading/trailing '_', no '__')"`
	Project       string `json:"project,omitempty" jsonschema:"project label; defaults to global"`
	ConfirmSecret bool   `json:"confirm_secret,omitempty" jsonschema:"confirm a guard hit on the project label is a false positive (secret_guard=ask only); set only after the user approved the exact finding"`
}

type worksetListInput struct {
	Project string `json:"project,omitempty" jsonschema:"project label to list; empty lists every project"`
}

type worksetShowInput struct {
	Name      string   `json:"name" jsonschema:"workset name or alias"`
	After     int      `json:"after,omitempty" jsonschema:"keep entries after this 1-based position (exclusive)"`
	Before    int      `json:"before,omitempty" jsonschema:"keep entries before this 1-based position (exclusive)"`
	Limit     int      `json:"limit,omitempty" jsonschema:"max entries to return (default 50, cap 200)"`
	Phase     []string `json:"phase,omitempty" jsonschema:"phase filter (todo|in_progress|blocked|testing|done|cancelled|failed); applied before the positional window"`
	LiveOnly  bool     `json:"live_only,omitempty" jsonschema:"keep only entries whose fact or workset reference is still verified"`
	Journal   int      `json:"journal,omitempty" jsonschema:"also return the newest N journal entries (0: no journal)"`
	Expand    bool     `json:"expand,omitempty" jsonschema:"also walk nested workset references (default depth 1, cap 5)"`
	Depth     int      `json:"depth,omitempty" jsonschema:"expansion depth with expand (default 1, cap 5)"`
	WithFacts bool     `json:"with_facts,omitempty" jsonschema:"with expand, include the facts of every child workset"`
}

type worksetAddInput struct {
	Name          string   `json:"name" jsonschema:"workset name or alias"`
	FactIDs       []string `json:"fact_ids,omitempty" jsonschema:"fact ids to add (a nested reference or fact id is required)"`
	Worksets      []string `json:"worksets,omitempty" jsonschema:"nested workset references by name or alias (v2)"`
	Phase         string   `json:"phase,omitempty" jsonschema:"initial phase: todo|in_progress|blocked|testing|done|cancelled|failed (default todo); done is accepted for reference entries"`
	Note          string   `json:"note,omitempty" jsonschema:"note stored on each added entry"`
	Priority      *int     `json:"priority,omitempty" jsonschema:"queue priority for the added entries (larger is claimed first by velruna_workset_next)"`
	ConfirmSecret bool     `json:"confirm_secret,omitempty" jsonschema:"confirm a guard hit on note is a false positive (secret_guard=ask only); set only after the user approved the exact finding"`
}

type worksetRemoveInput struct {
	Name    string   `json:"name" jsonschema:"workset name or alias"`
	FactIDs []string `json:"fact_ids" jsonschema:"fact ids to remove (at least one)"`
}

type worksetPhaseInput struct {
	Name          string   `json:"name" jsonschema:"workset name or alias"`
	FactIDs       []string `json:"fact_ids" jsonschema:"fact ids or nested workset ids to move (at least one)"`
	To            string   `json:"to" jsonschema:"target phase: todo|in_progress|blocked|testing|done|cancelled|failed"`
	Note          string   `json:"note,omitempty" jsonschema:"reason for the move (stored in the journal)"`
	Takeover      bool     `json:"takeover,omitempty" jsonschema:"break a claim held by another author (journaled as an explicit takeover)"`
	Priority      *int     `json:"priority,omitempty" jsonschema:"also set the entry priority (larger is claimed first by velruna_workset_next)"`
	ConfirmSecret bool     `json:"confirm_secret,omitempty" jsonschema:"confirm a guard hit on note is a false positive (secret_guard=ask only); set only after the user approved the exact finding"`
}

type worksetRenameInput struct {
	Name    string `json:"name" jsonschema:"current workset name or alias"`
	NewName string `json:"new_name" jsonschema:"new slug; the old name stays resolvable as an alias"`
}

// worksetDeleteInput carries a confirm flag: the delete is irreversible and
// shared, and MCP has no interactive prompt, so an agent must show the name to
// the user and re-call with confirm=true (the velruna_prune contract).
type worksetDeleteInput struct {
	Name    string `json:"name" jsonschema:"workset name or alias to delete (destructive, no undo)"`
	Confirm bool   `json:"confirm,omitempty" jsonschema:"must be true to delete; without it the call is refused with the workset name for confirmation"`
}

type worksetCursorInput struct {
	Name          string `json:"name" jsonschema:"workset name or alias"`
	At            *int   `json:"at,omitempty" jsonschema:"set the cursor to this 1-based position (0 is a valid position)"`
	Clear         bool   `json:"clear,omitempty" jsonschema:"clear this reader's cursor"`
	Author        string `json:"author,omitempty" jsonschema:"author label; defaults to the resolved writer label"`
	Host          string `json:"host,omitempty" jsonschema:"host label; defaults to the resolved host label"`
	ConfirmSecret bool   `json:"confirm_secret,omitempty" jsonschema:"confirm a guard hit on author/host is a false positive (secret_guard=ask only); set only after the user approved the exact finding"`
}

type worksetEntryView struct {
	Index      int    `json:"index" jsonschema:"1-based position in the workset (after phase/live filters, before the --after/--before window)"`
	Kind       string `json:"kind,omitempty" jsonschema:"fact|workset (empty means fact, the pre-v2 default)"`
	FactID     string `json:"fact_id,omitempty" jsonschema:"the referenced fact (empty for a workset reference)"`
	WorksetID  string `json:"workset_id,omitempty" jsonschema:"the referenced workset id (nested references)"`
	FactState  string `json:"fact_state" jsonschema:"verified | obsolete | missing | unknown (unknown = the state read did not answer)"`
	Phase      string `json:"phase" jsonschema:"todo | in_progress | blocked | testing | done | cancelled | failed"`
	PhaseBy    string `json:"phase_by,omitempty" jsonschema:"author who entered the current phase"`
	PhaseAt    string `json:"phase_at,omitempty" jsonschema:"RFC3339 timestamp of when the current phase was entered"`
	LeaseUntil string `json:"lease_until,omitempty" jsonschema:"RFC3339 claim deadline written by velruna_workset_next"`
	Attempts   int    `json:"attempts,omitempty" jsonschema:"how many times next claimed this entry"`
	Priority   int    `json:"priority,omitempty" jsonschema:"next-queue priority (larger first)"`
	Note       string `json:"note,omitempty" jsonschema:"per-entry note"`
}

// worksetChildView is one nested workset in an expanded show answer. The flat
// list carries level and parent_id so an agent can reconstruct the tree; the
// extra fields are additive (a reader that does not know them ignores them).
type worksetChildView struct {
	Name     string         `json:"name" jsonschema:"child workset slug"`
	Project  string         `json:"project" jsonschema:"child project label"`
	ID       string         `json:"id" jsonschema:"child workset id"`
	Level    int            `json:"level" jsonschema:"distance from the root (direct children are level 1)"`
	ParentID string         `json:"parent_id" jsonschema:"id of the parent workset that references this child"`
	Entries  int            `json:"entries" jsonschema:"number of entries in the child"`
	Phases   map[string]int `json:"phases,omitempty" jsonschema:"entry count per phase in the child"`
	Facts    []string       `json:"facts,omitempty" jsonschema:"child fact references (only with with_facts)"`
	Missing  bool           `json:"missing,omitempty" jsonschema:"the referenced workset was deleted"`
	// AlreadyShown marks a reference whose target was already visited at this or
	// an earlier level (a shared child or a cycle edge): the target's details are
	// not repeated, so this marker is the only record of the edge.
	AlreadyShown bool `json:"already_shown,omitempty" jsonschema:"the target was already shown (shared child or cycle); its details are not repeated"`
}

type worksetView struct {
	ID        string             `json:"id,omitempty" jsonschema:"workset id"`
	Name      string             `json:"name" jsonschema:"workset slug"`
	Aliases   []string           `json:"aliases,omitempty" jsonschema:"former names that still resolve"`
	Project   string             `json:"project" jsonschema:"project label"`
	Version   int64              `json:"version" jsonschema:"workset document write counter"`
	Entries   []worksetEntryView `json:"entries,omitempty" jsonschema:"entries in workset order"`
	CreatedBy string             `json:"created_by,omitempty" jsonschema:"author who created the workset"`
	UpdatedBy string             `json:"updated_by,omitempty" jsonschema:"author who last changed the workset"`
	UpdatedAt string             `json:"updated_at,omitempty" jsonschema:"RFC3339 timestamp of the last change"`
}

type worksetSummaryView struct {
	Name      string   `json:"name" jsonschema:"workset slug"`
	Project   string   `json:"project" jsonschema:"project label"`
	Aliases   []string `json:"aliases,omitempty" jsonschema:"former names that still resolve"`
	Entries   int      `json:"entries" jsonschema:"number of entries"`
	Version   int64    `json:"version" jsonschema:"workset document write counter"`
	UpdatedAt string   `json:"updated_at,omitempty" jsonschema:"RFC3339 timestamp of the last change"`
}

type worksetJournalView struct {
	Op       string `json:"op" jsonschema:"create|add|remove|rename|delete|phase|takeover"`
	Takeover string `json:"takeover,omitempty" jsonschema:"explicit or stale when the row broke another author's claim; empty otherwise"`
	FactID   string `json:"fact_id,omitempty" jsonschema:"entry the record is about"`
	From     string `json:"from,omitempty" jsonschema:"previous phase"`
	To       string `json:"to,omitempty" jsonschema:"new phase"`
	Note     string `json:"note,omitempty" jsonschema:"reason recorded with the change"`
	By       string `json:"by" jsonschema:"author of the change"`
	At       string `json:"at" jsonschema:"RFC3339 timestamp"`
}

type worksetCursorView struct {
	Key       string `json:"key" jsonschema:"author@host cursor key"`
	At        int    `json:"at" jsonschema:"1-based position"`
	UpdatedAt string `json:"updated_at,omitempty" jsonschema:"RFC3339 timestamp of the last move"`
}

type worksetOutput struct {
	Workset          *worksetView         `json:"workset,omitempty" jsonschema:"the workset (create/add/remove/phase/rename/show)"`
	Worksets         []worksetSummaryView `json:"worksets,omitempty" jsonschema:"list results"`
	Name             string               `json:"name,omitempty" jsonschema:"affected name (delete)"`
	Count            int                  `json:"count,omitempty" jsonschema:"number of items in the answer"`
	Deleted          bool                 `json:"deleted,omitempty" jsonschema:"true when the workset was deleted"`
	Cursor           *worksetCursorView   `json:"cursor,omitempty" jsonschema:"this reader's cursor"`
	Cursors          []string             `json:"cursors,omitempty" jsonschema:"every reader's cursor position, author@host@index, newest first (show)"`
	Journal          []worksetJournalView `json:"journal,omitempty" jsonschema:"newest journal entries (show with journal>0)"`
	InProgress       []string             `json:"in_progress,omitempty" jsonschema:"presence line entries: author@host@index for every in_progress entry"`
	SelfVerified     []string             `json:"self_verified,omitempty" jsonschema:"done entries closed by the author who tested them, when the loaded journal proves it"`
	TruncatedEntries int                  `json:"truncated_entries,omitempty" jsonschema:"entries omitted from the returned rows because the workset is larger than the cap"`
	Entry            *worksetEntryView    `json:"entry,omitempty" jsonschema:"the entry claimed by velruna_workset_next"`
	QueueEmpty       bool                 `json:"queue_empty,omitempty" jsonschema:"true when velruna_workset_next found no claimable entry (not an error)"`
	Children         []worksetChildView   `json:"children,omitempty" jsonschema:"nested workset summaries (show with expand)"`
	Hint             string               `json:"hint,omitempty" jsonschema:"next right move (filter order, missing cursor, empty list)"`
	Redactions       []model.Redaction    `json:"redactions,omitempty" jsonschema:"secret-guard audit rows: what was edited out before the write"`
}

// worksetToolClient is the lazy loader shared by every workset tool: config is
// reloaded per call (a broken file or an unreachable store must not kill the
// server), the fact index is ensured by newClientWithConfig, and the separate
// worksets indices are ensured here.
func (s *mcpServer) worksetToolClient(ctx context.Context) (*client.Client, *config.Config, error) {
	c, cfg, err := s.newClientWithConfig(ctx)
	if err != nil {
		return nil, nil, storeError("velruna workset", err)
	}
	if err := c.EnsureWorksetIndexes(ctx); err != nil {
		return nil, nil, storeError("velruna workset", err)
	}
	return c, cfg, nil
}

// worksetToolReadClient is worksetToolClient without worksets index setup: a
// read-only tool must not create the worksets index or raise its schema marker.
// (The fact index is still ensured by the shared client constructor; that is
// the facts schema, not the worksets one.) The worksets store may be read by
// older binaries, so an innocent `show` must not flip it to schema 2 for
// everyone.
func (s *mcpServer) worksetToolReadClient(ctx context.Context) (*client.Client, error) {
	c, _, err := s.newClientWithConfig(ctx)
	if err != nil {
		return nil, storeError("velruna workset", err)
	}
	return c, nil
}

// worksetToolError classifies a workset failure into an actionable line: the
// client's message is kept, the hint names the tool call that resolves it.
func worksetToolError(op string, err error) error {
	switch {
	case errors.Is(err, client.ErrWorksetNotFound):
		return fmt.Errorf("%s: %w. No workset or alias matches that name; call velruna_workset_list to see the available names", op, err)
	case errors.Is(err, client.ErrWorksetExists):
		return fmt.Errorf("%s: %w. A workset with that name or alias already exists; pick another name or use velruna_workset_rename", op, err)
	case errors.Is(err, client.ErrWorksetLocked):
		return fmt.Errorf("%s: %w. Another author holds the entry; pass takeover=true, move it to todo first, or wait for the staleness window", op, err)
	case errors.Is(err, client.ErrWorksetConflict):
		return fmt.Errorf("%s: %w. Re-read with velruna_workset_show and retry; the phase matrix may forbid this move", op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// worksetWindowHint documents the filter order once, in the answer, so an
// agent reading positions does not have to guess which view they index.
const worksetWindowHint = "filters apply in order: phase/live_only, then 1-based after/before positions in the filtered view, then limit"

func (s *mcpServer) worksetCreate(ctx context.Context, req *mcp.CallToolRequest, in worksetCreateInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_create"
	name, err := model.NormalizeName(in.Name)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	project := strings.TrimSpace(in.Project)
	if project == "" {
		project = model.DefaultProject
	}
	if err := model.ValidateProjectLabel(project, ""); err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	c, cfg, err := s.worksetToolClient(ctx)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	if err := guardCheck(cfg.SecretGuard, in.ConfirmSecret, guardField{Name: "project", Text: project}); err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	labels := c.AuthorLabels(ctx)
	ws, err := c.CreateWorkset(ctx, client.WorksetCreate{Name: name, Project: project, By: labels.Author})
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	return nil, worksetOutput{
		Workset: worksetViewOf(ws, nil),
		Hint:    "add entries with velruna_workset_add(name, fact_ids); phase defaults to todo",
	}, nil
}

func (s *mcpServer) worksetList(ctx context.Context, req *mcp.CallToolRequest, in worksetListInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_list"
	project := strings.TrimSpace(in.Project)
	c, err := s.worksetToolReadClient(ctx)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	sets, err := c.ListWorksets(ctx, project)
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	out := worksetOutput{Count: len(sets)}
	for _, ws := range sets {
		if ws == nil {
			continue
		}
		out.Worksets = append(out.Worksets, worksetSummaryView{
			Name:      ws.Name,
			Project:   ws.Project,
			Aliases:   ws.Aliases,
			Entries:   len(ws.Entries),
			Version:   ws.Version,
			UpdatedAt: formatWorksetTime(ws.UpdatedAt),
		})
	}
	if len(out.Worksets) == 0 {
		out.Hint = "no worksets; create one with velruna_workset_create"
		if project != "" {
			out.Hint = "no worksets for project " + project + "; omit project to list every project, or create one with velruna_workset_create"
		}
	}
	return nil, out, nil
}

func (s *mcpServer) worksetShow(ctx context.Context, req *mcp.CallToolRequest, in worksetShowInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_show"
	name, err := model.NormalizeName(in.Name)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	if in.After < 0 {
		return nil, worksetOutput{}, fmt.Errorf("%s: after must be >= 0 (got %d): positions are 1-based", op, in.After)
	}
	if in.Before < 0 {
		return nil, worksetOutput{}, fmt.Errorf("%s: before must be >= 0 (got %d): positions are 1-based", op, in.Before)
	}
	limit, err := worksetLimit(in.Limit)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	journalN, err := worksetJournalCount(in.Journal)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	phases, err := normalizePhases(in.Phase)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	c, err := s.worksetToolReadClient(ctx)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	ws, err := c.GetWorkset(ctx, name)
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	states, stateOmitted, err := worksetStates(ctx, c, worksetStateScope(ws.Entries, phases, in.LiveOnly, in.After, in.Before, limit))
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	filtered := worksetWindow(ws.Entries, states, phases, in.LiveOnly, in.After, in.Before, 0)
	rows := filtered
	omitted := 0
	if limit > 0 && len(filtered) > limit {
		rows = filtered[:limit]
		omitted = len(filtered) - limit
	}
	var journal []model.WorksetJournalEntry
	if journalN > 0 {
		journal, err = c.WorksetJournal(ctx, name, journalN)
		if err != nil {
			return nil, worksetOutput{}, worksetToolError(op, err)
		}
	}
	labels := c.AuthorLabels(ctx)
	allRows := worksetRows(ws.Entries, states)
	out := worksetOutput{
		Workset:          worksetViewOf(ws, rows),
		Cursors:          worksetCursorItems(ws.Cursors),
		Journal:          worksetJournalViews(journal),
		InProgress:       worksetPresenceItems(allRows, labels.Host),
		Hint:             worksetWindowHint,
		TruncatedEntries: omitted,
	}
	if journalN > 0 {
		out.SelfVerified = worksetSelfVerifiedIDs(allRows, journal)
	}
	switch {
	case stateOmitted > 0:
		out.Hint = fmt.Sprintf("state read capped at %d references: %d entries render as unknown and are dropped by live_only; narrow with phase or drop live_only to see them; %s",
			worksetStateReadCap, stateOmitted, worksetWindowHint)
	case omitted > 0:
		out.Hint = fmt.Sprintf("%d entries are past the limit; raise limit to see them; %s", omitted, worksetWindowHint)
	case len(rows) == 0:
		out.Hint = "no entries match the filters (or the workset is empty); " + worksetWindowHint
	}
	if in.Expand {
		depth, derr := worksetExpandDepth(in.Depth, true)
		if derr != nil {
			return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, derr)
		}
		children, cerr := s.worksetChildren(ctx, c, ws, depth, in.WithFacts)
		if cerr != nil {
			return nil, worksetOutput{}, worksetToolError(op, cerr)
		}
		out.Children = children
	}
	return nil, out, nil
}

func (s *mcpServer) worksetAdd(ctx context.Context, req *mcp.CallToolRequest, in worksetAddInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_add"
	name, err := model.NormalizeName(in.Name)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	var ids []string
	if len(in.FactIDs) > 0 {
		ids, err = normalizeFactIDs(in.FactIDs)
		if err != nil {
			return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
		}
	}
	if len(ids) == 0 && len(in.Worksets) == 0 {
		return nil, worksetOutput{}, fmt.Errorf("%s: at least one fact_id or worksets reference is required", op)
	}
	phase, err := parsePhaseValue(in.Phase)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	if phase == "" {
		phase = model.PhaseTodo
	}
	c, cfg, err := s.worksetToolClient(ctx)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	redactions, gErr := guardSanitize(cfg.SecretGuard, in.ConfirmSecret, textField("note", &in.Note))
	if gErr != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %w", op, gErr)
	}
	ws, err := c.AddEntries(ctx, name, client.WorksetAdd{
		FactIDs:      ids,
		WorksetNames: in.Worksets,
		Note:         in.Note,
		Phase:        phase,
		Priority:     in.Priority,
	})
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	out, err := s.worksetOutputWithStates(ctx, c, ws)
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	out.Redactions = redactions
	return nil, out, nil
}

func (s *mcpServer) worksetRemove(ctx context.Context, req *mcp.CallToolRequest, in worksetRemoveInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_remove"
	name, err := model.NormalizeName(in.Name)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	ids, err := normalizeFactIDs(in.FactIDs)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	c, _, err := s.worksetToolClient(ctx)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	labels := c.AuthorLabels(ctx)
	ws, err := c.RemoveEntries(ctx, name, ids, labels.Author)
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	out, err := s.worksetOutputWithStates(ctx, c, ws)
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	return nil, out, nil
}

func (s *mcpServer) worksetPhase(ctx context.Context, req *mcp.CallToolRequest, in worksetPhaseInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_phase"
	name, ids, to, err := worksetMutationArgs(op, in.Name, in.FactIDs, in.To, true)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	c, cfg, err := s.worksetToolClient(ctx)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	redactions, gErr := guardSanitize(cfg.SecretGuard, in.ConfirmSecret, textField("note", &in.Note))
	if gErr != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %w", op, gErr)
	}
	labels := c.AuthorLabels(ctx)
	ws, err := c.SetPhases(ctx, name, client.WorksetPhaseChange{
		FactIDs:  ids,
		To:       to,
		Note:     in.Note,
		By:       labels.Author,
		Takeover: in.Takeover,
		Priority: in.Priority,
	})
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	out, err := s.worksetOutputWithStates(ctx, c, ws)
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	out.Redactions = redactions
	return nil, out, nil
}

func (s *mcpServer) worksetRename(ctx context.Context, req *mcp.CallToolRequest, in worksetRenameInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_rename"
	oldName, err := model.NormalizeName(in.Name)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	newName, err := model.NormalizeName(in.NewName)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	if oldName == newName {
		return nil, worksetOutput{}, fmt.Errorf("%s: new_name equals the current name: nothing to rename", op)
	}
	c, _, err := s.worksetToolClient(ctx)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	labels := c.AuthorLabels(ctx)
	ws, err := c.RenameWorkset(ctx, oldName, newName, labels.Author)
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	out, err := s.worksetOutputWithStates(ctx, c, ws)
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	return nil, out, nil
}

func (s *mcpServer) worksetDelete(ctx context.Context, req *mcp.CallToolRequest, in worksetDeleteInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_delete"
	name, err := model.NormalizeName(in.Name)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	if !in.Confirm {
		return nil, worksetOutput{}, fmt.Errorf("%s: workset %q is deleted for every reader and there is no undo; show that name to the user and re-call with confirm=true only after their approval", op, name)
	}
	c, _, err := s.worksetToolClient(ctx)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	labels := c.AuthorLabels(ctx)
	if err := c.DeleteWorkset(ctx, name, labels.Author); err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	return nil, worksetOutput{Name: name, Deleted: true}, nil
}

func (s *mcpServer) worksetCursor(ctx context.Context, req *mcp.CallToolRequest, in worksetCursorInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_cursor"
	name, err := model.NormalizeName(in.Name)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	change, err := worksetCursorArgsFor(in.At, in.Clear)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	c, cfg, err := func() (*client.Client, *config.Config, error) {
		if change.Mutate {
			return s.worksetToolClient(ctx)
		}
		c, cfg, cerr := s.newClientWithConfig(ctx)
		if cerr != nil {
			return nil, nil, storeError("velruna workset", cerr)
		}
		return c, cfg, nil
	}()
	if err != nil {
		return nil, worksetOutput{}, err
	}
	labels := c.AuthorLabels(ctx)
	author, host, err := worksetCursorIdentityFromInput(labels, in.Author, in.Host)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	key := model.CursorKey(author, host)
	if key == "" {
		return nil, worksetOutput{}, fmt.Errorf("%s: author is empty: a cursor names the reader it belongs to", op)
	}
	if !change.Mutate {
		ws, err := c.GetWorkset(ctx, name)
		if err != nil {
			return nil, worksetOutput{}, worksetToolError(op, err)
		}
		out := worksetOutput{
			Workset: worksetViewOf(ws, nil),
			Cursor:  worksetCursorViewOf(ws, author, host),
		}
		if out.Cursor == nil {
			out.Hint = "no cursor for " + key + "; pass at to set one"
		}
		return nil, out, nil
	}
	// The cursor key is stored identity: a guard finding refuses the write.
	if err := guardCheck(cfg.SecretGuard, in.ConfirmSecret,
		guardField{Name: "author", Text: author, HighOnly: true},
		guardField{Name: "host", Text: host, HighOnly: true}); err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	ws, err := c.SetCursor(ctx, name, client.CursorInput{Author: author, Host: host, At: change.At, Clear: change.Clear})
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	out, err := s.worksetOutputWithStates(ctx, c, ws)
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	out.Cursor = worksetCursorViewOf(ws, author, host)
	if out.Cursor == nil {
		out.Hint = "cursor cleared for " + key
	}
	return nil, out, nil
}

// worksetNextInput claims the next queue entry. An empty queue is a normal
// answer (queue_empty=true), not an error, mirroring the CLI exit code.
type worksetNextInput struct {
	Name     string `json:"name" jsonschema:"workset name or alias"`
	Takeover bool   `json:"takeover,omitempty" jsonschema:"claim an in_progress/blocked entry when no todo row remains"`
}

func (s *mcpServer) worksetNext(ctx context.Context, req *mcp.CallToolRequest, in worksetNextInput) (*mcp.CallToolResult, worksetOutput, error) {
	const op = "velruna_workset_next"
	name, err := model.NormalizeName(in.Name)
	if err != nil {
		return nil, worksetOutput{}, fmt.Errorf("%s: %v", op, err)
	}
	c, _, err := s.worksetToolClient(ctx)
	if err != nil {
		return nil, worksetOutput{}, err
	}
	labels := c.AuthorLabels(ctx)
	ws, entry, err := c.NextEntry(ctx, name, labels.Author, labels.Host, in.Takeover)
	if errors.Is(err, client.ErrWorksetEmpty) {
		out := worksetOutput{QueueEmpty: true, Hint: "queue empty: no todo entry to claim"}
		if ws != nil {
			out.Workset = worksetViewOf(ws, nil)
		}
		return nil, out, nil
	}
	if err != nil {
		return nil, worksetOutput{}, worksetToolError(op, err)
	}
	states, _, serr := worksetStates(ctx, c, []model.Entry{*entry})
	if serr != nil {
		return nil, worksetOutput{}, worksetToolError(op, serr)
	}
	rows := worksetRows([]model.Entry{*entry}, states)
	out := worksetOutput{Workset: worksetViewOf(ws, nil)}
	if len(rows) > 0 {
		claimed := worksetEntryViewFromRow(rows[0])
		out.Entry = &claimed
		out.Hint = "claimed; move it to testing when done, or failed if the attempt cannot continue"
	}
	return nil, out, nil
}

// worksetChildren walks nested workset references for an expanded show. A
// missing child is reported as a finding-like view instead of failing the whole
// read; a shared/cycle edge is kept as a marker instead of being dropped, so an
// agent can reconstruct the tree from the flat list.
func (s *mcpServer) worksetChildren(ctx context.Context, c *client.Client, root *model.Workset, depth int, withFacts bool) ([]worksetChildView, error) {
	return expandWorksetChildren(root, depth, withFacts, func(id string) (*model.Workset, error) {
		return c.GetWorksetByID(ctx, id)
	})
}

// expandWorksetChildren is the store-free walker behind worksetChildren: it
// takes the child loader so the tree shape is testable without a store. Every
// child view carries its level and parent_id; an already-visited target is
// emitted as an already_shown marker rather than dropped.
func expandWorksetChildren(root *model.Workset, depth int, withFacts bool, load func(string) (*model.Workset, error)) ([]worksetChildView, error) {
	visited := map[string]bool{root.ID: true}
	current := []*model.Workset{root}
	var out []worksetChildView
	for level := 1; level <= depth && len(current) > 0; level++ {
		var next []*model.Workset
		for _, ws := range current {
			for _, e := range ws.Entries {
				if e.EffectiveKind() != model.KindWorkset || e.WorksetID == "" {
					continue
				}
				child, err := load(e.WorksetID)
				if errors.Is(err, client.ErrWorksetNotFound) {
					out = append(out, worksetChildView{Name: e.WorksetID, ID: e.WorksetID, Level: level, ParentID: ws.ID, Missing: true})
					continue
				}
				if err != nil {
					return nil, err
				}
				if visited[child.ID] {
					// A shared child or a cycle edge: record the edge without
					// repeating the target's details (and do not recurse into it).
					out = append(out, worksetChildView{Name: child.Name, ID: child.ID, Level: level, ParentID: ws.ID, AlreadyShown: true})
					continue
				}
				visited[child.ID] = true
				v := worksetChildView{
					Name:     child.Name,
					Project:  child.Project,
					ID:       child.ID,
					Level:    level,
					ParentID: ws.ID,
					Entries:  len(child.Entries),
					Phases:   worksetPhaseCountMap(child.Entries),
				}
				if withFacts {
					for _, fe := range child.Entries {
						v.Facts = append(v.Facts, worksetRefLabel(fe)+" "+string(fe.Phase))
					}
				}
				out = append(out, v)
				next = append(next, child)
			}
		}
		current = next
	}
	return out, nil
}

// worksetPhaseCountMap tallies child entries by phase for the expanded view.
func worksetPhaseCountMap(entries []model.Entry) map[string]int {
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string]int, len(entries))
	for _, e := range entries {
		out[string(e.Phase)]++
	}
	return out
}

// worksetMutationArgs validates the name, fact ids and (when required) the
// target phase shared by add/phase. An empty phase is only an error when the
// operation requires a target; add defaults to todo at the call site.
func worksetMutationArgs(op, rawName string, rawIDs []string, rawPhase string, phaseRequired bool) (string, []string, model.Phase, error) {
	name, err := model.NormalizeName(rawName)
	if err != nil {
		return "", nil, "", fmt.Errorf("%s: %v", op, err)
	}
	ids, err := normalizeFactIDs(rawIDs)
	if err != nil {
		return "", nil, "", fmt.Errorf("%s: %v", op, err)
	}
	phase, err := parsePhaseValue(rawPhase)
	if err != nil {
		return "", nil, "", fmt.Errorf("%s: %v", op, err)
	}
	if phase == "" {
		if phaseRequired {
			return "", nil, "", fmt.Errorf("%s: to is required (todo|in_progress|blocked|testing|done|cancelled|failed)", op)
		}
		phase = model.PhaseTodo
	}
	return name, ids, phase, nil
}

// worksetOutputWithStates builds the mutation answer: the workset plus the
// entries with their current fact_state. The rows are capped at
// worksetMaxLimit and the omitted count is reported, so a large workset does
// not flood the answer (the full queue is a velruna_workset_show paged read).
func (s *mcpServer) worksetOutputWithStates(ctx context.Context, c *client.Client, ws *model.Workset) (worksetOutput, error) {
	entries := ws.Entries
	if len(entries) > worksetMaxLimit {
		entries = entries[:worksetMaxLimit]
	}
	states, _, err := worksetStates(ctx, c, entries)
	if err != nil {
		return worksetOutput{}, err
	}
	out := worksetOutput{
		Workset:          worksetViewOf(ws, worksetRows(entries, states)),
		TruncatedEntries: len(ws.Entries) - len(entries),
	}
	if out.TruncatedEntries > 0 {
		out.Hint = fmt.Sprintf("%d entries omitted (first %d of %d shown); call velruna_workset_show with after/before to page the rest",
			out.TruncatedEntries, len(entries), len(ws.Entries))
	}
	return out, nil
}

// worksetRows renders every entry with its 1-based index (no filters, no cap).
func worksetRows(entries []model.Entry, states map[string]string) []worksetRow {
	return worksetWindow(entries, states, nil, false, 0, 0, 0)
}

func worksetViewOf(ws *model.Workset, rows []worksetRow) *worksetView {
	v := &worksetView{
		ID:        ws.ID,
		Name:      ws.Name,
		Aliases:   ws.Aliases,
		Project:   ws.Project,
		Version:   ws.Version,
		CreatedBy: ws.CreatedBy,
		UpdatedBy: ws.UpdatedBy,
		UpdatedAt: formatWorksetTime(ws.UpdatedAt),
	}
	for _, r := range rows {
		v.Entries = append(v.Entries, worksetEntryViewFromRow(r))
	}
	return v
}

// worksetEntryViewFromRow renders one entry (and its resolved state) for the
// MCP answer. Kind is omitted for a plain fact so a v1 reader sees the same
// shape it always did.
func worksetEntryViewFromRow(r worksetRow) worksetEntryView {
	v := worksetEntryView{
		Index:     r.Index,
		FactID:    r.Entry.FactID,
		WorksetID: r.Entry.WorksetID,
		FactState: r.State,
		Phase:     string(r.Entry.Phase),
		PhaseBy:   r.Entry.PhaseBy,
		PhaseAt:   formatWorksetTime(r.Entry.PhaseAt),
		Attempts:  r.Entry.Attempts,
		Priority:  r.Entry.Priority,
		Note:      r.Entry.Note,
	}
	if r.Entry.EffectiveKind() == model.KindWorkset {
		v.Kind = string(model.KindWorkset)
	}
	if r.Entry.LeaseUntil != nil {
		v.LeaseUntil = formatWorksetTime(*r.Entry.LeaseUntil)
	}
	return v
}

func worksetJournalViews(entries []model.WorksetJournalEntry) []worksetJournalView {
	if len(entries) == 0 {
		return nil
	}
	out := make([]worksetJournalView, 0, len(entries))
	for _, e := range entries {
		out = append(out, worksetJournalView{
			Op:       e.Op,
			Takeover: e.Takeover,
			FactID:   e.FactID,
			From:     string(e.From),
			To:       string(e.To),
			Note:     e.Note,
			By:       e.By,
			At:       formatWorksetTime(e.At),
		})
	}
	return out
}

func worksetCursorViewOf(ws *model.Workset, author, host string) *worksetCursorView {
	key := model.CursorKey(author, host)
	cur, ok := ws.Cursors[key]
	if !ok {
		return nil
	}
	return &worksetCursorView{Key: key, At: cur.At, UpdatedAt: formatWorksetTime(cur.UpdatedAt)}
}

// worksetCursorIdentityFromInput resolves the cursor key halves for the MCP
// edge: explicit input wins, normalized like a config label so a control
// character cannot forge the rendered key.
func worksetCursorIdentityFromInput(labels client.AuthorInfo, authorOverride, hostOverride string) (string, string, error) {
	author := labels.Author
	if strings.TrimSpace(authorOverride) != "" {
		a, err := config.NormalizeLabel(authorOverride)
		if err != nil {
			return "", "", fmt.Errorf("author: %w", err)
		}
		author = a
	}
	host := labels.Host
	if strings.TrimSpace(hostOverride) != "" {
		h, err := config.NormalizeLabel(hostOverride)
		if err != nil {
			return "", "", fmt.Errorf("host: %w", err)
		}
		host = h
	}
	return author, host, nil
}

// formatWorksetTime renders a workset timestamp; the zero time is omitted so a
// pre-field document does not answer "0001-01-01".
func formatWorksetTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// registerWorksetTools registers the nine velruna_workset_* tools. It is called
// from runMCPServer (cmd/mcp.go) next to the other AddTool blocks.
func registerWorksetTools(srv *mcp.Server, s *mcpServer) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_create",
		Description: "Create a named workset: a shared ordered queue of fact references " +
			"with a per-entry phase. The name is a slug (1..64 chars: a-z, 0-9, '_'); " +
			"names are globally unique and a project label (default global) groups them " +
			"for listing. Use velruna_workset_add to fill the queue.",
	}, s.worksetCreate)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_list",
		Description: "List worksets, optionally limited to one project label. Each row " +
			"carries name, project, aliases, entry count, version and updated_at — enough " +
			"to pick the queue; velruna_workset_show reads the entries.",
	}, s.worksetList)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_show",
		Description: "Show a workset's entries with fact_state (verified|obsolete|missing|unknown), " +
			"phase, phase owner and phase age. Filters apply in order: phase/live_only " +
			"first, then 1-based after/before positions in the filtered view (both " +
			"exclusive), then limit (default 50, cap 200). live_only keeps only verified " +
			"facts. The answer also carries the in_progress presence (author@host@index), " +
			"every reader's cursor positions (author@host@index, newest first), " +
			"self_verified done entries (only with journal>0, when the loaded rows prove " +
			"the same author tested and closed them), and the newest journal entries when " +
			"journal>0. Presence and cursors describe the whole workset, not the filtered " +
			"window. A limit cut is reported as truncated_entries plus a hint.",
	}, s.worksetShow)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_add",
		Description: "Add one or more fact ids and/or nested workset references to a workset. " +
			"The initial phase defaults to todo; done is accepted for reference entries (work " +
			"already finished). Duplicate references in one call are collapsed. worksets " +
			"resolves each name to its stable id; a reference that would close a cycle is " +
			"refused (v2). priority orders the queue for velruna_workset_next.",
	}, s.worksetAdd)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_remove",
		Description: "Remove one or more fact ids from a workset. Removing an entry drops " +
			"its phase and claim; the change is journaled.",
	}, s.worksetRemove)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_phase",
		Description: "Move workset entries to another phase. The phase matrix and the " +
			"ownership lock are enforced: done is reachable only through testing, failed is " +
			"reachable from in_progress/blocked and reopens only through todo/in_progress, " +
			"and an in_progress/blocked claim held by another author is broken only by " +
			"takeover, by moving the entry to todo, or by staleness (workset_takeover_seconds). " +
			"note is the journaled reason; priority rewrites the next-queue order.",
	}, s.worksetPhase)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_rename",
		Description: "Rename a workset. The old slug remains resolvable as an alias, so " +
			"another agent's saved handle keeps working; entries and cursors are kept.",
	}, s.worksetRename)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_delete",
		Description: "Delete a workset and its cursors. DESTRUCTIVE and shared: every reader " +
			"of the queue loses it and there is no undo. MCP has no interactive prompt: pass " +
			"confirm=true only after showing the name to the user; without it the call is refused.",
	}, s.worksetDelete)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_cursor",
		Description: "Read or move this reader's cursor (key author@host). With neither at " +
			"nor clear it only reads the current position. A cursor is navigation state, " +
			"not a journaled change: movers do not append to the workset journal. author and " +
			"host are stored identity: the secret guard refuses a credential-like label.",
	}, s.worksetCursor)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "velruna_workset_next",
		Description: "Claim the next queue entry atomically: the highest priority, then the " +
			"oldest added_at, moved to in_progress owned by author@host. A CAS conflict " +
			"re-reads and retries, so two concurrent callers never win the same entry. An " +
			"empty queue returns queue_empty=true with a hint (not an error). takeover extends " +
			"the candidates to in_progress/blocked rows when no todo row remains.",
	}, s.worksetNext)
}
