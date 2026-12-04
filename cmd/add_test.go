package cmd

import (
	"strings"
	"testing"

	"github.com/NemoNobody/velruna/internal/client"
)

// TestAddRejectsReservedProjectLabel pins the reserved @ namespace on the real
// CLI: the label is refused before config/store contact, while @rules + rule
// passes the label check and fails later on the dead store instead.
func TestAddRejectsReservedProjectLabel(t *testing.T) {
	for _, args := range [][]string{
		{"add", "k", "v", "rule", "--project", "@foo"},
		{"add", "k", "v", "config", "--project", "@rules"},
	} {
		out, code := runCLISubprocess(t, "http://127.0.0.1:9", args...)
		if code != 1 {
			t.Fatalf("%v exited %d, want 1; output: %s", args, code, out)
		}
		if !strings.Contains(out, "reserved") {
			t.Errorf("%v output does not name the reserved label: %s", args, out)
		}
	}

	out, code := runCLISubprocess(t, "http://127.0.0.1:9", "add", "k", "v", "rule", "--project", "@rules")
	if strings.Contains(out, "reserved") {
		t.Errorf("@rules + rule must pass the label check, got: %s", out)
	}
	if code == 0 {
		t.Errorf("a dead store must not exit 0; output: %s", out)
	}
}

// obsolete fact back to verified must say so (Add reports Changed=true on
// every resurrection path, so a bare "updated" would hide the status flip).
func TestAddVerbNamesResurrection(t *testing.T) {
	cases := []struct {
		name string
		res  client.AddResult
		want string
	}{
		{"birth", client.AddResult{Created: true}, "added"},
		{"correction", client.AddResult{Changed: true}, "updated"},
		{"touch", client.AddResult{}, "touched (same value)"},
		{"correction resurrection", client.AddResult{Changed: true, Resurrected: true}, "updated, resurrected an obsolete fact"},
	}
	for _, c := range cases {
		if got := addVerb(c.res); got != c.want {
			t.Errorf("%s: addVerb = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestAddSummaryNoteNamesTheDrop pins the CLI hint for a dropped summary: the
// resurrection branch reports Changed=true, so the note cannot be derived
// from the shape alone, and the advice must be CLI-executable (no `velruna
// patch` command exists).
func TestAddSummaryNoteNamesTheDrop(t *testing.T) {
	if got := addSummaryNote(client.AddResult{}); got != "" {
		t.Errorf("addSummaryNote (nothing dropped) = %q, want empty", got)
	}
	touch := addSummaryNote(client.AddResult{SummaryIgnored: true})
	if !strings.Contains(touch, "same-value touch") || !strings.Contains(touch, "correct the value") {
		t.Errorf("touch note = %q, want the same-value wording with CLI advice", touch)
	}
	resurrect := addSummaryNote(client.AddResult{Changed: true, Resurrected: true, SummaryIgnored: true})
	if !strings.Contains(resurrect, "stored value was unchanged") || strings.Contains(resurrect, "same-value touch") {
		t.Errorf("resurrect note = %q, want the unchanged-value wording, not the touch phrasing", resurrect)
	}
	for _, s := range []string{touch, resurrect} {
		if strings.Contains(s, "velruna patch") || strings.Contains(s, "velruna_patch") {
			t.Errorf("note = %q names a patch action; the CLI has no patch command and the note must stay CLI-executable", s)
		}
	}
}
