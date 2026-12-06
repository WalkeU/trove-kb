package server

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"trove/internal/api"
	"trove/internal/store"
)

// wantStale checks the refusal of a stale submit: the file, the next step,
// and a draft that is exactly as before.
func (ev *env) wantStale(id string, err error, before, path string) {
	ev.t.Helper()
	wantKind(ev.t, err, KindConflict)
	e := err.(*Error)
	if !reflect.DeepEqual(e.Details, []string{path}) || !strings.Contains(e.Msg, "trove rebase "+id) || !strings.Contains(e.Msg, "trove_rebase") {
		ev.t.Fatalf("unclear refusal: %v", err)
	}
	if ev.state(id) != store.StateDraft || ev.storedDraft(id) != before {
		ev.t.Fatal("the refused submit changed the draft")
	}
}

func TestSubmitRefusesStaleDraft(t *testing.T) {
	for _, auto := range []bool{false, true} {
		ev := newEnv(t, nil, defaultFiles())
		d := ev.begin("mine")
		for _, p := range []string{"notes/alpha.md", "notes/beta.md"} {
			if _, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: p, Op: store.OpPut, Content: md("x", "mine"), Version: ev.read(p, "").Version}); err != nil {
				t.Fatal(err)
			}
		}
		ev.apply(put("notes/alpha.md", md("alpha", "theirs")))
		if auto {
			set, off := ev.e.Settings(), false
			set.RequireApproval = &off
			if _, err := ev.e.UpdateSettings(owner, set, false); err != nil {
				t.Fatal(err)
			}
		}
		commits, before := ev.commits(), ev.storedDraft(d.ID)
		_, err := ev.e.Submit(agent1, d.ID, nil)
		ev.wantStale(d.ID, err, before, "notes/alpha.md")
		if ev.commits() != commits {
			t.Fatal("something was committed")
		}
		// The next step the message names really works.
		r := ev.rebase(d.ID, nil)
		if _, err := ev.e.WriteChange(agent1, r.New.ID, api.ChangeReq{Path: "notes/alpha.md", Op: api.OpDrop}); err != nil {
			t.Fatal(err)
		}
		if _, err := ev.e.Submit(agent1, r.New.ID, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// Another proposal is approved while this one is being validated: what
// counts is the knowledge base at the moment of freezing.
func TestSubmitStaleDuringValidation(t *testing.T) {
	ev := newEnv(t, nil, defaultFiles())
	theirs := ev.propose(agent2, "theirs", put("notes/alpha.md", md("alpha", "theirs")))
	d := ev.begin("mine")
	if _, err := ev.e.WriteChange(agent1, d.ID, api.ChangeReq{Path: "notes/alpha.md", Op: store.OpPut, Content: md("alpha", "mine"), Version: ev.read("notes/alpha.md", "").Version}); err != nil {
		t.Fatal(err)
	}
	before := ev.storedDraft(d.ID)
	for i := 0; i < cap(ev.e.valSem); i++ {
		ev.e.valSem <- struct{}{}
	}
	done := make(chan error, 1)
	go func() {
		_, err := ev.e.Submit(agent1, d.ID, nil)
		done <- err
	}()
	for started := false; !started; time.Sleep(time.Millisecond) {
		ev.e.mu.Lock()
		started = ev.e.inflight["agent1"]
		ev.e.mu.Unlock()
	}
	if _, err := ev.e.Approve(owner, theirs.ID, theirs.Digest); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < cap(ev.e.valSem); i++ {
		<-ev.e.valSem
	}
	ev.wantStale(d.ID, <-done, before, "notes/alpha.md")
}
