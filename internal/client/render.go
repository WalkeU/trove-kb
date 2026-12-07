package client

import (
	"fmt"
	"strings"

	"trove/internal/api"
	"trove/internal/safe"
	"trove/internal/store"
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
		b.WriteString("result: NOT OK, a submit would be refused\n")
	}
	fmt.Fprintf(&b, "draft:  %s\ntopic:  %s\n", line(s.ID), line(s.Topic))
	list("errors", r.Errors)
	list("stale files (they changed in the knowledge base since the base of this draft)", s.StaleFiles)
	if len(s.StaleFiles) > 0 {
		fmt.Fprintf(&b, "  next step: rebase the draft (trove rebase %s, or trove_rebase)\n", line(s.ID))
	}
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

// Carries reports whether the server that sent r carries files over; an
// older one only opens an empty draft.
func Carries(r api.RebaseResp) bool { return r.Changes != nil }

// RebaseText renders the result of a rebase for a person or an agent. dir
// is the folder with the saved copies, "" when there is none (MCP).
func RebaseText(r api.RebaseResp, dir string) string {
	var b strings.Builder
	line := func(s string) string { return safe.Line(s, 0) }
	fmt.Fprintf(&b, "%s superseded; new draft %s (based on %s)\n", line(r.Old.ID), line(r.New.ID), line(short(r.New.Base)))
	if dir != "" {
		fmt.Fprintf(&b, "your files as they were are saved in %s\n", line(dir))
	}
	if !Carries(r) {
		b.WriteString("the server is older than this trove client and carried nothing over: redo every change on the current files\n")
		return b.String()
	}
	fmt.Fprintf(&b, "carried over: %d file(s)\n", len(r.Changes))
	for _, c := range r.Changes {
		fmt.Fprintf(&b, "  %-6s %s\n", line(c.Op), line(c.Path))
	}
	if len(r.Applied) > 0 {
		fmt.Fprintf(&b, "already in the knowledge base, nothing to do: %d file(s)\n", len(r.Applied))
		for _, p := range r.Applied {
			fmt.Fprintf(&b, "  %s\n", line(p))
		}
	}
	fmt.Fprintf(&b, "NOT carried over, to be decided: %d file(s)\n", len(r.Unresolved))
	for _, u := range r.Unresolved {
		fmt.Fprintf(&b, "  %-6s %s: %s\n", line(u.Op), line(u.Path), line(u.Why))
	}
	if len(r.Unresolved) == 0 {
		return b.String()
	}
	if dir != "" {
		b.WriteString("The draft cannot be submitted until each of these files is settled. In the mirror they are as in the knowledge base now: make your change on that text, or run trove drop <path> if it is not needed any more.\n")
	} else {
		b.WriteString("The draft cannot be submitted until each of these files is settled: read it through the new draft (trove_read) and make your change on that text, or use trove_drop if it is not needed any more. Do not write your old version back.\n")
	}
	fmt.Fprintf(&b, "\nNOTE: %s\n", line(r.Notice))
	for _, u := range r.Unresolved {
		if u.Theirs != "" {
			fmt.Fprintf(&b, "\n=== %s: what changed in the knowledge base ===\n%s", line(u.Path), safe.Text(u.Theirs, 0, 0))
		}
		fmt.Fprintf(&b, "\n=== %s: what you had changed ===\n", line(u.Path))
		if u.Op == store.OpDelete {
			b.WriteString("(deleted)\n")
		} else {
			b.WriteString(safe.Text(u.Mine, 0, 0))
		}
	}
	return b.String()
}
