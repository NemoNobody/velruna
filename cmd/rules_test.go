package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/NemoNobody/velruna/rules"
)

func TestRulesRenderSections(t *testing.T) {
	text, err := rulesRender("contract", false, false)
	if err != nil {
		t.Fatalf("rulesRender(contract): %v", err)
	}
	if !strings.HasPrefix(text, "## Tool contract (non-negotiable)\n") {
		t.Errorf("contract section starts with %q", strings.SplitN(text, "\n", 2)[0])
	}
	if strings.HasPrefix(text, "---") {
		t.Error("default output includes the YAML frontmatter")
	}

	full, err := rulesRender("main", true, false)
	if err != nil {
		t.Fatalf("rulesRender(full): %v", err)
	}
	for _, want := range []string{"## Main\n", "## Tool contract", "## Recommendations", "## User rules"} {
		if !strings.Contains(full, want) {
			t.Errorf("full output lacks %q", want)
		}
	}
	if strings.HasPrefix(full, "---") {
		t.Error("full output includes the YAML frontmatter")
	}

	withFM, err := rulesRender("main", false, true)
	if err != nil {
		t.Fatalf("rulesRender(with frontmatter): %v", err)
	}
	if !strings.HasPrefix(withFM, "---\n") {
		t.Error("--with-frontmatter output does not start with the YAML block")
	}
	if !strings.Contains(withFM, "## Main") {
		t.Error("--with-frontmatter output lost the section")
	}

	if _, err := rulesRender("nope", false, false); err == nil {
		t.Fatal("an unknown section was accepted")
	}
}

func TestRulesRenderTrimsSection(t *testing.T) {
	if _, err := rulesRender(" main ", false, false); err != nil {
		t.Fatalf("a section with surrounding spaces was rejected: %v", err)
	}
}

// TestRulesCmdOutputSeparation pins the promise behind
// `velruna rules > AGENTS.md`: stdout carries only the pack (no caveat), the
// caveat goes to stderr, and the JSON mode keeps stdout valid JSON.
func TestRulesCmdOutputSeparation(t *testing.T) {
	cmd := RulesCmd()
	var out, errb bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errb)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rules: %v", err)
	}
	if !strings.HasPrefix(out.String(), "## Main\n") {
		t.Errorf("stdout starts with %q, want the Main heading", strings.SplitN(out.String(), "\n", 2)[0])
	}
	if strings.Contains(out.String(), "note:") {
		t.Error("the caveat leaked into stdout: a redirect would not be a clean rule file")
	}
	if !strings.Contains(errb.String(), "advisory") {
		t.Errorf("stderr = %q, want the advisory caveat", errb.String())
	}

	cmd = RulesCmd()
	out.Reset()
	errb.Reset()
	cmd.SetOut(&out)
	cmd.SetErr(&errb)
	cmd.SetArgs([]string{"--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rules --json: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(out.String()), "{") {
		t.Errorf("--json stdout is not a JSON object: %q", out.String())
	}
	var anyObj map[string]any
	if err := json.Unmarshal(out.Bytes(), &anyObj); err != nil {
		t.Errorf("--json stdout is not valid JSON: %v", err)
	}
	if _, ok := anyObj["advisory"]; !ok {
		t.Error("--json output lacks the advisory field")
	}
	if !strings.Contains(errb.String(), "advisory") {
		t.Error("--json dropped the stderr caveat")
	}
}

// TestRulesFullWithFrontmatterReproducesTheFile pins the documented digest
// claim: the full pack with its frontmatter is byte-for-byte the repository
// file, so the reported sha256 is reproducible by a user.
func TestRulesFullWithFrontmatterReproducesTheFile(t *testing.T) {
	text, err := rulesRender("", true, true)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../rules/velruna.md")
	if err != nil {
		t.Fatalf("read rules/velruna.md: %v", err)
	}
	if text != string(raw) {
		t.Errorf("full+frontmatter differs from rules/velruna.md (len %d vs %d)", len(text), len(raw))
	}
	want := sha256.Sum256(raw)
	if got := sha256.Sum256([]byte(text)); got != want {
		t.Errorf("sha256 = %s, want %s", hex.EncodeToString(got[:]), hex.EncodeToString(want[:]))
	}
	if rules.SHA256() != hex.EncodeToString(want[:]) {
		t.Errorf("rules.SHA256() = %q, want the file digest", rules.SHA256())
	}
}

func TestRulesJSONPayload(t *testing.T) {
	text, err := rulesRender("main", false, false)
	if err != nil {
		t.Fatal(err)
	}
	out := rulesJSONPayloadFor("main", false, text)
	if !out.Advisory {
		t.Error("advisory = false, want true")
	}
	if len(out.OutrankedBy) == 0 {
		t.Error("outranked_by is empty")
	}
	if len(out.SHA256) != 64 {
		t.Errorf("sha256 = %q, want 64 hex chars", out.SHA256)
	}
	if out.Version == "" {
		t.Error("version is empty (a plain source build should still say dev)")
	}
	if len(out.Sections) != 4 {
		t.Errorf("sections = %d, want 4", len(out.Sections))
	}
	if out.Section != "main" || out.Full {
		t.Errorf("section/full = %q/%v, want main/false", out.Section, out.Full)
	}

	fullText, err := rulesRender("main", true, false)
	if err != nil {
		t.Fatal(err)
	}
	full := rulesJSONPayloadFor("main", true, fullText)
	if full.Section != "" {
		t.Errorf("section = %q with full=true, want empty", full.Section)
	}
	if !full.Full {
		t.Error("full = false, want true")
	}
}
