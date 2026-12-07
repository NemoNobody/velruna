package client

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestBuildSearchBodyNavFilters pins the wire shape of the activity window and
// author clauses: since/until become one range on updated_at (RFC3339), the
// author becomes a match (not a term — see applyNavFilters), and the zero
// value adds nothing.
func TestBuildSearchBodyNavFilters(t *testing.T) {
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	t.Run("zero filters add nothing", func(t *testing.T) {
		got := buildSearchBody("q", "", "", "", "", NavFilters{}, 0)
		filters := searchFilters(t, got)
		if len(filters) != 0 {
			t.Errorf("zero NavFilters produced %d clauses, want 0: %v", len(filters), filters)
		}
	})

	t.Run("window becomes a range on updated_at", func(t *testing.T) {
		got := buildSearchBody("q", "", "", "", "", NavFilters{Since: since, Until: until}, 0)
		rng := findRange(t, got, "updated_at")
		if rng["gte"] != since.Format(time.RFC3339) || rng["lte"] != until.Format(time.RFC3339) {
			t.Errorf("range = %v, want gte/lte RFC3339 of the window", rng)
		}
	})

	t.Run("open window emits one bound", func(t *testing.T) {
		got := buildSearchBody("q", "", "", "", "", NavFilters{Since: since}, 0)
		rng := findRange(t, got, "updated_at")
		if _, ok := rng["lte"]; ok {
			t.Errorf("open-ended window must not carry lte: %v", rng)
		}
		if rng["gte"] != since.Format(time.RFC3339) {
			t.Errorf("gte = %v, want the since bound", rng["gte"])
		}
	})

	t.Run("author becomes a match clause", func(t *testing.T) {
		got := buildSearchBody("q", "", "", "", "", NavFilters{Author: "mrnobody"}, 0)
		filters := searchFilters(t, got)
		var match map[string]interface{}
		for _, f := range filters {
			if m, ok := f["match"]; ok {
				match = m.(map[string]interface{})
			}
		}
		if match == nil {
			t.Fatalf("no match clause in %v", filters)
		}
		if match["author"] != "mrnobody" {
			t.Errorf("match author = %v, want mrnobody", match["author"])
		}
	})
}

// TestBuildProjectBodyNavFilters is the list-side twin: the same clauses
// reach the project query body.
func TestBuildProjectBodyNavFilters(t *testing.T) {
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	got := buildProjectBody("p", "", "key", NavFilters{Since: since, Author: "agent"})
	filters := searchFilters(t, got)
	var foundRange, foundMatch bool
	for _, f := range filters {
		if r, ok := f["range"]; ok {
			foundRange = true
			if r.(map[string]interface{})["updated_at"] == nil {
				t.Error("range clause must target updated_at")
			}
		}
		if m, ok := f["match"]; ok {
			foundMatch = true
			if m.(map[string]interface{})["author"] != "agent" {
				t.Errorf("match author = %v, want agent", m.(map[string]interface{})["author"])
			}
		}
	}
	if !foundRange || !foundMatch {
		t.Errorf("expected range+match clauses, got %v", filters)
	}
}

// TestSearchAuthorDriftHint pins the drift branch of the author filter: on a
// store whose author field is NOT keyword the answer carries the analyzed-
// match caveat; on a keyword store it stays silent; and without an author
// filter the mapping is never read.
func TestSearchAuthorDriftHint(t *testing.T) {
	mappingBody := func(authorType string) string {
		return `{"velruna":{"mappings":{"properties":{"author":{"type":"` + authorType + `"}}}}}`
	}
	emptySearch := `{"took":1,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`

	cases := []struct {
		name       string
		authorType string
		wantNote   bool
		wantRead   bool
	}{
		{"text store warns", "text", true, true},
		{"keyword store is silent", "keyword", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// newFakeClient resets the process caches (resetProcessCaches),
			// including the author-type memo.
			c, fake := newFakeClient(t, func(r recordedRequest) (int, string) {
				switch {
				case r.Method == http.MethodGet && r.Path == "/velruna/_mapping":
					return http.StatusOK, mappingBody(tc.authorType)
				case r.Method == http.MethodPost && r.Path == "/velruna/_search":
					return http.StatusOK, emptySearch
				}
				return http.StatusInternalServerError, `{"status":500,"error":"unexpected: ` + r.Method + ` ` + r.Path + `"}`
			})
			_, meta, err := c.Search(context.Background(), "q", "", "", "", "", NavFilters{Author: "mrnobody"}, 10)
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if got := len(fake.requestsFor(http.MethodGet, "/velruna/_mapping")); (got > 0) != tc.wantRead {
				t.Errorf("mapping reads = %d, want read=%v", got, tc.wantRead)
			}
			if (len(meta.Notes) > 0) != tc.wantNote {
				t.Fatalf("notes = %v, want note=%v", meta.Notes, tc.wantNote)
			}
			if tc.wantNote && !strings.Contains(meta.Notes[0], "analyzed") {
				t.Errorf("note = %q, want the analyzed-match caveat", meta.Notes[0])
			}
		})
	}

	t.Run("no author filter reads no mapping", func(t *testing.T) {
		c, fake := newFakeClient(t, func(r recordedRequest) (int, string) {
			if r.Method == http.MethodPost && r.Path == "/velruna/_search" {
				return http.StatusOK, emptySearch
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected: ` + r.Method + ` ` + r.Path + `"}`
		})
		if _, _, err := c.Search(context.Background(), "q", "", "", "", "", NavFilters{}, 10); err != nil {
			t.Fatalf("Search: %v", err)
		}
		if got := fake.requestsFor(http.MethodGet, "/velruna/_mapping"); len(got) != 0 {
			t.Errorf("mapping reads = %d without an author filter, want 0", len(got))
		}
	})
}

// searchFilters extracts the bool.filter clauses of a query body. It accepts
// both shapes: the Go-built map ([]map[string]interface{}) and the
// JSON-round-tripped one ([]interface{}).
func searchFilters(t *testing.T, body map[string]interface{}) []map[string]interface{} {
	t.Helper()
	q, ok := body["query"].(map[string]interface{})["bool"].(map[string]interface{})
	if !ok {
		t.Fatalf("body has no query.bool: %v", body)
	}
	raw, ok := q["filter"]
	if !ok {
		return nil
	}
	switch fs := raw.(type) {
	case []map[string]interface{}:
		return fs
	case []interface{}:
		var out []map[string]interface{}
		for _, item := range fs {
			m, ok := item.(map[string]interface{})
			if !ok {
				t.Fatalf("filter clause is not an object: %T", item)
			}
			out = append(out, m)
		}
		return out
	}
	t.Fatalf("filter has unexpected type %T", raw)
	return nil
}

// findRange returns the range bounds of one field in a query body.
func findRange(t *testing.T, body map[string]interface{}, field string) map[string]interface{} {
	t.Helper()
	for _, f := range searchFilters(t, body) {
		r, ok := f["range"].(map[string]interface{})
		if !ok {
			continue
		}
		if bounds, ok := r[field].(map[string]interface{}); ok {
			return bounds
		}
	}
	t.Fatalf("no range clause on %q in %v", field, body)
	return nil
}

// The JSON round-trip guard: the clauses must survive marshalling (the body
// is sent as JSON, and a typo in a clause key is invisible in Go maps).
func TestNavFiltersBodyMarshals(t *testing.T) {
	body := buildSearchBody("q", "", "", "", "", NavFilters{
		Since:  time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Author: "mrnobody",
	}, 5)
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back map[string]interface{}
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	filters := searchFilters(t, back)
	if len(filters) != 2 {
		t.Fatalf("round-tripped body has %d clauses, want 2: %v", len(filters), filters)
	}
}

// TestAuthorTypeCachePerStore pins the cache key after the pro review: two
// stores reached at DIFFERENT endpoints under the SAME index name must not
// share the author type. The MCP server reloads its config per call, so an
// endpoint change without a restart must not serve one cluster's author type
// (keying on the index name alone did exactly that).
func TestAuthorTypeCachePerStore(t *testing.T) {
	const emptySearch = `{"took":1,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`
	respond := func(mapping string) func(recordedRequest) (int, string) {
		return func(r recordedRequest) (int, string) {
			switch {
			case r.Method == http.MethodGet && r.Path == "/velruna/_mapping":
				return http.StatusOK, mapping
			case r.Method == http.MethodPost && r.Path == "/velruna/_search":
				return http.StatusOK, emptySearch
			}
			return http.StatusInternalServerError, `{"status":500,"error":"unexpected"}`
		}
	}

	// BOTH clients exist before either search: newFakeClient resets the
	// process caches, so creating store B after store A's search would clear
	// the memo and the poisoning could not show.
	cA, _ := newFakeClient(t, respond(`{"velruna":{"mappings":{"properties":{"author":{"type":"text"}}}}}`))
	cB, _ := newFakeClient(t, respond(`{"velruna":{"mappings":{"properties":{"author":{"type":"keyword"}}}}}`))

	// Store A: author=text (a drifted store) — the note must appear and the
	// memo now holds store A's type.
	_, metaA, err := cA.Search(context.Background(), "q", "", "", "", "", NavFilters{Author: "mrnobody"}, 10)
	if err != nil {
		t.Fatalf("Search A: %v", err)
	}
	if len(metaA.Notes) == 0 || !strings.Contains(metaA.Notes[0], "analyzed") {
		t.Errorf("store A (text) must carry the note, got %v", metaA.Notes)
	}

	// Store B: a DIFFERENT endpoint, the SAME index name, author=keyword —
	// the memo must not serve store A's type.
	_, metaB, err := cB.Search(context.Background(), "q", "", "", "", "", NavFilters{Author: "mrnobody"}, 10)
	if err != nil {
		t.Fatalf("Search B: %v", err)
	}
	if len(metaB.Notes) != 0 {
		t.Errorf("store B (keyword) must stay silent, got %v (cross-store cache poisoning?)", metaB.Notes)
	}
}
