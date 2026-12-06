package server

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"trove/internal/client"
	"trove/internal/config"
	"trove/internal/store"
)

func (ev *env) storedDraft(id string) string {
	ev.t.Helper()
	b, err := os.ReadFile(filepath.Join(ev.cfg.DataDir, "proposals", id+".json"))
	if err != nil {
		ev.t.Fatal(err)
	}
	return string(b)
}

// A check finds what a submit finds, and changes nothing.
func TestCheckMatchesSubmit(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("check")
	bad := []store.Change{
		put("notes/a.md", "no frontmatter \u2014"),
		put("notes/b.md", md("b", "password=Hunter2Secret")),
		put("secret/x.md", md("x", "x")),
		del("notes/none.md"),
	}
	before := ev.storedDraft(d.ID)
	audit, _ := os.ReadFile(filepath.Join(ev.cfg.DataDir, "audit.jsonl"))
	c, err := ev.e.Check(agent1, d.ID, bad)
	if err != nil {
		t.Fatal(err)
	}
	if c.OK || len(c.Errors) < 4 || len(c.Files) != 4 || c.Notice == "" {
		t.Fatalf("check: %+v", c)
	}
	if ev.storedDraft(d.ID) != before {
		t.Fatal("a check changed the stored draft")
	}
	if a, _ := os.ReadFile(filepath.Join(ev.cfg.DataDir, "audit.jsonl")); string(a) != string(audit) {
		t.Fatal("a check is not a state change, it must not be audited")
	}
	_, err = ev.e.Submit(agent1, d.ID, bad)
	wantKind(t, err, KindInvalid)
	if got := err.(*Error).Details; !reflect.DeepEqual(got, c.Errors) {
		t.Fatalf("submit found %q, check found %q", got, c.Errors)
	}

	good := []store.Change{put("notes/alpha.md", md("alpha", "Alpha \u2014 note.")), put("notes/new.md", "\ufeff"+md("n", "x")), put("notes/beta.md", md("beta", "Beta note."))}
	c, err = ev.e.Check(agent1, d.ID, good)
	if err != nil || !c.OK || len(c.Errors) != 0 || c.Summary.Status != "ready" {
		t.Fatalf("check: %v %+v", err, c)
	}
	if ev.state(d.ID) != store.StateDraft {
		t.Fatal("a check submitted the draft")
	}
	if len(c.Files) != 2 || !strings.Contains(c.Files[0].Diff, "-Alpha note.\n+Alpha") || !c.Files[1].New {
		t.Fatalf("diff: %+v", c.Files)
	}
	s, err := ev.e.Submit(agent1, d.ID, good)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.Warnings, c.Summary.Warnings) || !reflect.DeepEqual(s.Files, c.Summary.Files) {
		t.Fatalf("submit %+v, check %+v", s, c.Summary)
	}
	_, err = ev.e.Check(agent1, d.ID, nil)
	wantKind(t, err, KindConflict) // submitted, there is nothing to check
}

func TestCheckServerDraftStaleAndOverlap(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.openDraft(agent1, "mine", "notes/alpha.md")
	ev.propose(agent2, "pending", put("notes/alpha.md", md("alpha", "pending")))
	c, err := ev.e.Check(agent1, d.ID, nil)
	if err != nil || !c.OK || c.Summary.OverlapCount != 1 || len(c.Summary.Overlaps) != 0 {
		t.Fatalf("overlap: %v %+v", err, c.Summary)
	}
	ev.apply(put("notes/alpha.md", md("alpha", "approved")))
	c, err = ev.e.Check(agent1, d.ID, nil)
	if err != nil || c.OK || c.Summary.Status != "stale" || !reflect.DeepEqual(c.Summary.StaleFiles, []string{"notes/alpha.md"}) {
		t.Fatalf("stale: %v %+v", err, c.Summary)
	}
	// Content sent with the check counts, not the stored one (CLI).
	c, err = ev.e.Check(agent1, d.ID, []store.Change{put("notes/beta.md", md("beta", "x"))})
	if err != nil || !c.OK || len(c.Files) != 1 {
		t.Fatalf("sent content: %v %+v", err, c)
	}
	// Only the agent that owns the draft may check it.
	_, err = ev.e.Check(agent2, d.ID, nil)
	wantKind(t, err, KindNotFound)
	_, err = ev.e.Check(readerA, d.ID, nil)
	wantKind(t, err, KindForbidden)
	_, err = ev.e.Check(owner, d.ID, nil)
	wantKind(t, err, KindForbidden)
}

// C-2 for drafts: nothing the draft touches changed, but a case-twin folder
// appeared, so it would be stale as soon as it was submitted.
func TestCheckFolderTwin(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("twin")
	ev.apply(put("notes/Sub/x.md", md("x", "x")))
	c, err := ev.e.Check(agent1, d.ID, []store.Change{put("notes/sub/y.md", md("y", "y"))})
	if err != nil || c.OK || c.Summary.Status != "stale" {
		t.Fatalf("check: %v %+v", err, c)
	}
	// A draft that does not fit its own base is invalid, not stale.
	c, err = ev.e.Check(agent1, d.ID, []store.Change{del("notes/none.md")})
	if err != nil || c.OK || c.Summary.Status != "ready" || len(c.Errors) != 1 {
		t.Fatalf("invalid draft: %v %+v", err, c)
	}
}

// Sent content costs quota like a submit, and one check or submit per agent
// runs at a time.
func TestCheckLoadProtection(t *testing.T) {
	ev := newEnv(t, func(c *config.Config) { c.Limits.AgentBytesPerDay = 10_000 }, defaultFiles())
	d := ev.begin("load")
	body := []store.Change{put("notes/a.md", md("a", strings.Repeat("x", 4000)))}
	for i := 0; i < 2; i++ {
		if _, err := ev.e.Check(agent1, d.ID, body); err != nil {
			t.Fatal(err)
		}
	}
	_, err := ev.e.Check(agent1, d.ID, body)
	wantKind(t, err, KindLimit)
	// The stored draft was paid for when it was written.
	if _, err := ev.e.Check(agent1, d.ID, nil); err != nil {
		t.Fatal(err)
	}
	ev.e.mu.Lock()
	ev.e.inflight["agent1"] = true
	ev.e.mu.Unlock()
	_, err = ev.e.Check(agent1, d.ID, nil)
	wantKind(t, err, KindLimit)
	_, err = ev.e.Submit(agent1, d.ID, nil)
	wantKind(t, err, KindLimit)
	ev.e.mu.Lock()
	delete(ev.e.inflight, "agent1")
	ev.e.mu.Unlock()
	if _, err := ev.e.Check(agent1, d.ID, nil); err != nil {
		t.Fatal(err)
	}
	if ev.e.inflight["agent1"] || len(ev.e.valSem) != 0 {
		t.Fatal("a slot was not released")
	}
}

// The diff is untrusted: escaped by the server and again by the client.
func TestCheckEscapes(t *testing.T) {
	h := newHTTPEnv(t)
	d := h.begin("escape")
	c, err := h.agent.Check(d.ID, []store.Change{put("notes/alpha.md", md("alpha", "zero\u200bwidth \u202e bidi \x1b[2J"))})
	if err != nil || c.OK {
		t.Fatalf("check: %v %+v", err, c)
	}
	if !strings.Contains(c.Files[0].Diff, `zero\u{200b}width \u{202e} bidi \u{001b}[2J`) {
		t.Fatalf("diff not escaped: %q", c.Files[0].Diff)
	}
	c.Files[0].Diff, c.Files[0].Path, c.Errors = "\x1b[2J", "a\nb", []string{"\x1b]0;x"}
	if txt := client.CheckText(c); strings.ContainsAny(txt, "\x1b\u200b\u202e") || strings.Contains(txt, "a\nb") {
		t.Fatalf("client output not escaped: %q", txt)
	}
}

func TestMCPCheck(t *testing.T) {
	h := newHTTPEnv(t)
	draft := h.toolJSON("trove_begin", map[string]any{"topic": "mine"})["id"]
	h.toolJSON("trove_write", map[string]any{"draft": draft, "path": "notes/new.md", "content": "no frontmatter\n"})
	out, isErr := h.tool("trove_check", map[string]any{"draft": draft})
	if isErr || !strings.Contains(out[0], "NOT OK") || !strings.Contains(out[0], "missing frontmatter") || !strings.Contains(out[0], "+no frontmatter") {
		t.Fatalf("check: %q", out)
	}
	if h.state(draft.(string)) != store.StateDraft {
		t.Fatal("the check changed the state")
	}
}
