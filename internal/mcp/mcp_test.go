package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"trove/internal/api"
	"trove/internal/client"
)

func TestNoApprovalTools(t *testing.T) {
	for _, tl := range tools {
		for _, banned := range []string{"approve", "reject", "import", "review"} {
			if strings.Contains(tl.Name, banned) {
				t.Fatalf("tool %s must not be exposed over MCP", tl.Name)
			}
		}
	}
	if len(tools) != 14 {
		t.Fatalf("expected the 14 planned tools, got %d", len(tools))
	}
}

func TestProtocolBasics(t *testing.T) {
	// The client points nowhere; initialize falls back to the embedded instructions.
	c := client.New("http://192.0.2.1:9", "x")
	c.HTTP.Timeout = 1
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"trove_approve","arguments":{}}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"nope"}` + "\n")
	var out bytes.Buffer
	if err := Run(context.Background(), c, in, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 responses (notification gets none), got %d: %s", len(lines), out.String())
	}
	var r struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct{ Code int } `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &r); err != nil || !r.Result.IsError {
		t.Fatalf("unknown tool must be an error result: %s", lines[1])
	}
	r.Error = nil
	if err := json.Unmarshal([]byte(lines[2]), &r); err != nil || r.Error == nil || r.Error.Code != -32601 {
		t.Fatalf("unknown method must be -32601: %s", lines[2])
	}
}

func TestProposalTools(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/proposals" {
			w.Write([]byte(`[{"id":"abc","state":"pending","agent":"other","topic":"t","files":[]}]`))
			return
		}
		w.Write([]byte(`{"id":"abc","state":"pending","agent":"other","topic":"t","files":[],"changes":[{"path":"a.md","op":"put","content":"x"}]}`))
	}))
	defer srv.Close()
	c := client.New(srv.URL, "x")

	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name)
	}
	for _, want := range []string{"trove_proposals", "trove_proposal", "trove_list"} {
		if !strings.Contains(strings.Join(names, " "), want) {
			t.Fatalf("tool %s missing", want)
		}
	}

	call := func(name string, raw json.RawMessage) (string, error) {
		blocks, err := callTool(c, name, raw)
		return strings.Join(blocks, "|"), err
	}
	out, err := call("trove_proposals", json.RawMessage(`{"state":"all","all_agents":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, client.ProposalNotice+"\n\n[") || !strings.Contains(out, `"agent": "other"`) {
		t.Fatalf("output must start with the notice then the JSON: %s", out)
	}
	if _, err := call("trove_proposals", nil); err != nil {
		t.Fatal(err)
	}
	out, err = call("trove_proposal", json.RawMessage(`{"id":"abc"}`))
	if err != nil || !strings.HasPrefix(out, client.ProposalNotice+"\n\n{") || !strings.Contains(out, "a.md") {
		t.Fatalf("detail output: %v %s", err, out)
	}
	if len(queries) != 3 || !strings.Contains(queries[0], "agents=all") || !strings.Contains(queries[0], "state=all") {
		t.Fatalf("all_agents must send agents=all: %v", queries)
	}
	if strings.Contains(queries[1], "agents=") {
		t.Fatalf("default list must not send agents: %v", queries)
	}
}

// The version travels in its own content block, the file block is exactly
// the file.
func TestReadBlocks(t *testing.T) {
	content := "---\ntitle: x\n---\nversion: 0000\nno newline at the end"
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(body))
	}))
	defer srv.Close()
	c := client.New(srv.URL, "x")
	read := func(f api.FileResp) []string {
		b, _ := json.Marshal(f)
		body = string(b)
		blocks, err := callTool(c, "trove_read", json.RawMessage(`{"path":"a.md"}`))
		if err != nil {
			t.Fatal(err)
		}
		return blocks
	}
	got := read(api.FileResp{Path: "a.md", Content: content, Version: "abc123"})
	if len(got) != 2 || got[1] != content || !strings.Contains(got[0], "version: abc123\n") {
		t.Fatalf("blocks: %q", got)
	}
	if got := read(api.FileResp{Path: "a.md", Content: content}); len(got) != 2 || got[1] != content || !strings.Contains(got[0], "update the server") {
		t.Fatalf("older server: %q", got)
	}
	if got := read(api.FileResp{Path: "a.md", Draft: "d", Deleted: true}); len(got) != 1 || strings.Contains(got[0], "version") {
		t.Fatalf("deleted file: %q", got)
	}
}

// A server without version checks must refuse the write, not ignore the
// version: the field is always on the wire, and the error says what to do.
func TestWriteSendsVersionAlways(t *testing.T) {
	var got []map[string]any
	old := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		got = append(got, m)
		w.Header().Set("Content-Type", "application/json")
		if old {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid JSON body: json: unknown field \"version\""}`))
			return
		}
		w.Write([]byte(`{"id":"d","version":"v2"}`))
	}))
	defer srv.Close()
	c := client.New(srv.URL, "x")
	for _, call := range [][2]string{
		{"trove_write", `{"draft":"d","path":"a.md","content":"x"}`},
		{"trove_write", `{"draft":"d","path":"a.md","content":"","version":"v1"}`},
		{"trove_edit", `{"draft":"d","path":"a.md","old_text":"x","new_text":"","version":"v1"}`},
		{"trove_delete", `{"draft":"d","path":"a.md","version":"v1"}`},
	} {
		out, err := callTool(c, call[0], json.RawMessage(call[1]))
		if err != nil || !strings.Contains(out[0], `"version": "v2"`) {
			t.Fatalf("%v: %v %q", call, err, out)
		}
	}
	for i, want := range []map[string]any{
		{"op": "put", "version": "", "content": "x"}, {"op": "put", "version": "v1"},
		{"op": "edit", "version": "v1", "old": "x"}, {"op": "delete", "version": "v1"},
	} {
		for k, v := range want {
			if got[i][k] != v {
				t.Fatalf("request %d: %v, want %s=%v", i, got[i], k, v)
			}
		}
	}
	if _, err := callTool(c, "trove_edit", json.RawMessage(`{"draft":"d","path":"a.md","old_text":"x"}`)); err == nil {
		t.Fatal("new_text must be explicit")
	}
	old = true
	if _, err := callTool(c, "trove_write", json.RawMessage(`{"draft":"d","path":"a.md","content":"x"}`)); err == nil || !strings.Contains(err.Error(), "update the server") {
		t.Fatalf("older server: %v", err)
	}
}
