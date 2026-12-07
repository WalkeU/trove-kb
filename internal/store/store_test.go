package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTransitions(t *testing.T) {
	if !CanTransition(StateDraft, StatePending) || !CanTransition(StatePending, StateApplied) {
		t.Fatal("valid transition refused")
	}
	for _, from := range []State{StateApplied, StateRejected, StateAborted, StateExpired, StateSuperseded} {
		for _, to := range []State{StatePending, StateApplied, StateDraft} {
			if CanTransition(from, to) {
				t.Errorf("%s -> %s must be impossible", from, to)
			}
		}
	}
	if CanTransition(StateDraft, StateApplied) {
		t.Error("a draft cannot be applied")
	}
}

func TestSaveArchiveAndReload(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := NewID()
	p := &Proposal{ID: id, State: StatePending, Topic: "t", CreatedAt: time.Now().UTC(), Changes: []Change{{Path: "a.md", Op: OpPut, Content: "x"}}}
	if err := s.Save(p); err != nil {
		t.Fatal(err)
	}
	p.State = StateApplied
	if err := s.Save(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "proposals", id+".json")); !os.IsNotExist(err) {
		t.Fatal("terminal proposal still in proposals/")
	}
	// Simulate a crash that left a stale active copy behind.
	p.State = StatePending
	data := []byte(`{"id":"` + id + `","state":"pending"}`)
	if err := os.WriteFile(filepath.Join(dir, "proposals", id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	all, err := s.LoadAll(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if all[id].State != StateApplied {
		t.Fatalf("archived copy must win, got %s", all[id].State)
	}
	if _, err := os.Stat(filepath.Join(dir, "proposals", id+".json")); !os.IsNotExist(err) {
		t.Fatal("stale active copy not cleaned up")
	}
	if err := s.Save(&Proposal{ID: "../x"}); err == nil {
		t.Fatal("invalid id must not be saved")
	}
}

func TestLockExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trove.lock")
	l, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(path); err == nil {
		t.Fatal("second lock must fail")
	}
	l.Release()
	l2, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	l2.Release()
}

// A pending proposal written by v0.2.x loads, and its digest still verifies.
func TestLoadV02Proposal(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := "0123456789abcdef0123456789abcdef"
	stored := `{"id":"` + id + `","state":"pending","topic":"t","agent":"agent1","base":"1111111111111111111111111111111111111111",
 "changes":[{"path":"notes/a.md","op":"put","content":"\u00e9\n"},{"path":"notes/b.md","op":"delete"}],
 "digest":"672ff8aa5146083e634c892446dab4a97793e3a61db1a6c1aa06c3aac594d296",
 "created_at":"2026-11-01T10:00:00Z","submitted_at":"2026-11-01T10:05:00Z","updated_at":"2026-11-01T10:05:00Z",
 "bytes_written":3,"writes":[{"hour":"2026-11-01T10:00:00Z","bytes":3}]}`
	if err := os.WriteFile(filepath.Join(dir, "proposals", id+".json"), []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	all, err := s.LoadAll(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if p := all[id]; p == nil || p.State != StatePending || p.Unresolved != nil || ComputeDigest(p) != p.Digest {
		t.Fatalf("loaded: %+v", p)
	}
}

// Once the archive copy is written the proposal is closed, also if the
// active file cannot be removed (on Windows another program may have it open).
func TestSaveArchivedButNotRemoved(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := &Proposal{ID: "0123456789abcdef0123456789abcdef", State: StateAborted, UpdatedAt: time.Now()}
	// A folder that is not empty cannot be removed.
	if err := os.MkdirAll(filepath.Join(dir, "proposals", p.ID+".json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(p); err != nil {
		t.Fatal(err)
	}
	all, err := s.LoadAll(time.Time{})
	if err != nil || all[p.ID] == nil || all[p.ID].State != StateAborted {
		t.Fatalf("loaded: %v %+v", err, all[p.ID])
	}
}
