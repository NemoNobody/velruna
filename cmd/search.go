package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/NemoNobody/velruna/internal/client"
	"github.com/NemoNobody/velruna/internal/model"
	"github.com/spf13/cobra"
)

var searchFlags struct {
	project  string
	category string
	status   string
	keyword  string
	since    string
	until    string
	author   string
	limit    int
}

func SearchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Keyword search facts",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			query := args[0]
			// Shape before store contact: an empty query, an invalid status or
			// a negative limit are the caller's problem. A negative limit would
			// read as "no cap" (0 = up to 1000) and silently widen the page; an
			// empty query answers a silent zero (navigation is what list/keys
			// are for — the search_docs edge refuses the same input).
			if strings.TrimSpace(query) == "" {
				fatalErr(errors.New("query is required"))
			}
			if searchFlags.limit < 0 {
				fatalErr(fmt.Errorf("search: --limit must be >= 0, got %d (0 = up to 1000)", searchFlags.limit))
			}
			if searchFlags.limit > client.NavSizeCap {
				// Clamp instead of forwarding: beyond the navigation cap the
				// cluster answers a raw 400 about result windows; the cap is the
				// honest ceiling of one page (the truncation note below says so),
				// and the stderr note keeps the caller from believing a capped
				// page was complete.
				searchFlags.limit = client.NavSizeCap
				if err := writeLine(os.Stderr, "note: --limit clamped to "+strconv.Itoa(client.NavSizeCap)+" (the navigation cap of one page)"); err != nil {
					fatalErr(err)
				}
			}
			status, serr := resolveStatus(searchFlags.status)
			if serr != nil {
				fatalErr(serr)
			}
			// The activity window and the author are shape errors: refuse them
			// before any store contact (the same order as the status filter).
			since, serr := parseRFC3339Bound("search", "--since", searchFlags.since)
			if serr != nil {
				fatalErr(serr)
			}
			until, uerr := parseRFC3339Bound("search", "--until", searchFlags.until)
			if uerr != nil {
				fatalErr(uerr)
			}
			if !since.IsZero() && !until.IsZero() && since.After(until) {
				fatalErr(errors.New("search: --since is after --until"))
			}
			ctx := context.Background()
			c, err := newClient()
			if err != nil {
				fatalErr(err)
			}
			// Write edges store the lowercase canonical category; the term
			// filter is case-sensitive and whitespace-exact, so canonicalize
			// the filter the same way (search -c " Config" must match "config").
			keyword := ""
			if searchFlags.keyword != "" {
				kw, kerr := model.NormalizeKeywords([]string{searchFlags.keyword})
				if kerr != nil {
					fatalErr(kerr)
				}
				if len(kw) == 0 {
					fatalErr(errors.New("--keyword must not be blank"))
				}
				keyword = kw[0]
			}
			f := client.NavFilters{Since: since, Until: until, Author: strings.TrimSpace(searchFlags.author)}
			facts, meta, err := c.Search(ctx, query, strings.TrimSpace(searchFlags.project), strings.ToLower(strings.TrimSpace(searchFlags.category)), status, keyword, f, searchFlags.limit)
			if err != nil {
				fatalErr(err)
			}
			if len(facts) == 0 {
				if err := writeLine(os.Stdout, "no matches"); err != nil {
					fatalErr(err)
				}
				if err := noteSkipped(os.Stdout, meta); err != nil {
					fatalErr(err)
				}
				// The drift caveat matters most on a zero: a silent zero under an
				// analyzed author filter reads like "no facts by this author".
				if err := noteFilters(os.Stdout, meta); err != nil {
					fatalErr(err)
				}
				return
			}
			if err := printFacts(os.Stdout, facts, time.Now().UTC()); err != nil {
				fatalErr(err)
			}
			if meta.Total > len(facts)+meta.Skipped {
				// The page is cut by the limit. Skipped hits are reported by
				// noteSkipped and are NOT recoverable by raising --limit, so
				// they must not count as "more matches to show".
				advice := "narrow the query (the page is already at the cap)"
				// limit==0 means "the whole page": it already sits at the cap,
				// so "raise --limit" would be advice that cannot be followed.
				if searchFlags.limit != 0 && searchFlags.limit < client.NavSizeCap {
					advice = "raise --limit (0 = up to " + strconv.Itoa(client.NavSizeCap) + ") or narrow the query"
				}
				if err := writeLine(os.Stdout, "truncated: showing the first "+strconv.Itoa(len(facts))+
					" of "+strconv.Itoa(meta.Total)+
					" matches; "+advice); err != nil {
					fatalErr(err)
				}
			}
			if err := noteSkipped(os.Stdout, meta); err != nil {
				fatalErr(err)
			}
			if err := noteFilters(os.Stdout, meta); err != nil {
				fatalErr(err)
			}
		},
	}
	cmd.Flags().StringVarP(&searchFlags.project, "project", "p", "", "project name")
	cmd.Flags().StringVarP(&searchFlags.category, "category", "c", "", "category")
	cmd.Flags().StringVarP(&searchFlags.status, "status", "s", "verified", "status filter: verified, obsolete, any")
	cmd.Flags().StringVar(&searchFlags.keyword, "keyword", "", "tag filter: exact keyword match (stored tags are lowercase single tokens)")
	cmd.Flags().StringVar(&searchFlags.since, "since", "", "only facts whose updated_at is at or after this RFC3339 timestamp (e.g. 2026-12-01T00:00:00Z)")
	cmd.Flags().StringVar(&searchFlags.until, "until", "", "only facts whose updated_at is at or before this RFC3339 timestamp")
	cmd.Flags().StringVar(&searchFlags.author, "author", "", "only facts written by this author label (exact on a current store; analyzed on a pre-marker store — the answer notes which)")
	cmd.Flags().IntVar(&searchFlags.limit, "limit", 10, "max hits to return (0 = up to 1000)")
	return cmd
}

// noteFilters prints the filter diagnostics (SearchMeta.Notes) the way the
// truncation/skipped notes are printed: one "note:" line each, after the
// results — the author-filter caveat on a drifted store belongs where the
// reader already looks for qualifications.
func noteFilters(w io.Writer, meta client.SearchMeta) error {
	for _, n := range meta.Notes {
		if err := writeLine(w, "note: "+n); err != nil {
			return err
		}
	}
	return nil
}
