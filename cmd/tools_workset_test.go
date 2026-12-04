package cmd

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/model"
)

// The tool inputs are the MCP contract: an agent sends exactly these JSON keys.
// These tests pin the wiring (json tag names, array vs scalar, the optional
// cursor at) without a live server.
// TestWorksetCreateReservedProject pins the MCP edge: a workset project is a
// non-fact write, so every @ label (including @rules) is refused before the
// store client is even created.
func TestWorksetCreateReservedProject(t *testing.T) {
	s := &mcpServer{}
	for _, project := range []string{"@foo", "@rules"} {
		_, _, err := s.worksetCreate(context.Background(), nil, worksetCreateInput{Name: "x", Project: project})
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("worksetCreate(project=%q) err = %v, want the reserved-label refusal", project, err)
		}
	}
}

func TestWorksetShowInputUnmarshal(t *testing.T) {
	raw := `{"name":"p2","after":2,"before":9,"limit":10,"phase":["todo","in_progress"],"live_only":true,"journal":5}`
	var in worksetShowInput
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatalf("unmarshal worksetShowInput: %v", err)
	}
	if in.Name != "p2" || in.After != 2 || in.Before != 9 || in.Limit != 10 || !in.LiveOnly || in.Journal != 5 {
		t.Fatalf("scalar fields = %+v", in)
	}
	if len(in.Phase) != 2 || in.Phase[0] != "todo" || in.Phase[1] != "in_progress" {
		t.Fatalf("phase = %v, want [todo in_progress]", in.Phase)
	}
	phases, err := normalizePhases(in.Phase)
	if err != nil || len(phases) != 2 {
		t.Fatalf("normalizePhases(input) = %v, %v", phases, err)
	}
}

func TestWorksetAddInputJSONKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want []string
	}{
		{
			name: "add",
			in:   worksetAddInput{Name: "p2", FactIDs: []string{"a", "b"}, Phase: "todo"},
			want: []string{`"name":"p2"`, `"fact_ids":["a","b"]`, `"phase":"todo"`},
		},
		{
			name: "phase",
			in:   worksetPhaseInput{Name: "p2", FactIDs: []string{"c"}, To: "done", Takeover: true},
			want: []string{`"fact_ids":["c"]`, `"to":"done"`, `"takeover":true`},
		},
		{
			name: "rename",
			in:   worksetRenameInput{Name: "old", NewName: "new"},
			want: []string{`"new_name":"new"`},
		},
		{
			name: "delete",
			in:   worksetDeleteInput{Name: "p2", Confirm: true},
			want: []string{`"name":"p2"`},
		},
	} {
		b, err := json.Marshal(tc.in)
		if err != nil {
			t.Fatalf("%s: marshal: %v", tc.name, err)
		}
		for _, want := range tc.want {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s: %s missing %s", tc.name, b, want)
			}
		}
	}
}

// at is a pointer so "0" (a valid cursor position) is distinguishable from
// "absent" (read-only mode).
func TestWorksetCursorInputAtPointer(t *testing.T) {
	var withAt worksetCursorInput
	if err := json.Unmarshal([]byte(`{"name":"p2","at":0}`), &withAt); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if withAt.At == nil || *withAt.At != 0 {
		t.Fatalf("at = %v, want pointer to 0", withAt.At)
	}
	var withoutAt worksetCursorInput
	if err := json.Unmarshal([]byte(`{"name":"p2"}`), &withoutAt); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if withoutAt.At != nil {
		t.Fatalf("at = %v, want nil", withoutAt.At)
	}
}

func TestWorksetToolRejectsUnknownPhase(t *testing.T) {
	if _, _, _, err := worksetMutationArgs("op", "p2", []string{"a"}, "working", true); err == nil {
		t.Fatal("unknown phase: want an edge validation error")
	}
	// add defaults an omitted phase to todo
	_, ids, phase, err := worksetMutationArgs("op", "p2", []string{"a", "a"}, "", false)
	if err != nil {
		t.Fatalf("worksetMutationArgs(add): %v", err)
	}
	if len(ids) != 1 || ids[0] != "a" {
		t.Fatalf("ids = %v, want [a] (duplicates collapsed)", ids)
	}
	if phase != model.PhaseTodo {
		t.Fatalf("phase = %q, want todo", phase)
	}
	// phase requires a target
	if _, _, _, err := worksetMutationArgs("op", "p2", []string{"a"}, "", true); err == nil {
		t.Fatal("phase without to: want an error")
	}
	// the name is a slug, not free text
	if _, _, _, err := worksetMutationArgs("op", "p2 fixes", []string{"a"}, "todo", true); err == nil {
		t.Fatal("invalid slug: want an error")
	}
}

func TestWorksetToolOutputOmitsEmptyFields(t *testing.T) {
	b, err := json.Marshal(worksetOutput{Deleted: true, Name: "p2"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(b)
	for _, unwanted := range []string{`"workset"`, `"worksets"`, `"journal"`, `"cursor"`} {
		if strings.Contains(out, unwanted) {
			t.Errorf("delete answer must not carry %s: %s", unwanted, out)
		}
	}
	if !strings.Contains(out, `"deleted":true`) || !strings.Contains(out, `"name":"p2"`) {
		t.Errorf("delete answer = %s", out)
	}
}

// TestWorksetJournalViewCarriesTakeover pins the journal field that tells an
// explicit takeover from a stale one: op alone no longer has to encode it.
func TestWorksetJournalViewCarriesTakeover(t *testing.T) {
	views := worksetJournalViews([]model.WorksetJournalEntry{
		{Op: "takeover", Takeover: "explicit", FactID: "f1", To: model.PhaseInProgress, By: "bob"},
		{Op: "phase", Takeover: "stale", FactID: "f2", To: model.PhaseTesting, By: "carol"},
		{Op: "add", FactID: "f3", By: "alice"},
	})
	b, err := json.Marshal(views)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(b)
	for _, want := range []string{`"takeover":"explicit"`, `"takeover":"stale"`} {
		if !strings.Contains(out, want) {
			t.Errorf("journal views missing %s: %s", want, out)
		}
	}
	if views[2].Takeover != "" {
		t.Errorf("a plain add carries takeover=%q, want empty", views[2].Takeover)
	}
}

// TestWorksetCursorInputConfirmSecret: the cursor key is stored identity, so
// the input accepts the same per-call confirmation as the other writes.
func TestWorksetCursorInputConfirmSecret(t *testing.T) {
	var in worksetCursorInput
	if err := json.Unmarshal([]byte(`{"name":"p2","author":"alice","confirm_secret":true}`), &in); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !in.ConfirmSecret {
		t.Fatal("confirm_secret did not parse")
	}
}

// TestWorksetNextAndNestingInputs pins the v2 input keys: next's takeover, the
// add worksets/priority fields, show's expand/depth/with_facts.
func TestWorksetNextAndNestingInputs(t *testing.T) {
	var next worksetNextInput
	if err := json.Unmarshal([]byte(`{"name":"p2","takeover":true}`), &next); err != nil {
		t.Fatalf("unmarshal next: %v", err)
	}
	if next.Name != "p2" || !next.Takeover {
		t.Fatalf("next input = %+v", next)
	}

	var add worksetAddInput
	if err := json.Unmarshal([]byte(`{"name":"p2","worksets":["child"],"priority":4}`), &add); err != nil {
		t.Fatalf("unmarshal add: %v", err)
	}
	if len(add.Worksets) != 1 || add.Worksets[0] != "child" || add.Priority == nil || *add.Priority != 4 {
		t.Fatalf("add input = %+v (priority=%v)", add, add.Priority)
	}

	var show worksetShowInput
	if err := json.Unmarshal([]byte(`{"name":"p2","expand":true,"depth":3,"with_facts":true}`), &show); err != nil {
		t.Fatalf("unmarshal show: %v", err)
	}
	if !show.Expand || show.Depth != 3 || !show.WithFacts {
		t.Fatalf("show input = %+v", show)
	}
}

// TestWorksetEntryViewCarriesKind pins the v2 entry shape: a nested reference
// renders kind=workset and workset_id, while a plain fact omits kind so a v1
// reader sees the old shape.
func TestWorksetEntryViewCarriesKind(t *testing.T) {
	views := worksetViewOf(&model.Workset{Name: "p2", Project: "p"}, []worksetRow{
		{Index: 1, Entry: model.Entry{FactID: "f1", Phase: model.PhaseTodo}, State: "verified"},
		{Index: 2, Entry: model.Entry{Kind: model.KindWorkset, WorksetID: "ws-1", Phase: model.PhaseTodo, Priority: 3, Attempts: 2}, State: "verified"},
	}).Entries
	b, err := json.Marshal(views)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(b)
	if strings.Contains(out, `"fact_id":"f1","kind"`) {
		t.Errorf("a plain fact must omit kind: %s", out)
	}
	for _, want := range []string{`"kind":"workset"`, `"workset_id":"ws-1"`, `"priority":3`, `"attempts":2`} {
		if !strings.Contains(out, want) {
			t.Errorf("nested entry view missing %s: %s", want, out)
		}
	}
}

// TestExpandWorksetChildrenLevelParentAndCycles pins the expanded-child shape:
// every child carries level and parent_id so an agent can reconstruct the tree
// from the flat list, and a shared/cycle edge is kept as an already_shown
// marker instead of being silently dropped.
func TestExpandWorksetChildrenLevelParentAndCycles(t *testing.T) {
	docs := map[string]*model.Workset{
		"root": {ID: "root", Name: "root", Project: "p", Entries: []model.Entry{
			{Kind: model.KindWorkset, WorksetID: "b"},
			{Kind: model.KindWorkset, WorksetID: "c"},
		}},
		"b": {ID: "b", Name: "b", Project: "p", Entries: []model.Entry{
			{Kind: model.KindWorkset, WorksetID: "d"},
			{Kind: model.KindWorkset, WorksetID: "root"},
		}},
		"c": {ID: "c", Name: "c", Project: "p", Entries: []model.Entry{
			{Kind: model.KindWorkset, WorksetID: "d"},
		}},
		"d": {ID: "d", Name: "d", Project: "p", Entries: []model.Entry{
			{FactID: "f1", Phase: model.PhaseTodo},
		}},
	}
	load := func(id string) (*model.Workset, error) {
		if ws, ok := docs[id]; ok {
			return ws, nil
		}
		return nil, client.ErrWorksetNotFound
	}

	children, err := expandWorksetChildren(docs["root"], 2, false, load)
	if err != nil {
		t.Fatalf("expandWorksetChildren: %v", err)
	}
	byID := map[string][]worksetChildView{}
	for _, ch := range children {
		byID[ch.ID] = append(byID[ch.ID], ch)
	}
	if b := byID["b"]; len(b) != 1 || b[0].Level != 1 || b[0].ParentID != "root" || b[0].AlreadyShown {
		t.Errorf("b = %+v, want level 1 parent root", b)
	}
	if c := byID["c"]; len(c) != 1 || c[0].Level != 1 || c[0].ParentID != "root" || c[0].AlreadyShown {
		t.Errorf("c = %+v, want level 1 parent root", c)
	}
	ds := byID["d"]
	if len(ds) != 2 {
		t.Fatalf("d occurrences = %d, want 2 (one full, one already-shown)", len(ds))
	}
	if ds[0].Level != 2 || ds[0].ParentID != "b" || ds[0].AlreadyShown {
		t.Errorf("d[0] = %+v, want level 2 parent b not already-shown", ds[0])
	}
	if !ds[1].AlreadyShown || ds[1].ParentID != "c" || ds[1].Level != 2 {
		t.Errorf("d[1] = %+v, want already-shown from c at level 2", ds[1])
	}
	roots := byID["root"]
	if len(roots) != 1 || !roots[0].AlreadyShown || roots[0].Level != 2 || roots[0].ParentID != "b" {
		t.Errorf("root back-edge = %+v, want one already-shown marker at level 2 from b", roots)
	}
}
