package server

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"trove/internal/mcp"
)

// tool runs one MCP tool call through the gateway and the HTTP API and
// returns the text blocks of the answer.
func (h *httpEnv) tool(name string, args map[string]any) (blocks []string, isError bool) {
	h.t.Helper()
	line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		h.t.Fatal(err)
	}
	var out bytes.Buffer
	if err := mcp.Run(context.Background(), h.agent, bytes.NewReader(line), &out); err != nil {
		h.t.Fatal(err)
	}
	var resp struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || len(resp.Result.Content) == 0 {
		h.t.Fatalf("%s: %v %s", name, err, out.String())
	}
	for _, c := range resp.Result.Content {
		blocks = append(blocks, c.Text)
	}
	return blocks, resp.Result.IsError
}

// toolJSON runs a tool that must succeed and decodes its JSON answer.
func (h *httpEnv) toolJSON(name string, args map[string]any) map[string]any {
	h.t.Helper()
	blocks, isErr := h.tool(name, args)
	var m map[string]any
	if err := json.Unmarshal([]byte(blocks[0]), &m); isErr || err != nil {
		h.t.Fatalf("%s: %q", name, blocks)
	}
	return m
}

func versionOf(t *testing.T, readBlock string) string {
	t.Helper()
	for _, l := range strings.Split(readBlock, "\n") {
		if v, ok := strings.CutPrefix(l, "version: "); ok {
			return v
		}
	}
	t.Fatalf("no version in %q", readBlock)
	return ""
}

// TROVE-0011 over the real MCP path: read, approve something else, begin,
// write the old text back.
func TestMCPLostUpdate(t *testing.T) {
	h := newHTTPEnv(t)
	old, _ := h.tool("trove_read", map[string]any{"path": "notes/alpha.md"})
	h.apply(put("notes/alpha.md", md("alpha", "Alpha note.\nCall the on-call team.")))
	draft := h.toolJSON("trove_begin", map[string]any{"topic": "mine"})["id"]
	for _, version := range []string{"", versionOf(t, old[0])} {
		msg, isErr := h.tool("trove_write", map[string]any{"draft": draft, "path": "notes/alpha.md", "content": old[1] + "Mine.\n", "version": version})
		if !isErr || !strings.Contains(msg[0], "nothing was saved") {
			t.Fatalf("version %q: the write went through: %q", version, msg)
		}
	}
	// A partial edit leaves the accepted line alone; afterwards the write
	// with a fresh read works.
	h.toolJSON("trove_edit", map[string]any{"draft": draft, "path": "notes/alpha.md", "old_text": "Alpha note.\n", "new_text": "Alpha note, edited.\n"})
	cur, _ := h.tool("trove_read", map[string]any{"draft": draft, "path": "notes/alpha.md"})
	w := h.toolJSON("trove_write", map[string]any{"draft": draft, "path": "notes/alpha.md", "content": cur[1] + "Mine.\n", "version": versionOf(t, cur[0])})
	if w["version"] == "" || w["status"] != "ready" {
		t.Fatalf("write: %v", w)
	}
	s := h.toolJSON("trove_submit", map[string]any{"draft": draft})
	if _, err := h.e.Approve(owner, s["id"].(string), s["digest"].(string)); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.readHead("notes/alpha.md"); got != md("alpha", "Alpha note, edited.\nCall the on-call team.")+"Mine.\n" {
		t.Fatalf("final note: %q", got)
	}
}

// The whole rebase over MCP, starting from a draft.
func TestMCPRebase(t *testing.T) {
	h := newHTTPEnv(t)
	draft := h.toolJSON("trove_begin", map[string]any{"topic": "mine"})["id"]
	for _, p := range []string{"notes/alpha.md", "notes/beta.md"} {
		cur, _ := h.tool("trove_read", map[string]any{"path": p, "draft": draft})
		h.toolJSON("trove_write", map[string]any{"draft": draft, "path": p, "content": cur[1] + "Mine.\n", "version": versionOf(t, cur[0])})
	}
	h.apply(put("notes/alpha.md", md("alpha", "Alpha note.\nTheirs.")))
	out, isErr := h.tool("trove_rebase", map[string]any{"id": draft})
	if isErr || len(out) != 3 {
		t.Fatalf("rebase: %q", out)
	}
	for _, want := range []string{"carried over: 1 file(s)", "put    notes/beta.md", "notes/alpha.md: changed in the knowledge base", "+Theirs.", "+Mine.", "trove_drop"} {
		if !strings.Contains(out[0], want) {
			t.Fatalf("output lacks %q: %s", want, out[0])
		}
	}
	if out[2] != md("alpha", "Alpha note.")+"Mine.\n" {
		t.Fatalf("own old version: %q", out[2])
	}
	d, err := h.e.Get(agent1, draft.(string))
	if err != nil {
		t.Fatal(err)
	}
	draft = d.SupersededBy
	if msg, isErr := h.tool("trove_submit", map[string]any{"draft": draft}); !isErr || !strings.Contains(msg[0], "notes/alpha.md: not resolved") {
		t.Fatalf("incomplete draft submitted: %q", msg)
	}
	h.toolJSON("trove_edit", map[string]any{"draft": draft, "path": "notes/alpha.md", "old_text": "Theirs.\n", "new_text": "Theirs.\nMine.\n"})
	if s := h.toolJSON("trove_submit", map[string]any{"draft": draft}); len(s["files"].([]any)) != 2 {
		t.Fatalf("submitted: %v", s)
	}
}
