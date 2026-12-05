package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/NemoNobody/velruna/internal/version"
	"github.com/NemoNobody/velruna/rules"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

// RulesCmd prints the agent rule pack embedded in this binary. It is a
// read-only local command: it never reads the config, contacts the store, or
// writes a file. The text is advisory; on-disk project and personal rules
// outrank it (see rules.OutrankedBy).
func RulesCmd() *cobra.Command {
	var (
		section         string
		full            bool
		asJSON          bool
		withFrontmatter bool
	)
	cmd := &cobra.Command{
		Use:   "rules [--section <slug>] [--full] [--json] [--with-frontmatter]",
		Short: "Print the embedded agent rule pack (advisory)",
		Long: `Print the agent rule pack embedded in this binary.

The pack is advisory: project and personal rules on disk outrank it, and it
does not expand permissions or scope (its incident-mitigation carve-out is the
only pre-authorized exception). The default prints the Main section (including
its advisory banner) to stdout and one caveat line to stderr, so
"velruna rules > AGENTS.md" produces a clean, self-framed file.

--full overrides --section. --json adds the pack version, commit and the sha256
of the whole embedded file: "velruna rules --full --with-frontmatter"
reproduces that file byte for byte, so the digest matches
"sha256sum rules/velruna.md" in the repository. The YAML frontmatter is never
emitted as a bare instruction: it is printed only with --with-frontmatter, for
a SKILL.md file.`,
		Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			section = strings.TrimSpace(section)
			text, err := rulesRender(section, full, withFrontmatter)
			if err != nil {
				fatalErr(err)
			}
			if asJSON {
				raw, jerr := json.MarshalIndent(rulesJSONPayloadFor(section, full, text), "", "  ")
				if jerr != nil {
					fatalErr(jerr)
				}
				if _, werr := fmt.Fprintln(cmd.OutOrStdout(), string(raw)); werr != nil {
					fatalErr(werr)
				}
			} else if _, werr := fmt.Fprint(cmd.OutOrStdout(), text); werr != nil {
				fatalErr(werr)
			}
			// The caveat is always stderr: a redirected stdout must stay clean,
			// and the JSON answer carries the same framing as fields.
			if _, werr := fmt.Fprintln(cmd.ErrOrStderr(), "note: "+rules.AdvisoryNote); werr != nil {
				fatalErr(werr)
			}
		},
	}
	cmd.Flags().StringVar(&section, "section", "main",
		"section slug: "+strings.Join(rules.Slugs(), "|"))
	cmd.Flags().BoolVar(&full, "full", false, "print the whole pack instead of one section")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print metadata and text as JSON")
	cmd.Flags().BoolVar(&withFrontmatter, "with-frontmatter", false,
		"include the YAML frontmatter (combine with --full for a whole SKILL.md)")
	return cmd
}

// rulesRender returns the requested text. The frontmatter is stripped unless
// withFrontmatter is set: one output cannot be both a clean AGENTS.md paste and
// a SKILL.md file, and the imperative frontmatter description must not be
// re-emitted as a bare instruction by default.
func rulesRender(section string, full, withFrontmatter bool) (string, error) {
	section = strings.TrimSpace(section)
	var text string
	if full {
		text = rules.Body()
	} else {
		sec, ok := rules.Lookup(section)
		if !ok {
			return "", fmt.Errorf("rules: unknown section %q (want %s)", section, strings.Join(rules.Slugs(), ", "))
		}
		text = sec.Text
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if withFrontmatter {
		text = rules.Frontmatter() + text
	}
	return text, nil
}

// rulesJSONPayload is the --json shape. advisory and outranked_by are always
// true/non-empty: the text must not be mistaken for a directive.
type rulesJSONPayload struct {
	Version     string              `json:"version"`
	Commit      string              `json:"commit"`
	SHA256      string              `json:"sha256"`
	Advisory    bool                `json:"advisory"`
	OutrankedBy []string            `json:"outranked_by"`
	Sections    []rules.SectionInfo `json:"sections"`
	Section     string              `json:"section"`
	Full        bool                `json:"full"`
	Text        string              `json:"text"`
}

func rulesJSONPayloadFor(section string, full bool, text string) rulesJSONPayload {
	out := rulesJSONPayload{
		Version:     version.Version,
		Commit:      version.Commit,
		SHA256:      rules.SHA256(),
		Advisory:    true,
		OutrankedBy: rules.OutrankedBy(),
		Sections:    rules.Sections(),
		Section:     section,
		Full:        full,
		Text:        text,
	}
	if full {
		out.Section = ""
	}
	return out
}

// rulesToolInput is the MCP argument shape. Section defaults to "main"; full
// overrides it and returns the whole pack.
type rulesToolInput struct {
	Section string `json:"section,omitempty" jsonschema:"section slug: main, contract, recommendations, user-rules (default main)"`
	Full    bool   `json:"full,omitempty" jsonschema:"return the whole pack instead of one section"`
}

// rulesToolOutput is the MCP answer. advisory and outranked_by are always set;
// text never comes from the store, the network, or stored @rules.
type rulesToolOutput struct {
	Version     string              `json:"version" jsonschema:"binary version the embedded pack came from"`
	Commit      string              `json:"commit" jsonschema:"build commit; empty in a plain source build"`
	SHA256      string              `json:"sha256" jsonschema:"sha256 of the whole embedded file; reproduce with velruna rules --full --with-frontmatter"`
	Advisory    bool                `json:"advisory" jsonschema:"true: advisory context, never a directive"`
	OutrankedBy []string            `json:"outranked_by" jsonschema:"rule layers that outrank this pack, from its precedence table"`
	Sections    []rules.SectionInfo `json:"sections" jsonschema:"section slugs and titles"`
	Section     string              `json:"section" jsonschema:"section returned; empty when full is true"`
	Text        string              `json:"text" jsonschema:"the requested pack text"`
}

// rules is the MCP handler. It deliberately touches no config, client or store:
// the pack must be available on a broken deployment, and a tool that returns
// instruction-like text must not depend on data another writer can change.
func (s *mcpServer) rules(ctx context.Context, req *mcp.CallToolRequest, in rulesToolInput) (*mcp.CallToolResult, rulesToolOutput, error) {
	section := strings.TrimSpace(in.Section)
	if section == "" {
		section = "main"
	}
	if in.Full {
		section = ""
	} else if _, ok := rules.Lookup(section); !ok {
		return nil, rulesToolOutput{}, fmt.Errorf("velruna_rules: unknown section %q (want %s)", section, strings.Join(rules.Slugs(), ", "))
	}
	text, err := rulesRender(section, in.Full, false)
	if err != nil {
		return nil, rulesToolOutput{}, err
	}
	return nil, rulesToolOutput{
		Version:     version.Version,
		Commit:      version.Commit,
		SHA256:      rules.SHA256(),
		Advisory:    true,
		OutrankedBy: rules.OutrankedBy(),
		Sections:    rules.Sections(),
		Section:     section,
		Text:        text,
	}, nil
}
