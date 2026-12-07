package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"trove/internal/api"
	"trove/internal/auth"
	"trove/internal/config"
	"trove/internal/server"
	"trove/internal/store"
)

// flow is a real server with an agent's mirror: the CLI runs against it
// through its environment variables.
type flow struct {
	t   *testing.T
	e   *server.Engine
	dir string
	// fault breaks requests: "down" fails before the server does anything,
	// "lost" lets it work and drops the answer.
	// "gone" answers 404 like another server would, "replay" is a request
	// that failed as "down" and reaches the server now, just before this one.
	fault atomic.Pointer[func(r *http.Request) string]
}

var (
	flowOwner = auth.Actor{Name: "owner", Role: auth.RoleApprover}
	flowOther = auth.Actor{Name: "other", Role: auth.RoleAgent}
)

func note(title, body string) string {
	return "---\ntitle: " + title + "\nupdated: 2026-01-01\nstatus: current\n---\n\n" + body + "\n"
}

func newFlow(t *testing.T, files map[string]string) *flow {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found")
	}
	clearTokenEnv(t)
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	e, err := server.Open(cfg, server.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg})
		io.WriteString(tw, files[n])
	}
	tw.Close()
	if _, err := e.Import(flowOwner, "tar", &buf); err != nil {
		t.Fatal(err)
	}
	tok, err := auth.NewToken(auth.RoleAgent)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := auth.NewKeyring([]auth.TokenEntry{{Name: "agent", Role: auth.RoleAgent, SHA256: auth.Hash(tok)}})
	if err != nil {
		t.Fatal(err)
	}
	f := &flow{t: t, e: e, dir: t.TempDir()}
	h := server.NewHandler(e, keys, log.New(io.Discard, "", 0))
	var late *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode := ""
		if fault := f.fault.Load(); fault != nil {
			mode = (*fault)(r)
		}
		switch mode {
		case "replay":
			h.ServeHTTP(httptest.NewRecorder(), late)
			fallthrough
		case "":
			h.ServeHTTP(w, r)
			return
		case "gone":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"proposal not found"}`)
			return
		case "lost":
			h.ServeHTTP(httptest.NewRecorder(), r)
		case "down":
			body, _ := io.ReadAll(r.Body)
			late = r.Clone(context.Background())
			late.Body = io.NopCloser(bytes.NewReader(body))
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("TROVE_URL", srv.URL)
	t.Setenv("TROVE_TOKEN", tok)
	t.Setenv("TROVE_DIR", f.dir)
	f.ok("sync")
	return f
}

// ok runs a command that must succeed.
func (f *flow) ok(args ...string) string {
	f.t.Helper()
	code, out := run(f.t, args...)
	if code != 0 {
		f.t.Fatalf("trove %v: exit %d\n%s", args, code, out)
	}
	return out
}

// fails runs a command that must fail with every given text.
func (f *flow) fails(want []string, args ...string) string {
	f.t.Helper()
	code, out := run(f.t, args...)
	if code == 0 {
		f.t.Fatalf("trove %v succeeded:\n%s", args, out)
	}
	f.has(out, want...)
	return out
}

func (f *flow) has(out string, want ...string) {
	f.t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			f.t.Fatalf("output lacks %q:\n%s", w, out)
		}
	}
}

func (f *flow) write(path, content string) {
	f.t.Helper()
	p := filepath.Join(f.dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// read returns a mirror file, "" if it does not exist.
func (f *flow) read(path string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(path)))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return string(b)
}

// approveOther lands a change of another agent.
func (f *flow) approveOther(changes ...store.Change) {
	f.t.Helper()
	d, err := f.e.Begin(flowOther, api.BeginReq{Topic: "other"})
	if err != nil {
		f.t.Fatal(err)
	}
	s, err := f.e.Submit(flowOther, d.ID, changes)
	if err != nil {
		f.t.Fatal(err)
	}
	f.approve(s.ID)
}

func (f *flow) approve(id string) {
	f.t.Helper()
	d, err := f.e.Get(flowOwner, id)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.e.Approve(flowOwner, id, d.Digest); err != nil {
		f.t.Fatal(err)
	}
}

var idRe = regexp.MustCompile(`\b[0-9a-f]{32}\b`)

// lastID returns the last proposal id in a command output.
func lastID(t *testing.T, out string) string {
	t.Helper()
	ids := idRe.FindAllString(out, -1)
	if len(ids) == 0 {
		t.Fatalf("no id in %q", out)
	}
	return ids[len(ids)-1]
}

func TestSubmitDryRun(t *testing.T) {
	f := newFlow(t, map[string]string{"runbooks/a.md": note("a", "one")})
	f.has(f.ok("submit", "--dry-run"), "no local changes")
	f.write("runbooks/a.md", note("a", "two"))
	f.has(f.ok("submit", "--dry-run"), "put    runbooks/a.md", "no open draft")
	id := lastID(t, f.ok("begin", "topic"))
	f.has(f.ok("submit", "--dry-run"), "result: OK", "-one", "+two", "nothing was submitted")

	f.write("runbooks/b.md", "no frontmatter \u2014 \u202e\n")
	out := f.fails([]string{"result: NOT OK", "runbooks/b.md: line 1: bidirectional", "nothing was submitted", `\u{202e}`}, "submit", "--dry-run")
	if strings.Contains(out, "\u202e") {
		t.Fatalf("raw control character: %q", out)
	}
	// The path filter applies to the check too.
	f.has(f.ok("submit", "--dry-run", "runbooks/a.md"), "result: OK")
	if d, err := f.e.Get(flowOwner, id); err != nil || d.State != store.StateDraft || len(d.Changes) != 0 {
		t.Fatalf("a dry run changed the draft: %v %+v", err, d)
	}

	f.approveOther(store.Change{Path: "runbooks/a.md", Op: store.OpPut, Content: note("a", "theirs")})
	f.fails([]string{"result: NOT OK", "stale files", "- runbooks/a.md"}, "submit", "--dry-run", "runbooks/a.md")
}
