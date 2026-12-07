package server

import (
	"context"
	"strings"

	"trove/internal/api"
	"trove/internal/auth"
	"trove/internal/gitrepo"
	"trove/internal/safe"
	"trove/internal/store"
	"trove/internal/validate"
)

// draftFile is one path as seen through a draft.
type draftFile struct {
	version string        // "" when the file does not exist there
	own     *store.Change // the change of this draft, nil if it is the base file
}

// fileIn returns path as seen through draft p, whose base tree is bt.
func fileIn(p *store.Proposal, bt map[string]gitrepo.Entry, path string) draftFile {
	for i := range p.Changes {
		if c := p.Changes[i]; c.Path == path {
			f := draftFile{own: &c}
			if c.Op == store.OpPut {
				f.version = gitrepo.BlobID(c.Content, p.Base)
			}
			return f
		}
	}
	return draftFile{version: bt[path].ID}
}

// checkVersion refuses a change that was not made from the text it would
// replace. Without this a whole-file write silently reverts whatever was
// approved between the agent's read and its begin (TROVE-0011).
//
// The messages never contain the current version: an agent that could copy
// it from the error would not read the new text.
func (e *Engine) checkVersion(ctx context.Context, p *store.Proposal, f draftFile, req api.ChangeReq) error {
	shown := safe.Line(req.Path, 0)
	switch {
	case f.version == req.Version:
		if f.version == "" && req.Op != store.OpPut {
			return newErr(KindNotFound, "%s does not exist in this draft", shown)
		}
		return nil
	case f.version == "":
		return newErr(KindConflict, "%s does not exist in this draft (deleted or moved since you read it), nothing was saved; only if it should exist again, write it without a version", shown)
	case req.Version == "":
		if req.Op == api.OpEdit {
			return nil // the old text must match, the rest of the file stays
		}
		return newErr(KindConflict, "%s already exists, nothing was saved: read it through this draft first, make the change on that text and send the version you got with it (if reading shows no version, the trove client is older than the server: update it)", shown)
	case f.own != nil:
		return newErr(KindConflict, "%s was already changed in this draft, and the version you sent is not the latest one; nothing was saved: read it through this draft and make the change on that text", shown)
	}
	if head, err := e.repo.Head(ctx); err == nil && head != p.Base {
		if ht, err := e.tree(ctx, head); err == nil && ht[req.Path].ID != f.version {
			next := "rebase the draft (trove_rebase)"
			if len(p.Changes) == 0 && len(p.Unresolved) == 0 {
				next = "abort the draft, begin a new one"
			}
			return newErr(KindConflict, "%s changed in the knowledge base after this draft was opened, nothing was saved: %s and make the change on the current text", shown, next)
		}
	}
	return newErr(KindConflict, "%s changed since you read it, nothing was saved: read it again through this draft and make the change on that text", shown)
}

// replaceOnce replaces old, which must occur exactly once in text.
func replaceOnce(text, old, new string) (string, error) {
	if old == "" {
		return "", newErr(KindInvalid, "the old text must not be empty")
	}
	if old == new {
		return "", newErr(KindInvalid, "the old and the new text are the same")
	}
	i := strings.Index(text, old)
	if i < 0 {
		return "", newErr(KindInvalid, "the old text was not found, nothing was saved: it must match the file exactly, including spaces and line breaks")
	}
	// Overlapping occurrences count too.
	if strings.Contains(text[i+1:], old) {
		return "", newErr(KindInvalid, "the old text occurs more than once, nothing was saved: include more of the surrounding text")
	}
	return text[:i] + new + text[i+len(old):], nil
}

// checkWrite applies the hard rules for anything that is stored in a draft.
func (e *Engine) checkWrite(c store.Change) error {
	shown := safe.Line(c.Path, 0)
	if err := e.ruleSet().CheckPath(c.Path); err != nil {
		return newErr(KindInvalid, "%s: %v", shown, err)
	}
	if c.Op == store.OpDelete && c.Content != "" {
		return newErr(KindInvalid, "%s: delete must not carry content", shown)
	}
	if len(c.Content) > e.cfg.Limits.MaxFileBytes {
		return newErr(KindInvalid, "%s: file too large (limit %d bytes)", shown, e.cfg.Limits.MaxFileBytes)
	}
	return nil
}

// scanWrites refuses content that must not even reach a draft, because
// drafts are stored on disk: secrets and characters that are never allowed.
// It runs in a validation slot and must not be called with the engine mutex
// held. The findings go to the agent only, the security log gets no text.
func (e *Engine) scanWrites(ctx context.Context, a auth.Actor, event, id string, changes []store.Change) error {
	// Parallel writes of one agent wait for each other here, so that they
	// never take more than one slot from the others.
	e.mu.Lock()
	turn, ok := e.writing[a.Name]
	if !ok {
		turn = make(chan struct{}, 1)
		e.writing[a.Name] = turn
	}
	e.mu.Unlock()
	for _, sem := range []chan struct{}{turn, e.valSem} {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			return newErr(KindLimit, "the server is busy, nothing was saved; try again")
		}
	}
	rules := e.ruleSet()
	var found []string
	for _, c := range changes {
		if err := validate.ContentError(c.Content); err != nil {
			return newErr(KindInvalid, "%s: %v", safe.Line(c.Path, 0), err)
		}
		found = append(found, rules.SecretErrors(c.Path, c.Content)...)
	}
	if len(found) == 0 {
		return nil
	}
	e.refused(a, event, id, "rejected", "possible secret")
	return &Error{Kind: KindInvalid, Details: found, Msg: "possible secret, nothing was saved: write only where the secret is stored (for example \"in the password manager, entry X\")"}
}

// WriteChange changes one file in a server-side draft: put, edit or delete
// (used by MCP), or drop. A change of an existing file must carry the
// version it was made from (see checkVersion). Any of them settles a file
// that a rebase left open.
//
// The new content is computed and scanned outside the engine mutex, before
// anything is stored. The save then requires that the file in the draft is
// still the one the change was made from.
func (e *Engine) WriteChange(a auth.Actor, id string, req api.ChangeReq) (api.ChangeResp, error) {
	ctx, cancel := gitCtx()
	defer cancel()
	base, cur, err := e.startWrite(ctx, a, id, req)
	if err != nil {
		return api.ChangeResp{}, err
	}
	if req.Op == api.OpDrop {
		return e.saveWrite(ctx, a, id, req, cur, store.Change{Path: req.Path})
	}
	c := store.Change{Path: req.Path, Op: store.OpPut, Content: req.Content}
	switch req.Op {
	case store.OpDelete:
		c.Op = store.OpDelete
	case api.OpEdit:
		var old string
		if cur.own != nil {
			old = cur.own.Content
		} else if old, _, err = e.readAt(ctx, base, req.Path); err != nil {
			return api.ChangeResp{}, newErr(KindInternal, "%v", err)
		}
		if c.Content, err = replaceOnce(old, req.Old, req.New); err != nil {
			return api.ChangeResp{}, err
		}
	}
	if err := e.checkWrite(c); err != nil {
		return api.ChangeResp{}, err
	}
	// An edit stores the whole file, so the whole file is charged.
	if err := e.chargeWrite(a, id, len(c.Content)); err != nil {
		return api.ChangeResp{}, err
	}
	// Like a submit does. Before the scan, so that what was scanned is what
	// is stored.
	c.Content = validate.StripBOM(c.Content)
	if err := e.scanWrites(ctx, a, "write", id, []store.Change{c}); err != nil {
		return api.ChangeResp{}, err
	}
	resp, err := e.saveWrite(ctx, a, id, req, cur, c)
	if err == nil && c.Op == store.OpPut {
		resp.Problems = e.ruleSet().FrontmatterErrors(c.Path, c.Content)
	}
	return resp, err
}

// startWrite checks the request against the draft and returns the base of
// the draft and the file the change is made from.
func (e *Engine) startWrite(ctx context.Context, a auth.Actor, id string, req api.ChangeReq) (base string, cur draftFile, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.expireLocked()
	p, err := e.ownOpen(a, "write", id, store.StateDraft)
	if err != nil {
		return "", cur, err
	}
	switch req.Op {
	case store.OpPut, store.OpDelete, api.OpEdit, api.OpDrop:
	default:
		return "", cur, newErr(KindInvalid, "op must be put, edit, delete or drop")
	}
	if req.Op != store.OpPut && req.Content != "" {
		return "", cur, newErr(KindInvalid, "%s must not carry content", req.Op)
	}
	if req.Op != api.OpEdit && (req.Old != "" || req.New != "") {
		return "", cur, newErr(KindInvalid, "only edit takes an old and a new text")
	}
	bt, err := e.tree(ctx, p.Base)
	if err != nil {
		return "", cur, newErr(KindInternal, "%v", err)
	}
	cur = fileIn(p, bt, req.Path)
	if req.Op != api.OpDrop {
		err = e.checkVersion(ctx, p, cur, req)
	}
	return p.Base, cur, err
}

// chargeWrite takes the quota for a write before the content is scanned.
func (e *Engine) chargeWrite(a auth.Actor, id string, n int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, err := e.ownOpen(a, "write", id, store.StateDraft)
	if err != nil {
		return err
	}
	return e.reserveQuota(a, "write", p, n)
}

// saveWrite stores the scanned change c (or drops the file), if the draft
// still holds the file the change was made from.
func (e *Engine) saveWrite(ctx context.Context, a auth.Actor, id string, req api.ChangeReq, from draftFile, c store.Change) (api.ChangeResp, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, err := e.ownOpen(a, "write", id, store.StateDraft)
	if err != nil {
		return api.ChangeResp{}, err
	}
	bt, err := e.tree(ctx, p.Base)
	if err != nil {
		return api.ChangeResp{}, newErr(KindInternal, "%v", err)
	}
	drop := req.Op == api.OpDrop
	cur := fileIn(p, bt, c.Path)
	if cur.version != from.version {
		return api.ChangeResp{}, newErr(KindConflict, "%s was changed in this draft by another request at the same time, nothing was saved: read it through this draft and make the change on that text", safe.Line(c.Path, 0))
	}
	open := missing(p.Unresolved, []store.Change{c})
	if drop && cur.own == nil && len(open) == len(p.Unresolved) {
		return api.ChangeResp{}, newErr(KindNotFound, "%s is not part of this draft", safe.Line(c.Path, 0))
	}
	changes := []store.Change{}
	for _, o := range p.Changes {
		if o.Path != c.Path {
			changes = append(changes, o)
		}
	}
	// Deleting a file that only exists in this draft just drops it.
	if _, inBase := bt[c.Path]; !drop && (c.Op == store.OpPut || inBase) {
		changes = append(changes, c)
	}
	if len(changes) > e.limitFiles() && !drop {
		return api.ChangeResp{}, newErr(KindInvalid, "too many files (limit %d)", e.limitFiles())
	}
	store.SortChanges(changes)
	q := p.Clone()
	q.Changes, q.Unresolved = changes, open
	// Open files count too: they are stored with the draft until settled.
	if n := contentBytes(q); n > e.cfg.Limits.MaxTotalBytes && !drop {
		return api.ChangeResp{}, newErr(KindInvalid, "draft too large: %d bytes (limit %d)", n, e.cfg.Limits.MaxTotalBytes)
	}
	q.UpdatedAt = e.now().UTC()
	// Bound the stored size too (JSON escaping of quotes and backslashes).
	if b, err := store.Marshal(q); err != nil || len(b) > maxStoredBytes(e.cfg.Limits.MaxTotalBytes) {
		return api.ChangeResp{}, newErr(KindInvalid, "draft too large when stored")
	}
	if err := e.store.Save(q); err != nil {
		return api.ChangeResp{}, newErr(KindInternal, "saving proposal: %v", err)
	}
	*p = *q
	e.draftRev[id]++
	var resp api.ChangeResp
	if req.Op == store.OpPut || req.Op == api.OpEdit && req.Version != "" {
		resp.Version = gitrepo.BlobID(c.Content, p.Base)
	}
	head, _ := e.repo.Head(ctx)
	resp.Summary, err = e.summary(ctx, p, head, a)
	return resp, err
}
