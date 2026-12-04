package cmd

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/model"
)

// TestWorksetCreateRejectsReservedProject pins the reserved @ namespace for
// worksets on the real CLI: a workset project is not a fact category, so even
// @rules is refused.
func TestWorksetCreateRejectsReservedProject(t *testing.T) {
	for _, project := range []string{"@foo", "@rules"} {
		out, code := runCLISubprocess(t, "http://127.0.0.1:9", "workset", "create", "x", "--project", project)
		if code != 1 {
			t.Fatalf("workset create --project %s exited %d, want 1; output: %s", project, code, out)
		}
		if !strings.Contains(out, "reserved") {
			t.Errorf("workset create --project %s output does not name the reserved label: %s", project, out)
		}
	}
}

func wsTestEntry(id string, phase model.Phase) model.Entry {
	return model.Entry{FactID: id, Phase: phase}
}

// The window contract: phase and live filters run FIRST, so the positions
// --after/--before name are positions in the filtered view, not in the raw
// workset. This test pins that order (and would fail if the index were taken
// from the unfiltered list).
func TestWorksetWindowFiltersBeforeWindow(t *testing.T) {
	entries := []model.Entry{
		wsTestEntry("e1", model.PhaseTodo),
		wsTestEntry("e2", model.PhaseInProgress),
		wsTestEntry("e3", model.PhaseInProgress),
		wsTestEntry("e4", model.PhaseTesting),
		wsTestEntry("e5", model.PhaseInProgress),
		wsTestEntry("e6", model.PhaseInProgress),
	}
	states := map[string]string{
		"e1": worksetStateVerified,
		"e2": worksetStateVerified,
		"e3": worksetStateObsolete,
		"e4": worksetStateVerified,
		"e5": worksetStateMissing,
		"e6": worksetStateVerified,
	}
	// in_progress = e2,e3,e5,e6; live-only drops e3 (obsolete) and e5 (missing).
	rows := worksetWindow(entries, states, []model.Phase{model.PhaseInProgress}, true, 0, 0, 0)
	if len(rows) != 2 || rows[0].Entry.FactID != "e2" || rows[1].Entry.FactID != "e6" {
		t.Fatalf("filters = %v, want [e2 e6]", rowIDs(rows))
	}
	if rows[0].Index != 1 || rows[1].Index != 2 {
		t.Fatalf("indices = %d,%d, want 1,2 (assigned after filtering)", rows[0].Index, rows[1].Index)
	}

	// --after is exclusive on the filtered index: e2 (1) goes, e6 (2) stays.
	rows = worksetWindow(entries, states, []model.Phase{model.PhaseInProgress}, true, 1, 0, 0)
	if len(rows) != 1 || rows[0].Entry.FactID != "e6" || rows[0].Index != 2 {
		t.Fatalf("after=1 = %v, want [e6@2]", rowIDs(rows))
	}
	// --before is exclusive too.
	rows = worksetWindow(entries, states, []model.Phase{model.PhaseInProgress}, true, 0, 2, 0)
	if len(rows) != 1 || rows[0].Entry.FactID != "e2" || rows[0].Index != 1 {
		t.Fatalf("before=2 = %v, want [e2@1]", rowIDs(rows))
	}
	// --limit is applied last.
	rows = worksetWindow(entries, states, []model.Phase{model.PhaseInProgress}, true, 0, 0, 1)
	if len(rows) != 1 || rows[0].Entry.FactID != "e2" {
		t.Fatalf("limit=1 = %v, want [e2]", rowIDs(rows))
	}
}

func TestWorksetWindowWithoutFiltersKeepsOrderAndIndexes(t *testing.T) {
	entries := []model.Entry{
		wsTestEntry("a", model.PhaseTodo),
		wsTestEntry("b", model.PhaseDone),
	}
	rows := worksetWindow(entries, nil, nil, false, 0, 0, 0)
	if len(rows) != 2 || rows[0].Index != 1 || rows[1].Index != 2 {
		t.Fatalf("rows = %+v, want two entries indexed 1,2", rows)
	}
	// A missing state answer must render as unknown, never as verified.
	if rows[0].State != worksetStateUnknown {
		t.Fatalf("state = %q, want %q for an absent state", rows[0].State, worksetStateUnknown)
	}
}

func rowIDs(rows []worksetRow) []string {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.Entry.FactID
	}
	return ids
}

func TestWorksetLimit(t *testing.T) {
	cases := []struct {
		in      int
		want    int
		wantErr bool
	}{
		{in: 0, want: worksetDefaultLimit},
		{in: 1, want: 1},
		{in: worksetMaxLimit, want: worksetMaxLimit},
		{in: worksetMaxLimit + 100, want: worksetMaxLimit},
		{in: -1, wantErr: true},
	}
	for _, tc := range cases {
		got, err := worksetLimit(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("worksetLimit(%d): want error, got %d", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("worksetLimit(%d): unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("worksetLimit(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestWorksetJournalCount(t *testing.T) {
	if got, err := worksetJournalCount(0); err != nil || got != 0 {
		t.Fatalf("worksetJournalCount(0) = %d, %v; want 0, nil", got, err)
	}
	if got, err := worksetJournalCount(500); err != nil || got != worksetMaxLimit {
		t.Fatalf("worksetJournalCount(500) = %d, %v; want %d, nil", got, err, worksetMaxLimit)
	}
	if _, err := worksetJournalCount(-1); err == nil {
		t.Fatal("worksetJournalCount(-1): want error")
	}
}

func TestParsePhaseList(t *testing.T) {
	got, err := parsePhaseList("todo, in_progress")
	if err != nil {
		t.Fatalf("parsePhaseList: %v", err)
	}
	if len(got) != 2 || got[0] != model.PhaseTodo || got[1] != model.PhaseInProgress {
		t.Fatalf("parsePhaseList = %v, want [todo in_progress]", got)
	}
	// Duplicates collapse, order is preserved.
	got, err = parsePhaseList("todo, todo , blocked")
	if err != nil {
		t.Fatalf("parsePhaseList: %v", err)
	}
	if len(got) != 2 || got[0] != model.PhaseTodo || got[1] != model.PhaseBlocked {
		t.Fatalf("parsePhaseList dedupe = %v, want [todo blocked]", got)
	}
	if got, err := parsePhaseList("  "); err != nil || got != nil {
		t.Fatalf("parsePhaseList(blank) = %v, %v; want nil, nil", got, err)
	}
	if _, err := parsePhaseList("todo,nope"); err == nil {
		t.Fatal("parsePhaseList with an unknown phase: want error")
	}
}

func TestNormalizePhases(t *testing.T) {
	got, err := normalizePhases([]string{" Testing ", "testing"})
	if err != nil {
		t.Fatalf("normalizePhases: %v", err)
	}
	if len(got) != 1 || got[0] != model.PhaseTesting {
		t.Fatalf("normalizePhases = %v, want [testing]", got)
	}
	if _, err := normalizePhases([]string{"nope"}); err == nil {
		t.Fatal("normalizePhases with an unknown phase: want error")
	}
}

func TestParsePhaseValue(t *testing.T) {
	p, err := parsePhaseValue(" In_Progress ")
	if err != nil || p != model.PhaseInProgress {
		t.Fatalf("parsePhaseValue = %q, %v; want in_progress, nil", p, err)
	}
	if p, err := parsePhaseValue(""); err != nil || p != "" {
		t.Fatalf("parsePhaseValue(empty) = %q, %v; want empty, nil", p, err)
	}
	if _, err := parsePhaseValue("working"); err == nil {
		t.Fatal("parsePhaseValue(working): want error")
	}
}

func TestWorksetPresence(t *testing.T) {
	rows := []worksetRow{
		{Index: 3, Entry: model.Entry{Phase: model.PhaseInProgress, PhaseBy: "alice"}},
		{Index: 7, Entry: model.Entry{Phase: model.PhaseInProgress, PhaseBy: "bob"}},
		{Index: 1, Entry: model.Entry{Phase: model.PhaseTodo, PhaseBy: "carol"}},
	}
	got := worksetPresence(rows, "box")
	want := "in_progress: alice@box@3, bob@box@7"
	if got != want {
		t.Fatalf("worksetPresence = %q, want %q", got, want)
	}
	if got := worksetPresence([]worksetRow{{Index: 1, Entry: model.Entry{Phase: model.PhaseTodo}}}, "box"); got != "" {
		t.Fatalf("worksetPresence with no in_progress = %q, want empty", got)
	}
}

func TestWorksetSelfVerified(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	done := model.Entry{FactID: "f1", Phase: model.PhaseDone, PhaseBy: "alice", PhaseAt: now}

	// Without the journal there is nothing to compare: no marker, never a
	// fallback that would call every done entry self-verified.
	if worksetSelfVerified(done, nil) {
		t.Fatal("no journal: self_verified must not be inferred")
	}
	sameAuthor := []model.WorksetJournalEntry{
		{FactID: "f1", To: model.PhaseTesting, By: "alice", At: now.Add(-time.Hour)},
	}
	if !worksetSelfVerified(done, sameAuthor) {
		t.Fatal("testing by the done author must mark self_verified")
	}
	otherAuthor := []model.WorksetJournalEntry{
		{FactID: "f1", To: model.PhaseTesting, By: "bob", At: now.Add(-time.Hour)},
	}
	if worksetSelfVerified(done, otherAuthor) {
		t.Fatal("testing by another author must not mark self_verified")
	}
	// A transition recorded after the done phase belongs to a later cycle and
	// proves nothing about who tested this done entry.
	laterCycle := []model.WorksetJournalEntry{
		{FactID: "f1", To: model.PhaseInProgress, By: "bob", At: now.Add(time.Hour)},
	}
	if worksetSelfVerified(done, laterCycle) {
		t.Fatal("a later cycle's transition must not be compared with this done entry")
	}
	// A small --journal window can miss the testing row: the entry is not
	// marked, because the loaded window does not contain the proof.
	unrelatedWindow := []model.WorksetJournalEntry{
		{FactID: "f2", To: model.PhaseTesting, By: "alice", At: now.Add(-time.Hour)},
	}
	if worksetSelfVerified(done, unrelatedWindow) {
		t.Fatal("a window without the entry's testing row must not mark self_verified")
	}
	if worksetSelfVerified(model.Entry{FactID: "f1", Phase: model.PhaseCancelled, PhaseBy: "alice"}, nil) {
		t.Fatal("only done entries can be self_verified")
	}
}

func TestWorksetCursorsLine(t *testing.T) {
	base := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	cursors := map[string]model.Cursor{
		"old@box": {At: 1, UpdatedAt: base.Add(-2 * time.Hour)},
		"new@box": {At: 9, UpdatedAt: base},
		"mid@box": {At: 4, UpdatedAt: base.Add(-time.Hour)},
	}
	got := worksetCursorsLine(cursors)
	want := "cursors: new@box@9, mid@box@4, old@box@1"
	if got != want {
		t.Fatalf("worksetCursorsLine = %q, want %q", got, want)
	}
	if got := worksetCursorsLine(nil); got != "" {
		t.Fatalf("empty cursors = %q, want empty", got)
	}
	// Ties break by key, so two identical reads render the same page.
	tie := map[string]model.Cursor{
		"b": {At: 2, UpdatedAt: base},
		"a": {At: 1, UpdatedAt: base},
	}
	if got := worksetCursorsLine(tie); got != "cursors: a@1, b@2" {
		t.Fatalf("tie order = %q, want a then b", got)
	}
}

// TestPrintWorksetPresenceFromAllEntries pins finding 9: the table may be
// filtered, but presence, cursors and self_verified describe the whole
// workset.
func TestPrintWorksetPresenceFromAllEntries(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	ws := &model.Workset{
		Name: "p2", Project: "p", Version: 2,
		Cursors: map[string]model.Cursor{"reader@box": {At: 2, UpdatedAt: now}},
		Entries: []model.Entry{
			{FactID: "f1", Phase: model.PhaseInProgress, PhaseBy: "alice", PhaseAt: now},
			{FactID: "f2", Phase: model.PhaseInProgress, PhaseBy: "bob", PhaseAt: now},
		},
	}
	allRows := worksetWindow(ws.Entries, nil, nil, false, 0, 0, 0)
	filtered := worksetWindow(ws.Entries, nil, []model.Phase{model.PhaseInProgress}, false, 0, 0, 1)
	var b strings.Builder
	if err := printWorkset(&b, ws, filtered, allRows, 0, "box", nil, false, now, time.Hour); err != nil {
		t.Fatalf("printWorkset: %v", err)
	}
	out := b.String()
	for _, want := range []string{"in_progress: alice@box@1, bob@box@2", "cursors: reader@box@2"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// The table itself stays filtered to one row.
	if strings.Contains(out, "f2 ") {
		t.Errorf("filtered table leaked the second entry:\n%s", out)
	}
}

func TestWorksetTableMarksStale(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	rows := []worksetRow{{
		Index: 1,
		Entry: model.Entry{
			FactID:  "f1",
			Phase:   model.PhaseInProgress,
			PhaseBy: "alice",
			PhaseAt: now.Add(-2 * time.Hour),
			Note:    "work",
		},
		State: worksetStateVerified,
	}}
	out := worksetTable(rows, now, time.Hour)
	for _, want := range []string{"fact_id", "state", "phase", "phase_by", "age", "f1", "verified", "in_progress", "alice", "(stale)", "work"} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}
}

func TestWorksetPhaseAge(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	at := func(h time.Time) model.Entry { return model.Entry{PhaseAt: h} }
	cases := []struct {
		name  string
		entry model.Entry
		want  string
	}{
		{"zero", model.Entry{}, "unknown"},
		{"seconds", at(now.Add(-30 * time.Second)), "<1m"},
		{"minutes", at(now.Add(-5 * time.Minute)), "5m"},
		{"hours", at(now.Add(-2 * time.Hour)), "2h"},
		{"days", at(now.Add(-72 * time.Hour)), "3d"},
	}
	for _, tc := range cases {
		if got := worksetPhaseAge(tc.entry, now, 365*24*time.Hour); got != tc.want {
			t.Errorf("%s: worksetPhaseAge = %q, want %q", tc.name, got, tc.want)
		}
	}
	stale := now.Add(-2 * time.Hour)
	if got := worksetPhaseAge(at(stale), now, time.Hour); got != "2h (stale)" {
		t.Errorf("stale age = %q, want %q", got, "2h (stale)")
	}
	// A future timestamp (clock skew) is never stale and never negative.
	future := now.Add(time.Hour)
	if got := worksetPhaseAge(at(future), now, time.Hour); got != "<1m" {
		t.Errorf("future age = %q, want <1m", got)
	}
	// A live lease keeps an old phase from reading as stale.
	liveLease := now.Add(30 * time.Minute)
	if got := worksetPhaseAge(model.Entry{PhaseAt: stale, LeaseUntil: &liveLease}, now, time.Hour); got != "2h" {
		t.Errorf("leased age = %q, want 2h (no stale marker)", got)
	}
	// A lease is stale once now > lease_until (one window, not two): a claim
	// entered 2h ago whose 1h lease expired 30m ago is already stale, even
	// though the phase clock alone would not be past the window a second time.
	deadline := now.Add(-30 * time.Minute)
	if got := worksetPhaseAge(model.Entry{PhaseAt: stale, LeaseUntil: &deadline}, now, time.Hour); got != "2h (stale)" {
		t.Errorf("expired lease age = %q, want 2h (stale)", got)
	}
}

func TestWorksetJournalBlock(t *testing.T) {
	if got := worksetJournalBlock(nil); got != "journal: none\n" {
		t.Fatalf("empty journal = %q", got)
	}
	out := worksetJournalBlock([]model.WorksetJournalEntry{{
		Op:       "takeover",
		Takeover: "explicit",
		FactID:   "f1",
		From:     model.PhaseTodo,
		To:       model.PhaseInProgress,
		Note:     "start",
		By:       "alice",
		At:       time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC),
	}})
	for _, want := range []string{"journal (newest first)", "takeover", "takeover=explicit", "f1", "todo→in_progress", "by=alice", "note=start"} {
		if !strings.Contains(out, want) {
			t.Errorf("journal block missing %q:\n%s", want, out)
		}
	}
}

func TestWorksetSummary(t *testing.T) {
	ws := &model.Workset{
		Name:    "p2",
		Project: "global",
		Version: 3,
		Entries: []model.Entry{wsTestEntry("a", model.PhaseTodo), wsTestEntry("b", model.PhaseDone)},
		Aliases: []string{"old"},
	}
	out := worksetSummary(ws)
	for _, want := range []string{"workset: p2", "project: global", "version: 3", "entries: 2", "aliases: old"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q: %s", want, out)
		}
	}
}

func TestRequireDeleteConfirm(t *testing.T) {
	if err := requireDeleteConfirm("p2", true); err != nil {
		t.Fatalf("requireDeleteConfirm(yes) = %v, want nil", err)
	}
	err := requireDeleteConfirm("p2", false)
	if err == nil {
		t.Fatal("requireDeleteConfirm(no): want error")
	}
	if !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("refusal must name --yes, got: %v", err)
	}
}

func TestWorksetCursorArgsFor(t *testing.T) {
	if got, err := worksetCursorArgsFor(nil, false); err != nil || got.Mutate {
		t.Fatalf("read-only = %+v, %v; want no mutation", got, err)
	}
	zero := 0
	if got, err := worksetCursorArgsFor(&zero, false); err != nil || !got.Mutate || got.At != 0 {
		t.Fatalf("at=0 = %+v, %v; want mutate at 0", got, err)
	}
	three := 3
	if got, err := worksetCursorArgsFor(&three, false); err != nil || !got.Mutate || got.At != 3 {
		t.Fatalf("at=3 = %+v, %v; want mutate at 3", got, err)
	}
	if _, err := worksetCursorArgsFor(&three, true); err == nil {
		t.Fatal("at + clear: want error")
	}
	neg := -1
	if _, err := worksetCursorArgsFor(&neg, false); err == nil {
		t.Fatal("at=-1: want error")
	}
	if got, err := worksetCursorArgsFor(nil, true); err != nil || !got.Mutate || !got.Clear {
		t.Fatalf("clear = %+v, %v; want clear mutation", got, err)
	}
}

func TestWorksetCursorIdentity(t *testing.T) {
	author, host, err := worksetCursorIdentity("alice", "box", "", "")
	if err != nil || author != "alice" || host != "box" {
		t.Fatalf("defaults = %q,%q,%v; want alice,box,nil", author, host, err)
	}
	author, host, err = worksetCursorIdentity("alice", "box", " bob ", " rack1 ")
	if err != nil || author != "bob" || host != "rack1" {
		t.Fatalf("overrides = %q,%q,%v; want bob,rack1,nil", author, host, err)
	}
	if _, _, err := worksetCursorIdentity("alice", "box", "  ", ""); err != nil {
		t.Fatalf("blank override must be ignored, got %v", err)
	}
	if _, _, err := worksetCursorIdentity("alice", "box", "\x00", ""); err == nil {
		t.Fatal("a label that is blank after sanitizing: want error")
	}
}

func TestNormalizeFactIDs(t *testing.T) {
	got, err := normalizeFactIDs([]string{" a ", "b", "a"})
	if err != nil {
		t.Fatalf("normalizeFactIDs: %v", err)
	}
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("normalizeFactIDs = %v, want [a b]", got)
	}
	if _, err := normalizeFactIDs([]string{"a", " "}); err == nil {
		t.Fatal("an empty id: want error")
	}
	if _, err := normalizeFactIDs(nil); err == nil {
		t.Fatal("no ids: want error")
	}
}

// TestWorksetStateScope pins the state-read window: a non-live show fetches
// states for the entries it will actually render (after/before/limit), while
// live-only must see every phase-surviving entry because the live filter runs
// before the positional window.
func TestWorksetStateScope(t *testing.T) {
	entries := []model.Entry{
		wsTestEntry("e1", model.PhaseTodo),
		wsTestEntry("e2", model.PhaseInProgress),
		wsTestEntry("e3", model.PhaseInProgress),
		wsTestEntry("e4", model.PhaseInProgress),
		wsTestEntry("e5", model.PhaseTodo),
	}

	// Positions are 1-based over the phase-filtered view: e1..e5 with no phase
	// filter. --after 2 --limit 2 renders e3,e4 and scopes the state read to them.
	got := worksetStateScope(entries, nil, false, 2, 0, 2)
	if want := []string{"e3", "e4"}; !equalIDs(got, want) {
		t.Errorf("non-live scope = %v, want %v", entryIDs(got), want)
	}

	// --before is exclusive too, and the phase filter applies first.
	got = worksetStateScope(entries, []model.Phase{model.PhaseInProgress}, false, 0, 3, 0)
	if want := []string{"e2", "e3"}; !equalIDs(got, want) {
		t.Errorf("phased scope = %v, want %v", entryIDs(got), want)
	}

	// live-only ignores the positional window at scope time: the surviving
	// positions cannot be known before the states are read.
	got = worksetStateScope(entries, []model.Phase{model.PhaseInProgress}, true, 2, 0, 1)
	if want := []string{"e2", "e3", "e4"}; !equalIDs(got, want) {
		t.Errorf("live-only scope = %v, want %v", entryIDs(got), want)
	}
}

func entryIDs(entries []model.Entry) []string {
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.FactID
	}
	return ids
}

func equalIDs(entries []model.Entry, want []string) bool {
	got := entryIDs(entries)
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestWorksetCheckExitCodes pins the exit contract on the real process: a
// report with findings exits 2, a check that could not run (unknown workset)
// exits 1, and a clean walk exits 0. The split matters because a store outage
// must never read as "dirty" or "clean".
func TestWorksetCheckExitCodes(t *testing.T) {
	const wsIndex = "velruna-worksets"
	startFake := func(t *testing.T, modes ...string) string {
		t.Helper()
		mode := "dirty"
		if len(modes) > 0 {
			mode = modes[0]
		}
		doc := `{"id":"ws-1","name":"a","project":"p","version":1,"entries":[]}`
		if mode == "dirty" {
			doc = `{"id":"ws-1","name":"a","project":"p","version":1,"entries":[` +
				`{"fact_id":"f1","phase":"todo"},{"fact_id":"f1","phase":"todo"}]}`
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodHead:
				w.WriteHeader(http.StatusOK)
			case r.URL.Path == "/_security/authinfo":
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"status":404}`)
			case strings.HasPrefix(r.URL.Path, "/_ingest/pipeline/"):
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"status":404}`)
					return
				}
				_, _ = io.WriteString(w, `{"acknowledged":true}`)
			case r.URL.Path == "/"+wsIndex+"/_mapping":
				_, _ = io.WriteString(w, `{"velruna-worksets":{"mappings":{"_meta":{"velruna_worksets_schema":2}}}}`)
			case strings.HasSuffix(r.URL.Path, "/_mapping"):
				_, _ = io.WriteString(w, `{}`)
			case r.Method == http.MethodPost && r.URL.Path == "/"+wsIndex+"/_search":
				if mode == "missing" {
					_, _ = io.WriteString(w, `{"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`)
					return
				}
				_, _ = io.WriteString(w, `{"hits":{"total":{"value":1,"relation":"eq"},"hits":[{"_index":"`+wsIndex+`","_id":"ws-1","_source":{"id":"ws-1"}}]}}`)
			case r.Method == http.MethodGet && r.URL.Path == "/"+wsIndex+"/_doc/ws-1":
				_, _ = io.WriteString(w, `{"_index":"`+wsIndex+`","_id":"ws-1","_seq_no":1,"_primary_term":1,"found":true,"_source":`+doc+`}`)
			case r.Method == http.MethodPost && r.URL.Path == "/velruna/_search":
				_, _ = io.WriteString(w, `{"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`)
			default:
				_, _ = io.WriteString(w, `{}`)
			}
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}

	t.Run("findings exit 2", func(t *testing.T) {
		out, code := runCLISubprocess(t, startFake(t), "workset", "check", "a")
		if code != 2 {
			t.Fatalf("check with findings exited %d, want 2; output: %s", code, out)
		}
		if !strings.Contains(out, "findings:") {
			t.Errorf("output does not carry the report: %s", out)
		}
	})

	t.Run("unknown workset exits 1", func(t *testing.T) {
		out, code := runCLISubprocess(t, startFake(t, "missing"), "workset", "check", "a")
		if code != 1 {
			t.Fatalf("check on an unknown workset exited %d, want 1; output: %s", code, out)
		}
	})

	t.Run("clean exits 0", func(t *testing.T) {
		out, code := runCLISubprocess(t, startFake(t, "clean"), "workset", "check", "a")
		if code != 0 {
			t.Fatalf("clean check exited %d, want 0; output: %s", code, out)
		}
	})
}

func TestWorksetCheckText(t *testing.T) {
	out := worksetCheckText(&client.WorksetCheckReport{Worksets: 2, Entries: 4, Findings: []client.WorksetCheckFinding{
		{Kind: "dangling_workset", Parent: "a", Ref: "ws-9", Chain: []string{"a", "b"}, Detail: "gone"},
	}})
	for _, want := range []string{"checked: 2 worksets, 4 entries", "findings: 1", "dangling_workset", "parent=a", "ref=ws-9", "chain=a -> b"} {
		if !strings.Contains(out, want) {
			t.Errorf("check text missing %q:\n%s", want, out)
		}
	}
	if clean := worksetCheckText(&client.WorksetCheckReport{Worksets: 1}); !strings.Contains(clean, "clean:") {
		t.Errorf("clean text missing the clean line: %q", clean)
	}
}

func TestWorksetExpandDepth(t *testing.T) {
	cases := []struct {
		depth  int
		expand bool
		want   int
		wantOK bool
	}{
		{depth: 0, expand: false, want: 0, wantOK: true},
		{depth: 0, expand: true, want: 1, wantOK: true},
		{depth: 3, expand: true, want: 3, wantOK: true},
		{depth: 99, expand: true, want: 5, wantOK: true},
		{depth: -1, expand: true, wantOK: false},
	}
	for _, tc := range cases {
		got, err := worksetExpandDepth(tc.depth, tc.expand)
		if !tc.wantOK {
			if err == nil {
				t.Errorf("depth=%d expand=%v: want error", tc.depth, tc.expand)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("depth=%d expand=%v = %d, %v; want %d, nil", tc.depth, tc.expand, got, err, tc.want)
		}
	}
}

// TestPrintWorksetExpansionDepthAndVisits pins the show --expand walk: depth
// bounds the levels, a shared/cyclic child is shown once, and with-facts lists
// the child's references.
func TestPrintWorksetExpansionDepthAndVisits(t *testing.T) {
	root := &model.Workset{ID: "root", Name: "root", Project: "p", Entries: []model.Entry{
		{Kind: model.KindWorkset, WorksetID: "b"},
		{Kind: model.KindWorkset, WorksetID: "c"},
	}}
	docs := map[string]*model.Workset{
		"root": root,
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

	var one strings.Builder
	if err := printWorksetExpansion(&one, root, 1, false, load); err != nil {
		t.Fatalf("depth 1: %v", err)
	}
	if !strings.Contains(one.String(), "child: b") || !strings.Contains(one.String(), "child: c") {
		t.Errorf("depth 1 missing direct children:\n%s", one.String())
	}
	if strings.Contains(one.String(), "child: d") {
		t.Errorf("depth 1 leaked a grandchild:\n%s", one.String())
	}

	var two strings.Builder
	if err := printWorksetExpansion(&two, root, 2, true, load); err != nil {
		t.Fatalf("depth 2: %v", err)
	}
	out := two.String()
	if strings.Count(out, "child: d  project") != 1 {
		t.Errorf("shared grandchild d must be shown once:\n%s", out)
	}
	if !strings.Contains(out, "already shown: cycle or shared child") {
		t.Errorf("cycle/visited marker missing:\n%s", out)
	}
	if !strings.Contains(out, "f1") {
		t.Errorf("with-facts did not list the child's fact:\n%s", out)
	}
	if !strings.Contains(out, "phases: todo=1") {
		t.Errorf("phase counters missing:\n%s", out)
	}
}

func TestWorksetPhaseCounts(t *testing.T) {
	got := worksetPhaseCounts([]model.Entry{
		{Phase: model.PhaseTodo}, {Phase: model.PhaseTodo}, {Phase: model.PhaseFailed},
	})
	if got != "todo=2 failed=1" {
		t.Errorf("worksetPhaseCounts = %q, want todo=2 failed=1", got)
	}
	if got := worksetPhaseCounts(nil); got != "none" {
		t.Errorf("empty counts = %q, want none", got)
	}
}

func TestWorksetRefLabel(t *testing.T) {
	if got := worksetRefLabel(model.Entry{FactID: "f1"}); got != "f1" {
		t.Errorf("fact label = %q, want f1", got)
	}
	if got := worksetRefLabel(model.Entry{Kind: model.KindWorkset, WorksetID: "ws-1"}); got != "workset:ws-1" {
		t.Errorf("workset label = %q, want workset:ws-1", got)
	}
}

// TestWorksetStateRefsOmitted pins the state-read cap: entries beyond
// worksetStateReadCap are not resolved, and the helper reports how many rows
// (by position) that leaves as unknown — the count the show path reports.
func TestWorksetStateRefsOmitted(t *testing.T) {
	entries := make([]model.Entry, worksetStateReadCap+10)
	for i := range entries {
		entries[i] = model.Entry{FactID: fmt.Sprintf("f%03d", i)}
	}
	factIDs, worksetIDs, omitted := worksetStateRefs(entries)
	if omitted != 10 {
		t.Fatalf("omitted = %d, want 10", omitted)
	}
	if len(factIDs) != worksetStateReadCap {
		t.Fatalf("factIDs = %d, want %d", len(factIDs), worksetStateReadCap)
	}
	if len(worksetIDs) != 0 {
		t.Fatalf("worksetIDs = %d, want 0", len(worksetIDs))
	}
}

// TestPrintWorksetSelfVerifiedGated pins that the self_verified line is emitted
// only when the journal was loaded: without --journal there is nothing to
// compare, so the line must not appear (and must not claim to).
func TestPrintWorksetSelfVerifiedGated(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	ws := &model.Workset{
		Name: "p2", Project: "p", Version: 1,
		Entries: []model.Entry{{FactID: "f1", Phase: model.PhaseDone, PhaseBy: "alice", PhaseAt: now}},
	}
	allRows := worksetWindow(ws.Entries, nil, nil, false, 0, 0, 0)
	journal := []model.WorksetJournalEntry{
		{FactID: "f1", To: model.PhaseTesting, By: "alice", At: now.Add(-time.Hour)},
	}
	var b strings.Builder
	if err := printWorkset(&b, ws, allRows, allRows, 0, "box", journal, false, now, time.Hour); err != nil {
		t.Fatalf("printWorkset (no journal): %v", err)
	}
	if strings.Contains(b.String(), "self_verified") {
		t.Errorf("self_verified must be gated on the journal:\n%s", b.String())
	}
	b.Reset()
	if err := printWorkset(&b, ws, allRows, allRows, 0, "box", journal, true, now, time.Hour); err != nil {
		t.Fatalf("printWorkset (journal): %v", err)
	}
	if !strings.Contains(b.String(), "self_verified: f1") {
		t.Errorf("self_verified must render with the journal:\n%s", b.String())
	}
}

// TestWorksetReadCommandsDoNotTouchSchema pins the read-only workset commands:
// check/list/show/cursor-read must not create the worksets index or upgrade its
// schema marker, or a read on a shared store would flip it to v2 and lock out
// older binaries.
func TestWorksetReadCommandsDoNotTouchSchema(t *testing.T) {
	const wsIndex = "velruna-worksets"
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case r.URL.Path == "/_security/authinfo":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"status":404}`)
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/_mapping"):
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodPost && r.URL.Path == "/"+wsIndex+"/_search":
			_, _ = io.WriteString(w, `{"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)

	out, code := runCLISubprocess(t, srv.URL, "workset", "list")
	if code != 0 {
		t.Fatalf("workset list exited %d; output: %s", code, out)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, r := range requests {
		if strings.Contains(r, "/"+wsIndex+"/_mapping") {
			t.Errorf("read command touched the worksets schema mapping: %s", r)
		}
		if strings.HasPrefix(r, "HEAD /"+wsIndex) {
			t.Errorf("read command checked or created the worksets index: %s", r)
		}
	}
}
