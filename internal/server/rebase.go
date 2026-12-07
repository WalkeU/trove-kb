package server

import (
	"context"
	"fmt"

	"trove/internal/api"
	"trove/internal/auth"
	"trove/internal/diff"
	"trove/internal/gitrepo"
	"trove/internal/safe"
	"trove/internal/store"
	"trove/internal/validate"
)

// Rebase supersedes an outdated draft or a stale pending proposal and opens
// a new draft at HEAD that refers to it. The approval context does not
// carry over: the new draft is checked, submitted, digested and reviewed
// like any other.
//
// Files that nothing touched since the old base move to the new draft. A
// stale file does not: on the fresh base the old text would silently revert
// what was approved meanwhile. It is kept in the new draft as unresolved,
// and the draft cannot be submitted until the agent has redone it on the
// current text or dropped it.
//
// changes is the content of a draft whose files are in the agent's mirror
// (CLI); nil means the stored content. A repeated call for an already
// superseded proposal returns the same new draft, so an answer that got
// lost on the way can be fetched again.
func (e *Engine) Rebase(a auth.Actor, id string, changes []store.Change) (api.RebaseResp, error) {
	ctx, cancel := gitCtx()
	defer cancel()
	in, err := e.reserveRebase(a, id, changes)
	if err != nil {
		return api.RebaseResp{}, err
	}
	defer e.releaseInspection(a)
	if in != nil {
		if changes, err = e.storable(changes); err != nil {
			return api.RebaseResp{}, err
		}
		if err = e.scanWrites(ctx, a, "rebase", id, changes); err != nil {
			return api.RebaseResp{}, err
		}
	}
	resp, np, err := e.rebase(ctx, a, id, in, changes)
	if err != nil {
		return resp, err
	}
	// The diffs between two commits, outside the engine mutex.
	if resp.Unresolved, err = e.unresolvedFiles(ctx, np); err != nil {
		return resp, newErr(KindInternal, "draft %s was created, but its diff failed: %v; rebase again to get it", np.ID, err)
	}
	return resp, nil
}

// reserveRebase takes the in-flight slot of the agent, because the diffs of
// a rebase are as expensive as a check, and the quota for sent content. The
// inspection is nil if the stored content is used: also when the proposal is
// already superseded, so that a client that did not get the first answer can
// simply send the same request again.
func (e *Engine) reserveRebase(a auth.Actor, id string, changes []store.Change) (*inspection, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.expireLocked()
	p, err := e.ownOpen(a, "rebase", id, "")
	if err != nil {
		return nil, err
	}
	if changes != nil && p.State != store.StateSuperseded {
		in, _, err := e.reserveLocked(a, "rebase", id, changes)
		return in, err
	}
	if err := e.idle(a, "rebase", id); err != nil {
		return nil, err
	}
	e.inflight[a.Name] = true
	return nil, nil
}

// storable applies the hard limits of a server-side draft to a whole change
// set. Content that is only invalid for a submit (missing frontmatter) passes.
func (e *Engine) storable(changes []store.Change) ([]store.Change, error) {
	if len(changes) > e.limitFiles() {
		return nil, newErr(KindInvalid, "too many files (limit %d)", e.limitFiles())
	}
	out := make([]store.Change, 0, len(changes))
	seen := map[string]bool{}
	total := 0
	for _, c := range changes {
		if c.Op != store.OpPut && c.Op != store.OpDelete {
			return nil, newErr(KindInvalid, "op must be put or delete")
		}
		if err := e.checkWrite(c); err != nil {
			return nil, err
		}
		if seen[c.Path] {
			return nil, newErr(KindInvalid, "%s: listed more than once", safe.Line(c.Path, 0))
		}
		seen[c.Path] = true
		total += len(c.Content)
		out = append(out, store.Change{Path: c.Path, Op: c.Op, Content: validate.StripBOM(c.Content)})
	}
	if total > e.cfg.Limits.MaxTotalBytes {
		return nil, newErr(KindInvalid, "draft too large: %d bytes (limit %d)", total, e.cfg.Limits.MaxTotalBytes)
	}
	store.SortChanges(out)
	return out, nil
}

// rebase does the state change of Rebase under the engine mutex and returns
// a copy of the new draft.
func (e *Engine) rebase(ctx context.Context, a auth.Actor, id string, in *inspection, changes []store.Change) (api.RebaseResp, *store.Proposal, error) {
	fail := func(err error) (api.RebaseResp, *store.Proposal, error) { return api.RebaseResp{}, nil, err }
	e.mu.Lock()
	defer e.mu.Unlock()
	e.expireLocked()
	p, err := e.ownOpen(a, "rebase", id, "")
	if err != nil {
		return fail(err)
	}
	head, err := e.repo.Head(ctx)
	if err != nil {
		return fail(newErr(KindInternal, "%v", err))
	}
	if p.State == store.StateSuperseded {
		return e.rebased(ctx, a, p, head)
	}
	if !p.State.Open() {
		return fail(newErr(KindConflict, "proposal is already %s", p.State))
	}
	q := p.Clone()
	if in != nil {
		if !e.current(in) {
			return fail(newErr(KindConflict, "the draft changed during the rebase; try again"))
		}
		q.Changes = changes
		q.Unresolved = missing(q.Unresolved, changes)
		if n := contentBytes(q); n > e.cfg.Limits.MaxTotalBytes {
			return fail(newErr(KindInvalid, "draft too large: %d bytes (limit %d)", n, e.cfg.Limits.MaxTotalBytes))
		}
	}
	if p.State == store.StateDraft {
		if p.Base == head {
			return fail(newErr(KindConflict, "the draft is already based on the current knowledge base; nothing to rebase"))
		}
		// An older CLI does not send the content of its draft, and would not
		// know what to do with the answer.
		if in == nil && len(p.Changes) == 0 && len(p.Unresolved) == 0 {
			return fail(newErr(KindConflict, "the draft has no files on the server, there is nothing to rebase: abort it and begin a new one (if your changes are in a trove mirror, update the trove client first: an older one cannot rebase a draft)"))
		}
	} else {
		stale, err := e.staleness(ctx, p, head)
		if err != nil {
			return fail(newErr(KindInternal, "%v", err))
		}
		if len(stale) == 0 {
			return fail(newErr(KindConflict, "proposal is not stale; nothing to rebase"))
		}
	}
	nid, err := store.NewID()
	if err != nil {
		return fail(newErr(KindInternal, "%v", err))
	}
	np := &store.Proposal{ID: nid, State: store.StateDraft, Topic: p.Topic, Agent: p.Agent, Scope: p.Scope,
		Base: head, Supersedes: p.ID, CreatedAt: e.now().UTC()}
	applied, err := e.carryOver(ctx, q, np)
	if err != nil {
		return fail(newErr(KindInternal, "%v", err))
	}
	// Capture the old content for the agent before the closed proposal
	// drops it.
	od, err := e.detail(ctx, q, head, a)
	if err != nil {
		return fail(newErr(KindInternal, "%v", err))
	}
	// A crash between the two saves is finished by Recover.
	if err := e.save(np); err != nil {
		return fail(err)
	}
	e.props[nid] = np
	digest := p.Digest
	if err := e.commitState(p, func(c *store.Proposal) {
		c.Changes = q.Changes
		c.State = store.StateSuperseded
		c.SupersededBy = nid
	}); err != nil {
		// The old proposal stays as it was, so the new draft must go.
		if aerr := e.commitState(np, func(c *store.Proposal) { c.State = store.StateAborted }); aerr != nil {
			delete(e.props, nid)
		}
		return fail(err)
	}
	delete(e.checked, digest)
	od.State, od.SupersededBy, od.Status, od.StaleFiles, od.Summary.Unresolved = p.State, nid, "", nil, nil
	e.logEvent(a, "rebase", id, "ok", fmt.Sprintf("new=%s carried=%d unresolved=%d", nid, len(np.Changes), len(np.Unresolved)))
	ns, err := e.summary(ctx, np, head, a)
	if err != nil {
		return fail(newErr(KindInternal, "%v", err))
	}
	c := np.Clone()
	return api.RebaseResp{New: ns, Old: od, Changes: append([]store.Change{}, c.Changes...), Applied: applied, Notice: reviewNotice}, c, nil
}

// rebased answers a repeated rebase: the draft that replaced p, as it is
// now. The content that p dropped when it was closed lives on there.
func (e *Engine) rebased(ctx context.Context, a auth.Actor, p *store.Proposal, head string) (api.RebaseResp, *store.Proposal, error) {
	np, ok := e.props[p.SupersededBy]
	if !ok {
		return api.RebaseResp{}, nil, newErr(KindConflict, "proposal was already rebased")
	}
	if np.State != store.StateDraft {
		return api.RebaseResp{}, nil, newErr(KindConflict, "proposal was already rebased as %s, which is %s", np.ID, np.State)
	}
	ns, err := e.summary(ctx, np, head, a)
	if err != nil {
		return api.RebaseResp{}, nil, newErr(KindInternal, "%v", err)
	}
	od, err := e.detail(ctx, p, head, a)
	if err != nil {
		return api.RebaseResp{}, nil, newErr(KindInternal, "%v", err)
	}
	c := np.Clone()
	// Only entries with content: older clients save these files.
	od.Changes = append([]store.Change{}, c.Changes...)
	for _, u := range c.Unresolved {
		od.Changes = append(od.Changes, u.Change)
	}
	store.SortChanges(od.Changes)
	return api.RebaseResp{New: ns, Old: od, Changes: append([]store.Change{}, c.Changes...), Notice: reviewNotice}, c, nil
}

// carryOver fills np, a draft at a newer base, with the content of q. It
// returns the paths that need nothing any more because the knowledge base
// already holds exactly that content.
func (e *Engine) carryOver(ctx context.Context, q, np *store.Proposal) (applied []string, err error) {
	stale, err := e.staleFiles(ctx, q, np.Base)
	if err != nil {
		return nil, err
	}
	isStale := map[string]bool{}
	for _, s := range stale {
		isStale[s] = true
	}
	ht, err := e.tree(ctx, np.Base)
	if err != nil {
		return nil, err
	}
	done := func(c store.Change) bool {
		id := ht[c.Path].ID
		if c.Op == store.OpDelete {
			return id == ""
		}
		return id == gitrepo.BlobID(validate.StripBOM(c.Content), np.Base)
	}
	open := append([]store.Unresolved{}, q.Unresolved...)
	np.Changes = []store.Change{}
	gone := map[string]bool{}
	var puts []store.Change
	for _, c := range q.Changes {
		switch {
		case isStale[c.Path]:
			open = append(open, store.Unresolved{Change: c, Base: q.Base})
		case c.Op == store.OpDelete:
			np.Changes = append(np.Changes, c)
			gone[c.Path] = true
		default:
			puts = append(puts, c)
		}
	}
	// A file can be untouched and still not fit the new tree (a case-twin
	// folder appeared): that needs a decision too.
	idx := validate.NewPathIndex()
	for p := range ht {
		if !gone[p] {
			idx.Add(p)
		}
	}
	for _, c := range puts {
		if idx.Conflict(c.Path) != "" {
			open = append(open, store.Unresolved{Change: c, Base: q.Base})
			continue
		}
		idx.Add(c.Path)
		np.Changes = append(np.Changes, c)
	}
	store.SortChanges(np.Changes)
	for _, u := range open {
		if done(u.Change) {
			applied = append(applied, u.Path)
		} else {
			np.Unresolved = append(np.Unresolved, u)
		}
	}
	store.SortUnresolved(np.Unresolved)
	return applied, nil
}

// contentBytes is the content a draft stores, open files included.
func contentBytes(p *store.Proposal) int {
	n := 0
	for _, c := range p.Changes {
		n += len(c.Content)
	}
	for _, u := range p.Unresolved {
		n += len(u.Content)
	}
	return n
}

// finishRebases completes a rebase that a crash interrupted between saving
// the new draft and closing the old proposal. If the old draft was changed
// after that (a failed save without a crash), it is the one that counts.
// So it is if the new draft is empty: v0.2 carried nothing over, and the
// content would be gone.
func (e *Engine) finishRebases() error {
	for _, np := range e.props {
		old, ok := e.props[np.Supersedes]
		if !ok || np.State != store.StateDraft || !old.State.Open() {
			continue
		}
		drop, change := np, func(q *store.Proposal) { q.State = store.StateAborted }
		empty := len(np.Changes)+len(np.Unresolved) == 0 && len(old.Changes)+len(old.Unresolved) > 0
		if !empty && !old.UpdatedAt.After(np.UpdatedAt) {
			drop, change = old, func(q *store.Proposal) { q.State, q.SupersededBy = store.StateSuperseded, np.ID }
		}
		if err := e.commitState(drop, change); err != nil {
			return err
		}
		e.logEvent(system, "recover", drop.ID, "ok", "interrupted rebase: "+string(drop.State))
	}
	return nil
}

// missing returns the unresolved files that changes does not decide.
func missing(open []store.Unresolved, changes []store.Change) []store.Unresolved {
	has := map[string]bool{}
	for _, c := range changes {
		has[c.Path] = true
	}
	var out []store.Unresolved
	for _, u := range open {
		if !has[u.Path] {
			out = append(out, u)
		}
	}
	return out
}

// unresolvedFiles renders the unresolved files of a draft: what changed in
// the knowledge base since the agent's version, and what the agent changed.
func (e *Engine) unresolvedFiles(ctx context.Context, p *store.Proposal) ([]api.Unresolved, error) {
	out := []api.Unresolved{}
	if len(p.Unresolved) == 0 {
		return out, nil
	}
	select {
	case e.valSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-e.valSem }()
	for _, u := range p.Unresolved {
		old, inOld, err := e.readAt(ctx, u.Base, u.Path)
		if err != nil {
			return nil, err
		}
		now, inNow, err := e.readAt(ctx, p.Base, u.Path)
		if err != nil {
			return nil, err
		}
		f := api.Unresolved{Path: u.Path, Op: u.Op, Content: u.Content,
			Theirs: safe.Text(diff.Unified(old, now, 3), 0, 0), Mine: safe.Text(diff.Unified(old, u.Content, 3), 0, 0)}
		switch {
		case inOld && !inNow:
			f.Why = "deleted or moved in the knowledge base"
		case !inOld && inNow:
			f.Why = "created in the knowledge base"
		case old != now:
			f.Why = "changed in the knowledge base"
		default:
			f.Why = "does not fit the current folders (a file or folder appeared whose name is the same or differs only in letter case)"
			f.Theirs = ""
		}
		out = append(out, f)
	}
	return out, nil
}
