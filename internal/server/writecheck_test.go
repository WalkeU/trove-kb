package server

import (
	"encoding/base64"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"trove/internal/api"
	"trove/internal/store"
)

// wantNowhere fails if text is in any file of the data directory (drafts,
// archive, audit log, security log, git).
func (ev *env) wantNowhere(text string) {
	ev.t.Helper()
	err := filepath.WalkDir(ev.cfg.DataDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if strings.Contains(string(b), text) {
			ev.t.Errorf("%s contains %q", p, text)
		}
		return err
	})
	if err != nil {
		ev.t.Fatal(err)
	}
}

func TestWriteRefusesSecret(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("t")
	key := "ghp_" + strings.Repeat("a1B2", 10)
	enc := base64.StdEncoding.EncodeToString([]byte("token: " + key))
	before := ev.storedDraft(d.ID)
	write := func(req api.ChangeReq) error {
		_, err := ev.e.WriteChange(agent1, d.ID, req)
		return err
	}
	for name, req := range map[string]api.ChangeReq{
		"content":  {Path: "notes/new.md", Op: store.OpPut, Content: md("n", key)},
		"path":     {Path: "notes/" + key + ".md", Op: store.OpPut, Content: md("n", "x")},
		"base64":   {Path: "notes/new.md", Op: store.OpPut, Content: md("n", enc)},
		"with BOM": {Path: "notes/new.md", Op: store.OpPut, Content: md("n", key[:8]+"\ufeff"+key[8:])},
		"edit":     {Path: "notes/alpha.md", Op: api.OpEdit, Old: "Alpha note.", New: key},
	} {
		err := write(req)
		wantKind(t, err, KindInvalid)
		if !strings.Contains(err.Error(), "possible secret, nothing was saved") {
			t.Fatalf("%s: unclear message: %v", name, err)
		}
		if name != "path" && (strings.Contains(err.Error(), key[:12]) || strings.Contains(err.Error(), enc[:12])) {
			t.Fatalf("%s: the message repeats the secret: %v", name, err)
		}
	}
	if ev.storedDraft(d.ID) != before {
		t.Fatal("a refused write changed the draft")
	}
	// The other ways content gets to the server.
	_, err := ev.e.Submit(agent1, d.ID, []store.Change{put("notes/"+key+".md", md("n", "x")), put("notes/b.md", md("n", enc))})
	wantKind(t, err, KindInvalid)
	ev.apply(put("notes/beta.md", md("beta", "theirs")))
	_, err = ev.e.Rebase(agent1, d.ID, []store.Change{put("notes/new.md", md("n", key))})
	wantKind(t, err, KindInvalid)
	if ev.state(d.ID) != store.StateDraft {
		t.Fatal("the refused rebase closed the draft")
	}
	ev.wantNowhere(key[:12])
	ev.wantNowhere(enc[:12])

	// A secret put together by two edits does not get through either.
	if err := write(api.ChangeReq{Path: "notes/new.md", Op: store.OpPut, Content: md("n", key[:8]+" ")}); err != nil {
		t.Fatal(err)
	}
	wantKind(t, write(api.ChangeReq{Path: "notes/new.md", Op: api.OpEdit, Old: key[:8] + " ", New: key}), KindInvalid)
}

func TestWriteListsFrontmatterProblems(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("t")
	write := func(req api.ChangeReq) api.ChangeResp {
		t.Helper()
		r, err := ev.e.WriteChange(agent1, d.ID, req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := write(api.ChangeReq{Path: "notes/new.md", Op: store.OpPut, Content: "text\n"})
	if len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "notes/new.md: missing frontmatter") || len(r.Files) != 1 {
		t.Fatalf("response: %+v", r)
	}
	c, err := ev.e.Check(agent1, d.ID, nil)
	if err != nil || strings.Join(c.Errors, "|") != strings.Join(r.Problems, "|") {
		t.Fatalf("write says %q, check says %q (%v)", r.Problems, c.Errors, err)
	}
	r = write(api.ChangeReq{Path: "notes/new.md", Op: store.OpPut, Content: "---\ntitle: x\n---\n\ntext\n", Version: r.Version})
	if len(r.Problems) != 2 || !strings.Contains(r.Problems[0], "updated") || !strings.Contains(r.Problems[1], "status") {
		t.Fatalf("problems: %q", r.Problems)
	}
	if r = write(api.ChangeReq{Path: "notes/new.md", Op: api.OpEdit, Old: "title: x\n", New: "title: x\nupdated: 2026-12-06\nstatus: active\n"}); len(r.Problems) != 0 {
		t.Fatalf("problems: %q", r.Problems)
	}
	if r = write(api.ChangeReq{Path: "notes/new.md", Op: store.OpDelete, Version: ev.read("notes/new.md", d.ID).Version}); len(r.Problems) != 0 {
		t.Fatalf("problems after a delete: %q", r.Problems)
	}
}

// While the content of a write is waiting for its scan the engine serves
// everybody else, and the save notices what happened to the draft meanwhile.
func TestWriteScanOutsideMutex(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("t")
	paused := func(req api.ChangeReq, meanwhile func()) error {
		t.Helper()
		used := func() int {
			ev.e.mu.Lock()
			defer ev.e.mu.Unlock()
			_, n := ev.e.usage("agent1")
			return n
		}
		n := used()
		resume := ev.pauseScans()
		done := make(chan error, 1)
		go func() {
			_, err := ev.e.WriteChange(agent1, d.ID, req)
			done <- err
		}()
		for used() == n { // charged before the scan; takes the engine mutex
			time.Sleep(time.Millisecond)
		}
		if _, err := ev.e.Get(agent1, d.ID); err != nil {
			t.Fatal(err)
		}
		meanwhile()
		resume()
		return <-done
	}
	// Another request of the same agent changes the file.
	err := paused(api.ChangeReq{Path: "notes/alpha.md", Op: api.OpEdit, Old: "Alpha note.", New: "edited"}, func() {
		if _, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/none.md", Op: api.OpDrop}); err == nil {
			t.Error("dropped a file that is not there")
		}
		ev.e.mu.Lock()
		defer ev.e.mu.Unlock()
		p := ev.e.props[d.ID]
		p.Changes = []store.Change{put("notes/alpha.md", md("alpha", "Alpha note. other"))}
	})
	wantKind(t, err, KindConflict)
	if got := ev.read("notes/alpha.md", d.ID).Content; got != md("alpha", "Alpha note. other") {
		t.Fatalf("the other change was overwritten: %q", got)
	}
	// The draft is closed.
	err = paused(api.ChangeReq{Path: "notes/beta.md", Op: store.OpPut, Content: md("b", "late write"), Version: ev.read("notes/beta.md", "").Version}, func() {
		if _, err := ev.e.Abort(agent1, d.ID); err != nil {
			t.Error(err)
		}
	})
	wantKind(t, err, KindConflict)
	ev.wantNowhere("late write")
}

// Parallel writes all arrive, and wait for one validation slot together.
func TestWriteParallel(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	d := ev.begin("t")
	turn := make(chan struct{}, 1)
	turn <- struct{}{}
	ev.e.writing["agent1"] = turn
	errs := make(chan error, 8)
	for i := 0; i < cap(errs); i++ {
		go func() {
			p := "notes/p" + string(rune('a'+i)) + ".md"
			_, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: p, Op: store.OpPut, Content: md("p", p)})
			errs <- err
		}()
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(ev.e.valSem); n != 0 {
		t.Fatalf("%d slots taken by waiting writes", n)
	}
	<-turn
	for i := 0; i < cap(errs); i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := ev.draftFiles(d.ID); len(got) != 8 {
		t.Fatalf("lost writes: %v", got)
	}
}
