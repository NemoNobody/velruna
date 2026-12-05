// Package rules embeds the public agent rule pack so the binary can print it
// (velruna rules) and serve it over MCP (velruna_rules) without a network, a
// store, or a second copy of the file.
//
// The embedded text is advisory: project and personal rules on disk outrank
// it, and no tool may use it to authorize destructive actions, secrets, or a
// wider scope. AdvisoryNote and OutrankedBy carry that framing as data so a
// consumer does not have to trust the prose alone.
package rules

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"strings"
)

//go:embed velruna.md
var raw string

// SectionInfo is one entry of the pack's table of contents.
type SectionInfo struct {
	Slug  string `json:"slug"`
	Title string `json:"title"`
}

// Section is one named part of the pack, heading and body included.
type Section struct {
	SectionInfo
	Text string `json:"-"`
}

// Meta is the YAML frontmatter, parsed line-wise: the pack's frontmatter is
// intentionally simple (name and description on one line each).
type Meta struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// AdvisoryNote is the one-line caveat the CLI writes to stderr. It stays out of
// stdout so `velruna rules > AGENTS.md` produces a clean file.
const AdvisoryNote = "advisory text: project and personal rules on disk outrank it; it does not expand permissions or scope (the pack's incident-mitigation carve-out is the only pre-authorized exception)"

// sectionSpecs is the fixed public mapping. The slug is stable API (CLI
// --section and the MCP `section` argument); the title is the literal
// "## " heading from the file.
var sectionSpecs = []SectionInfo{
	{Slug: "main", Title: "Main"},
	{Slug: "contract", Title: "Tool contract (non-negotiable)"},
	{Slug: "recommendations", Title: "Recommendations"},
	{Slug: "user-rules", Title: "User rules"},
}

var (
	frontmatter, body = splitFrontmatter(raw)
	meta              = parseMeta(frontmatter)
	sections          = parseSections(body)
	digest            = sha256.Sum256([]byte(raw))
)

// Full returns the embedded file byte-for-byte, frontmatter included.
func Full() string { return raw }

// Frontmatter returns the YAML block with its --- delimiters (empty when the
// file has none).
func Frontmatter() string { return frontmatter }

// Body returns the pack without the YAML frontmatter.
func Body() string { return body }

// Metadata returns the parsed frontmatter fields.
func Metadata() Meta { return meta }

// SHA256 returns the hex digest of the embedded file, so a reader can compare
// it with the repository copy (sha256sum rules/velruna.md).
func SHA256() string { return hex.EncodeToString(digest[:]) }

// Sections returns the table of contents in file order.
func Sections() []SectionInfo {
	out := make([]SectionInfo, len(sections))
	for i, s := range sections {
		out[i] = s.SectionInfo
	}
	return out
}

// Section returns one section by slug.
func Lookup(slug string) (Section, bool) {
	for _, s := range sections {
		if s.Slug == slug {
			return s, true
		}
	}
	return Section{}, false
}

// Slugs returns the accepted section slugs, for flag help and error messages.
func Slugs() []string {
	out := make([]string, len(sectionSpecs))
	for i, s := range sectionSpecs {
		out[i] = s.Slug
	}
	return out
}

// OutrankedBy names the layers that outrank this pack, echoing the pack's own
// precedence table. It is data, not an instruction: a consumer can show it
// beside the text instead of relying on the prose.
func OutrankedBy() []string {
	return []string{"project rules on disk", "personal rules on disk"}
}

// splitFrontmatter cuts a leading YAML block (--- ... ---) from the body. The
// block is returned with its delimiters AND the blank lines that follow it, so
// frontmatter + body reproduces the file byte-for-byte (the `--full
// --with-frontmatter` output hashes to the same digest as the repository copy).
// Both LF and CRLF checkouts are accepted; `.gitattributes` keeps the file LF.
func splitFrontmatter(s string) (fm, rest string) {
	var open int
	switch {
	case strings.HasPrefix(s, "---\n"):
		open = len("---\n")
	case strings.HasPrefix(s, "---\r\n"):
		open = len("---\r\n")
	default:
		return "", s
	}
	idx := strings.Index(s[open:], "\n---")
	if idx < 0 {
		return "", s
	}
	end := open + idx + len("\n---")
	// Keep the delimiter line's ending and any blank lines with the
	// frontmatter: the body must start at the title, and the two halves must
	// still add up to the original bytes.
	for end < len(s) && (s[end] == '\n' || s[end] == '\r') {
		end++
	}
	return s[:end], s[end:]
}

// parseMeta reads the simple `key: value` pairs of the frontmatter. It does not
// attempt YAML: multi-line values and nested structures are deliberately out of
// scope for a file we ship ourselves.
func parseMeta(fm string) Meta {
	var m Meta
	for _, line := range strings.Split(fm, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)
		switch strings.TrimSpace(key) {
		case "name":
			m.Name = value
		case "description":
			m.Description = value
		}
	}
	return m
}

// parseSections splits the body on top-level "## " headings. A heading's text
// runs to the next top-level heading, so "###" subsections stay inside their
// parent (Main).
func parseSections(b string) []Section {
	var out []Section
	var cur *Section
	flush := func() {
		if cur != nil {
			out = append(out, *cur)
			cur = nil
		}
	}
	for _, line := range strings.SplitAfter(b, "\n") {
		if rest, ok := strings.CutPrefix(line, "## "); ok {
			flush()
			title := strings.TrimSpace(rest)
			cur = &Section{SectionInfo: SectionInfo{Slug: slugFor(title), Title: title}}
		}
		if cur != nil {
			cur.Text += line
		}
	}
	flush()
	return out
}

// slugFor maps a heading to its public slug. A heading without a spec still
// gets a stable normalized slug, so a new section is addressable before the
// spec is updated (the tests pin the current four).
func slugFor(title string) string {
	for _, s := range sectionSpecs {
		if s.Title == title {
			return s.Slug
		}
	}
	slug := strings.ToLower(title)
	slug = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r == ' ':
			return '-'
		}
		return -1
	}, slug)
	return strings.Trim(slug, "-")
}
