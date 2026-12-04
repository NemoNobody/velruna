package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NemoNobody/velruna/internal/config"
	"github.com/NemoNobody/velruna/internal/model"
	"github.com/opensearch-project/opensearch-go/v4"
)

// TestIsReadOnlyClusterBlock pins the 403 classification: only a deliberate
// cluster block may be skipped by a read path, never an authorization failure.
func TestIsReadOnlyClusterBlock(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"cluster block (struct)", &opensearch.StructError{Status: http.StatusForbidden, Err: opensearch.Err{
			Type:   "cluster_block_exception",
			Reason: "index [velruna-worksets] blocked by: [FORBIDDEN/12/index read-only / allow delete (api)]",
		}}, true},
		{"security (struct)", &opensearch.StructError{Status: http.StatusForbidden, Err: opensearch.Err{
			Type:   "security_exception",
			Reason: "no permissions for [indices:admin/create]",
		}}, false},
		{"cluster block (string)", &opensearch.StringError{Status: http.StatusForbidden, Err: "cluster_block_exception: index read-only"}, true},
		{"security (string)", &opensearch.StringError{Status: http.StatusForbidden, Err: "security_exception: no permissions"}, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isReadOnlyClusterBlock(tc.err); got != tc.want {
				t.Errorf("isReadOnlyClusterBlock(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestReadOnlyBlockBody pins the status+body form of the same classification
// used when the schema-marker PUT is refused (the typed helper sees an error,
// this path has only the raw response).
func TestReadOnlyBlockBody(t *testing.T) {
	if !readOnlyBlockBody(`{"error":{"type":"cluster_block_exception","reason":"index is read-only"}}`) {
		t.Error("a cluster_block_exception body must classify as a read-only block")
	}
	if !readOnlyBlockBody(`{"error":{"reason":"blocked by: [FORBIDDEN/12/index read-only / allow delete (api)]"}}`) {
		t.Error("a read-only reason must classify as a read-only block")
	}
	if readOnlyBlockBody(`{"status":403,"error":{"type":"security_exception"}}`) {
		t.Error("an authorization refusal must not classify as a read-only block")
	}
}

// Workset tests run against the recordedRequest fake transport (cas_test.go /
// contract_test.go): no live OpenSearch. They pin the HTTP contract — which
// endpoints, which query params, which bodies — because that is where the CAS,
// read-after-write and journal-order bugs live.

const worksetTestIndex = "velruna-worksets"

// worksetTestConfig fills the config fields the workset paths read. NewClient
// itself only needs the password/URL the fake sets.
func worksetTestConfig(cfg *config.Config) {
	cfg.WorksetsIndexName = worksetTestIndex
	cfg.HistoryIndexPeriod = "month"
	cfg.WorksetTakeoverSeconds = 3600
	cfg.WorksetCursorTTLDays = 7
	cfg.Author = "tester"
}

// worksetPrelude answers the requests that surround every workset write: the
// author probe (the fake has no security plugin) and the per-process history
// index check (the index "already exists" here). ok=false means "not mine".
func worksetPrelude(r recordedRequest) (status int, body string, ok bool) {
	if r.Method == http.MethodGet && r.Path == "/_security/authinfo" {
		return http.StatusNotFound, `{"status":404,"error":"security plugin disabled"}`, true
	}
	if r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping" {
		// Most workset tests exercise v2 writes: the marker already matches.
		return http.StatusOK, `{"velruna-worksets":{"mappings":{"_meta":{"velruna_worksets_schema":2}}}}`, true
	}
	if strings.HasPrefix(r.Path, "/_ingest/pipeline/") {
		if r.Method == http.MethodGet {
			return http.StatusNotFound, `{"status":404,"error":"pipeline not found"}`, true
		}
		return http.StatusOK, `{"acknowledged":true}`, true
	}
	if strings.HasPrefix(r.Path, "/"+worksetTestIndex+"-history-") {
		if r.Method == http.MethodHead {
			return http.StatusOK, "", true
		}
		return http.StatusOK, `{"_index":"history","_id":"wj-1","result":"created"}`, true
	}
	return 0, "", false
}

// worksetSearchResponse renders a search page from whole documents (the _source
// is what readers decode; the top-level _id is what resolve uses).
func worksetSearchResponse(docs ...model.Workset) (int, string) {
	hits := make([]string, 0, len(docs))
	for _, ws := range docs {
		src, _ := json.Marshal(ws)
		hits = append(hits, fmt.Sprintf(`{"_index":%q,"_id":%q,"_source":%s}`, worksetTestIndex, ws.ID, src))
	}
	return http.StatusOK, fmt.Sprintf(
		`{"took":1,"hits":{"total":{"value":%d,"relation":"eq"},"hits":[%s]}}`,
		len(hits), strings.Join(hits, ","))
}

// worksetDocResponse renders a realtime GET with the version pair a CAS write
// must carry.
func worksetDocResponse(ws model.Workset, seqNo, primaryTerm int) (int, string) {
	src, _ := json.Marshal(ws)
	return http.StatusOK, fmt.Sprintf(
		`{"_index":%q,"_id":%q,"_version":2,"_seq_no":%d,"_primary_term":%d,"found":true,"_source":%s}`,
		worksetTestIndex, ws.ID, seqNo, primaryTerm, src)
}

// worksetStandardResponder serves one pre-write snapshot: resolve search → GET
// with seq 5/term 2 → PUT capture. writeStatus/writeBody is the CAS write's
// outcome (200 "updated", or a 409 conflict body).
func worksetStandardResponder(read model.Workset, capture *recordedRequest, writeStatus int, writeBody string) func(recordedRequest) (int, string) {
	return func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			return worksetSearchResponse(read)
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/"+read.ID:
			return worksetDocResponse(read, 5, 2)
		case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_doc/"+read.ID:
			if capture != nil {
				*capture = r
			}
			return writeStatus, writeBody
		}
		return http.StatusInternalServerError,
			`{"status":500,"error":"unexpected ` + r.Method + " " + r.Path + `"}`
	}
}

// worksetJournalRequests returns the workset journal appends (POST _doc into a
// period index; auto-id appends use POST).
func worksetJournalRequests(fake *fakeOpenSearch) []recordedRequest {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	var out []recordedRequest
	for _, r := range fake.requests {
		if r.Method == http.MethodPost &&
			strings.HasPrefix(r.Path, "/"+worksetTestIndex+"-history-") &&
			strings.Contains(r.Path, "/_doc") {
			out = append(out, r)
		}
	}
	return out
}

// mappingProps / mappingMeta keep the body-shape assertions readable.
func mappingProps(t *testing.T, body map[string]interface{}) map[string]interface{} {
	t.Helper()
	mappings, ok := body["mappings"].(map[string]interface{})
	if !ok {
		t.Fatalf("body has no mappings: %#v", body)
	}
	props, ok := mappings["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("mappings has no properties: %#v", mappings)
	}
	return props
}

func mappingMeta(t *testing.T, body map[string]interface{}) map[string]interface{} {
	t.Helper()
	mappings, ok := body["mappings"].(map[string]interface{})
	if !ok {
		t.Fatalf("body has no mappings: %#v", body)
	}
	meta, ok := mappings["_meta"].(map[string]interface{})
	if !ok {
		t.Fatalf("mappings has no _meta: %#v", mappings)
	}
	return meta
}

func fieldType(t *testing.T, props map[string]interface{}, name string) string {
	t.Helper()
	raw, ok := props[name]
	if !ok {
		t.Fatalf("mapping is missing field %q", name)
	}
	m, ok := raw.(map[string]interface{})
	if !ok {
		t.Fatalf("field %q is not an object: %#v", name, raw)
	}
	if t, ok := m["type"].(string); ok {
		return t
	}
	return ""
}

// TestWorksetIndexBodies pins both catalogs: every required field plus the two
// schema markers. The mappings are what make name/alias resolution and project
// filtering work at all (a dynamic mapping would index name as text and the
// exact term lookup would miss).
func TestWorksetIndexBodies(t *testing.T) {
	wsBody := buildWorksetsIndexBody(0)
	if got := mappingMeta(t, wsBody)["velruna_worksets_schema"]; got != 2 {
		t.Errorf("worksets _meta[velruna_worksets_schema] = %v, want 2", got)
	}
	props := mappingProps(t, wsBody)
	wantTypes := map[string]string{
		"id":         "keyword",
		"name":       "keyword",
		"aliases":    "keyword",
		"project":    "keyword",
		"created_at": "date",
		"updated_at": "date",
		"created_by": "keyword",
		"updated_by": "keyword",
		"version":    "long",
		"schema_v":   "integer",
		"entries":    "object",
		"cursors":    "object",
	}
	for name, want := range wantTypes {
		if got := fieldType(t, props, name); got != want {
			t.Errorf("worksets property %q type = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"entries", "cursors"} {
		m := props[name].(map[string]interface{})
		if enabled, ok := m["enabled"]; !ok || enabled != false {
			t.Errorf("worksets property %q must be enabled:false (stored-only), got %#v", name, m)
		}
	}

	histBody := buildWorksetsHistoryIndexBody(0, worksetTestIndex)
	if got := mappingMeta(t, histBody)["velruna_worksets_history_schema"]; got != 1 {
		t.Errorf("history _meta[velruna_worksets_history_schema] = %v, want 1", got)
	}
	settings, ok := histBody["settings"].(map[string]interface{})
	if !ok {
		t.Fatalf("history body has no settings: %#v", histBody)
	}
	if got := settings["index.default_pipeline"]; got != "velruna-worksets-journal-ts" {
		t.Errorf("history default_pipeline = %v, want velruna-worksets-journal-ts", got)
	}
	hprops := mappingProps(t, histBody)
	histTypes := map[string]string{
		"workset_id": "keyword",
		"workset":    "keyword",
		"op":         "keyword",
		"takeover":   "keyword",
		"fact_id":    "keyword",
		"from":       "keyword",
		"to":         "keyword",
		"by":         "keyword",
		"at":         "date",
		"ingest_at":  "date",
		"note":       "text",
	}
	for name, want := range histTypes {
		if got := fieldType(t, hprops, name); got != want {
			t.Errorf("history property %q type = %q, want %q", name, got, want)
		}
	}
}

// TestWorksetResolveSearchAndListFilter pins the two read bodies: resolution is
// a bool-should over name OR aliases (a normalized term, not a text match), and
// a project listing filters with a term.
func TestWorksetResolveSearchAndListFilter(t *testing.T) {
	t.Run("resolve name or alias", func(t *testing.T) {
		doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p"}
		c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if code, body, ok := worksetPrelude(r); ok {
				return code, body
			}
			switch {
			case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
				return worksetSearchResponse(model.Workset{ID: "ws-1"})
			case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				return worksetDocResponse(doc, 1, 1)
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})

		got, err := c.GetWorkset(context.Background(), " P2 ")
		if err != nil {
			t.Fatalf("GetWorkset: %v", err)
		}
		if got.Name != "p2" {
			t.Errorf("name = %q, want p2", got.Name)
		}
		searches := fake.requestsFor(http.MethodPost, "/"+worksetTestIndex+"/_search")
		if len(searches) != 1 {
			t.Fatalf("search requests = %d, want 1", len(searches))
		}
		body := searches[0].Body
		for _, want := range []string{
			`"should"`,
			`"name":"p2"`,
			`"aliases":"p2"`,
			`"minimum_should_match":1`,
			`"sort"`,
			`"created_at"`,
			`"id"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("resolve body missing %s: %s", want, body)
			}
		}
	})

	t.Run("list project filter", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if code, body, ok := worksetPrelude(r); ok {
				return code, body
			}
			if r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search" {
				return worksetSearchResponse()
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})

		list, err := c.ListWorksets(context.Background(), "proj1")
		if err != nil {
			t.Fatalf("ListWorksets: %v", err)
		}
		if len(list) != 0 {
			t.Errorf("worksets = %d, want 0", len(list))
		}
		searches := fake.requestsFor(http.MethodPost, "/"+worksetTestIndex+"/_search")
		if len(searches) != 1 {
			t.Fatalf("search requests = %d, want 1", len(searches))
		}
		body := searches[0].Body
		if !strings.Contains(body, `"term":{"project":"proj1"}`) {
			t.Errorf("list body missing project term: %s", body)
		}
		if !strings.Contains(body, `"size":200`) {
			t.Errorf("list body missing size cap 200: %s", body)
		}
	})
}

// TestWorksetCASParams pins that a mutation carries the version pair from the
// read: without it a concurrent writer's change would be silently clobbered.
func TestWorksetCASParams(t *testing.T) {
	doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1}
	var put recordedRequest
	c, _ := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(doc, &put,
		http.StatusOK, `{"_index":"velruna-worksets","_id":"ws-1","result":"updated"}`))

	if _, err := c.SetCursor(context.Background(), "p2", CursorInput{Author: "reader", Host: "box", At: 3}); err != nil {
		t.Fatalf("SetCursor: %v", err)
	}
	if got := put.Query.Get("if_seq_no"); got != "5" {
		t.Errorf("if_seq_no = %q, want 5 (the version pair from the snapshot read)", got)
	}
	if got := put.Query.Get("if_primary_term"); got != "2" {
		t.Errorf("if_primary_term = %q, want 2", got)
	}
	if got := put.Query.Get("refresh"); got != "wait_for" {
		t.Errorf("refresh = %q, want wait_for", got)
	}
}

// TestWorksetConflictMaps: a 409 on the conditional write is a stale snapshot,
// not a generic store failure — callers retry via errors.Is.
func TestWorksetConflictMaps(t *testing.T) {
	doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1}
	c, fake := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(doc, nil,
		http.StatusConflict, casConflictBody))

	_, err := c.SetCursor(context.Background(), "p2", CursorInput{Author: "reader", Host: "box", At: 3})
	if !errors.Is(err, ErrWorksetConflict) {
		t.Fatalf("err = %v, want ErrWorksetConflict", err)
	}
	if len(worksetJournalRequests(fake)) != 0 {
		t.Error("a failed CAS wrote journal rows; nothing was applied")
	}
}

// TestWorksetAddIdempotent pins the add contract: an existing entry keeps its
// phase and owner, a new entry gets the default phase and the writer as its
// author, and exactly one journal row is written (per added fact).
func TestWorksetAddIdempotent(t *testing.T) {
	old := time.Now().UTC().Add(-time.Hour)
	doc := model.Workset{
		ID: "ws-1", Name: "p2", Project: "p", Version: 1,
		Entries: []model.Entry{{
			FactID: "f1", Phase: model.PhaseInProgress, PhaseBy: "alice",
			PhaseAt: old, AddedAt: old, AddedBy: "alice",
		}},
	}
	var put recordedRequest
	c, fake := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(doc, &put,
		http.StatusOK, `{"_index":"velruna-worksets","_id":"ws-1","result":"updated"}`))

	res, err := c.AddEntries(context.Background(), "p2", WorksetAdd{
		FactIDs: []string{"f1", "f2", "f2"},
		Note:    "queued",
	})
	if err != nil {
		t.Fatalf("AddEntries: %v", err)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("entries = %d, want 2 (f1 already present, f2 deduped)", len(res.Entries))
	}
	first := res.Entries[0]
	if first.FactID != "f1" || first.Phase != model.PhaseInProgress || first.PhaseBy != "alice" {
		t.Errorf("existing entry was overwritten: %#v", first)
	}
	added := res.Entries[1]
	if added.FactID != "f2" {
		t.Fatalf("added fact = %q, want f2", added.FactID)
	}
	if added.Phase != model.PhaseTodo {
		t.Errorf("default phase = %q, want todo", added.Phase)
	}
	if added.PhaseBy != "tester" || added.AddedBy != "tester" {
		t.Errorf("entry author = %q/%q, want tester/tester", added.PhaseBy, added.AddedBy)
	}
	if added.Note != "queued" {
		t.Errorf("note = %q, want queued", added.Note)
	}
	if added.AddedAt.IsZero() || added.PhaseAt.IsZero() {
		t.Error("entry timestamps are zero")
	}
	if time.Since(added.AddedAt) > time.Minute {
		t.Errorf("added_at = %s, not the write moment", added.AddedAt)
	}
	if got := put.Query.Get("if_seq_no"); got != "5" {
		t.Errorf("if_seq_no = %q, want 5", got)
	}

	journals := worksetJournalRequests(fake)
	if len(journals) != 1 {
		t.Fatalf("journal appends = %d, want 1 (one per added fact)", len(journals))
	}
	body := journals[0].Body
	for _, want := range []string{`"op":"add"`, `"fact_id":"f2"`, `"to":"todo"`, `"by":"tester"`} {
		if !strings.Contains(body, want) {
			t.Errorf("journal row missing %s: %s", want, body)
		}
	}
}

// TestWorksetSetPhases covers the ownership matrix end to end: a lock is
// diagnosed (not a generic refusal), release to todo is always allowed, an
// explicit takeover and a stale claim are both admitted, and a bad id in the
// batch leaves the document untouched.
func TestWorksetSetPhases(t *testing.T) {
	freshClaim := func() model.Workset {
		now := time.Now().UTC()
		return model.Workset{
			ID: "ws-1", Name: "p2", Project: "p", Version: 1,
			Entries: []model.Entry{{
				FactID: "f1", Phase: model.PhaseInProgress, PhaseBy: "alice",
				PhaseAt: now.Add(-time.Minute), AddedAt: now.Add(-time.Hour), AddedBy: "alice",
			}},
		}
	}
	staleClaim := func() model.Workset {
		ws := freshClaim()
		ws.Entries[0].PhaseAt = time.Now().UTC().Add(-2 * time.Hour)
		return ws
	}
	updatedBody := `{"_index":"velruna-worksets","_id":"ws-1","result":"updated"}`

	t.Run("lock refusal", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig,
			worksetStandardResponder(freshClaim(), nil, http.StatusOK, updatedBody))
		_, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
			FactIDs: []string{"f1"}, To: model.PhaseInProgress, By: "bob",
		})
		if !errors.Is(err, ErrWorksetLocked) {
			t.Fatalf("err = %v, want ErrWorksetLocked", err)
		}
		for _, want := range []string{"phase_by=", "phase_at=", "use --takeover or move to todo first"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("lock error missing %q: %v", want, err)
			}
		}
		if puts := fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_doc/ws-1"); len(puts) != 0 {
			t.Errorf("a refused transition wrote the document (%d PUTs)", len(puts))
		}
	})

	t.Run("release to todo is allowed", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig,
			worksetStandardResponder(freshClaim(), nil, http.StatusOK, updatedBody))
		res, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
			FactIDs: []string{"f1"}, To: model.PhaseTodo, By: "bob",
		})
		if err != nil {
			t.Fatalf("SetPhases to todo: %v", err)
		}
		if res.Entries[0].Phase != model.PhaseTodo || res.Entries[0].PhaseBy != "bob" {
			t.Errorf("entry = %#v, want todo owned by bob", res.Entries[0])
		}
		journals := worksetJournalRequests(fake)
		if len(journals) != 1 || !strings.Contains(journals[0].Body, `"op":"phase"`) {
			t.Errorf("journal = %v, want one op=phase row", journals)
		}
	})

	t.Run("explicit takeover is allowed and journaled as takeover", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig,
			worksetStandardResponder(freshClaim(), nil, http.StatusOK, updatedBody))
		res, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
			FactIDs: []string{"f1"}, To: model.PhaseInProgress, By: "bob", Takeover: true,
		})
		if err != nil {
			t.Fatalf("SetPhases with takeover: %v", err)
		}
		if res.Entries[0].PhaseBy != "bob" {
			t.Errorf("phase_by = %q, want bob", res.Entries[0].PhaseBy)
		}
		journals := worksetJournalRequests(fake)
		if len(journals) != 1 || !strings.Contains(journals[0].Body, `"op":"takeover"`) {
			t.Errorf("journal = %v, want one op=takeover row", journals)
		}
		if len(journals) == 1 && !strings.Contains(journals[0].Body, `"takeover":"explicit"`) {
			t.Errorf("journal row missing takeover=explicit: %s", journals[0].Body)
		}
	})

	t.Run("stale claim is allowed without a takeover", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig,
			worksetStandardResponder(staleClaim(), nil, http.StatusOK, updatedBody))
		if _, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
			FactIDs: []string{"f1"}, To: model.PhaseInProgress, By: "bob",
		}); err != nil {
			t.Fatalf("SetPhases over a stale claim: %v", err)
		}
		journals := worksetJournalRequests(fake)
		if len(journals) != 1 || !strings.Contains(journals[0].Body, `"op":"phase"`) {
			t.Errorf("journal = %v, want one op=phase row", journals)
		}
		if len(journals) == 1 && !strings.Contains(journals[0].Body, `"takeover":"stale"`) {
			t.Errorf("stale takeover row missing takeover=stale: %s", journals[0].Body)
		}
	})

	t.Run("unknown fact id writes nothing", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig,
			worksetStandardResponder(freshClaim(), nil, http.StatusOK, updatedBody))
		_, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
			FactIDs: []string{"f1", "nope"}, To: model.PhaseTodo, By: "bob",
		})
		if err == nil {
			t.Fatal("SetPhases with an unknown fact id succeeded")
		}
		if !strings.Contains(err.Error(), `"nope"`) {
			t.Errorf("error does not name the unknown id: %v", err)
		}
		if puts := fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_doc/ws-1"); len(puts) != 0 {
			t.Errorf("atomicity broken: %d PUTs on a failed batch", len(puts))
		}
		if len(worksetJournalRequests(fake)) != 0 {
			t.Error("atomicity broken: journal rows on a failed batch")
		}
	})
}

// TestWorksetRename covers alias bookkeeping and collision refusal. Renaming to
// a name the document already answers to (an alias of itself) is allowed and
// drops the duplicate alias; a name held by another document is refused.
func TestWorksetRename(t *testing.T) {
	t.Run("old name becomes an alias, target alias dropped", func(t *testing.T) {
		doc := model.Workset{
			ID: "ws-1", Name: "old", Aliases: []string{"p2", "new"}, Project: "p", Version: 1,
		}
		var put recordedRequest
		c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if code, body, ok := worksetPrelude(r); ok {
				return code, body
			}
			switch {
			case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
				// Both lookups (the current name and the target, which is an
				// alias of this same document) resolve to ws-1.
				return worksetSearchResponse(model.Workset{ID: "ws-1"})
			case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				return worksetDocResponse(doc, 5, 2)
			case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				put = r
				return http.StatusOK, `{"_index":"velruna-worksets","_id":"ws-1","result":"updated"}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})

		res, err := c.RenameWorkset(context.Background(), "old", "new", "tester")
		if err != nil {
			t.Fatalf("RenameWorkset: %v", err)
		}
		if res.Name != "new" {
			t.Errorf("name = %q, want new", res.Name)
		}
		wantAliases := []string{"p2", "old"}
		if strings.Join(res.Aliases, ",") != strings.Join(wantAliases, ",") {
			t.Errorf("aliases = %v, want %v (drop the new name, append the old)", res.Aliases, wantAliases)
		}
		if res.Version != 2 {
			t.Errorf("version = %d, want 2", res.Version)
		}
		if got := put.Query.Get("if_seq_no"); got != "5" {
			t.Errorf("if_seq_no = %q, want 5", got)
		}
		journals := worksetJournalRequests(fake)
		if len(journals) != 1 || !strings.Contains(journals[0].Body, `"op":"rename"`) {
			t.Errorf("journal = %v, want one op=rename row", journals)
		}
	})

	t.Run("collision with another workset is refused", func(t *testing.T) {
		self := model.Workset{ID: "ws-1", Name: "old", Project: "p", Version: 1}
		other := model.Workset{ID: "ws-2", Name: "new", Project: "p", Version: 1}
		c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if code, body, ok := worksetPrelude(r); ok {
				return code, body
			}
			switch {
			case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
				if strings.Contains(r.Body, `"name":"new"`) {
					return worksetSearchResponse(other)
				}
				return worksetSearchResponse(self)
			case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				return worksetDocResponse(self, 5, 2)
			case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-2":
				return worksetDocResponse(other, 1, 1)
			case r.Method == http.MethodPut:
				return http.StatusOK, `{"result":"updated"}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})

		_, err := c.RenameWorkset(context.Background(), "old", "new", "tester")
		if !errors.Is(err, ErrWorksetExists) {
			t.Fatalf("err = %v, want ErrWorksetExists", err)
		}
		if puts := fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_doc/ws-1"); len(puts) != 0 {
			t.Errorf("a refused rename wrote the document (%d PUTs)", len(puts))
		}
	})
}

// TestWorksetSetCursor pins the cursor key shape, the MaxCursors eviction and
// the "cursors are not journaled" rule.
func TestWorksetSetCursor(t *testing.T) {
	base := time.Now().UTC()
	cursors := make(map[string]model.Cursor, model.MaxCursors)
	for i := 0; i < model.MaxCursors; i++ {
		cursors[fmt.Sprintf("c%02d", i)] = model.Cursor{
			At:        i,
			UpdatedAt: base.Add(-time.Duration(i) * time.Minute),
		}
	}
	doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1, Cursors: cursors}
	var put recordedRequest
	c, fake := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(doc, &put,
		http.StatusOK, `{"_index":"velruna-worksets","_id":"ws-1","result":"updated"}`))

	res, err := c.SetCursor(context.Background(), "p2", CursorInput{Author: "reader", Host: "box", At: 7})
	if err != nil {
		t.Fatalf("SetCursor: %v", err)
	}
	cur, ok := res.Cursors["reader@box"]
	if !ok {
		t.Fatalf("cursor key reader@box missing; got %v", res.Cursors)
	}
	if cur.At != 7 {
		t.Errorf("cursor at = %d, want 7", cur.At)
	}
	if len(res.Cursors) != model.MaxCursors {
		t.Errorf("cursors = %d, want %d (evicted to the cap)", len(res.Cursors), model.MaxCursors)
	}
	if _, gone := res.Cursors["c19"]; gone {
		t.Error("oldest cursor c19 was not evicted")
	}
	if _, kept := res.Cursors["c00"]; !kept {
		t.Error("newest seeded cursor c00 was evicted")
	}
	if got := put.Query.Get("if_seq_no"); got != "5" {
		t.Errorf("if_seq_no = %q, want 5", got)
	}
	if len(worksetJournalRequests(fake)) != 0 {
		t.Error("SetCursor wrote a journal row; cursor moves are not journaled")
	}
}

// TestWorksetCASRequiresVersionPair: a zero version pair must never degrade
// into an unconditional write. The fake returns a snapshot without seq/term
// (a broken read), and the mutation must refuse before any PUT is sent.
func TestWorksetCASRequiresVersionPair(t *testing.T) {
	doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1}
	var puts int
	c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			return worksetSearchResponse(model.Workset{ID: "ws-1"})
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
			return worksetDocResponse(doc, 0, 0)
		case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
			puts++
			return http.StatusOK, `{"result":"updated"}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})

	_, err := c.SetCursor(context.Background(), "p2", CursorInput{Author: "reader", Host: "box", At: 3})
	if err == nil {
		t.Fatal("SetCursor with a zero version pair succeeded")
	}
	if !strings.Contains(err.Error(), "missing version pair") {
		t.Errorf("error does not name the missing pair: %v", err)
	}
	if puts != 0 {
		t.Errorf("wrote the document %d time(s) without a version pair", puts)
	}
}

// TestWorksetSetCursorRetriesCAS: cursor moves are idempotent, so a conflict
// from a concurrent phase write is retried (up to three attempts) instead of
// surfacing as noise. A burst that outlasts the retries still reports the
// conflict honestly.
func TestWorksetSetCursorRetriesCAS(t *testing.T) {
	doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1}
	responder := func(conflicts int) (func(recordedRequest) (int, string), *int) {
		puts := 0
		return func(r recordedRequest) (int, string) {
			if code, body, ok := worksetPrelude(r); ok {
				return code, body
			}
			switch {
			case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
				return worksetSearchResponse(model.Workset{ID: "ws-1"})
			case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				return worksetDocResponse(doc, 5, 2)
			case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				puts++
				if puts <= conflicts {
					return http.StatusConflict, casConflictBody
				}
				return http.StatusOK, `{"result":"updated"}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		}, &puts
	}

	t.Run("retries and succeeds", func(t *testing.T) {
		respond, puts := responder(2)
		c, _ := newFakeClientCfg(t, worksetTestConfig, respond)
		if _, err := c.SetCursor(context.Background(), "p2", CursorInput{Author: "reader", Host: "box", At: 3}); err != nil {
			t.Fatalf("SetCursor after conflicts: %v", err)
		}
		if *puts != 3 {
			t.Errorf("PUT attempts = %d, want 3 (two conflicts, then success)", *puts)
		}
	})

	t.Run("gives up after three retries", func(t *testing.T) {
		respond, puts := responder(99)
		c, _ := newFakeClientCfg(t, worksetTestConfig, respond)
		_, err := c.SetCursor(context.Background(), "p2", CursorInput{Author: "reader", Host: "box", At: 3})
		if !errors.Is(err, ErrWorksetConflict) {
			t.Fatalf("err = %v, want ErrWorksetConflict", err)
		}
		if *puts != 4 {
			t.Errorf("PUT attempts = %d, want 4 (initial write plus three retries)", *puts)
		}
	})
}

// worksetRetryResponder serves the reads for one-workset mutations (resolve
// search matches a document by name; an unknown name resolves to no hit) and
// answers the first `conflicts` CAS writes with a 409.
func worksetRetryResponder(docs map[string]model.Workset, conflicts int, puts *int) func(recordedRequest) (int, string) {
	return func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			for name, ws := range docs {
				if strings.Contains(r.Body, `"name":"`+name+`"`) {
					return worksetSearchResponse(model.Workset{ID: ws.ID})
				}
			}
			return worksetSearchResponse()
		case r.Method == http.MethodGet && strings.HasPrefix(r.Path, "/"+worksetTestIndex+"/_doc/"):
			id := strings.TrimPrefix(r.Path, "/"+worksetTestIndex+"/_doc/")
			for _, ws := range docs {
				if ws.ID == id {
					return worksetDocResponse(ws, 5, 2)
				}
			}
			return http.StatusNotFound, `{"status":404,"error":"not found"}`
		case r.Method == http.MethodPut && strings.HasPrefix(r.Path, "/"+worksetTestIndex+"/_doc/"):
			*puts = *puts + 1
			if *puts <= conflicts {
				return http.StatusConflict, casConflictBody
			}
			return http.StatusOK, `{"result":"updated"}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	}
}

// TestWorksetMutationsRetryCAS pins the retry contract for add, remove and
// rename: a conflict on the first write re-reads and re-applies, so a
// concurrent writer does not turn an idempotent operation into an error.
func TestWorksetMutationsRetryCAS(t *testing.T) {
	t.Run("add", func(t *testing.T) {
		doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1}
		puts := 0
		c, fake := newFakeClientCfg(t, worksetTestConfig,
			worksetRetryResponder(map[string]model.Workset{"p2": doc}, 1, &puts))
		res, err := c.AddEntries(context.Background(), "p2", WorksetAdd{FactIDs: []string{"f1"}})
		if err != nil {
			t.Fatalf("AddEntries after a conflict: %v", err)
		}
		if puts != 2 {
			t.Errorf("PUT attempts = %d, want 2 (one conflict, then success)", puts)
		}
		if len(res.Entries) != 1 || res.Entries[0].FactID != "f1" {
			t.Errorf("entries = %#v, want the re-applied f1", res.Entries)
		}
		if len(worksetJournalRequests(fake)) != 1 {
			t.Errorf("journal rows = %d, want 1 (only the accepted write)", len(worksetJournalRequests(fake)))
		}
	})

	t.Run("remove", func(t *testing.T) {
		doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1,
			Entries: []model.Entry{{FactID: "f1", Phase: model.PhaseTodo}}}
		puts := 0
		c, fake := newFakeClientCfg(t, worksetTestConfig,
			worksetRetryResponder(map[string]model.Workset{"p2": doc}, 1, &puts))
		res, err := c.RemoveEntries(context.Background(), "p2", []string{"f1"}, "tester")
		if err != nil {
			t.Fatalf("RemoveEntries after a conflict: %v", err)
		}
		if puts != 2 {
			t.Errorf("PUT attempts = %d, want 2", puts)
		}
		if len(res.Entries) != 0 {
			t.Errorf("entries = %d, want 0 (f1 removed on the retry)", len(res.Entries))
		}
		if len(worksetJournalRequests(fake)) != 1 {
			t.Errorf("journal rows = %d, want 1", len(worksetJournalRequests(fake)))
		}
	})

	t.Run("rename", func(t *testing.T) {
		doc := model.Workset{ID: "ws-1", Name: "old", Project: "p", Version: 1}
		puts := 0
		c, fake := newFakeClientCfg(t, worksetTestConfig,
			worksetRetryResponder(map[string]model.Workset{"old": doc}, 1, &puts))
		res, err := c.RenameWorkset(context.Background(), "old", "new", "tester")
		if err != nil {
			t.Fatalf("RenameWorkset after a conflict: %v", err)
		}
		if puts != 2 {
			t.Errorf("PUT attempts = %d, want 2", puts)
		}
		if res.Name != "new" {
			t.Errorf("name = %q, want new", res.Name)
		}
		if len(worksetJournalRequests(fake)) != 1 {
			t.Errorf("journal rows = %d, want 1", len(worksetJournalRequests(fake)))
		}
	})
}

// TestWorksetAddFailedRequiresV2: seeding an entry as failed is a v2-only
// write, so add must fail closed on a store that refused the v2 marker (the
// `done` exception does not extend to failed).
func TestWorksetAddFailedRequiresV2(t *testing.T) {
	c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping" {
			return http.StatusForbidden, `{"status":403,"error":{"type":"security_exception"}}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})
	_, err := c.AddEntries(context.Background(), "p2", WorksetAdd{FactIDs: []string{"f1"}, Phase: model.PhaseFailed})
	if !errors.Is(err, ErrWorksetV2) {
		t.Fatalf("err = %v, want ErrWorksetV2", err)
	}
	if puts := fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_doc/ws-1"); len(puts) != 0 {
		t.Errorf("a fail-closed add wrote the document (%d PUTs)", len(puts))
	}
}

// TestWorksetLeaseExtendsClaim pins the lease semantics: a live lease keeps the
// claim from reading as stale, an expired lease falls back to phase_at, and
// leaving the claim phases clears the deadline.
func TestWorksetLeaseExtendsClaim(t *testing.T) {
	now := time.Now().UTC()
	liveLease := now.Add(30 * time.Minute)
	expiredLease := now.Add(-3 * time.Hour) // earlier than phase_at: the phase clock rules
	claimed := func(lease *time.Time) model.Workset {
		return model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1,
			Entries: []model.Entry{{
				FactID: "f1", Phase: model.PhaseInProgress, PhaseBy: "alice",
				PhaseAt: now.Add(-2 * time.Hour), LeaseUntil: lease, AddedAt: now.Add(-3 * time.Hour), AddedBy: "alice",
			}}}
	}
	ok := `{"result":"updated"}`

	t.Run("a live lease keeps the claim locked", func(t *testing.T) {
		doc := claimed(&liveLease)
		c, fake := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(doc, nil, http.StatusOK, ok))
		_, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
			FactIDs: []string{"f1"}, To: model.PhaseTesting, By: "bob",
		})
		if !errors.Is(err, ErrWorksetLocked) {
			t.Fatalf("err = %v, want ErrWorksetLocked (the lease renews the claim)", err)
		}
		if !strings.Contains(err.Error(), "lease_until=") {
			t.Errorf("lock error does not name the lease: %v", err)
		}
		if puts := fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_doc/ws-1"); len(puts) != 0 {
			t.Errorf("a refused leased claim wrote the document (%d PUTs)", len(puts))
		}
	})

	t.Run("an expired lease before the phase clock falls back to phase_at", func(t *testing.T) {
		doc := claimed(&expiredLease)
		c, _ := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(doc, nil, http.StatusOK, ok))
		if _, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
			FactIDs: []string{"f1"}, To: model.PhaseTesting, By: "bob",
		}); err != nil {
			t.Fatalf("a claim stale past the window must be takeover-able: %v", err)
		}
	})

	t.Run("leaving the claim clears the lease", func(t *testing.T) {
		doc := claimed(&liveLease)
		var put recordedRequest
		c, _ := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(doc, &put, http.StatusOK, ok))
		res, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
			FactIDs: []string{"f1"}, To: model.PhaseTodo, By: "bob",
		})
		if err != nil {
			t.Fatalf("SetPhases to todo: %v", err)
		}
		if res.Entries[0].LeaseUntil != nil {
			t.Errorf("lease_until = %v, want nil after leaving in_progress", res.Entries[0].LeaseUntil)
		}
		if strings.Contains(put.Body, "lease_until") {
			t.Errorf("the todo entry still carries a lease in the write: %s", put.Body)
		}
	})
}

// TestWorksetNoteOnlyJournalHasNoTransition: an attribute update (note or
// priority on an unchanged phase) must not journal from==to, which would read
// as a real phase movement in the audit.
func TestWorksetNoteOnlyJournalHasNoTransition(t *testing.T) {
	doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1,
		Entries: []model.Entry{{FactID: "f1", Phase: model.PhaseTodo}}}
	c, fake := newFakeClientCfg(t, worksetTestConfig,
		worksetStandardResponder(doc, nil, http.StatusOK, `{"result":"updated"}`))
	if _, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
		FactIDs: []string{"f1"}, To: model.PhaseTodo, Note: "still queued", By: "tester",
	}); err != nil {
		t.Fatalf("SetPhases note-only: %v", err)
	}
	journals := worksetJournalRequests(fake)
	if len(journals) != 1 || !strings.Contains(journals[0].Body, `"op":"note"`) {
		t.Fatalf("journal = %v, want one op=note row", journals)
	}
	if strings.Contains(journals[0].Body, `"from"`) || strings.Contains(journals[0].Body, `"to"`) {
		t.Errorf("a note-only row carries a transition: %s", journals[0].Body)
	}
}

// TestWorksetSchemaVersion pins the schema-marker policy: a newer marker is
// refused before any write; an older/absent marker is reconciled with a PUT
// whose body carries ONLY _meta; a refused reconcile leaves v1 working but
// blocks v2 (RequireWorksetV2).
func TestWorksetSchemaVersion(t *testing.T) {
	t.Run("newer is refused", func(t *testing.T) {
		c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping" {
				return http.StatusOK, `{"velruna-worksets":{"mappings":{"_meta":{"velruna_worksets_schema":3}}}}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})
		if err := c.ensureWorksetSchemaVersion(context.Background()); err == nil || !strings.Contains(err.Error(), "newer velruna") {
			t.Fatalf("err = %v, want a newer-schema refusal", err)
		}
	})

	t.Run("current is adopted without a write", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping" {
				return http.StatusOK, `{"velruna-worksets":{"mappings":{"_meta":{"velruna_worksets_schema":2}}}}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})
		if err := c.ensureWorksetSchemaVersion(context.Background()); err != nil {
			t.Fatalf("ensureWorksetSchemaVersion: %v", err)
		}
		if err := c.RequireWorksetV2(context.Background()); err != nil {
			t.Fatalf("RequireWorksetV2 on a v2 store: %v", err)
		}
		if puts := fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_mapping"); len(puts) != 0 {
			t.Errorf("a current marker was re-written (%d PUTs)", len(puts))
		}
	})

	for _, tc := range []struct {
		name   string
		body   string
		status int
	}{
		{name: "older is reconciled", body: `{"velruna-worksets":{"mappings":{"_meta":{"velruna_worksets_schema":1}}}}`, status: http.StatusOK},
		{name: "absent is reconciled", body: `{"velruna-worksets":{"mappings":{"properties":{"name":{"type":"keyword"}}}}}`, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
				switch {
				case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping":
					return tc.status, tc.body
				case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_mapping":
					return http.StatusOK, `{"acknowledged":true}`
				}
				return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
			})
			if err := c.ensureWorksetSchemaVersion(context.Background()); err != nil {
				t.Fatalf("ensureWorksetSchemaVersion: %v", err)
			}
			puts := fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_mapping")
			if len(puts) != 1 {
				t.Fatalf("mapping PUTs = %d, want 1", len(puts))
			}
			// The body must carry only _meta: adding a field on a read path
			// would make a v1 index drift silently.
			if puts[0].Body != `{"_meta":{"velruna_worksets_schema":2}}` {
				t.Errorf("mapping PUT body = %s, want only the _meta marker", puts[0].Body)
			}
			if err := c.RequireWorksetV2(context.Background()); err != nil {
				t.Fatalf("RequireWorksetV2 after reconcile: %v", err)
			}
		})
	}

	t.Run("index absent is created with this schema", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping" {
				return http.StatusNotFound, `{"status":404}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})
		if err := c.RequireWorksetV2(context.Background()); err != nil {
			t.Fatalf("RequireWorksetV2 on an absent index: %v", err)
		}
		if puts := fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_mapping"); len(puts) != 0 {
			t.Errorf("an absent index was reconciled with %d PUTs", len(puts))
		}
	})

	t.Run("unreadable mapping is not a v1 verdict but blocks v2", func(t *testing.T) {
		c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping" {
				return http.StatusForbidden, `{"status":403}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})
		if err := c.ensureWorksetSchemaVersion(context.Background()); err != nil {
			t.Fatalf("v1 read path must keep working: %v", err)
		}
		if err := c.RequireWorksetV2(context.Background()); !errors.Is(err, ErrWorksetV2) {
			t.Fatalf("RequireWorksetV2 = %v, want ErrWorksetV2", err)
		}
	})

	t.Run("refused mapping PUT fails v2 closed but leaves v1 working", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			switch {
			case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping":
				return http.StatusOK, `{"velruna-worksets":{"mappings":{"_meta":{"velruna_worksets_schema":1}}}}`
			case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_mapping":
				return http.StatusForbidden, `{"status":403,"error":{"type":"security_exception"}}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})
		if err := c.ensureWorksetSchemaVersion(context.Background()); err != nil {
			t.Fatalf("EnsureWorksetIndexes path must not fail for v1: %v", err)
		}
		if len(fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_mapping")) != 1 {
			t.Fatal("the reconciliation PUT was not attempted")
		}
		err := c.RequireWorksetV2(context.Background())
		if !errors.Is(err, ErrWorksetV2) {
			t.Fatalf("RequireWorksetV2 = %v, want ErrWorksetV2", err)
		}
		for _, want := range []string{"grant mapping write", "schema v2"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("fail-closed error missing %q: %v", want, err)
			}
		}
	})

	t.Run("a read-only cluster block is not a missing grant", func(t *testing.T) {
		c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			switch {
			case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping":
				return http.StatusOK, `{"velruna-worksets":{"mappings":{"_meta":{"velruna_worksets_schema":1}}}}`
			case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_mapping":
				return http.StatusForbidden, `{"status":403,"error":{"type":"cluster_block_exception","reason":"index [velruna-worksets] blocked by: [FORBIDDEN/12/index read-only / allow delete (api)]"}}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})
		err := c.RequireWorksetV2(context.Background())
		if !errors.Is(err, ErrWorksetV2) {
			t.Fatalf("RequireWorksetV2 = %v, want ErrWorksetV2", err)
		}
		if !strings.Contains(err.Error(), "read-only") {
			t.Errorf("the refusal does not name the read-only block: %v", err)
		}
		if strings.Contains(err.Error(), "grant mapping write") {
			t.Errorf("a cluster block was reported as a missing grant: %v", err)
		}
	})
}

// TestWorksetOldDocumentReadsWithoutMigration pins the additive v2 change: a
// document written before kind/schema_v decodes as a plain fact reference.
func TestWorksetOldDocumentReadsWithoutMigration(t *testing.T) {
	old := `{"id":"ws-1","name":"p2","project":"p","version":1,` +
		`"entries":[{"fact_id":"f1","phase":"todo","phase_at":"2026-01-01T00:00:00Z","added_at":"2026-01-01T00:00:00Z","added_by":"alice"}]}`
	c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			return http.StatusOK, `{"hits":{"total":{"value":1,"relation":"eq"},"hits":[{"_index":"velruna-worksets","_id":"ws-1","_source":` + old + `}]}}`
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
			return http.StatusOK, `{"_index":"velruna-worksets","_id":"ws-1","_seq_no":1,"_primary_term":1,"found":true,"_source":` + old + `}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})
	ws, err := c.GetWorkset(context.Background(), "p2")
	if err != nil {
		t.Fatalf("GetWorkset: %v", err)
	}
	if ws.SchemaV != 0 {
		t.Errorf("schema_v = %d, want the zero (pre-v2) value", ws.SchemaV)
	}
	if len(ws.Entries) != 1 || ws.Entries[0].EffectiveKind() != model.KindFact || ws.Entries[0].RefID() != "f1" {
		t.Fatalf("old entry did not read as a fact reference: %#v", ws.Entries)
	}
}

// TestWorksetSetCursorRequiresAuthor: an empty author names no reader, so no
// anonymous "@host" cursor is ever stored (and no request is sent).
func TestWorksetSetCursorRequiresAuthor(t *testing.T) {
	c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})
	_, err := c.SetCursor(context.Background(), "p2", CursorInput{Host: "box", At: 3})
	if err == nil || !strings.Contains(err.Error(), "author is empty") {
		t.Fatalf("err = %v, want an empty-author refusal", err)
	}
}

// TestWorksetJournalSortsByIngestClock pins finding 14: the workset journal
// read orders by the store-stamped ingest_at first (writer clocks skew), with
// the writer-clock `at` as the fallback for rows written before the pipeline.
func TestWorksetJournalSortsByIngestClock(t *testing.T) {
	doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p"}
	c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			return worksetSearchResponse(model.Workset{ID: "ws-1"})
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
			return worksetDocResponse(doc, 1, 1)
		case r.Method == http.MethodPost && strings.HasPrefix(r.Path, "/"+worksetTestIndex+"-history-") && strings.HasSuffix(r.Path, "/_search"):
			return http.StatusOK, `{"took":1,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})

	if _, err := c.WorksetJournal(context.Background(), "p2", 10); err != nil {
		t.Fatalf("WorksetJournal: %v", err)
	}
	var searched recordedRequest
	fake.mu.Lock()
	for _, r := range fake.requests {
		if r.Method == http.MethodPost && strings.HasPrefix(r.Path, "/"+worksetTestIndex+"-history-") && strings.HasSuffix(r.Path, "/_search") {
			searched = r
		}
	}
	fake.mu.Unlock()
	if searched.Path == "" {
		t.Fatal("no workset journal search was sent")
	}
	for _, want := range []string{`"ingest_at"`, `"order":"desc"`, `"missing":"_last"`, `"sort"`} {
		if !strings.Contains(searched.Body, want) {
			t.Errorf("journal read body missing %s: %s", want, searched.Body)
		}
	}
	if strings.Index(searched.Body, `"ingest_at"`) > strings.Index(searched.Body, `"at"`) {
		t.Errorf("ingest_at is not the primary sort key: %s", searched.Body)
	}
}

// TestFactStates pins the batch mapping: verified/obsolete come from the hit,
// and an id with no hit is missing (one terms query, not N gets).
func TestFactStates(t *testing.T) {
	c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		if r.Method == http.MethodPost && r.Path == "/velruna/_search" {
			return http.StatusOK, `{"took":1,"hits":{"total":{"value":2,"relation":"eq"},"hits":[` +
				`{"_index":"velruna","_id":"a","_source":{"fact_id":"a","status":"verified"}},` +
				`{"_index":"velruna","_id":"b","_source":{"fact_id":"b","status":"obsolete"}}` +
				`]}}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})

	states, err := c.FactStates(context.Background(), []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("FactStates: %v", err)
	}
	if states["a"] != FactStateVerified {
		t.Errorf("a = %q, want verified", states["a"])
	}
	if states["b"] != FactStateObsolete {
		t.Errorf("b = %q, want obsolete", states["b"])
	}
	if states["c"] != FactStateMissing {
		t.Errorf("c = %q, want missing", states["c"])
	}
	if len(states) != 3 {
		t.Errorf("states = %d, want 3", len(states))
	}

	searches := fake.requestsFor(http.MethodPost, "/velruna/_search")
	if len(searches) != 1 {
		t.Fatalf("fact searches = %d, want 1", len(searches))
	}
	body := searches[0].Body
	for _, want := range []string{
		`"terms":{"fact_id":["a","b","c"]}`,
		`"size":3`,
		`"_source":["fact_id","status"]`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("fact-states body missing %s: %s", want, body)
		}
	}
}

// TestWorksetNextConcurrentOneWinner runs two real concurrent claims against a
// stateful fake that enforces if_seq_no: exactly one call wins the entry, the
// other re-reads, sees the claim and reports an empty queue.
func TestWorksetNextConcurrentOneWinner(t *testing.T) {
	now := time.Now().UTC()
	var mu sync.Mutex
	seq := 1
	doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1,
		Entries: []model.Entry{{FactID: "f1", Phase: model.PhaseTodo, AddedAt: now}}}
	c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			return worksetSearchResponse(model.Workset{ID: "ws-1"})
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
			mu.Lock()
			d, s := doc, seq
			mu.Unlock()
			return worksetDocResponse(d, s, 1)
		case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
			mu.Lock()
			defer mu.Unlock()
			if r.Query.Get("if_seq_no") != strconv.Itoa(seq) {
				return http.StatusConflict, casConflictBody
			}
			var incoming model.Workset
			if err := json.Unmarshal([]byte(r.Body), &incoming); err != nil {
				return http.StatusBadRequest, `{"error":"bad body"}`
			}
			doc = incoming
			seq++
			return http.StatusOK, `{"result":"updated"}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})

	var wins int32
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, entry, err := c.NextEntry(context.Background(), "p2", "tester", "box", false)
			if err == nil && entry != nil {
				atomic.AddInt32(&wins, 1)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, ErrWorksetEmpty) {
			t.Errorf("unexpected error from a concurrent next: %v", err)
		}
	}
	if got := atomic.LoadInt32(&wins); got != 1 {
		t.Fatalf("winners = %d, want exactly 1", got)
	}
}

// claimOwnerFor normalizes a stored claim for a lock comparison: an author@host
// claim produced by workset next is held by the same author without the host
// (the phase command's identity), while a bare author claim stays exact.
func TestClaimOwnerFor(t *testing.T) {
	if got := claimOwnerFor("tester@box", "tester"); got != "tester" {
		t.Errorf("claimOwnerFor(tester@box, tester) = %q, want tester", got)
	}
	if got := claimOwnerFor("alice@box", "bob"); got != "alice@box" {
		t.Errorf("another author must stay locked, got %q", got)
	}
	if got := claimOwnerFor("alice", "alice"); got != "alice" {
		t.Errorf("bare claim = %q, want alice", got)
	}
}

// TestWorksetCursorTTLPrunedOnMutation pins the lazy cursor expiry: a cursor
// older than workset_cursor_ttl_days is dropped by the next mutation, while
// recent cursors stay. Cursor pruning is never journaled.
func TestWorksetCursorTTLPrunedOnMutation(t *testing.T) {
	now := time.Now().UTC()
	doc := model.Workset{
		ID: "ws-1", Name: "p2", Project: "p", Version: 1,
		Cursors: map[string]model.Cursor{
			"old@box": {At: 1, UpdatedAt: now.Add(-10 * 24 * time.Hour)},
			"new@box": {At: 2, UpdatedAt: now.Add(-time.Hour)},
		},
	}
	c, fake := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(doc, nil,
		http.StatusOK, `{"result":"updated"}`))

	res, err := c.SetCursor(context.Background(), "p2", CursorInput{Author: "reader", Host: "box", At: 5})
	if err != nil {
		t.Fatalf("SetCursor: %v", err)
	}
	if _, gone := res.Cursors["old@box"]; gone {
		t.Error("the 10-day-old cursor was not pruned by a 7-day TTL")
	}
	if _, kept := res.Cursors["new@box"]; !kept {
		t.Error("the recent cursor was pruned")
	}
	if _, set := res.Cursors["reader@box"]; !set {
		t.Error("the new cursor was not stored")
	}
	if len(worksetJournalRequests(fake)) != 0 {
		t.Error("cursor pruning wrote a journal row")
	}
}

// TestWorksetNextEntry covers the queue primitive: priority then added_at,
// attempts/lease on claim, a CAS conflict retried, and the loser of a race
// seeing an empty queue instead of the same entry.
func TestWorksetNextEntry(t *testing.T) {
	now := time.Now().UTC()
	priorityDoc := model.Workset{
		ID: "ws-1", Name: "p2", Project: "p", Version: 1,
		Entries: []model.Entry{
			{FactID: "low", Phase: model.PhaseTodo, Priority: 1, AddedAt: now.Add(-3 * time.Hour)},
			{FactID: "high", Phase: model.PhaseTodo, Priority: 9, AddedAt: now.Add(-time.Hour)},
			{FactID: "mid", Phase: model.PhaseTodo, Priority: 1, AddedAt: now.Add(-2 * time.Hour)},
		},
	}

	t.Run("priority then added_at", func(t *testing.T) {
		var put recordedRequest
		c, _ := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(priorityDoc, &put,
			http.StatusOK, `{"result":"updated"}`))
		_, entry, err := c.NextEntry(context.Background(), "p2", "tester", "box", false)
		if err != nil {
			t.Fatalf("NextEntry: %v", err)
		}
		if entry.FactID != "high" {
			t.Fatalf("claimed %q, want high (largest priority)", entry.FactID)
		}
		if entry.Phase != model.PhaseInProgress || entry.PhaseBy != "tester@box" {
			t.Errorf("claim = %s by %q, want in_progress by tester@box", entry.Phase, entry.PhaseBy)
		}
		if entry.Attempts != 1 || entry.LeaseUntil == nil {
			t.Errorf("attempts/lease not written: attempts=%d lease=%v", entry.Attempts, entry.LeaseUntil)
		}
		for _, want := range []string{`"phase":"in_progress"`, `"phase_by":"tester@box"`, `"attempts":1`, `"lease_until"`} {
			if !strings.Contains(put.Body, want) {
				t.Errorf("claim PUT body missing %s: %s", want, put.Body)
			}
		}
	})

	t.Run("a CAS conflict is retried", func(t *testing.T) {
		puts := 0
		doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1,
			Entries: []model.Entry{{FactID: "f1", Phase: model.PhaseTodo, AddedAt: now.Add(-time.Hour)}}}
		c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if code, body, ok := worksetPrelude(r); ok {
				return code, body
			}
			switch {
			case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
				return worksetSearchResponse(model.Workset{ID: "ws-1"})
			case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				return worksetDocResponse(doc, 5, 2)
			case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				puts++
				if puts == 1 {
					return http.StatusConflict, casConflictBody
				}
				return http.StatusOK, `{"result":"updated"}`
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})
		_, entry, err := c.NextEntry(context.Background(), "p2", "tester", "box", false)
		if err != nil {
			t.Fatalf("NextEntry after a conflict: %v", err)
		}
		if entry.FactID != "f1" || puts != 2 {
			t.Errorf("entry=%q puts=%d; want f1 after 2 attempts", entry.FactID, puts)
		}
	})

	t.Run("the loser of a race sees an empty queue", func(t *testing.T) {
		gets := 0
		todo := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1,
			Entries: []model.Entry{{FactID: "f1", Phase: model.PhaseTodo, AddedAt: now}}}
		won := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 2,
			Entries: []model.Entry{{FactID: "f1", Phase: model.PhaseInProgress, PhaseBy: "other@box", PhaseAt: now, AddedAt: now}}}
		puts := 0
		c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
			if code, body, ok := worksetPrelude(r); ok {
				return code, body
			}
			switch {
			case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
				return worksetSearchResponse(model.Workset{ID: "ws-1"})
			case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				gets++
				if gets == 1 {
					return worksetDocResponse(todo, 5, 2)
				}
				return worksetDocResponse(won, 6, 2)
			case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
				puts++
				return http.StatusConflict, casConflictBody
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		})
		_, _, err := c.NextEntry(context.Background(), "p2", "tester", "box", false)
		if !errors.Is(err, ErrWorksetEmpty) {
			t.Fatalf("err = %v, want ErrWorksetEmpty after losing the race", err)
		}
		if puts != 1 {
			t.Errorf("PUT attempts = %d, want 1 (the losing write)", puts)
		}
	})

	t.Run("an empty queue is not an error", func(t *testing.T) {
		doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1}
		c, _ := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(doc, nil,
			http.StatusOK, `{"result":"updated"}`))
		_, _, err := c.NextEntry(context.Background(), "p2", "tester", "box", false)
		if !errors.Is(err, ErrWorksetEmpty) {
			t.Fatalf("err = %v, want ErrWorksetEmpty", err)
		}
	})
}

// worksetGraphResponder serves a few workset documents by name/id for the
// nesting tests (resolve searches name, then reads the doc by id).
func worksetGraphResponder(docs map[string]model.Workset, capture *recordedRequest) func(recordedRequest) (int, string) {
	return func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			for _, ws := range docs {
				if strings.Contains(r.Body, `"name":"`+ws.Name+`"`) {
					return worksetSearchResponse(model.Workset{ID: ws.ID})
				}
			}
			return worksetSearchResponse()
		case r.Method == http.MethodGet && strings.HasPrefix(r.Path, "/"+worksetTestIndex+"/_doc/"):
			id := strings.TrimPrefix(r.Path, "/"+worksetTestIndex+"/_doc/")
			for _, ws := range docs {
				if ws.ID == id {
					return worksetDocResponse(ws, 5, 2)
				}
			}
			return http.StatusNotFound, `{"status":404,"error":"not found"}`
		case r.Method == http.MethodPut && strings.HasPrefix(r.Path, "/"+worksetTestIndex+"/_doc/"):
			if capture != nil {
				*capture = r
			}
			return http.StatusOK, `{"result":"updated"}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	}
}

// TestWorksetAddNestedReferences pins the v2 nesting rules: a reference to a
// workset is stored by stable id, and a batch that would close a cycle is
// refused before any write.
func TestWorksetAddNestedReferences(t *testing.T) {
	nested := model.Workset{ID: "ws-b", Name: "b", Project: "p", Version: 1,
		Entries: []model.Entry{{Kind: model.KindWorkset, WorksetID: "ws-a", Phase: model.PhaseTodo}}}
	emptyA := model.Workset{ID: "ws-a", Name: "a", Project: "p", Version: 1}
	emptyC := model.Workset{ID: "ws-c", Name: "c", Project: "p", Version: 1}

	t.Run("a cycle is refused", func(t *testing.T) {
		var put recordedRequest
		c, fake := newFakeClientCfg(t, worksetTestConfig, worksetGraphResponder(
			map[string]model.Workset{"a": emptyA, "b": nested}, &put))
		_, err := c.AddEntries(context.Background(), "a", WorksetAdd{WorksetNames: []string{"b"}})
		if err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("err = %v, want a cycle refusal", err)
		}
		if put.Path != "" {
			t.Error("a cycle was refused AFTER writing the document")
		}
		if len(worksetJournalRequests(fake)) != 0 {
			t.Error("a refused cycle wrote journal rows")
		}
	})

	t.Run("a self reference is refused", func(t *testing.T) {
		var put recordedRequest
		c, _ := newFakeClientCfg(t, worksetTestConfig, worksetGraphResponder(
			map[string]model.Workset{"a": emptyA}, &put))
		_, err := c.AddEntries(context.Background(), "a", WorksetAdd{WorksetNames: []string{"a"}})
		if err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("err = %v, want a self-cycle refusal", err)
		}
		if put.Path != "" {
			t.Error("a self cycle wrote the document")
		}
	})

	t.Run("a legal nested reference stores the stable id", func(t *testing.T) {
		var put recordedRequest
		c, fake := newFakeClientCfg(t, worksetTestConfig, worksetGraphResponder(
			map[string]model.Workset{"a": emptyA, "c": emptyC}, &put))
		res, err := c.AddEntries(context.Background(), "a", WorksetAdd{WorksetNames: []string{"c"}})
		if err != nil {
			t.Fatalf("AddEntries: %v", err)
		}
		if len(res.Entries) != 1 {
			t.Fatalf("entries = %d, want 1", len(res.Entries))
		}
		e := res.Entries[0]
		if e.EffectiveKind() != model.KindWorkset || e.WorksetID != "ws-c" || e.FactID != "" {
			t.Errorf("nested entry = %#v, want kind=workset id=ws-c and no fact id", e)
		}
		for _, want := range []string{`"kind":"workset"`, `"workset_id":"ws-c"`, `"phase":"todo"`} {
			if !strings.Contains(put.Body, want) {
				t.Errorf("nested add body missing %s: %s", want, put.Body)
			}
		}
		if len(worksetJournalRequests(fake)) != 1 {
			t.Errorf("journal rows = %d, want 1", len(worksetJournalRequests(fake)))
		}
	})
}

// TestWorksetFailedTransitions pins the hardening state end to end: failed is
// reached from a held in_progress, never jumps to done, and reopens to todo.
func TestWorksetFailedTransitions(t *testing.T) {
	claimed := func() model.Workset {
		now := time.Now().UTC()
		return model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1,
			Entries: []model.Entry{{FactID: "f1", Phase: model.PhaseInProgress, PhaseBy: "alice", PhaseAt: now, AddedAt: now}}}
	}
	failed := func() model.Workset {
		ws := claimed()
		ws.Entries[0].Phase = model.PhaseFailed
		return ws
	}
	ok := `{"result":"updated"}`

	t.Run("in_progress to failed is allowed", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(claimed(), nil, http.StatusOK, ok))
		res, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{FactIDs: []string{"f1"}, To: model.PhaseFailed, By: "alice"})
		if err != nil {
			t.Fatalf("SetPhases to failed: %v", err)
		}
		if res.Entries[0].Phase != model.PhaseFailed {
			t.Errorf("phase = %q, want failed", res.Entries[0].Phase)
		}
		journals := worksetJournalRequests(fake)
		if len(journals) != 1 || !strings.Contains(journals[0].Body, `"to":"failed"`) {
			t.Errorf("journal = %v, want one row to failed", journals)
		}
	})

	t.Run("failed to done is refused", func(t *testing.T) {
		c, fake := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(failed(), nil, http.StatusOK, ok))
		_, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{FactIDs: []string{"f1"}, To: model.PhaseDone, By: "alice"})
		if err == nil || !strings.Contains(err.Error(), "cannot move") {
			t.Fatalf("err = %v, want a structural refusal", err)
		}
		if puts := fake.requestsFor(http.MethodPut, "/"+worksetTestIndex+"/_doc/ws-1"); len(puts) != 0 {
			t.Errorf("a refused failed->done wrote the document (%d PUTs)", len(puts))
		}
	})

	t.Run("failed reopens to todo", func(t *testing.T) {
		c, _ := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(failed(), nil, http.StatusOK, ok))
		res, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{FactIDs: []string{"f1"}, To: model.PhaseTodo, By: "alice"})
		if err != nil {
			t.Fatalf("SetPhases failed->todo: %v", err)
		}
		if res.Entries[0].Phase != model.PhaseTodo {
			t.Errorf("phase = %q, want todo", res.Entries[0].Phase)
		}
	})

	t.Run("a next claim (author@host) is held by its author", func(t *testing.T) {
		ws := claimed()
		ws.Entries[0].PhaseBy = "alice@box"
		c, _ := newFakeClientCfg(t, worksetTestConfig, worksetStandardResponder(ws, nil, http.StatusOK, ok))
		res, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{FactIDs: []string{"f1"}, To: model.PhaseFailed, By: "alice"})
		if err != nil {
			t.Fatalf("SetPhases on a next claim: %v", err)
		}
		if res.Entries[0].Phase != model.PhaseFailed {
			t.Errorf("phase = %q, want failed", res.Entries[0].Phase)
		}
	})
}

// TestWorksetCheckFindsIntegrityProblems walks a small broken graph and pins
// every finding kind plus the owner of each broken reference.
func TestWorksetCheckFindsIntegrityProblems(t *testing.T) {
	root := model.Workset{ID: "ws-a", Name: "a", Project: "p", Version: 1, Entries: []model.Entry{
		{FactID: "f1", Phase: model.PhaseTodo},
		{FactID: "f2", Phase: model.PhaseTodo},
		{FactID: "f2", Phase: model.PhaseTodo},
		{Kind: model.KindWorkset, WorksetID: "ws-missing", Phase: model.PhaseTodo},
		{Kind: model.KindWorkset, WorksetID: "ws-c", Phase: model.PhaseTodo},
		// No kind and no reference id: a v2 row rewritten by an older binary.
		{Phase: model.PhaseTodo},
	}}
	child := model.Workset{ID: "ws-c", Name: "c", Project: "p", Version: 1, Entries: []model.Entry{
		{Kind: model.KindWorkset, WorksetID: "ws-a", Phase: model.PhaseTodo},
	}}
	c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			return worksetSearchResponse(model.Workset{ID: "ws-a"})
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-a":
			return worksetDocResponse(root, 1, 1)
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-c":
			return worksetDocResponse(child, 1, 1)
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-missing":
			return http.StatusNotFound, `{"status":404,"error":"not found"}`
		case r.Method == http.MethodPost && r.Path == "/velruna/_search":
			return http.StatusOK, `{"hits":{"total":{"value":1,"relation":"eq"},"hits":[{"_index":"velruna","_id":"f2","_source":{"fact_id":"f2","status":"verified"}}]}}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})

	rep, err := c.CheckWorkset(context.Background(), "a")
	if err != nil {
		t.Fatalf("CheckWorkset: %v", err)
	}
	if rep.Clean() {
		t.Fatal("a broken graph was reported clean")
	}
	kinds := map[string]int{}
	for _, f := range rep.Findings {
		kinds[f.Kind]++
		if f.Parent == "" {
			t.Errorf("finding %+v has no parent", f)
		}
	}
	for _, want := range []string{"cycle", "dangling_workset", "missing_fact", "duplicate", "empty_reference"} {
		if kinds[want] == 0 {
			t.Errorf("finding %q missing: %+v", want, rep.Findings)
		}
	}
	if rep.Worksets != 2 || rep.Entries != 7 {
		t.Errorf("walked %d worksets/%d entries, want 2/7", rep.Worksets, rep.Entries)
	}
}

// TestWorksetSetPhasesJournalsNoteAndPriority pins finding 10: a note and a
// priority changed on an unchanged phase are two distinct facts, so the call
// journals both rows (op=note and op=priority) instead of letting the note row
// hide the priority change.
func TestWorksetSetPhasesJournalsNoteAndPriority(t *testing.T) {
	doc := model.Workset{ID: "ws-1", Name: "p2", Project: "p", Version: 1,
		Entries: []model.Entry{{FactID: "f1", Phase: model.PhaseTodo}}}
	c, fake := newFakeClientCfg(t, worksetTestConfig,
		worksetStandardResponder(doc, nil, http.StatusOK, `{"result":"updated"}`))
	prio := 7
	if _, err := c.SetPhases(context.Background(), "p2", WorksetPhaseChange{
		FactIDs: []string{"f1"}, To: model.PhaseTodo, Note: "still queued", Priority: &prio, By: "tester",
	}); err != nil {
		t.Fatalf("SetPhases note+priority: %v", err)
	}
	journals := worksetJournalRequests(fake)
	if len(journals) != 2 {
		t.Fatalf("journal rows = %d, want 2 (note + priority)", len(journals))
	}
	var note, priority string
	for _, j := range journals {
		if strings.Contains(j.Body, `"op":"note"`) {
			note = j.Body
		}
		if strings.Contains(j.Body, `"op":"priority"`) {
			priority = j.Body
		}
	}
	if note == "" || priority == "" {
		t.Fatalf("expected both note and priority rows, got %v", journals)
	}
	if strings.Contains(note, `"from"`) || strings.Contains(note, `"to"`) {
		t.Errorf("note row carries a transition: %s", note)
	}
}

// TestWorksetRenamePrunesCursors pins finding 9: rename is an effective document
// change, so it must prune stale cursors like every other mutation.
func TestWorksetRenamePrunesCursors(t *testing.T) {
	now := time.Now().UTC()
	doc := model.Workset{
		ID: "ws-1", Name: "old", Project: "p", Version: 1,
		Cursors: map[string]model.Cursor{
			"old@box": {At: 1, UpdatedAt: now.Add(-10 * 24 * time.Hour)},
			"new@box": {At: 2, UpdatedAt: now.Add(-time.Hour)},
		},
	}
	c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			if strings.Contains(r.Body, `"name":"old"`) {
				return worksetSearchResponse(model.Workset{ID: "ws-1"})
			}
			return worksetSearchResponse()
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
			return worksetDocResponse(doc, 5, 2)
		case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_doc/ws-1":
			return http.StatusOK, `{"result":"updated"}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})

	res, err := c.RenameWorkset(context.Background(), "old", "new", "tester")
	if err != nil {
		t.Fatalf("RenameWorkset: %v", err)
	}
	if _, gone := res.Cursors["old@box"]; gone {
		t.Error("the 10-day-old cursor was not pruned by a 7-day TTL on rename")
	}
	if _, kept := res.Cursors["new@box"]; !kept {
		t.Error("the recent cursor was pruned")
	}
}

// TestWorksetCheckInvalidKind pins finding 11: a corrupted reference kind (with
// a workset_id) must report invalid_kind, not read as an empty-reference fact.
func TestWorksetCheckInvalidKind(t *testing.T) {
	root := model.Workset{ID: "ws-a", Name: "a", Project: "p", Version: 1, Entries: []model.Entry{
		{Kind: "junk", WorksetID: "ws-b", Phase: model.PhaseTodo},
	}}
	c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			return worksetSearchResponse(model.Workset{ID: "ws-a"})
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-a":
			return worksetDocResponse(root, 1, 1)
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})

	rep, err := c.CheckWorkset(context.Background(), "a")
	if err != nil {
		t.Fatalf("CheckWorkset: %v", err)
	}
	found := false
	for _, f := range rep.Findings {
		if f.Kind == "invalid_kind" {
			found = true
			if !strings.Contains(f.Detail, "junk") {
				t.Errorf("invalid_kind detail does not name the kind: %s", f.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("no invalid_kind finding: %+v", rep.Findings)
	}
}

// TestWorksetSchemaReadRefusalAndRecheck pins finding 7: a 403 on the mapping
// GET is reported as a read grant (not a write grant), and it is not cached —
// a later successful check clears the refusal.
func TestWorksetSchemaReadRefusalAndRecheck(t *testing.T) {
	gets := 0
	c, _ := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		switch {
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_mapping":
			gets++
			if gets == 1 {
				return http.StatusForbidden, `{"status":403}`
			}
			return http.StatusOK, `{"velruna-worksets":{"mappings":{"_meta":{"velruna_worksets_schema":2}}}}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})

	err := c.RequireWorksetV2(context.Background())
	if !errors.Is(err, ErrWorksetV2) {
		t.Fatalf("RequireWorksetV2 = %v, want ErrWorksetV2", err)
	}
	if !strings.Contains(err.Error(), "grant mapping read") {
		t.Errorf("read refusal must name the read grant, got: %v", err)
	}
	if strings.Contains(err.Error(), "grant mapping write") {
		t.Errorf("read refusal must not name a write grant, got: %v", err)
	}
	// The refusal is not cached: the next call re-checks and now succeeds.
	if err := c.RequireWorksetV2(context.Background()); err != nil {
		t.Fatalf("RequireWorksetV2 after the grant: %v", err)
	}
}

// TestWorksetAddConcurrentCycleRollback pins finding 1: the pre-write cycle
// check is check-then-act, so a concurrent add of the reverse edge can slip in
// and close a cycle. The post-write re-check must detect it and roll the
// just-added reference back.
func TestWorksetAddConcurrentCycleRollback(t *testing.T) {
	var mu sync.Mutex
	aDoc := model.Workset{ID: "ws-a", Name: "a", Project: "p", Version: 1}
	bGets := 0

	c, fake := newFakeClientCfg(t, worksetTestConfig, func(r recordedRequest) (int, string) {
		if code, body, ok := worksetPrelude(r); ok {
			return code, body
		}
		switch {
		case r.Method == http.MethodPost && r.Path == "/"+worksetTestIndex+"/_search":
			if strings.Contains(r.Body, `"name":"a"`) {
				return worksetSearchResponse(model.Workset{ID: "ws-a"})
			}
			if strings.Contains(r.Body, `"name":"b"`) {
				return worksetSearchResponse(model.Workset{ID: "ws-b"})
			}
			return worksetSearchResponse()
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-a":
			mu.Lock()
			d := aDoc
			mu.Unlock()
			return worksetDocResponse(d, 5, 2)
		case r.Method == http.MethodGet && r.Path == "/"+worksetTestIndex+"/_doc/ws-b":
			mu.Lock()
			bGets++
			n := bGets
			mu.Unlock()
			if n >= 3 {
				// The reverse edge "commits" between the pre-write check (get #2)
				// and the post-write re-check (get #3): b now reaches a.
				return worksetDocResponse(model.Workset{ID: "ws-b", Name: "b", Project: "p", Version: 1,
					Entries: []model.Entry{{Kind: model.KindWorkset, WorksetID: "ws-a", Phase: model.PhaseTodo}}}, 5, 2)
			}
			return worksetDocResponse(model.Workset{ID: "ws-b", Name: "b", Project: "p", Version: 1}, 5, 2)
		case r.Method == http.MethodPut && r.Path == "/"+worksetTestIndex+"/_doc/ws-a":
			var incoming model.Workset
			if err := json.Unmarshal([]byte(r.Body), &incoming); err != nil {
				return http.StatusBadRequest, `{"error":"bad body"}`
			}
			mu.Lock()
			aDoc = incoming
			mu.Unlock()
			return http.StatusOK, `{"result":"updated"}`
		}
		return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
	})

	_, err := c.AddEntries(context.Background(), "a", WorksetAdd{WorksetNames: []string{"b"}})
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("err = %v, want a cycle refusal after the concurrent reverse edge", err)
	}
	if !strings.Contains(err.Error(), "rolled back") {
		t.Errorf("error does not name the rollback: %v", err)
	}
	mu.Lock()
	final := aDoc
	mu.Unlock()
	for _, e := range final.Entries {
		if e.EffectiveKind() == model.KindWorkset && e.WorksetID == "ws-b" {
			t.Errorf("the a -> b reference survived the rollback: %#v", final.Entries)
		}
	}
	if journals := worksetJournalRequests(fake); len(journals) != 0 {
		t.Errorf("a rolled-back add wrote %d journal rows (the add was undone)", len(journals))
	}
}
