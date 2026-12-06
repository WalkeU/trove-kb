package server

import (
	"strings"
	"testing"

	"trove/internal/api"
	"trove/internal/store"
)

func (ev *env) begin(topic string) api.Summary {
	ev.t.Helper()
	d, err := ev.e.Begin(agent1, api.BeginReq{Topic: topic})
	if err != nil {
		ev.t.Fatalf("begin: %v", err)
	}
	return d
}

// apply proposes and approves changes as agent2.
func (ev *env) apply(changes ...store.Change) {
	ev.t.Helper()
	s := ev.propose(agent2, "other", changes...)
	if _, err := ev.e.Approve(owner, s.ID, s.Digest); err != nil {
		ev.t.Fatalf("approve: %v", err)
	}
}

func (ev *env) read(path, draft string) api.FileResp {
	ev.t.Helper()
	f, err := ev.e.ReadFile(agent1, path, draft)
	if err != nil {
		ev.t.Fatalf("read %s: %v", path, err)
	}
	return f
}

func (ev *env) draftFiles(id string) []api.FileChange {
	ev.t.Helper()
	d, err := ev.e.Get(agent1, id)
	if err != nil {
		ev.t.Fatal(err)
	}
	return d.Files
}

// TROVE-0011: read, another change is approved, begin, write the old text
// back. The write must be refused, the accepted line must survive.
func TestRegressLostUpdate(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	f := ev.read("notes/alpha.md", "")
	ev.apply(put("notes/alpha.md", md("alpha", "Alpha note.\nCall the on-call team.")))
	d := ev.begin("mine")
	for _, req := range []api.ChangeReq{
		{Path: "notes/alpha.md", Op: store.OpPut, Content: f.Content + "Mine.\n", Version: f.Version},
		{Path: "notes/alpha.md", Op: store.OpPut, Content: f.Content + "Mine.\n"}, // older gateway: no version
		{Path: "notes/alpha.md", Op: store.OpDelete, Version: f.Version},
		{Path: "notes/alpha.md", Op: store.OpDelete},
		{Path: "notes/alpha.md", Op: api.OpEdit, Old: "Alpha note.\n", New: "Beta note.\n", Version: f.Version},
	} {
		_, err := ev.e.WriteChange(agent1, d.ID, req)
		wantKind(t, err, KindConflict)
		if cur := ev.read("notes/alpha.md", d.ID); strings.Contains(err.Error(), cur.Version) {
			t.Fatalf("the error hands out the current version, the agent would not read again: %v", err)
		}
	}
	if n := len(ev.draftFiles(d.ID)); n != 0 {
		t.Fatalf("a refused write was saved: %d file(s)", n)
	}
	// Reading again and redoing the change works and keeps both lines.
	f = ev.read("notes/alpha.md", d.ID)
	if _, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: f.Content + "Mine.\n", Version: f.Version}); err != nil {
		t.Fatal(err)
	}
	s, err := ev.e.Submit(agent1, d.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ev.e.Approve(owner, s.ID, s.Digest); err != nil {
		t.Fatal(err)
	}
	got, _ := ev.readHead("notes/alpha.md")
	if !strings.Contains(got, "Call the on-call team.") || !strings.Contains(got, "Mine.") {
		t.Fatalf("a line was lost: %q", got)
	}
}

// The version is the git blob id, at HEAD and through a draft.
func TestFileVersion(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	ctx, cancel := gitCtx()
	defer cancel()
	tree, err := ev.e.tree(ctx, ev.head())
	if err != nil {
		t.Fatal(err)
	}
	d := ev.begin("v")
	want := tree["notes/alpha.md"].ID
	if h, dr := ev.read("notes/alpha.md", ""), ev.read("notes/alpha.md", d.ID); h.Version != want || dr.Version != want {
		t.Fatalf("version: head %q, draft %q, want %q", h.Version, dr.Version, want)
	}
	// What a write returns is what a read through the draft returns, and
	// what the file gets once it is approved.
	body := md("alpha", "árvíztűrő")
	w, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: body, Version: want})
	if err != nil {
		t.Fatal(err)
	}
	if r := ev.read("notes/alpha.md", d.ID); w.Version == "" || r.Version != w.Version {
		t.Fatalf("write returned %q, read %q", w.Version, r.Version)
	}
	if r := ev.read("notes/alpha.md", ""); r.Version != want {
		t.Fatalf("a draft changed the version at HEAD: %q", r.Version)
	}
	s, err := ev.e.Submit(agent1, d.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ev.e.Approve(owner, s.ID, s.Digest); err != nil {
		t.Fatal(err)
	}
	if r := ev.read("notes/alpha.md", ""); r.Version != w.Version {
		t.Fatalf("approved version %q, written %q", r.Version, w.Version)
	}
}

func TestWriteVersionRules(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("rules")
	write := func(req api.ChangeReq) (api.ChangeResp, error) { return ev.e.WriteChange(agent1, d.ID, req) }
	base := ev.read("notes/alpha.md", "").Version

	// A second write to the same file needs the version of the first one:
	// the base version no longer names what would be overwritten.
	w1, err := write(api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: md("alpha", "one"), Version: base})
	if err != nil {
		t.Fatal(err)
	}
	_, err = write(api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: md("alpha", "two"), Version: base})
	wantKind(t, err, KindConflict)
	if !strings.Contains(err.Error(), "in this draft") {
		t.Fatalf("message does not name the draft: %v", err)
	}
	w2, err := write(api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: md("alpha", "two"), Version: w1.Version})
	if err != nil {
		t.Fatal(err)
	}

	// Delete, then create again: the deleted file needs no version.
	if _, err := write(api.ChangeReq{Path: "notes/alpha.md", Op: store.OpDelete, Version: w2.Version}); err != nil {
		t.Fatal(err)
	}
	if f := ev.read("notes/alpha.md", d.ID); !f.Deleted || f.Version != "" {
		t.Fatalf("deleted file: %+v", f)
	}
	_, err = write(api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: md("alpha", "x"), Version: w2.Version})
	wantKind(t, err, KindConflict)
	if _, err := write(api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: md("alpha", "three")}); err != nil {
		t.Fatal(err)
	}

	// A new file needs no version, and a wrong belief that it exists is refused.
	_, err = write(api.ChangeReq{Path: "notes/new.md", Op: store.OpPut, Content: md("n", "x"), Version: base})
	wantKind(t, err, KindConflict)
	n, err := write(api.ChangeReq{Path: "notes/new.md", Op: store.OpPut, Content: md("n", "x")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = write(api.ChangeReq{Path: "notes/new.md", Op: store.OpPut, Content: md("n", "y")})
	wantKind(t, err, KindConflict)
	// Deleting a file that only exists in the draft drops it.
	if _, err := write(api.ChangeReq{Path: "notes/new.md", Op: store.OpDelete, Version: n.Version}); err != nil {
		t.Fatal(err)
	}
	if fs := ev.draftFiles(d.ID); len(fs) != 1 || fs[0].Path != "notes/alpha.md" {
		t.Fatalf("draft content: %+v", fs)
	}
	_, err = write(api.ChangeReq{Path: "notes/none.md", Op: store.OpDelete})
	wantKind(t, err, KindNotFound)
}

// The file came into existence between the agent's look and its draft.
func TestCreateOverNewFileRefused(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	if _, err := ev.e.ReadFile(agent1, "notes/fresh.md", ""); kindOf(err) != KindNotFound {
		t.Fatalf("unexpected: %v", err)
	}
	ev.apply(put("notes/fresh.md", md("fresh", "theirs")))
	d := ev.begin("create")
	_, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/fresh.md", Op: store.OpPut, Content: md("fresh", "mine")})
	wantKind(t, err, KindConflict)
}

// The agent read HEAD, but its draft is based on an older commit: the text
// it holds does not belong to the draft.
func TestWriteIntoOldDraft(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("old")
	ev.apply(put("notes/alpha.md", md("alpha", "theirs")))
	f := ev.read("notes/alpha.md", "")
	_, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: f.Content + "x\n", Version: f.Version})
	wantKind(t, err, KindConflict)
	if !strings.Contains(err.Error(), "after this draft was opened") || !strings.Contains(err.Error(), "begin a new one") {
		t.Fatalf("unclear message: %v", err)
	}
	_, err = ev.e.Rebase(agent1, d.ID, nil) // an empty draft (or the one of an older CLI)
	wantKind(t, err, KindConflict)
	// With something in the draft the way out is a rebase.
	if _, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/new.md", Op: store.OpPut, Content: md("n", "x")}); err != nil {
		t.Fatal(err)
	}
	_, err = ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/alpha.md", Op: store.OpDelete, Version: f.Version})
	if wantKind(t, err, KindConflict); !strings.Contains(err.Error(), "trove_rebase") {
		t.Fatalf("unclear message: %v", err)
	}
	r := ev.rebase(d.ID, nil)
	if _, err := ev.e.WriteChange(agent1, r.New.ID, api.ChangeReq{Path: "notes/alpha.md", Op: store.OpDelete, Version: f.Version}); err != nil {
		t.Fatalf("after the rebase: %v", err)
	}
}

func TestEdit(t *testing.T) {
	ev := newEnv(t, nil, map[string]string{"notes/a.md": md("a", "one\ntwo\ntwo\naaa")})
	d := ev.begin("edit")
	edit := func(old, new, version string) (api.ChangeResp, error) {
		return ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/a.md", Op: api.OpEdit, Old: old, New: new, Version: version})
	}
	for _, c := range []struct{ old, new string }{
		{"", "x"},         // nothing to look for
		{"three", "x"},    // not there
		{"two", "x"},      // twice
		{"aa", "x"},       // twice, overlapping
		{"one", "one"},    // no change
		{"one", "\x01"},   // invalid content
		{"one\r\n", "x"},  // line ending differs
		{" one\ntwo", ""}, // whitespace differs
	} {
		if _, err := edit(c.old, c.new, ""); kindOf(err) != KindInvalid {
			t.Fatalf("edit %q: want invalid, got %v", c.old, err)
		}
	}
	if n := len(ev.draftFiles(d.ID)); n != 0 {
		t.Fatalf("a refused edit was saved: %d", n)
	}
	// Without a version the agent may not know the rest of the file, so it
	// gets none back: a whole-file write still needs a read.
	w, err := edit("one\n", "ONE\n", "")
	if err != nil || w.Version != "" {
		t.Fatalf("edit: %v, version %q", err, w.Version)
	}
	cur := ev.read("notes/a.md", d.ID)
	if cur.Content != md("a", "ONE\ntwo\ntwo\naaa") {
		t.Fatalf("content: %q", cur.Content)
	}
	// With the version the edits can be chained.
	w, err = edit("two\ntwo\n", "", cur.Version)
	if err != nil || w.Version == "" {
		t.Fatalf("edit: %v, version %q", err, w.Version)
	}
	if _, err := edit("ONE", "1", cur.Version); kindOf(err) != KindConflict {
		t.Fatalf("stale version accepted: %v", err)
	}
	if _, err = edit("ONE", "1", w.Version); err != nil {
		t.Fatal(err)
	}
	s, err := ev.e.Submit(agent1, d.ID, nil)
	if err != nil || len(s.Files) != 1 {
		t.Fatalf("submit: %v %+v", err, s.Files)
	}
	rv, _ := ev.e.Get(owner, s.ID)
	if c := rv.Changes[0]; c.Op != store.OpPut || c.Content != md("a", "1\naaa") {
		t.Fatalf("stored change: %+v", c)
	}
	// There must be a file to edit.
	d2 := ev.begin("edit2")
	_, err = ev.e.WriteChange(agent1, d2.ID, api.ChangeReq{Path: "notes/none.md", Op: api.OpEdit, Old: "a", New: "b"})
	wantKind(t, err, KindNotFound)
}

// An edit stores the whole file, so it is charged like one.
func TestEditQuota(t *testing.T) {
	ev := newEnv(t, nil, map[string]string{"notes/a.md": md("a", strings.Repeat("x", 1000)+"\nend")})
	d := ev.begin("edit")
	if _, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/a.md", Op: api.OpEdit, Old: "end", New: "END"}); err != nil {
		t.Fatal(err)
	}
	ev.e.mu.Lock()
	_, used := ev.e.usage("agent1")
	ev.e.mu.Unlock()
	if used < 1000 {
		t.Fatalf("an edit of a 1 kB file cost %d bytes", used)
	}
}
