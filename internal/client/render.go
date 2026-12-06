package client

import (
	"fmt"
	"strings"

	"trove/internal/api"
	"trove/internal/safe"
)

// CheckText renders a check for a person or an agent (CLI and MCP). The
// findings come before the diffs: long output is often cut at the end.
// Every value is escaped, the server is not trusted to have done it.
func CheckText(r api.CheckResp) string {
	var b strings.Builder
	line := func(s string) string { return safe.Line(s, 0) }
	list := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s:\n", title)
		for _, s := range items {
			fmt.Fprintf(&b, "  - %s\n", line(s))
		}
	}
	s := r.Summary
	fmt.Fprintf(&b, "NOTE: %s\n\n", line(r.Notice))
	if r.OK {
		b.WriteString("result: OK, this can be submitted\n")
	} else {
		b.WriteString("result: NOT OK, a submit would be refused or could not be approved\n")
	}
	fmt.Fprintf(&b, "draft:  %s\ntopic:  %s\n", line(s.ID), line(s.Topic))
	list("errors", r.Errors)
	list("stale files (they changed in the knowledge base since the base of this draft)", s.StaleFiles)
	list("warnings", s.Warnings)
	if s.OverlapCount > 0 {
		fmt.Fprintf(&b, "overlap: %d other pending proposal(s) touch the same file(s)\n", s.OverlapCount)
	}
	for _, f := range r.Files {
		kind := f.Op
		if f.New {
			kind = "new"
		}
		fmt.Fprintf(&b, "\n=== %s %s ===\n%s", line(kind), line(f.Path), safe.Text(f.Diff, 0, 0))
	}
	return b.String()
}
