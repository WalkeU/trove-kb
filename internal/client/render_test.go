package client

import (
	"encoding/json"
	"strings"
	"testing"

	"trove/internal/api"
)

// A server without carry-over answers with the old shape: the output must
// not claim that the files moved.
func TestRebaseTextOlderServer(t *testing.T) {
	var r api.RebaseResp
	if err := json.Unmarshal([]byte(`{"new":{"id":"n","files":[]},"old":{"id":"o","files":[],"changes":[{"path":"a.md","op":"put","content":"x"}]}}`), &r); err != nil {
		t.Fatal(err)
	}
	if out := RebaseText(r, "dir"); Carries(r) || !strings.Contains(out, "carried nothing over") || strings.Contains(out, "carried over:") {
		t.Fatalf("output: %s", out)
	}
	if err := json.Unmarshal([]byte(`{"changes":[],"unresolved":[{"path":"a\u001b.md","op":"put","why":"\u001b","theirs":"\u001b[2J","mine":"\u202e"}]}`), &r); err != nil {
		t.Fatal(err)
	}
	if out := RebaseText(r, ""); !Carries(r) || strings.ContainsAny(out, "\x1b\u202e") {
		t.Fatalf("output: %q", out)
	}
}
