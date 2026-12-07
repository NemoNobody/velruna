package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/config"
	"github.com/NemoNobody/velruna/internal/model"

	"github.com/spf13/cobra"
)

var addFlags struct {
	project     string
	source      string
	notes       string
	summary     string
	keywords    []string
	ttlDays     int
	allowSecret bool
}

func AddCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add <key> <value> <category>",
		Short: "Add a fact",
		Args:  cobra.ExactArgs(3),
		Run: func(cmd *cobra.Command, args []string) {
			key, value, category := args[0], args[1], args[2]
			// Validate the shape before guard and store: an empty key produces
			// a cryptic store error, and an unknown category never ages
			// (silent rot). The MCP server enforces the same checks. Keys are
			// stored trimmed: a raw " k " would create a second document the
			// MCP edge (which trims) can never find.
			if strings.TrimSpace(key) == "" {
				fatalErr(errors.New("key must not be empty"))
			}
			key = strings.TrimSpace(key)
			if strings.TrimSpace(value) == "" {
				fatalErr(errors.New("value must not be empty"))
			}
			if !model.ValidCategory(category) {
				fatalErr(fmt.Errorf("unknown category %q (want location|config|endpoint|behavior|context_map|recipe|rule)", category))
			}
			// Canonicalize for storage: the TTL table and the search category
			// filter are case-sensitive, so a mixed-case write would silently
			// never age and never match --category. ValidCategory accepted it
			// case-insensitively; store the lowercase canonical form.
			category = strings.ToLower(category)
			// Project defaults to "global" (the MCP addOne rule): the project
			// label is a filter, and a document stored under project "" sits
			// outside every project-scoped navigation.
			project := strings.TrimSpace(addFlags.project)
			if project == "" {
				project = "global"
			}
			if err := model.ValidateProjectLabel(project, category); err != nil {
				fatalErr(err)
			}
			// Guard before any store contact: a rejected write must not even
			// create the index (the MCP server enforces the same order).
			cfg, err := config.LoadConfig()
			if err != nil {
				fatalErr(err)
			}
			kwForGuard := strings.Join(addFlags.keywords, " ")
			redactions, gErr := guardSanitize(cfg.SecretGuard, addFlags.allowSecret,
				identityField("key", &key),
				textField("value", &value),
				identityField("project", &project),
				textField("notes", &addFlags.notes),
				textField("summary", &addFlags.summary),
				identityField("keywords", &kwForGuard),
				identityField("source", &addFlags.source))
			if gErr != nil {
				fatalErr(gErr)
			}
			c, err := newClientFromConfig(cfg)
			if err != nil {
				fatalErr(err)
			}
			ctx := context.Background()
			f := model.NewFact(key, value, category, project, addFlags.source, addFlags.notes)
			f.Summary = addFlags.summary
			f.TTLDays = addFlags.ttlDays
			f.Redactions = redactions
			kw, kerr := model.NormalizeKeywords(addFlags.keywords)
			if kerr != nil {
				fatalErr(kerr)
			}
			f.Keywords = kw
			res, err := c.Add(ctx, f)
			if err != nil {
				fatalErr(err)
			}
			verb := addVerb(res)
			var b strings.Builder
			b.WriteString(verb)
			b.WriteString(" fact: key=")
			b.WriteString(strconv.Quote(key))
			b.WriteString(" category=")
			b.WriteString(strconv.Quote(category))
			b.WriteString(" project=")
			b.WriteString(strconv.Quote(project))
			b.WriteString("\n")
			b.WriteString(addSummaryNote(res))
			// Print what the store actually holds for THIS write: on a same-value
			// touch the guard's value/summary rows never landed, and echoing them
			// would claim a shortening that did not happen (round-23 finding).
			b.WriteString(redactionLines(res.Redactions))
			if w := valueWarnNote(cfg, value, res.Created || res.Changed); w != "" {
				b.WriteString("note: " + w + "\n")
			}
			if _, err := io.WriteString(os.Stdout, b.String()); err != nil {
				fatalErr(err)
			}
		},
	}
	cmd.Flags().StringVarP(&addFlags.project, "project", "p", "global", "project name")
	cmd.Flags().StringVarP(&addFlags.source, "source", "s", "user:confirmed",
		"where the fact came from (tool:read_file, experiment, doc:README)")
	cmd.Flags().StringVarP(&addFlags.notes, "notes", "n", "",
		"qualifiers: what was checked, how far, caveats")
	cmd.Flags().StringVar(&addFlags.summary, "summary", "",
		"short table-of-contents rendering of the value (under summary_max_len chars); required when the value is longer than summary_min_len; ignored when the value is unchanged (a same-value re-add moves notes when given, records the source (default user:confirmed), category always, ttl_days/keywords when given)")
	cmd.Flags().IntVar(&addFlags.ttlDays, "ttl-days", 0,
		"optional staleness window in days; may only shorten the category default (config/endpoint 14, location/behavior 30, recipe 180, rule 90; context_map uncapped)")
	cmd.Flags().StringSliceVar(&addFlags.keywords, "keyword", nil,
		"tag for cross-project slices and filtered search (repeatable; normalized to lowercase single tokens, max 10)")
	cmd.Flags().BoolVar(&addFlags.allowSecret, "allow-secret", false,
		"confirm the flagged text is not a secret (secret_guard=ask only, after user approval)")
	return cmd
}

// valueWarnNote is the soft-threshold warning for a stored value: the write
// is accepted, the answer says so. The effective hard limit is the cluster's
// http.max_content_length (default 100MB, configurable per deployment —
// velruna cannot enforce it from the client); this warning exists so an
// accidental dump is noticed long before it. stored=false (a same-value
// touch wrote nothing) and threshold 0 (off) stay silent.
func valueWarnNote(cfg *config.Config, value string, stored bool) string {
	if !stored || cfg == nil || cfg.ValueWarnBytes <= 0 {
		return ""
	}
	n := int64(len(value))
	if n <= cfg.ValueWarnBytes {
		return ""
	}
	return fmt.Sprintf("stored value is %d bytes, above value_warn_bytes (%d); stored anyway — the effective hard limit is the cluster's http.max_content_length", n, cfg.ValueWarnBytes)
}

// addSummaryNote is the dropped-summary hint line ("" when nothing was
// dropped). An ignored summary would rewrite the current value's table of
// contents without a new version — including on a same-value resurrection,
// which reports Changed=true, so the caller cannot infer the drop. The
// advice must be executable FROM THE CLI: there is no `velruna patch`
// command (only the MCP edge may name velruna_patch).
func addSummaryNote(res client.AddResult) string {
	if !res.SummaryIgnored {
		return ""
	}
	if res.Resurrected {
		return "note: the --summary value was ignored (the stored value was unchanged; re-add with a corrected value to set a summary)\n"
	}
	return "note: the --summary value was ignored on a same-value touch (correct the value to change its summary)\n"
}

// addVerb names what the write did. The resurrection suffix keeps the CLI
// answer honest: every resurrection path reports Changed=true, so the answer
// would read "updated" while the status also flipped back to verified.
func addVerb(res client.AddResult) string {
	verb := "touched (same value)"
	switch {
	case res.Created:
		verb = "added"
	case res.Changed:
		verb = "updated"
	}
	if res.Resurrected {
		verb += ", resurrected an obsolete fact"
	}
	return verb
}
