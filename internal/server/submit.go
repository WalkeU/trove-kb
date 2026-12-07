package server

import (
	"context"
	"fmt"

	"trove/internal/api"
	"trove/internal/auth"
	"trove/internal/safe"
	"trove/internal/store"
	"trove/internal/validate"
)

// normalize strips byte order marks from put content, drops puts
// identical to the base and sorts the changes.
func (e *Engine) normalize(ctx context.Context, base string, changes []store.Change) ([]store.Change, error) {
	var out []store.Change
	for _, c := range changes {
		if c.Op == store.OpPut {
			c.Content = validate.StripBOM(c.Content)
			old, ok, err := e.readAt(ctx, base, c.Path)
			if err != nil {
				return nil, err
			}
			if ok && old == c.Content {
				continue
			}
		}
		out = append(out, c)
	}
	store.SortChanges(out)
	return out, nil
}

// validated normalizes and checks changes on the base of p, in one of the
// cap(valSem) validation slots.
func (e *Engine) validated(ctx context.Context, p *store.Proposal, changes []store.Change) ([]store.Change, validate.Result, error) {
	e.valSem <- struct{}{}
	defer func() { <-e.valSem }()
	norm, err := e.normalize(ctx, p.Base, changes)
	if err != nil {
		return nil, validate.Result{}, err
	}
	bt, err := e.tree(ctx, p.Base)
	if err != nil {
		return nil, validate.Result{}, err
	}
	readBase := func(path string) (string, error) {
		s, _, err := e.readAt(ctx, p.Base, path)
		return s, err
	}
	return norm, e.ruleSet().Check(norm, bt, readBase, p.Scope), nil
}

// maxStoredBytes bounds a stored proposal file: content plus JSON escaping
// of quotes/backslashes (control characters are refused) plus metadata.
func maxStoredBytes(maxTotal int) int { return 2*maxTotal + 256<<10 }

// inspection is a draft with the content that would be submitted and the
// result of its validation.
type inspection struct {
	p   *store.Proposal // the draft itself, guarded by the engine mutex
	rev uint64          // its revision when the content was taken
	q   *store.Proposal // a copy with the normalized changes
	res validate.Result
}

// current reports whether the draft is still the one that was inspected.
// Caller holds the engine mutex.
func (e *Engine) current(in *inspection) bool {
	return e.props[in.p.ID] == in.p && in.p.State == store.StateDraft && e.draftRev[in.p.ID] == in.rev
}

// inspect validates the content of a draft: changes, or the server-side
// draft content if changes is nil. Submit and Check share it, so a check
// finds exactly what a submit would.
//
// The quota for sent content is checked and charged in one step under the
// mutex before any work (and not refunded when the request is refused), one
// submit or check per agent runs at a time (until release is called), and
// at most cap(valSem) validations run in parallel. The expensive part (git
// reads, validation, diff statistics) runs outside the engine mutex: the
// caller must test current again before it changes anything.
func (e *Engine) inspect(ctx context.Context, a auth.Actor, event, id string, changes []store.Change) (in *inspection, release func(), err error) {
	sent := changes // the stored draft never contains its unresolved files
	in, changes, err = e.reserveInspection(a, event, id, changes)
	if err != nil {
		return nil, nil, err
	}
	release = func() { e.releaseInspection(a) }
	done := false
	defer func() {
		if !done {
			release()
		}
	}()
	in.q.Changes, in.res, err = e.validated(ctx, in.q, changes)
	if err != nil {
		return nil, nil, newErr(KindInternal, "%v", err)
	}
	// A file that a rebase left open must not be missing from the proposal
	// by accident.
	in.q.Unresolved = missing(in.q.Unresolved, sent)
	var open []string
	for _, u := range in.q.Unresolved {
		open = append(open, fmt.Sprintf("%s: not resolved after the rebase: make your change on the current text, or drop the file (trove_drop, trove drop)", safe.Line(u.Path, 0)))
	}
	in.res.Errors = append(open, in.res.Errors...)
	in.q.Warnings = in.res.Warnings
	done = true
	return in, release, nil
}

// idle refuses a second expensive request of the same agent. Caller holds
// the engine mutex.
func (e *Engine) idle(a auth.Actor, event, id string) error {
	if !e.inflight[a.Name] {
		return nil
	}
	e.refused(a, event, id, "limit", "another submit, check or rebase in progress")
	return newErr(KindLimit, "another submit, check or rebase of this agent is in progress; try again when it has finished")
}

func (e *Engine) releaseInspection(a auth.Actor) {
	e.mu.Lock()
	delete(e.inflight, a.Name)
	e.mu.Unlock()
}

// reserveInspection takes the quota and the in-flight slot of the agent and
// a copy of the draft. It returns the changes to validate.
func (e *Engine) reserveInspection(a auth.Actor, event, id string, changes []store.Change) (*inspection, []store.Change, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.expireLocked()
	return e.reserveLocked(a, event, id, changes)
}

func (e *Engine) reserveLocked(a auth.Actor, event, id string, changes []store.Change) (*inspection, []store.Change, error) {
	p, err := e.ownOpen(a, event, id, store.StateDraft)
	if err != nil {
		return nil, nil, err
	}
	if err := e.idle(a, event, id); err != nil {
		return nil, nil, err
	}
	if changes == nil {
		changes = append([]store.Change(nil), p.Changes...)
	} else {
		if len(changes) > e.limitFiles()*2 {
			return nil, nil, newErr(KindInvalid, "too many files (limit %d)", e.limitFiles())
		}
		written := 0
		for _, c := range changes {
			written += len(c.Content)
		}
		if err := e.reserveQuota(a, event, p, written); err != nil {
			return nil, nil, err
		}
	}
	e.inflight[a.Name] = true
	// Base and scope are immutable for a draft.
	return &inspection{p: p, rev: e.draftRev[id], q: p.Clone()}, changes, nil
}

// Check reports what a submit of the same content would find, with the
// diff, and changes nothing about the draft.
func (e *Engine) Check(a auth.Actor, id string, changes []store.Change) (api.CheckResp, error) {
	ctx, cancel := gitCtx()
	defer cancel()
	in, release, err := e.inspect(ctx, a, "check", id, changes)
	if err != nil {
		return api.CheckResp{}, err
	}
	defer release()
	s, err := e.inspectedSummary(ctx, a, in)
	if err != nil {
		return api.CheckResp{}, err
	}
	// The diffs cost about as much as the validation: same slots.
	e.valSem <- struct{}{}
	defer func() { <-e.valSem }()
	files, err := e.reviewFiles(ctx, in.q.Base, in.q.Changes, false, false)
	if err != nil {
		return api.CheckResp{}, newErr(KindInternal, "%v", err)
	}
	return api.CheckResp{OK: in.res.OK() && len(s.StaleFiles) == 0, Errors: in.res.Errors, Summary: s, Files: files, Notice: reviewNotice}, nil
}

// inspectedSummary is the summary of the draft as if it held the inspected
// content, against the current HEAD.
func (e *Engine) inspectedSummary(ctx context.Context, a auth.Actor, in *inspection) (api.Summary, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.current(in) {
		return api.Summary{}, newErr(KindConflict, "the draft changed during the check; check again")
	}
	head, err := e.repo.Head(ctx)
	if err != nil {
		return api.Summary{}, newErr(KindInternal, "%v", err)
	}
	s, err := e.summary(ctx, in.q, head, a)
	if err != nil {
		return s, newErr(KindInternal, "%v", err)
	}
	return s, nil
}

// Submit freezes a draft into a pending proposal with a digest. If
// changes is nil the server-side draft content is used. A stale draft is
// refused: nobody could approve it. It stays a draft, to be rebased.
func (e *Engine) Submit(a auth.Actor, id string, changes []store.Change) (api.Summary, error) {
	ctx, cancel := gitCtx()
	defer cancel()
	in, release, err := e.inspect(ctx, a, "submit", id, changes)
	if err != nil {
		return api.Summary{}, err
	}
	defer release()

	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.current(in) {
		return api.Summary{}, newErr(KindConflict, "the draft changed during submit; submit again")
	}
	p, res := in.p, in.res
	// Against the HEAD of this moment: an approval may have moved it during
	// the validation. Reported before the other problems, because the rebase
	// comes first.
	head, err := e.repo.Head(ctx)
	if err != nil {
		return api.Summary{}, newErr(KindInternal, "%v", err)
	}
	stale, err := e.staleness(ctx, in.q, head)
	if err != nil {
		return api.Summary{}, newErr(KindInternal, "%v", err)
	}
	if len(stale) > 0 {
		return api.Summary{}, &Error{Kind: KindConflict, Details: stale, Msg: fmt.Sprintf(
			"the draft is stale, the files below changed in the knowledge base since its base; nothing was submitted, the draft is kept. Next step: rebase it (trove rebase %s, or trove_rebase), make your change on the current text of these files, submit the new draft", id)}
	}
	if !res.OK() {
		// The findings are not logged: they quote paths, which may contain
		// the secret.
		e.refused(a, "submit", id, "rejected", fmt.Sprintf("validation failed, %d problem(s)", len(res.Errors)))
		return api.Summary{}, &Error{Kind: KindInvalid, Msg: "validation failed", Details: res.Errors}
	}
	now := e.now().UTC()
	if err := e.commitState(p, func(q *store.Proposal) {
		q.Changes = in.q.Changes
		q.Unresolved = nil // all decided, or the validation had failed
		q.State = store.StatePending
		q.SubmittedAt = now
		q.Warnings = res.Warnings
		q.Digest = store.ComputeDigest(q)
	}); err != nil {
		return api.Summary{}, err
	}
	e.checked[p.Digest] = true
	e.logEvent(a, "submit", id, "ok", fmt.Sprintf("digest=%s files=%d warnings=%d", p.Digest, len(p.Changes), len(p.Warnings)))
	if e.autoApprove {
		digest := p.Digest
		e.mu.Unlock()
		// The same checks and the same commit path as a manual approval.
		// A refusal (for example another approval came in between) leaves
		// it pending for the owner; the submit itself still succeeded.
		_, aerr := e.Approve(AutoApprover, id, digest)
		e.mu.Lock()
		if aerr != nil {
			e.logEvent(AutoApprover, "auto-approve", id, "failed", safe.Line(aerr.Error(), 300))
		}
	}
	head, _ = e.repo.Head(ctx)
	return e.summary(ctx, p, head, a)
}
