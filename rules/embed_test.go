package rules

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// TestEmbedMatchesTheFile pins the single source of truth: the embedded text
// is byte-for-byte the repository file, and the advertised sha256 is that
// file's digest (what a user gets from `sha256sum rules/velruna.md`).
func TestEmbedMatchesTheFile(t *testing.T) {
	rawFile, err := os.ReadFile("velruna.md")
	if err != nil {
		t.Fatalf("read velruna.md: %v", err)
	}
	if Full() != string(rawFile) {
		t.Fatal("embedded pack differs from rules/velruna.md")
	}
	sum := sha256.Sum256(rawFile)
	if got, want := SHA256(), hex.EncodeToString(sum[:]); got != want {
		t.Errorf("SHA256 = %q, want %q", got, want)
	}
	if len(SHA256()) != 64 {
		t.Errorf("SHA256 length = %d, want 64", len(SHA256()))
	}
}

// TestSectionMap pins the public slugs: they are CLI flags and the MCP
// `section` argument, so renaming one is a breaking change.
func TestSectionMap(t *testing.T) {
	want := []string{"main", "contract", "recommendations", "user-rules"}
	got := Sections()
	if len(got) != len(want) {
		t.Fatalf("sections = %v, want %d", got, len(want))
	}
	for i, slug := range want {
		if got[i].Slug != slug {
			t.Errorf("section %d slug = %q, want %q", i, got[i].Slug, slug)
		}
		if got[i].Title == "" {
			t.Errorf("section %q has no title", slug)
		}
	}
	main, ok := Lookup("main")
	if !ok {
		t.Fatal("main section is missing")
	}
	// Main owns its "###" subsections; a naive split on any "##" would cut them.
	if !strings.Contains(main.Text, "### CLI & config") || !strings.Contains(main.Text, "### Tool index") {
		t.Errorf("main section does not include its subsections:\n%s", firstLines(main.Text, 5))
	}
	if !strings.HasPrefix(lf(main.Text), "## Main\n") {
		t.Errorf("main section does not start at its heading: %q", firstLines(main.Text, 1))
	}
	if _, ok := Lookup("nope"); ok {
		t.Error("unknown section resolved")
	}
}

// TestFrontmatterAndBody pins the frontmatter split: the body (used for
// AGENTS.md pastes and the default MCP text) must not start with the YAML
// block, the metadata must be available separately, and the two halves must add
// up to the original bytes so --full --with-frontmatter reproduces the file.
func TestFrontmatterAndBody(t *testing.T) {
	if !strings.HasPrefix(lf(Frontmatter()), "---\n") {
		t.Fatalf("frontmatter = %q, want a YAML block", firstLines(Frontmatter(), 1))
	}
	if strings.HasPrefix(Body(), "---") {
		t.Fatalf("body still starts with the frontmatter: %q", firstLines(Body(), 1))
	}
	if !strings.HasPrefix(Body(), "# velruna") {
		t.Errorf("body starts with %q, want the pack title", firstLines(Body(), 1))
	}
	if got := Frontmatter() + Body(); got != Full() {
		t.Error("frontmatter + body does not reproduce the embedded file")
	}
	meta := Metadata()
	if meta.Name == "" || meta.Description == "" {
		t.Errorf("metadata = %+v, want name and description", meta)
	}
}

// TestSplitFrontmatterCRLF pins the Windows-checkout tolerance: the parser
// accepts CRLF delimiters, still separates the metadata, and keeps the body
// starting at the title.
func TestSplitFrontmatterCRLF(t *testing.T) {
	fm, body := splitFrontmatter("---\r\nname: x\r\ndescription: y\r\n---\r\n\r\n# title\r\n")
	if !strings.HasPrefix(fm, "---\r\n") {
		t.Fatalf("fm = %q, want the CRLF block", fm)
	}
	if strings.HasPrefix(body, "---") || !strings.HasPrefix(body, "# title") {
		t.Fatalf("body = %q, want the title", body)
	}
	if fm+body != "---\r\nname: x\r\ndescription: y\r\n---\r\n\r\n# title\r\n" {
		t.Error("CRLF halves do not reproduce the input")
	}
}

// TestAdvisoryBanner keeps the pack self-framing even when it is copied into a
// file without the tool envelope: the banner lives in the Main section, so the
// default `velruna rules > AGENTS.md` output carries it.
func TestAdvisoryBanner(t *testing.T) {
	body := Body()
	if !strings.Contains(body, "Advisory.") {
		t.Error("the pack has no advisory banner")
	}
	main, _ := Lookup("main")
	if !strings.Contains(main.Text, "Advisory.") {
		t.Error("the default Main section has no advisory banner")
	}
	if len(OutrankedBy()) == 0 {
		t.Error("OutrankedBy is empty")
	}
	if AdvisoryNote == "" {
		t.Error("AdvisoryNote is empty")
	}
}

// lf normalizes a string for the line-prefix assertions: the production code
// accepts CRLF checkouts, so the suite must not reject one.
func lf(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}
