package client

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"trove/internal/api"
	"trove/internal/safe"
	"trove/internal/store"
)

// MaxSnapshotBytes bounds a sync download held in memory.
const MaxSnapshotBytes = 1 << 30

// UncoveredError lists local modifications that would be lost.
type UncoveredError struct{ Mods []Mod }

func (e *UncoveredError) Error() string {
	var b strings.Builder
	b.WriteString("the local mirror has modifications that are not part of a submitted proposal; refusing to overwrite them:")
	for _, m := range e.Mods {
		fmt.Fprintf(&b, "\n  %s %s", m.Kind, safe.Line(m.Path, 300))
	}
	b.WriteString("\nsubmit them, or revert them by hand, then sync again")
	return b.String()
}

// Sync downloads HEAD (or commit) into the mirror. It refuses when the
// mirror has modifications not covered by a submitted proposal, or
// unsupported files (symlinks).
func Sync(c *Client, w *Workspace, commit string) (string, error) {
	if err := w.idle(); err != nil {
		return "", err
	}
	mods, problems, err := w.Modifications()
	if err != nil {
		return "", err
	}
	if len(problems) > 0 {
		return "", problemsError(problems)
	}
	var uncovered []Mod
	for _, m := range mods {
		if m.Covered == "" {
			uncovered = append(uncovered, m)
		}
	}
	if len(uncovered) > 0 {
		return "", &UncoveredError{Mods: uncovered}
	}
	got, body, err := c.Snapshot(commit)
	if err != nil {
		return "", err
	}
	defer body.Close()
	files, _, err := ReadSnapshot(body, MaxSnapshotBytes)
	if err != nil {
		return "", err
	}
	if w.State.URL == "" {
		w.State.URL = c.BaseURL
	}
	if err := w.ApplySnapshot(got, files); err != nil {
		return "", err
	}
	return got, nil
}

// PendingChanges builds the change set for a submit: every uncovered local
// modification, optionally restricted to paths (files or folders).
func PendingChanges(w *Workspace, paths []string) ([]store.Change, error) {
	mods, problems, err := w.Modifications()
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, problemsError(problems)
	}
	var changes []store.Change
	for _, m := range mods {
		if m.Covered != "" || !selected(m.Path, paths) {
			continue
		}
		if m.Kind == "deleted" {
			changes = append(changes, store.Change{Path: m.Path, Op: store.OpDelete})
			continue
		}
		b, err := w.ReadLocal(m.Path)
		if err != nil {
			return nil, err
		}
		// JSON would silently replace the bytes it cannot carry.
		if !utf8.Valid(b) {
			return nil, fmt.Errorf("%s is not valid UTF-8; save it as UTF-8 and try again", safe.Line(m.Path, 300))
		}
		changes = append(changes, store.Change{Path: m.Path, Op: store.OpPut, Content: string(b)})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, nil
}

func selected(p string, filter []string) bool {
	if len(filter) == 0 {
		return true
	}
	for _, f := range filter {
		f = strings.Trim(strings.ReplaceAll(f, "\\", "/"), "/")
		if p == f || strings.HasPrefix(p, f+"/") {
			return true
		}
	}
	return false
}

// PickDraft returns the draft to use: the given id, or the only one open.
func PickDraft(w *Workspace, id string) (string, error) {
	if id != "" {
		if _, ok := w.State.Drafts[id]; !ok {
			return "", fmt.Errorf("draft %s was not opened from this mirror", id)
		}
		return id, nil
	}
	switch len(w.State.Drafts) {
	case 0:
		return "", fmt.Errorf("no open draft; run trove begin \"<topic>\" first")
	case 1:
		for d := range w.State.Drafts {
			return d, nil
		}
	}
	return "", fmt.Errorf("several open drafts; choose one with --draft")
}

// Begin opens a draft based on the mirror's synced commit.
func Begin(c *Client, w *Workspace, topic string, scope []string) (api.Summary, error) {
	if !w.Synced() {
		return api.Summary{}, fmt.Errorf("the mirror has not been synced yet; run trove sync first")
	}
	if err := w.idle(); err != nil {
		return api.Summary{}, err
	}
	s, err := c.Begin(api.BeginReq{Topic: topic, Scope: scope, Base: w.State.Commit})
	if err != nil {
		return s, err
	}
	if w.State.Drafts == nil {
		w.State.Drafts = map[string]string{}
	}
	w.State.Drafts[s.ID] = s.Base
	return s, w.Save()
}

// draftContent picks the draft and builds the change set to send for it.
func draftContent(w *Workspace, draftID string, paths []string) (string, []store.Change, error) {
	if err := w.idle(); err != nil {
		return "", nil, err
	}
	id, err := PickDraft(w, draftID)
	if err != nil {
		return "", nil, err
	}
	if base := w.State.Drafts[id]; base != w.State.Commit {
		return "", nil, baseError(id, base, w.State.Commit)
	}
	changes, err := PendingChanges(w, paths)
	if err != nil {
		return "", nil, err
	}
	if len(changes) == 0 {
		return "", nil, fmt.Errorf("no local changes to submit")
	}
	return id, changes, nil
}

// Check asks the server what a Submit with the same arguments would find.
func Check(c *Client, w *Workspace, draftID string, paths []string) (api.CheckResp, error) {
	id, changes, err := draftContent(w, draftID, paths)
	if err != nil {
		return api.CheckResp{}, err
	}
	return c.Check(id, changes)
}

// Submit sends the local modifications as the content of a draft.
func Submit(c *Client, w *Workspace, draftID string, paths []string) (api.Summary, error) {
	id, changes, err := draftContent(w, draftID, paths)
	if err != nil {
		return api.Summary{}, err
	}
	s, err := c.Submit(id, changes)
	if err != nil {
		return s, err
	}
	if w.State.Submitted == nil {
		w.State.Submitted = map[string]map[string]string{}
	}
	rec := map[string]string{}
	for _, ch := range changes {
		if ch.Op == store.OpDelete {
			rec[ch.Path] = ""
		} else {
			rec[ch.Path] = sum([]byte(ch.Content))
		}
	}
	w.State.Submitted[id] = rec
	delete(w.State.Drafts, id)
	return s, w.Save()
}

// Drop takes files out of a draft, which also settles files that a rebase
// left open. The content of a draft is what the mirror holds, so a local
// change of the file is undone too; its text is kept in DropDir.
func Drop(c *Client, w *Workspace, draftID string, paths []string) (api.Summary, error) {
	var s api.Summary
	if err := w.idle(); err != nil {
		return s, err
	}
	id, err := PickDraft(w, draftID)
	if err != nil {
		return s, err
	}
	if base := w.State.Drafts[id]; base != w.State.Commit {
		return s, baseError(id, base, w.State.Commit)
	}
	all, problems, err := w.Modifications()
	if err != nil {
		return s, err
	}
	if len(problems) > 0 {
		return s, problemsError(problems)
	}
	mods := map[string]Mod{}
	for _, m := range all {
		if m.Covered == "" {
			mods[m.Path] = m
		}
	}
	for _, p := range paths {
		p = strings.ReplaceAll(p, "\\", "/")
		m, local := mods[p]
		r, err := c.WriteChange(id, api.ChangeReq{Path: p, Op: api.OpDrop})
		var ae *APIError
		switch {
		case err == nil:
			s = r.Summary
		case local && errors.As(err, &ae) && ae.Status == http.StatusNotFound:
			// Only in the mirror. The proposal itself must exist, though.
			d, err := c.Get(id)
			if err != nil {
				return s, err
			}
			s = d.Summary
		default:
			return s, err
		}
		if local {
			if err := w.undo(c, id, m); err != nil {
				return s, fmt.Errorf("%s: dropped, but the mirror still has the change: %w", safe.Line(p, 300), err)
			}
		}
	}
	return s, nil
}

// DropDir is where Drop keeps the local text of the files it undoes.
func (w *Workspace) DropDir(id string) string {
	return filepath.Join(w.Dir, MetaDir, "dropped", id)
}

// undo saves the local text of a modified file and restores the base text,
// which the server returns through the draft now that the file is not in it.
func (w *Workspace) undo(c *Client, id string, m Mod) error {
	lp, err := w.localPath(m.Path)
	if err != nil {
		return err
	}
	if m.Kind != "deleted" {
		b, err := w.ReadLocal(m.Path)
		if err != nil {
			return err
		}
		if err := setAside(filepath.Join(w.DropDir(id), filepath.FromSlash(m.Path))); err != nil {
			return err
		}
		if err := writeCopies(w.DropDir(id), []store.Change{{Path: m.Path, Op: store.OpPut, Content: string(b)}}); err != nil {
			return err
		}
	}
	if m.Kind == "added" {
		if err := os.Remove(lp); err != nil {
			return err
		}
		w.removeEmptyParents(m.Path)
		return nil
	}
	f, err := c.ReadFile(m.Path, id)
	if err != nil {
		return err
	}
	if sum([]byte(f.Content)) != w.State.Manifest[m.Path] {
		return fmt.Errorf("the server returned a different text than the last sync")
	}
	if err := os.MkdirAll(filepath.Dir(lp), 0o755); err != nil {
		return err
	}
	return store.WriteFileAtomic(lp, []byte(f.Content))
}

// Forget removes a proposal from the mirror bookkeeping.
func Forget(w *Workspace, id string) error {
	delete(w.State.Drafts, id)
	delete(w.State.Submitted, id)
	if r := w.State.Rebase; r != nil && (id == r.ID || id == r.New) {
		w.State.Rebase = nil
	}
	return w.Save()
}

func problemsError(problems []string) error {
	return fmt.Errorf("unsupported files in the mirror:\n  %s", safe.Text(strings.Join(problems, "\n  "), 300, 0))
}

func baseError(id, base, commit string) error {
	return fmt.Errorf("draft %s is based on %s but the mirror is at %s; abort it and begin again", id, short(base), short(commit))
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	if s == "" {
		return "(none)"
	}
	return s
}
