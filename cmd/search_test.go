package cmd

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestParseRFC3339Bound pins the shared window-bound parser: empty is "no
// bound", a full RFC3339 timestamp parses, and a date-only value is refused
// (it would silently mean local midnight against UTC-stored timestamps).
func TestParseRFC3339Bound(t *testing.T) {
	if got, err := parseRFC3339Bound("test", "--since", ""); err != nil || !got.IsZero() {
		t.Errorf("empty bound = (%v, %v), want (zero, nil)", got, err)
	}
	if got, err := parseRFC3339Bound("test", "--since", "  "); err != nil || !got.IsZero() {
		t.Errorf("blank bound = (%v, %v), want (zero, nil)", got, err)
	}
	got, err := parseRFC3339Bound("test", "--since", "2026-12-01T00:00:00Z")
	if err != nil {
		t.Fatalf("valid bound: %v", err)
	}
	if !got.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("parsed = %v, want 2026-12-01T00:00:00Z", got)
	}
	if _, err := parseRFC3339Bound("test", "--since", "2026-12-01"); err == nil ||
		!strings.Contains(err.Error(), "RFC3339") {
		t.Errorf("date-only bound = %v, want an RFC3339 error", err)
	}
	if _, err := parseRFC3339Bound("test", "--since", "soon"); err == nil ||
		!strings.Contains(err.Error(), "RFC3339") {
		t.Errorf("garbage bound = %v, want an RFC3339 error", err)
	}
}

// TestCLISearchNavFlags pins the search activity-window and author flags end
// to end: the clauses reach the store as a range on updated_at and a match on
// author, and malformed shapes are refused before any store contact.
func TestCLISearchNavFlags(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  []string
		wantReq  []string
		deny     []string
	}{
		{
			name:     "window and author reach the wire",
			args:     []string{"search", "q", "--since", "2026-12-01T00:00:00Z", "--until", "2026-12-07T00:00:00Z", "--author", "mrnobody"},
			wantCode: 0,
			wantOut:  []string{"no matches"},
			wantReq: []string{`"range"`, `"updated_at"`, `"gte":"2026-12-01T00:00:00Z"`,
				`"lte":"2026-12-07T00:00:00Z"`, `"match"`, `"author":"mrnobody"`},
		},
		{
			name:     "author alone is a match clause",
			args:     []string{"search", "q", "--author", "agent-pro"},
			wantCode: 0,
			wantOut:  []string{"no matches"},
			wantReq:  []string{`"match"`, `"author":"agent-pro"`},
			deny:     []string{`"range"`},
		},
		{
			name:     "bad since is refused before the store",
			args:     []string{"search", "q", "--since", "not-a-date"},
			wantCode: 1,
			wantOut:  []string{"RFC3339"},
			deny:     []string{"/_search"},
		},
		{
			name:     "date-only since is refused",
			args:     []string{"search", "q", "--since", "2026-12-01"},
			wantCode: 1,
			wantOut:  []string{"RFC3339"},
			deny:     []string{"/_search"},
		},
		{
			name:     "since after until is refused",
			args:     []string{"search", "q", "--since", "2026-12-07T00:00:00Z", "--until", "2026-12-01T00:00:00Z"},
			wantCode: 1,
			wantOut:  []string{"--since is after --until"},
			deny:     []string{"/_search"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, calls := startTrimFake(t, false)
			out, code := runCLISubprocess(t, fake.URL, tc.args...)
			if code != tc.wantCode {
				t.Errorf("exit = %d, want %d (output: %s)", code, tc.wantCode, out)
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(out, want) {
					t.Errorf("output missing %q: %s", want, out)
				}
			}
			snapshot := calls()
			for _, want := range tc.wantReq {
				found := false
				for _, r := range snapshot {
					if strings.Contains(r.body, want) || strings.Contains(r.path, want) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("no request carries %q (requests: %d)", want, len(snapshot))
				}
			}
			for _, bad := range tc.deny {
				for _, r := range snapshot {
					if strings.Contains(r.body, bad) || strings.Contains(r.path, bad) {
						t.Errorf("denied %q appears in a request: %s %s", bad, r.method, r.path)
					}
				}
			}
		})
	}
}

// TestCLISearchDriftNoteEndToEnd pins the note's CLI surface: on a store
// whose author field is text, the search answer carries the analyzed-match
// caveat as a note line — the drift feature exists for this surface, so the
// rendering itself must be pinned (the client level pins meta.Notes, the MCP
// level pins factsOutput.Notes; this pins the CLI note line).
func TestCLISearchDriftNoteEndToEnd(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/velruna/_mapping":
			_, _ = w.Write([]byte(`{"velruna":{"mappings":{"properties":{"author":{"type":"text"}}}}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_search"):
			_, _ = w.Write([]byte(`{"took":1,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"acknowledged":true}`))
		}
	}))
	t.Cleanup(fake.Close)
	out, code := runCLISubprocess(t, fake.URL, "search", "q", "--author", "mrnobody")
	if code != 0 {
		t.Fatalf("search exited %d, want 0; output: %s", code, out)
	}
	if !strings.Contains(out, "note: author filter is analyzed on this store") {
		t.Errorf("the CLI answer must carry the drift note, got: %s", out)
	}
}
