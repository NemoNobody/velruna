package cmd

import (
	"strings"
	"testing"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/config"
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

// TestValueWarnNote pins the soft-threshold helper: silent under the
// threshold, silent when the write stored nothing (a same-value touch),
// silent when the threshold is off (0), and a warning that names both
// numbers plus the real hard limit when the value lands above it.
func TestValueWarnNote(t *testing.T) {
	cfg := &config.Config{ValueWarnBytes: 10}
	if got := valueWarnNote(cfg, "short", true); got != "" {
		t.Errorf("under the threshold must stay silent, got: %s", got)
	}
	got := valueWarnNote(cfg, "this is longer than ten bytes", true)
	if !strings.Contains(got, "29 bytes") || !strings.Contains(got, "value_warn_bytes (10)") ||
		!strings.Contains(got, "http.max_content_length") {
		t.Errorf("warning must name the size, the threshold and the hard limit, got: %s", got)
	}
	if valueWarnNote(cfg, "this is longer than ten bytes", false) != "" {
		t.Error("a touch that stored nothing must stay silent")
	}
	off := &config.Config{ValueWarnBytes: 0}
	if valueWarnNote(off, "this is longer than ten bytes", true) != "" {
		t.Error("threshold 0 must disable the warning")
	}
}

// TestAddValueWarnEndToEnd pins the CLI answer: with a lowered threshold the
// write is ACCEPTED and the warning rides the answer (the hard limit is the
// cluster's, not velruna's — a refusal would be the wrong tool).
func TestAddValueWarnEndToEnd(t *testing.T) {
	fake, _ := startTrimFake(t, false)
	out, code := runCLISubprocessEnv(t, fake.URL, []string{"VELRUNA_VALUE_WARN_BYTES=8"},
		"add", "k", "hello world value", "config")
	if code != 0 {
		t.Fatalf("add exited %d, want 0 (the write must be accepted); output: %s", code, out)
	}
	if !strings.Contains(out, "value_warn_bytes") || !strings.Contains(out, "http.max_content_length") {
		t.Errorf("the accepted write must carry the warning, got: %s", out)
	}

	out, code = runCLISubprocessEnv(t, fake.URL, []string{"VELRUNA_VALUE_WARN_BYTES=1000"},
		"add", "k2", "short", "config")
	if code != 0 {
		t.Fatalf("add exited %d, want 0; output: %s", code, out)
	}
	if strings.Contains(out, "value_warn_bytes") {
		t.Errorf("under the threshold must stay silent, got: %s", out)
	}
}
