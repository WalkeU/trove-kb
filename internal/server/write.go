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
			return newErr(KindConflict, "%s changed in the knowledge base after this draft was opened, nothing was saved: abort the draft, begin a new one and make the change on the current text", shown)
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

// WriteChange changes one file in a server-side draft (used by MCP): put,
// edit or delete. A change of an existing file must carry the version it
// was made from (see checkVersion).
func (e *Engine) WriteChange(a auth.Actor, id string, req api.ChangeReq) (api.ChangeResp, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.expireLocked()
	p, err := e.ownOpen(a, "write", id, store.StateDraft)
	if err != nil {
		return api.ChangeResp{}, err
	}
	if err := e.ruleSet().CheckPath(req.Path); err != nil {
		return api.ChangeResp{}, newErr(KindInvalid, "%s: %v", safe.Line(req.Path, 0), err)
	}
	switch req.Op {
	case store.OpPut, store.OpDelete, api.OpEdit:
	default:
		return api.ChangeResp{}, newErr(KindInvalid, "op must be put, edit or delete")
	}
	if req.Op != store.OpPut && req.Content != "" {
		return api.ChangeResp{}, newErr(KindInvalid, "%s must not carry content", req.Op)
	}
	if req.Op != api.OpEdit && (req.Old != "" || req.New != "") {
		return api.ChangeResp{}, newErr(KindInvalid, "only edit takes an old and a new text")
	}
	ctx, cancel := gitCtx()
	defer cancel()
	bt, err := e.tree(ctx, p.Base)
	if err != nil {
		return api.ChangeResp{}, newErr(KindInternal, "%v", err)
	}
	cur := fileIn(p, bt, req.Path)
	if err := e.checkVersion(ctx, p, cur, req); err != nil {
		return api.ChangeResp{}, err
	}
	content := req.Content
	if req.Op == api.OpEdit {
		var old string
		if cur.own != nil {
			old = cur.own.Content
		} else if old, _, err = e.readAt(ctx, p.Base, req.Path); err != nil {
			return api.ChangeResp{}, newErr(KindInternal, "%v", err)
		}
		if content, err = replaceOnce(old, req.Old, req.New); err != nil {
			return api.ChangeResp{}, err
		}
	}
	if len(content) > e.cfg.Limits.MaxFileBytes {
		return api.ChangeResp{}, newErr(KindInvalid, "file too large (limit %d bytes)", e.cfg.Limits.MaxFileBytes)
	}
	if err := validate.ContentError(content); err != nil {
		return api.ChangeResp{}, newErr(KindInvalid, "%s: %v", safe.Line(req.Path, 0), err)
	}
	// An edit stores the whole file, so the whole file is charged.
	if _, used := e.usage(a.Name); used+len(content) > e.cfg.Limits.AgentBytesPerDay {
		e.refused(a, "write", id, "limit", "daily byte quota reached")
		return api.ChangeResp{}, newErr(KindLimit, "daily write quota reached for this agent (%d bytes in 24 hours)", e.cfg.Limits.AgentBytesPerDay)
	}
	changes := []store.Change{}
	for _, c := range p.Changes {
		if c.Path != req.Path {
			changes = append(changes, c)
		}
	}
	_, inBase := bt[req.Path]
	switch {
	case req.Op != store.OpDelete:
		changes = append(changes, store.Change{Path: req.Path, Op: store.OpPut, Content: content})
	case inBase:
		changes = append(changes, store.Change{Path: req.Path, Op: store.OpDelete})
	default:
		// Deleting a file that only exists in this draft just drops it.
	}
	if len(changes) > e.limitFiles() {
		return api.ChangeResp{}, newErr(KindInvalid, "too many files (limit %d)", e.limitFiles())
	}
	total := 0
	for _, c := range changes {
		total += len(c.Content)
	}
	if total > e.cfg.Limits.MaxTotalBytes {
		return api.ChangeResp{}, newErr(KindInvalid, "draft too large: %d bytes (limit %d)", total, e.cfg.Limits.MaxTotalBytes)
	}
	store.SortChanges(changes)
	q := p.Clone()
	q.Changes = changes
	q.AddWrite(e.now(), len(content))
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
		resp.Version = gitrepo.BlobID(content, p.Base)
	}
	head, _ := e.repo.Head(ctx)
	resp.Summary, err = e.summary(ctx, p, head, a)
	return resp, err
}
