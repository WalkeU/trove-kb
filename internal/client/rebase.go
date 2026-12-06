package client

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"

	"trove/internal/api"
	"trove/internal/safe"
	"trove/internal/store"
	"trove/internal/validate"
)

// RebaseState marks a rebase that has started and not finished yet. It is
// written before the server is asked and removed in the same state write
// that records the new base, so an interrupted rebase can be repeated.
type RebaseState struct {
	ID string `json:"id"` // the proposal being rebased
	// Saved holds the local modifications when it started (path -> sha256,
	// "" = deleted). A copy of each is in RebaseDir, so the mirror files with
	// this content may be overwritten.
	Saved map[string]string `json:"saved,omitempty"`
	// Sent lists the files of a draft whose content is the mirror. The server
	// may have got an earlier state of them (see keepNewer).
	Sent []string `json:"sent,omitempty"`
	New  string   `json:"new,omitempty"` // the new draft, once known
}

// RebaseResult is the server's answer and the folder with the copies of the
// old content.
type RebaseResult struct {
	api.RebaseResp
	Dir string
}

// RebaseDir is where the content of a proposal is kept when it is rebased.
func (w *Workspace) RebaseDir(id string) string {
	return filepath.Join(w.Dir, MetaDir, "rebase", id)
}

// idle refuses an operation while a rebase is unfinished: the mirror may
// hold a mix of the old and the new base.
func (w *Workspace) idle() error {
	if w.State.Rebase == nil {
		return nil
	}
	return fmt.Errorf("the rebase of %s was interrupted; run trove rebase %s to finish it (nothing is lost, your files are saved in %s)",
		safe.Line(w.State.Rebase.ID, 40), safe.Line(w.State.Rebase.ID, 40), w.RebaseDir(w.State.Rebase.ID))
}

// Rebase moves a draft or a stale proposal to the current knowledge base:
// the server supersedes it with a new draft, the mirror is synced to the
// base of that draft, and the files the server could carry over are put
// back into the mirror as local modifications. The other files are left as
// they are in the knowledge base now, for the user to redo.
//
// No local work is lost: everything the mirror holds is copied to RebaseDir
// before the server is asked, local modifications that do not belong to the
// proposal stop the rebase before anything happens, and a file that was
// edited in between is never overwritten. An interrupted rebase is finished
// by running it again.
func Rebase(c *Client, w *Workspace, id string) (RebaseResult, error) {
	res := RebaseResult{}
	if !store.ValidID(id) {
		return res, fmt.Errorf("invalid proposal id")
	}
	if !w.Synced() {
		return res, fmt.Errorf("the mirror has not been synced yet; run trove sync first")
	}
	if r := w.State.Rebase; r != nil && r.ID != id {
		return res, w.idle()
	}
	res.Dir = w.RebaseDir(id)
	old, err := c.Get(id)
	if err != nil {
		return res, w.giveUp(err)
	}
	var changes []store.Change
	// Not started, or the server never got the request: either way the
	// mirror is still untouched.
	again := w.State.Rebase != nil
	fresh := !again || old.State.Open()
	if fresh {
		if changes, err = startRebase(w, old); err != nil {
			return res, err
		}
	}
	if res.RebaseResp, err = c.Rebase(id, changes); err != nil {
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status >= http.StatusInternalServerError {
			return res, fmt.Errorf("the mirror was not changed; run trove rebase %s again: %w", id, err)
		}
		if again && ae.Status == http.StatusTooManyRequests {
			// Most likely the server is still working on the first request.
			return res, fmt.Errorf("the mirror was not changed; run trove rebase %s again in a moment: %w", id, err)
		}
		if !fresh {
			return res, w.giveUp(err)
		}
		// Refused before anything happened: no trace of the attempt.
		w.State.Rebase = nil
		for _, dir := range []string{res.Dir, res.Dir + ".other"} {
			if rerr := os.RemoveAll(dir); rerr != nil {
				return res, rerr
			}
		}
		if serr := w.Save(); serr != nil {
			return res, serr
		}
		return res, err
	}
	if err := applyRebase(c, w, res); err != nil {
		return res, fmt.Errorf("new draft %s created, but the mirror could not be updated (your files are saved in %s); run trove rebase %s again: %w", safe.Line(res.New.ID, 40), res.Dir, id, err)
	}
	return res, nil
}

// giveUp forgets an interrupted rebase that cannot be finished any more,
// because the new draft is closed or gone. The saved copies stay.
func (w *Workspace) giveUp(err error) error {
	var ae *APIError
	if w.State.Rebase == nil || !errors.As(err, &ae) || ae.Status != http.StatusNotFound && ae.Status != http.StatusConflict {
		return err
	}
	id := w.State.Rebase.ID
	w.State.Rebase = nil
	if serr := w.Save(); serr != nil {
		return serr
	}
	return fmt.Errorf("the interrupted rebase of %s cannot be finished; your files are saved in %s, compare them with the mirror before you go on: %w", id, w.RebaseDir(id), err)
}

// startRebase checks the mirror, saves its content and records the rebase.
// It returns the content to send: nil if the server has it.
func startRebase(w *Workspace, old api.Detail) ([]store.Change, error) {
	if old.SupersededBy != "" {
		if _, ok := w.State.Drafts[old.SupersededBy]; ok {
			return nil, fmt.Errorf("%s was already rebased: the new draft is %s", old.ID, safe.Line(old.SupersededBy, 40))
		}
	}
	mods, problems, err := w.Modifications()
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, problemsError(problems)
	}
	base, ours := w.State.Drafts[old.ID]
	var changes []store.Change
	mirror := ours && (old.State == store.StateDraft || old.State == store.StateSuperseded)
	if mirror {
		// The content of this draft is the mirror. Superseded: an earlier run
		// reached the server, but this mirror does not know about it.
		if base != w.State.Commit {
			return nil, baseError(old.ID, base, w.State.Commit)
		}
		if changes, err = PendingChanges(w, nil); err != nil {
			return nil, err
		}
		if changes == nil {
			changes = []store.Change{} // none, instead of "what the server has"
		}
	} else {
		sent := map[string]string{}
		for _, ch := range old.Changes {
			sent[ch.Path] = changeSum(ch)
		}
		var other []Mod
		for _, m := range mods {
			if h, ok := sent[m.Path]; m.Covered == "" && (!ok || h != m.Hash) {
				other = append(other, m)
			}
		}
		if len(other) > 0 {
			return nil, &UncoveredError{Mods: other}
		}
	}
	keep := changes
	if keep == nil && old.State.Open() {
		keep = old.Changes
	}
	// A closed proposal has no content any more; applyRebase saves what its
	// new draft still has.
	if err := setAside(w.RebaseDir(old.ID)); err != nil {
		return nil, err
	}
	if mirror || old.State.Open() {
		if _, err := w.WriteReference(old.ID, keep); err != nil {
			return nil, err
		}
	}
	// The mirror can also hold changes of other submitted proposals; after a
	// rejection this is their only copy.
	kept := map[string]string{}
	for _, ch := range keep {
		kept[ch.Path] = changeSum(ch)
	}
	var others []store.Change
	r := &RebaseState{ID: old.ID, Saved: map[string]string{}}
	for _, ch := range changes {
		r.Sent = append(r.Sent, ch.Path)
	}
	for _, m := range mods {
		r.Saved[m.Path] = m.Hash
		if h, ok := kept[m.Path]; ok && h == m.Hash {
			continue
		}
		ch := store.Change{Path: m.Path, Op: store.OpDelete}
		if m.Kind != "deleted" {
			b, err := w.ReadLocal(m.Path)
			if err != nil {
				return nil, err
			}
			if sum(b) != m.Hash {
				return nil, fmt.Errorf("%s changed during the rebase; try again", safe.Line(m.Path, 300))
			}
			ch = store.Change{Path: m.Path, Op: store.OpPut, Content: string(b)}
		}
		others = append(others, ch)
	}
	if err := setAside(w.RebaseDir(old.ID) + ".other"); err != nil {
		return nil, err
	}
	if len(others) > 0 {
		if err := writeCopies(w.RebaseDir(old.ID)+".other", others); err != nil {
			return nil, err
		}
	}
	w.State.Rebase = r
	return changes, w.Save()
}

// applyRebase moves the mirror to the base of the new draft, with the
// carried over files as local modifications.
func applyRebase(c *Client, w *Workspace, res RebaseResult) error {
	w.State.Rebase.New = res.New.ID
	if err := w.Save(); err != nil {
		return err
	}
	if _, err := os.Stat(res.Dir); errors.Is(err, os.ErrNotExist) {
		if _, err := w.WriteReference(w.State.Rebase.ID, res.Old.Changes); err != nil {
			return err
		}
	}
	got, body, err := c.Snapshot(res.New.Base)
	if err != nil {
		return err
	}
	defer body.Close()
	files, _, err := ReadSnapshot(body, MaxSnapshotBytes)
	if err != nil {
		return err
	}
	target := make(map[string][]byte, len(files))
	for p, b := range files {
		target[p] = b
	}
	for _, ch := range res.Changes {
		if ch.Op == store.OpDelete {
			delete(target, ch.Path)
		} else {
			target[ch.Path] = []byte(ch.Content)
		}
	}
	if err := w.keepNewer(res, files, target); err != nil {
		return err
	}
	if err := w.checkOverwrite(files, target); err != nil {
		return err
	}
	old := w.State.Rebase.ID
	return w.apply(got, files, target, func() {
		delete(w.State.Drafts, old)
		if w.State.Drafts == nil {
			w.State.Drafts = map[string]string{}
		}
		w.State.Drafts[res.New.ID] = got
		w.State.Rebase = nil
	})
}

// keepNewer handles edits made between an interrupted run and this one: the
// server answers with what it got the first time. If nobody else touched
// such a file, the local change is still right on the new base and stays. If
// somebody did, the server cannot know that it is open, so it must not
// disappear from the mirror.
func (w *Workspace) keepNewer(res RebaseResult, files, target map[string][]byte) error {
	current, _, err := w.Scan()
	if err != nil {
		return err
	}
	open := map[string]bool{}
	for _, u := range res.Unresolved {
		open[u.Path] = true
	}
	var edited []Mod
	for _, p := range w.State.Rebase.Sent {
		h := w.State.Rebase.Saved[p]
		if open[p] || current[p] != h {
			continue // the user decides; or the edit is undone already
		}
		var mine []byte
		if h != "" {
			if mine, err = os.ReadFile(filepath.Join(res.Dir, filepath.FromSlash(p))); err != nil {
				return err
			}
			if sum(mine) != h {
				return fmt.Errorf("the saved copy of %s was changed", safe.Line(p, 300))
			}
		}
		now, exists := files[p]
		old, had := w.State.Manifest[p]
		switch {
		case had == exists && (!had || old == sum(now)): // nobody else touched it
			if h == "" {
				delete(target, p)
			} else {
				target[p] = mine
			}
		case exists == (h != "") && validate.StripBOM(string(mine)) == string(now):
			// The knowledge base has it already.
		default:
			edited = append(edited, Mod{Path: p, Kind: "modified", Hash: h})
		}
	}
	if len(edited) == 0 {
		return nil
	}
	return fmt.Errorf("files were edited after the rebase had started, and they changed in the knowledge base too; undo these edits first (copies are in %s): %w", res.Dir, &UncoveredError{Mods: edited})
}

// checkOverwrite makes sure that every file about to be replaced holds
// content that exists elsewhere: the old base, the new one, the new draft
// or the saved copy.
func (w *Workspace) checkOverwrite(files, target map[string][]byte) error {
	current, problems, err := w.Scan()
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return problemsError(problems)
	}
	known := func(p, h string) bool {
		if w.State.Manifest[p] == h || w.State.Rebase.Saved[p] == h {
			return true
		}
		for _, m := range []map[string][]byte{files, target} {
			if b, ok := m[p]; ok && sum(b) == h {
				return true
			}
		}
		return false
	}
	var edited []Mod
	for p, h := range current {
		if !known(p, h) {
			edited = append(edited, Mod{Path: p, Kind: "modified", Hash: h})
		}
	}
	if len(edited) == 0 {
		return nil
	}
	sort.Slice(edited, func(i, j int) bool { return edited[i].Path < edited[j].Path })
	return fmt.Errorf("files were edited after the rebase had started; move them out of the mirror first: %w", &UncoveredError{Mods: edited})
}

// setAside renames a folder of copies from an earlier rebase of the same
// proposal: copies are never overwritten or deleted.
func setAside(dir string) error {
	for i := 1; ; i++ {
		to := fmt.Sprintf("%s.%d", dir, i)
		if _, err := os.Lstat(to); errors.Is(err, os.ErrNotExist) {
			if err := os.Rename(dir, to); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		} else if err != nil {
			return err
		}
	}
}

func changeSum(c store.Change) string {
	if c.Op == store.OpDelete {
		return ""
	}
	return sum([]byte(c.Content))
}
