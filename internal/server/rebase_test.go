package server

import (
	"reflect"
	"strings"
	"testing"

	"trove/internal/api"
	"trove/internal/config"
	"trove/internal/store"
)

func paths(changes []store.Change) (out []string) {
	for _, c := range changes {
		out = append(out, c.Op+" "+c.Path)
	}
	return out
}

func (ev *env) rebase(id string, changes []store.Change) api.RebaseResp {
	ev.t.Helper()
	r, err := ev.e.Rebase(agent1, id, changes)
	if err != nil {
		ev.t.Fatalf("rebase: %v", err)
	}
	return r
}

// wantUnresolved checks that neither a check nor a submit accepts the draft
// and that both name the file.
func (ev *env) wantUnresolved(id, path string, changes []store.Change) {
	ev.t.Helper()
	want := path + ": not resolved"
	c, err := ev.e.Check(agent1, id, changes)
	if err != nil || c.OK || !strings.Contains(strings.Join(c.Errors, "\n"), want) {
		ev.t.Fatalf("check: %v %+v", err, c.Errors)
	}
	_, err = ev.e.Submit(agent1, id, changes)
	wantKind(ev.t, err, KindInvalid)
	if !strings.Contains(err.Error(), want) {
		ev.t.Fatalf("submit does not name the file: %v", err)
	}
	if ev.state(id) != store.StateDraft {
		ev.t.Fatal("the draft is gone")
	}
}

func TestRebaseCarriesUntouchedFiles(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	mine := ev.propose(agent1, "mine",
		put("notes/alpha.md", md("alpha", "Alpha note.\nMine.")),
		put("notes/beta.md", md("beta", "mine")),
		put("notes/new.md", md("new", "mine")),
		del("runbooks/deploy.md"))
	ev.apply(put("notes/alpha.md", md("alpha", "Alpha note.\nTheirs.")))
	r := ev.rebase(mine.ID, nil)

	if got := paths(r.Changes); !reflect.DeepEqual(got, []string{"put notes/beta.md", "put notes/new.md", "delete runbooks/deploy.md"}) {
		t.Fatalf("carried over: %v", got)
	}
	if len(r.Unresolved) != 1 || !reflect.DeepEqual(r.New.Unresolved, []string{"notes/alpha.md"}) || r.New.Status != "unresolved" {
		t.Fatalf("unresolved: %+v %+v", r.Unresolved, r.New)
	}
	u := r.Unresolved[0]
	if u.Content != md("alpha", "Alpha note.\nMine.") || !strings.Contains(u.Theirs, "+Theirs.") || !strings.Contains(u.Mine, "+Mine.") || strings.Contains(u.Theirs, "Mine.") || u.Why != "changed in the knowledge base" {
		t.Fatalf("unresolved file: %+v", u)
	}
	// Through the new draft the agent sees the approved text, not its own.
	cur := ev.read("notes/alpha.md", r.New.ID)
	if !strings.Contains(cur.Content, "Theirs.") || strings.Contains(cur.Content, "Mine.") {
		t.Fatalf("stale text carried over: %q", cur.Content)
	}
	ev.wantUnresolved(r.New.ID, "notes/alpha.md", nil)
	ev.wantUnresolved(r.New.ID, "notes/alpha.md", []store.Change{put("notes/beta.md", md("beta", "mine"))})

	// A blind write back of the old text is still refused.
	_, err := ev.e.WriteChange(agent1, r.New.ID, api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: u.Content, Version: mine.Digest[:40]})
	wantKind(t, err, KindConflict)
	w, err := ev.e.WriteChange(agent1, r.New.ID, api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: cur.Content + "Mine.\n", Version: cur.Version})
	if err != nil || w.Status != "ready" || len(w.Unresolved) != 0 {
		t.Fatalf("redone: %v %+v", err, w)
	}
	s, err := ev.e.Submit(agent1, r.New.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Digest == mine.Digest || s.Supersedes != mine.ID || len(s.Files) != 4 {
		t.Fatalf("new proposal: %+v", s)
	}
	for _, id := range []string{mine.ID, s.ID} {
		if _, err := ev.e.Approve(owner, id, mine.Digest); err == nil {
			t.Fatal("the old digest still approves something")
		}
	}
	if _, err := ev.e.Approve(owner, s.ID, s.Digest); err != nil {
		t.Fatal(err)
	}
	if got, _ := ev.readHead("notes/alpha.md"); got != md("alpha", "Alpha note.\nTheirs.")+"Mine.\n" {
		t.Fatalf("final text: %q", got)
	}
}

func TestRebaseDraft(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("draft")
	for _, f := range []string{"notes/alpha.md", "notes/beta.md"} {
		if _, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: f, Op: store.OpPut, Content: md("x", "mine"), Version: ev.read(f, "").Version}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := ev.e.Rebase(agent1, d.ID, nil)
	wantKind(t, err, KindConflict) // nothing newer
	ev.apply(put("notes/alpha.md", md("alpha", "theirs")))
	_, err = ev.e.Rebase(agent2, d.ID, nil)
	wantKind(t, err, KindNotFound)
	_, err = ev.e.Rebase(owner, d.ID, nil)
	wantKind(t, err, KindForbidden)
	r := ev.rebase(d.ID, nil)
	if ev.state(d.ID) != store.StateSuperseded || r.New.Base != ev.head() || !reflect.DeepEqual(paths(r.Changes), []string{"put notes/beta.md"}) {
		t.Fatalf("rebase: %+v", r)
	}
	ev.wantUnresolved(r.New.ID, "notes/alpha.md", nil)
	drop := func(path string) (api.ChangeResp, error) {
		return ev.e.WriteChange(agent1, r.New.ID, api.ChangeReq{Path: path, Op: api.OpDrop})
	}
	_, err = drop("notes/none.md")
	wantKind(t, err, KindNotFound)
	w, err := drop("notes/alpha.md")
	if err != nil || len(w.Unresolved) != 0 || len(w.Files) != 1 {
		t.Fatalf("drop: %v %+v", err, w)
	}
	_, err = drop("notes/alpha.md")
	wantKind(t, err, KindNotFound)
	// A normal change can be dropped too; the file itself stays.
	if w, err = drop("notes/beta.md"); err != nil || len(w.Files) != 0 {
		t.Fatalf("drop: %v %+v", err, w)
	}
	if f := ev.read("notes/beta.md", r.New.ID); !strings.Contains(f.Content, "Beta note.") {
		t.Fatalf("dropped file: %q", f.Content)
	}
}

// What the knowledge base already holds needs no decision.
func TestRebaseAlreadyApplied(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	mine := ev.propose(agent1, "mine", put("notes/alpha.md", md("alpha", "same")), del("notes/beta.md"), put("notes/new.md", md("n", "n")))
	ev.apply(put("notes/alpha.md", md("alpha", "same")), del("notes/beta.md"))
	r := ev.rebase(mine.ID, nil)
	if len(r.Unresolved) != 0 || !reflect.DeepEqual(r.Applied, []string{"notes/alpha.md", "notes/beta.md"}) || len(r.Changes) != 1 {
		t.Fatalf("rebase: %+v", r)
	}
	if _, err := ev.e.Submit(agent1, r.New.ID, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRebaseReasons(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	mine := ev.propose(agent1, "mine", put("notes/alpha.md", md("a", "m")), put("notes/new.md", md("n", "m")), del("notes/beta.md"), put("notes/sub/y.md", md("y", "m")))
	ev.apply(del("notes/alpha.md"), put("notes/new.md", md("n", "theirs")), put("notes/beta.md", md("beta", "theirs")), put("notes/Sub/x.md", md("x", "x")))
	r := ev.rebase(mine.ID, nil)
	got := map[string]string{}
	for _, u := range r.Unresolved {
		got[u.Path] = strings.Fields(u.Why)[0]
	}
	if want := map[string]string{"notes/alpha.md": "deleted", "notes/new.md": "created", "notes/beta.md": "changed", "notes/sub/y.md": "does"}; !reflect.DeepEqual(got, want) || len(r.Changes) != 0 {
		t.Fatalf("reasons: %v, carried %v", got, paths(r.Changes))
	}
	// The deleted file: write it as a new one. The rest: drop.
	if _, err := ev.e.WriteChange(agent1, r.New.ID, api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: md("a", "again")}); err != nil {
		t.Fatal(err)
	}
	if _, err := ev.e.WriteChange(agent1, r.New.ID, api.ChangeReq{Path: "notes/beta.md", Op: store.OpDelete, Version: ev.read("notes/beta.md", r.New.ID).Version}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"notes/new.md", "notes/sub/y.md"} {
		if _, err := ev.e.WriteChange(agent1, r.New.ID, api.ChangeReq{Path: p, Op: api.OpDrop}); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := ev.e.Submit(agent1, r.New.ID, nil); err != nil || len(s.Files) != 2 {
		t.Fatalf("submit: %v %+v", err, s.Files)
	}
}

// The answer of a rebase can get lost (or the server restarts): asking again
// returns the same draft with everything in it.
func TestRebaseRepeated(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	mine := ev.propose(agent1, "mine", put("notes/alpha.md", md("alpha", "mine")), put("notes/beta.md", md("beta", "mine")))
	ev.apply(put("notes/alpha.md", md("alpha", "theirs")))
	r := ev.rebase(mine.ID, nil)
	ev.reopen()
	r2 := ev.rebase(mine.ID, nil)
	if r2.New.ID != r.New.ID || !reflect.DeepEqual(r2.Changes, r.Changes) || !reflect.DeepEqual(r2.Unresolved, r.Unresolved) || !reflect.DeepEqual(r2.Old.Changes, r.Old.Changes) {
		t.Fatalf("first %+v\nsecond %+v", r, r2)
	}
	if d, err := ev.e.Get(agent1, r.New.ID); err != nil || len(d.UnresolvedFiles) != 1 || !strings.Contains(d.UnresolvedFiles[0].Content, "mine") {
		t.Fatalf("the own old version is not readable: %v %+v", err, d)
	}
	if _, err := ev.e.Abort(agent1, r.New.ID); err != nil {
		t.Fatal(err)
	}
	_, err := ev.e.Rebase(agent1, mine.ID, nil)
	wantKind(t, err, KindConflict)
	if !strings.Contains(err.Error(), r.New.ID) {
		t.Fatalf("the message does not name the successor: %v", err)
	}
}

// Another change lands while files are still open: they stay open, with the
// diff since the version the agent really worked on.
func TestRebaseTwice(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	mine := ev.propose(agent1, "mine", put("notes/alpha.md", md("alpha", "Alpha note.\nMine.")), put("notes/beta.md", md("beta", "mine")))
	ev.apply(put("notes/alpha.md", md("alpha", "Alpha note.\nFirst.")))
	r := ev.rebase(mine.ID, nil)
	ev.apply(put("notes/alpha.md", md("alpha", "Alpha note.\nFirst.\nSecond.")), put("notes/beta.md", md("beta", "theirs")))
	mineNew := r.New.ID
	r = ev.rebase(mineNew, nil)
	if len(r.Changes) != 0 || len(r.Unresolved) != 2 {
		t.Fatalf("rebase: %+v", r)
	}
	// "Nothing carried over" is an empty list; null means an older server.
	if r2 := ev.rebase(mineNew, nil); r.Changes == nil || r2.Changes == nil {
		t.Fatal("changes is null")
	}
	if u := r.Unresolved[0]; !strings.Contains(u.Theirs, "+First.") || !strings.Contains(u.Theirs, "+Second.") || !strings.Contains(u.Content, "Mine.") {
		t.Fatalf("alpha: %+v", u)
	}
	if u := r.Unresolved[1]; u.Path != "notes/beta.md" || !strings.Contains(u.Content, "mine") {
		t.Fatalf("beta: %+v", u)
	}
}

// CLI: the content of the draft is in the mirror and is sent along.
func TestRebaseSentContent(t *testing.T) {
	ev := newEnv(t, func(c *config.Config) { c.Limits.MaxFiles = 3 }, defaultFiles())
	d := ev.begin("cli")
	local := []store.Change{put("notes/beta.md", md("beta", "mine")), put("notes/alpha.md", "still without frontmatter\n")}
	ev.apply(put("notes/alpha.md", md("alpha", "theirs")))

	// Refused content changes nothing.
	for _, bad := range [][]store.Change{
		{put("../x.md", "x")}, {put("notes/a.md", "\x00")}, {{Path: "notes/a.md", Op: "edit"}},
		{{Path: "notes/a.md", Op: store.OpDelete, Content: "x"}},
		{put("notes/a.md", "x"), put("notes/a.md", "y")},
		{put("notes/a.md", strings.Repeat("x", ev.cfg.Limits.MaxFileBytes+1))},
		{put("notes/a.md", "x"), put("notes/b.md", "x"), put("notes/c.md", "x"), put("notes/d.md", "x")},
	} {
		_, err := ev.e.Rebase(agent1, d.ID, bad)
		wantKind(t, err, KindInvalid)
	}
	if ev.state(d.ID) != store.StateDraft || len(ev.e.inflight) != 0 {
		t.Fatal("a refused rebase changed something")
	}
	r := ev.rebase(d.ID, local)
	if !reflect.DeepEqual(paths(r.Changes), []string{"put notes/beta.md"}) || len(r.Unresolved) != 1 || len(r.Old.Changes) != 2 {
		t.Fatalf("rebase: %+v", r)
	}
	// The next submit sends the mirror again; alpha must be in it.
	ev.wantUnresolved(r.New.ID, "notes/alpha.md", r.Changes)
	s, err := ev.e.Submit(agent1, r.New.ID, append(r.Changes, put("notes/alpha.md", md("alpha", "theirs and mine"))))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ev.storedDraft(s.ID), "still without") {
		t.Fatal("the open version is still stored with the submitted proposal")
	}
	// The content of a submitted proposal is frozen.
	ev.apply(put("notes/beta.md", md("beta", "theirs")))
	_, err = ev.e.Rebase(agent1, s.ID, local)
	wantKind(t, err, KindConflict)
}

// A crash between saving the new draft and closing the old proposal.
func TestRebaseCrash(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	mine := ev.propose(agent1, "mine", put("notes/alpha.md", md("alpha", "mine")), put("notes/beta.md", md("beta", "mine")))
	ev.apply(put("notes/alpha.md", md("alpha", "theirs")))
	old := ev.storedDraft(mine.ID)
	r := ev.rebase(mine.ID, nil)
	restore := func(body string) {
		var p store.Proposal
		mustUnmarshal(t, body, &p)
		ev.e.mu.Lock()
		defer ev.e.mu.Unlock()
		if err := ev.e.store.Save(&p); err != nil {
			t.Fatal(err)
		}
	}
	restore(old)
	removeArchived(t, ev, mine.ID)
	ev.reopen()
	if ev.state(mine.ID) != store.StateSuperseded || ev.state(r.New.ID) != store.StateDraft {
		t.Fatalf("states: %s, %s", ev.state(mine.ID), ev.state(r.New.ID))
	}
	if r2 := ev.rebase(mine.ID, nil); r2.New.ID != r.New.ID || len(r2.Unresolved) != 1 || len(r2.Changes) != 1 {
		t.Fatalf("after recovery: %+v", r2)
	}
}

// Parallel rebases never make two drafts, and an agent cannot take more than
// one validation slot with them.
func TestRebaseParallel(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	mine := ev.propose(agent1, "mine", put("notes/alpha.md", md("alpha", "mine")))
	ev.apply(put("notes/alpha.md", md("alpha", "theirs")))
	resume := ev.pauseScans()
	ids, errs := make([]string, 8), make([]error, 8)
	done := make(chan int, 8)
	for i := range ids {
		go func() {
			r, err := ev.e.Rebase(agent1, mine.ID, nil)
			ids[i], errs[i] = r.New.ID, err
			done <- i
		}()
	}
	for i := 0; i < 7; i++ { // one is waiting for its slot
		wantKind(t, errs[<-done], KindLimit)
	}
	resume()
	if i := <-done; errs[i] != nil || ev.rebase(mine.ID, nil).New.ID != ids[i] {
		t.Fatalf("rebase: %v %q", errs[i], ids[i])
	}
}

// A client that did not get the first answer sends its content again.
func TestRebaseSentContentRepeated(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("cli")
	local := []store.Change{put("notes/beta.md", md("beta", "mine"))}
	ev.apply(put("notes/alpha.md", md("alpha", "theirs")))
	r := ev.rebase(d.ID, local)
	if r2 := ev.rebase(d.ID, local); r2.New.ID != r.New.ID || !reflect.DeepEqual(r2.Changes, r.Changes) {
		t.Fatalf("second answer: %+v", r2)
	}
}

// An unfinished draft stays hidden from other agents after a rebase.
func TestRebasedDraftHidden(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("plan")
	if _, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/plan.md", Op: store.OpPut, Content: md("p", "p")}); err != nil {
		t.Fatal(err)
	}
	ev.apply(put("notes/alpha.md", md("alpha", "theirs")))
	ev.rebase(d.ID, nil)
	_, err := ev.e.Get(agent2, d.ID)
	wantKind(t, err, KindNotFound)
	list, err := ev.e.List(agent2, "all", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list {
		if s.Topic == "plan" {
			t.Fatalf("agent2 sees %+v", s)
		}
	}
	if _, err := ev.e.Get(agent1, d.ID); err != nil {
		t.Fatal(err)
	}
}

// v0.2 opened an empty draft and closed the old proposal afterwards. If it
// crashed in between, the old one still has the only copy of the content.
func TestRebaseCrashV02(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	mine := ev.propose(agent1, "mine", put("notes/alpha.md", md("alpha", "mine")))
	ev.apply(put("notes/alpha.md", md("alpha", "theirs")))
	np := &store.Proposal{ID: strings.Repeat("ab", 16), State: store.StateDraft, Topic: "mine", Agent: "agent1", Base: ev.head(), Supersedes: mine.ID, Changes: []store.Change{}, CreatedAt: ev.e.now()}
	if err := ev.e.save(np); err != nil {
		t.Fatal(err)
	}
	ev.reopen()
	if ev.state(mine.ID) != store.StatePending || ev.state(np.ID) != store.StateAborted {
		t.Fatalf("states: %s, %s", ev.state(mine.ID), ev.state(np.ID))
	}
	if r := ev.rebase(mine.ID, nil); len(r.Unresolved) != 1 || !strings.Contains(r.Unresolved[0].Content, "mine") {
		t.Fatalf("rebase: %+v", r)
	}
}
