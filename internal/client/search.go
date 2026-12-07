package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/NemoNobody/velruna/internal/model"

	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
)

// NavFilters narrows a search or a project listing by activity window and
// authorship. The zero value means "no filter". Since/Until bound updated_at
// (activity — "what moved in this window"), with the same RFC3339 semantics
// the journal window uses at the edge. Author is an authorship label; see
// annotateAuthorFilter for the drifted-store caveat the answer carries.
type NavFilters struct {
	Since  time.Time
	Until  time.Time
	Author string
}

// Search performs a keyword search, capped to limit hits. limit <= 0 means
// "no caller cap": the size is then NavSizeCap (1000), not the server's
// default of 10, which would silently truncate. Relevance order is
// OpenSearch's. f narrows by activity window and author (zero = no filter).
func (c *Client) Search(ctx context.Context, query, project, category, status, keyword string, f NavFilters, limit int) ([]model.Fact, SearchMeta, error) {
	facts, meta, err := c.search(ctx, buildSearchBody(query, project, category, status, keyword, f, limit))
	if err != nil {
		return facts, meta, err
	}
	c.annotateAuthorFilter(ctx, &meta, f.Author)
	return facts, meta, nil
}

// List returns all facts for a project whose key starts with prefix.
// An empty prefix lists the whole project. A prefix may carry the trailing
// '*' sugar ("state:*" == "state:"); a '*' anywhere else is rejected.
//
// sort: "updated" (newest activity first — the session-start use-case: what
// moved since last time) or "key" (stable navigation order). Facts written
// before updated_at existed sort last under "updated" (missing:_last).
func (c *Client) List(ctx context.Context, project, prefix, sort string, f NavFilters) ([]model.Fact, SearchMeta, error) {
	p, err := NormalizePrefix(prefix)
	if err != nil {
		return nil, SearchMeta{}, err
	}
	facts, meta, err := c.search(ctx, buildProjectBody(project, p, sort, f))
	if err != nil {
		return facts, meta, err
	}
	c.annotateAuthorFilter(ctx, &meta, f.Author)
	return facts, meta, nil
}

// Keys returns facts whose key matches a prefix and/or a substring, across
// all projects (project == "" keeps the scope global). It is the key-level
// navigation tool: prefix answers "what is under this subtree", match
// answers "which keys mention this token". At least one of them is required:
// an unbounded key query is a context flood, not a search.
//
// match is a Lucene keyword pattern: '*' and '?' inside it are wildcards.
func (c *Client) Keys(ctx context.Context, prefix, match, project, status string) ([]model.Fact, SearchMeta, error) {
	p, err := NormalizePrefix(prefix)
	if err != nil {
		return nil, SearchMeta{}, err
	}
	if p == "" && match == "" {
		return nil, SearchMeta{}, fmt.Errorf("keys: provide a key prefix and/or a match pattern")
	}
	return c.search(ctx, buildKeysBody(p, match, project, status))
}

// buildSearchBody builds the search query body for a keyword search.
// The result budget matters as soon as one index holds bulk text (docs):
// an uncapped search ships every hit into the caller's context.
func buildSearchBody(query string, project, category, status, keyword string, f NavFilters, limit int) map[string]interface{} {
	filters := []map[string]interface{}{}
	if project != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"project": project}})
	}
	if category != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"category": category}})
	}
	if status != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"status": status}})
	}
	if keyword != "" {
		// A term filter on the keyword array: exact tag match, no analysis.
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"keywords": keyword}})
	}
	filters = applyNavFilters(filters, f)
	boolQuery := map[string]interface{}{
		"must": map[string]interface{}{
			// multi_match treats the query as text. query_string would parse
			// Lucene syntax, so keys like "proj:foo" or "foo(bar" would either
			// match the wrong field or fail with a 400.
			"multi_match": map[string]interface{}{
				"query":  query,
				"fields": []string{"value", "notes", "summary"},
			},
		},
	}
	if len(filters) > 0 {
		boolQuery["filter"] = filters
	}
	body := map[string]interface{}{
		"query": map[string]interface{}{"bool": boolQuery},
		// Exact totals, not the 10000-capped "gte" estimate: the truncation
		// advice ("of N matches") must be true at any store size, and the
		// counting cost is irrelevant at this store's scale.
		"track_total_hits": true,
	}
	if limit > 0 {
		body["size"] = limit
	} else {
		// "no cap": size is mandatory for predictability; the server default
		// of 10 silently truncates limit=0 queries.
		body["size"] = NavSizeCap
	}
	return body
}

// NavSizeCap is the explicit size for navigation queries (list/keys) and for
// "no cap" searches: without it OpenSearch returns 10 hits and callers
// silently receive an arbitrary subset.
const NavSizeCap = 1000

// buildProjectBody builds the search query body for a project lookup,
// optionally narrowed to a key prefix.
func buildProjectBody(project, prefix, sort string, f NavFilters) map[string]interface{} {
	filters := []map[string]interface{}{
		{"term": map[string]interface{}{"project": project}},
	}
	if prefix != "" {
		filters = append(filters, map[string]interface{}{
			"prefix": map[string]interface{}{"key": prefix},
		})
	}
	filters = applyNavFilters(filters, f)
	body := map[string]interface{}{
		"query":            map[string]interface{}{"bool": map[string]interface{}{"filter": filters}},
		"size":             NavSizeCap,
		"track_total_hits": true,
	}
	if sort == "updated" {
		body["sort"] = []map[string]interface{}{{
			"updated_at": map[string]interface{}{"order": "desc", "missing": "_last"},
		}}
	} else {
		body["sort"] = []map[string]interface{}{{"key": map[string]interface{}{"order": "asc"}}}
	}
	return body
}

// buildKeysBody builds the key-navigation query: AND of the given filters,
// sorted by key so the navigation output is stable.
func buildKeysBody(prefix, match, project, status string) map[string]interface{} {
	filters := []map[string]interface{}{}
	if prefix != "" {
		filters = append(filters, map[string]interface{}{
			"prefix": map[string]interface{}{"key": prefix},
		})
	}
	if match != "" {
		filters = append(filters, map[string]interface{}{
			"wildcard": map[string]interface{}{"key": "*" + match + "*"},
		})
	}
	if project != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"project": project}})
	}
	if status != "" {
		filters = append(filters, map[string]interface{}{"term": map[string]interface{}{"status": status}})
	}
	return map[string]interface{}{
		"query":            map[string]interface{}{"bool": map[string]interface{}{"filter": filters}},
		"sort":             []map[string]interface{}{{"key": map[string]interface{}{"order": "asc"}}},
		"size":             NavSizeCap,
		"track_total_hits": true,
	}
}

// SearchMeta carries query diagnostics that a facts-only return hides:
// Total is the cluster-side match count (the honest truncation signal: a
// page exactly filling the cap is a complete result), Skipped counts hits
// whose _source failed to decode — index corruption must never be silent.
// Notes carries filter diagnostics the answer edges surface (e.g. the
// author-filter caveat on a store whose author field is not keyword).
type SearchMeta struct {
	Total   int
	Skipped int
	Notes   []string
}

// applyNavFilters appends the activity-window and authorship clauses.
func applyNavFilters(filters []map[string]interface{}, f NavFilters) []map[string]interface{} {
	if !f.Since.IsZero() || !f.Until.IsZero() {
		range_ := map[string]interface{}{}
		if !f.Since.IsZero() {
			range_["gte"] = f.Since.Format(time.RFC3339)
		}
		if !f.Until.IsZero() {
			range_["lte"] = f.Until.Format(time.RFC3339)
		}
		filters = append(filters, map[string]interface{}{
			"range": map[string]interface{}{"updated_at": range_},
		})
	}
	if f.Author != "" {
		// match, not term: author is keyword in a current store (exact match on
		// the whole label) but text in a pre-marker store (analyzed). match
		// behaves correctly on both; term would silently miss on the drifted
		// one. annotateAuthorFilter tells the caller which store this is.
		filters = append(filters, map[string]interface{}{
			"match": map[string]interface{}{"author": f.Author},
		})
	}
	return filters
}

// authorTypeCache memoizes the stored author field type per STORE (effective
// node list + index name) for the process lifetime: the mapping cannot change
// in place (a re-index is a new store in practice), and the MCP server builds
// a fresh client per call, so a per-client cache would repeat the mapping read
// on every filtered call. The key follows the storeKey() pattern of the other
// process-wide gates: keying on the index name alone would serve one cluster's
// author type to another cluster reached after an endpoint change without a
// restart (the MCP server reloads its config per call).
var (
	authorTypeMu    sync.Mutex
	authorTypeCache = map[string]string{}
)

// resetAuthorTypeCache drops the process-wide author-type memo. Tests call it
// between subtests that pin different stored types for the same index name.
func resetAuthorTypeCache() {
	authorTypeMu.Lock()
	defer authorTypeMu.Unlock()
	authorTypeCache = map[string]string{}
}

// annotateAuthorFilter adds the drift caveat when the store's author field is
// not keyword: the match filter is then analyzed (single-token authors match
// exactly, multi-word authors loosely). The mapping read happens only when an
// author filter is in use, and only once per index per process.
func (c *Client) annotateAuthorFilter(ctx context.Context, meta *SearchMeta, author string) {
	if author == "" {
		return
	}
	t := c.authorFieldType(ctx)
	if t == "" || t == "keyword" {
		return
	}
	meta.Notes = append(meta.Notes, "author filter is analyzed on this store (author is "+t+", not keyword): single-token authors match exactly; multi-token authors (spaces or punctuation) match loosely; velruna_status reports the mapping drift")
}

// authorFieldType returns the stored type of the author field for this client's
// index ("", keyword, text, ...). "" when the read failed or the field is
// absent: a missing hint is better than a wrong one.
func (c *Client) authorFieldType(ctx context.Context) string {
	key := c.storeKey() + "|" + c.cfg.IndexName
	authorTypeMu.Lock()
	if t, ok := authorTypeCache[key]; ok {
		authorTypeMu.Unlock()
		return t
	}
	authorTypeMu.Unlock()
	// A failed read is NOT cached: a transient outage must not pin the store
	// to "unknown" for the process lifetime, and a persistent one (403) costs
	// one extra mapping read per author-filtered call — the honest price of
	// "a missing hint is better than a wrong one".
	t := c.readAuthorType(ctx)
	if t != "" {
		authorTypeMu.Lock()
		authorTypeCache[key] = t
		authorTypeMu.Unlock()
	}
	return t
}

// readAuthorType reads the facts-index mapping once and reports the stored
// type of the author field.
func (c *Client) readAuthorType(ctx context.Context) string {
	path := "/" + url.PathEscape(c.cfg.IndexName) + "/_mapping"
	status, body, err := c.doSavedObjectRequest(ctx, http.MethodGet, path, nil)
	if err != nil || status != http.StatusOK {
		return ""
	}
	var res map[string]struct {
		Mappings struct {
			Properties map[string]storedMappingField `json:"properties"`
		} `json:"mappings"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		return ""
	}
	for _, m := range res {
		if fld, ok := m.Mappings.Properties["author"]; ok {
			return storedType(fld)
		}
	}
	return ""
}

// search executes a search and returns the matching facts with meta.
func (c *Client) search(ctx context.Context, body map[string]interface{}) ([]model.Fact, SearchMeta, error) {
	data, _ := json.Marshal(body)
	resp, err := c.api.Search(ctx, &opensearchapi.SearchReq{
		Indices: []string{c.cfg.IndexName},
		Body:    bytes.NewReader(data),
	})
	if err != nil {
		return nil, SearchMeta{}, fmt.Errorf("search: %w", err)
	}
	meta := SearchMeta{Total: resp.Hits.Total.Value}
	var results []model.Fact
	for _, hit := range resp.Hits.Hits {
		var f model.Fact
		if err := json.Unmarshal(hit.Source, &f); err != nil {
			meta.Skipped++
			continue
		}
		results = append(results, f)
	}
	return results, meta, nil
}
