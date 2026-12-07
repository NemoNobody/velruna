package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/NemoNobody/velruna/internal/model"
)

// The summary is the store's table of contents: a one-line listing must
// show it instead of a long value (facts stored before summaries existed
// keep showing the value).
func TestPrintFactsPrefersSummary(t *testing.T) {
	var buf bytes.Buffer
	facts := []model.Fact{
		{Key: "k1", Value: strings.Repeat("v", 100), Summary: "toc of k1", Status: "verified"},
		{Key: "k2", Value: "plain value", Status: "verified"},
	}
	if err := printFacts(&buf, facts, time.Now()); err != nil {
		t.Fatalf("printFacts: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "k1: toc of k1 [summary]") {
		t.Errorf("a summarized fact must list its summary, got: %s", out)
	}
	if !strings.Contains(out, "k2: plain value") {
		t.Errorf("a fact without a summary must list its value, got: %s", out)
	}
	if strings.Contains(out, strings.Repeat("v", 100)) {
		t.Errorf("a summarized value must not bloat the listing, got: %s", out)
	}
}

// TestCLIListNavFlags pins the list activity-window and author flags: the
// clauses reach the store, and malformed shapes are refused before any store
// contact (the search edge pins the same contract; list keeps its own).
func TestCLIListNavFlags(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  []string
		wantReq  []string
		deny     []string
	}{
		{
			name:     "author reaches the wire",
			args:     []string{"list", "proj", "--author", "mrnobody"},
			wantCode: 0,
			wantOut:  []string{`no facts for project "proj"`},
			wantReq:  []string{`"match"`, `"author":"mrnobody"`},
		},
		{
			name:     "window reaches the wire",
			args:     []string{"list", "proj", "--since", "2026-12-01T00:00:00Z"},
			wantCode: 0,
			wantOut:  []string{`no facts for project "proj"`},
			wantReq:  []string{`"range"`, `"updated_at"`, `"gte":"2026-12-01T00:00:00Z"`},
			deny:     []string{`"match"`},
		},
		{
			name:     "bad since is refused before the store",
			args:     []string{"list", "proj", "--since", "yesterday"},
			wantCode: 1,
			wantOut:  []string{"RFC3339"},
			deny:     []string{"/_search"},
		},
		{
			name:     "since after until is refused",
			args:     []string{"list", "proj", "--since", "2026-12-07T00:00:00Z", "--until", "2026-12-01T00:00:00Z"},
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

// get shows the summary next to the value when one is stored.
func TestPrintFactShowsSummary(t *testing.T) {
	var buf bytes.Buffer
	f := &model.Fact{Key: "k", Value: "v", Summary: "toc", Status: "verified", Category: "config", Project: "p"}
	if err := printFact(&buf, f, time.Now(), false, nil, 0, 0, nil); err != nil {
		t.Fatalf("printFact: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "value: v\nsummary: toc\n") {
		t.Errorf("the summary must render right after the value, got: %s", out)
	}
}
