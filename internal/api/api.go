// Package api holds the JSON types shared by the HTTP server and client.
package api

import (
	"time"

	"trove/internal/gitrepo"
	"trove/internal/store"
)

// ErrorResp is returned with every non-2xx status.
type ErrorResp struct {
	Error   string   `json:"error"`
	Details []string `json:"details,omitempty"`
}

// HeadResp is the current commit of the knowledge base ("" if empty).
type HeadResp struct {
	Commit string `json:"commit"`
}

// FileChange summarizes one change without its content.
type FileChange struct {
	Path  string `json:"path"`
	Op    string `json:"op"`
	Bytes int    `json:"bytes"`
}

// Summary is a proposal as shown in lists. Status, StaleFiles and the
// overlap fields are computed at request time against the current HEAD.
type Summary struct {
	ID            string       `json:"id"`
	State         store.State  `json:"state"`
	Topic         string       `json:"topic"`
	Agent         string       `json:"agent"`
	Scope         []string     `json:"scope,omitempty"`
	Base          string       `json:"base"`
	Supersedes    string       `json:"supersedes,omitempty"`
	SupersededBy  string       `json:"superseded_by,omitempty"`
	Digest        string       `json:"digest,omitempty"`
	Files         []FileChange `json:"files"`
	Warnings      []string     `json:"warnings,omitempty"`
	CreatedAt     time.Time    `json:"created_at"`
	SubmittedAt   time.Time    `json:"submitted_at"`
	ExpiresAt     time.Time    `json:"expires_at"`
	AppliedCommit string       `json:"applied_commit,omitempty"`
	DecidedBy     string       `json:"decided_by,omitempty"`
	Reason        string       `json:"reason,omitempty"`
	Status        string       `json:"status,omitempty"` // ready | stale | unresolved (open proposals only)
	StaleFiles    []string     `json:"stale_files,omitempty"`
	// Unresolved lists the files a rebase left open: redo or drop each one
	// before the draft can be submitted.
	Unresolved   []string `json:"unresolved,omitempty"`
	OverlapCount int      `json:"overlap_count,omitempty"`
	Overlaps     []string `json:"overlaps,omitempty"` // ids, approver only
}

// Detail is a summary plus the full change contents.
type Detail struct {
	Summary
	Changes []store.Change `json:"changes"`
	// UnresolvedFiles is the agent's own old version of the files in
	// Unresolved. They are not part of the draft.
	UnresolvedFiles []store.Change `json:"unresolved_files,omitempty"`
}

// StatusResp is returned by GET /v1/status.
type StatusResp struct {
	Commit    string    `json:"commit"`
	Actor     string    `json:"actor"`
	Role      string    `json:"role"`
	Open      int       `json:"open"`
	Pending   int       `json:"pending"`
	Proposals []Summary `json:"proposals,omitempty"`
}

// BeginReq opens a draft.
type BeginReq struct {
	Topic string   `json:"topic"`
	Scope []string `json:"scope,omitempty"`
	Base  string   `json:"base,omitempty"` // default: HEAD
}

// ChangeReq operations next to store.OpPut and store.OpDelete.
const (
	// OpEdit replaces one piece of text; it is stored as a put of the result.
	OpEdit = "edit"
	// OpDrop takes a file out of the draft: the change made to it, or the
	// open question a rebase left about it. The knowledge base file stays.
	OpDrop = "drop"
)

// ChangeReq changes one file in a server-side draft.
type ChangeReq struct {
	Path string `json:"path"`
	Op   string `json:"op"`
	// Content is the whole new file (put).
	Content string `json:"content,omitempty"`
	// Old is replaced by New (edit); it must occur exactly once in the file.
	Old string `json:"old,omitempty"`
	New string `json:"new,omitempty"`
	// Version is FileResp.Version of the text the change was made from. A put
	// or delete of a file that exists in the draft is refused without it, and
	// every operation is refused when it does not match. Always sent: a server
	// that does not know the field refuses it instead of ignoring it.
	Version string `json:"version"`
}

// ChangeResp is the draft after a change.
type ChangeResp struct {
	Summary
	// Version of the file in the draft, for the next write to it. Empty after
	// a delete, and after an edit that was sent without a version: such an
	// agent may not have seen the rest of the file.
	Version string `json:"version,omitempty"`
	// Problems is what a submit would refuse about this file (frontmatter).
	// The file is saved anyway.
	Problems []string `json:"problems,omitempty"`
}

// SubmitReq freezes (or, for a check, only validates) a draft. If Changes is nil, the server-side draft
// content is used; otherwise it replaces the draft content.
type SubmitReq struct {
	Changes []store.Change `json:"changes"`
}

// CheckResp is what a submit of the same content would find, without
// submitting it. Summary shows the checked files, with the warnings, the
// stale files and the overlap.
type CheckResp struct {
	OK      bool     `json:"ok"` // a submit would be accepted now
	Errors  []string `json:"errors,omitempty"`
	Summary Summary  `json:"summary"`
	// Files holds the diff against the base of the draft, sanitized like a review.
	Files  []ReviewFile `json:"files"`
	Notice string       `json:"notice"`
}

// ApproveReq must carry the digest shown by review.
type ApproveReq struct {
	Digest string `json:"digest"`
}

// ApproveResp reports the commit created.
type ApproveResp struct {
	Commit   string  `json:"commit"`
	Proposal Summary `json:"proposal"`
}

// RejectReq carries the reason.
type RejectReq struct {
	Reason string `json:"reason"`
}

// RebaseReq optionally carries the content of a draft whose files are in
// the agent's mirror, not on the server.
type RebaseReq struct {
	Changes []store.Change `json:"changes"`
}

// RebaseResp holds the new draft and the old proposal (with content, for reference).
type RebaseResp struct {
	New Summary `json:"new"`
	Old Detail  `json:"old"`
	// Changes is the content of the new draft: the files that were carried
	// over. Never null (a server without carry-over does not send it).
	Changes []store.Change `json:"changes"`
	// Unresolved files were not carried over, see Unresolved.
	Unresolved []Unresolved `json:"unresolved"`
	// Applied files need nothing: the knowledge base already holds exactly
	// the proposed content.
	Applied []string `json:"applied,omitempty"`
	Notice  string   `json:"notice"`
}

// Unresolved is a file the agent has to redo on the current text, or drop.
type Unresolved struct {
	Path string `json:"path"`
	Op   string `json:"op"`
	Why  string `json:"why"`
	// Content is the agent's own old version (put), for reference only.
	Content string `json:"content,omitempty"`
	// Theirs is what changed in the knowledge base since the old base, Mine
	// what the agent had changed. Diffs, sanitized like a review.
	Theirs string `json:"theirs,omitempty"`
	Mine   string `json:"mine,omitempty"`
}

// ReviewFile is one file of a review, with a sanitized diff.
type ReviewFile struct {
	Path string `json:"path"`
	Op   string `json:"op"`
	New  bool   `json:"new"`
	Diff string `json:"diff"`
	// FullDiff is the complete file after the change with the removed
	// and added lines marked (every line prefixed with ' ', '-' or '+',
	// nothing collapsed, sanitized like Diff). Empty for deletes and for
	// closed proposals. The UI shows it in the "whole file" dialog.
	FullDiff string `json:"full_diff,omitempty"`
}

// ReviewResp is returned by GET /v1/proposals/{id}/review.
type ReviewResp struct {
	Summary Summary      `json:"summary"`
	Files   []ReviewFile `json:"files"`
	Notice  string       `json:"notice"`
}

// ImportResp reports an import.
type ImportResp struct {
	Commit   string   `json:"commit"`
	Files    int      `json:"files"`
	Commits  int      `json:"commits"`
	Skipped  []string `json:"skipped,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// TreeResp lists files at HEAD.
type TreeResp struct {
	Commit string   `json:"commit"`
	Files  []string `json:"files"`
}

// FileResp is one file.
type FileResp struct {
	Commit  string `json:"commit"`
	Path    string `json:"path"`
	Content string `json:"content"`
	// Version identifies this content (the git blob id). Send it back with a
	// write to the file.
	Version string `json:"version,omitempty"`
	Draft   string `json:"draft,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
}

// SearchResp lists search hits.
type SearchResp struct {
	Commit  string          `json:"commit"`
	Matches []gitrepo.Match `json:"matches"`
}

// VerifyResp reports an audit verification.
type VerifyResp struct {
	OK       bool   `json:"ok"`
	Lines    int    `json:"lines"`
	LastHash string `json:"last_hash"`
	Error    string `json:"error,omitempty"`
}

// Settings are the validation values the owner can change at runtime:
// the top-level folders and the file extensions a proposal may touch.
type Settings struct {
	AllowedDirs       []string `json:"allowed_dirs"`
	AllowedExtensions []string `json:"allowed_extensions"`
	// MaxFiles is the most files one proposal may change (1 to 500). 0 in a
	// request keeps the current value.
	MaxFiles int `json:"max_files"`
	// RequireApproval: true (the default) keeps every proposal pending
	// until the owner approves it; false applies a proposal as soon as it
	// passes validation on submit. Omitted in a request keeps the current
	// value; always set in a response.
	RequireApproval *bool `json:"require_approval,omitempty"`
	// DiffView is the diff style the review page opens with: "unified" or
	// "split". Empty in a request keeps the current value.
	DiffView string `json:"diff_view,omitempty"`
	// Warnings (response only) lists conflicts between the new values and
	// the existing KB or the open proposals. They do not block saving.
	Warnings []string `json:"warnings,omitempty"`
}

// RenameReq asks to rename a top-level folder of the knowledge base.
type RenameReq struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// RenameResp reports a (dry run of a) folder rename. Commit and Settings
// are set only when the rename was applied.
type RenameResp struct {
	From     string    `json:"from"`
	To       string    `json:"to"`
	Files    int       `json:"files"`
	Commit   string    `json:"commit,omitempty"`
	Settings *Settings `json:"settings,omitempty"`
	Warnings []string  `json:"warnings,omitempty"`
}

// AboutResp is returned by GET /v1/about: the running version and the
// changelog the binary was built from.
type AboutResp struct {
	Version   string `json:"version"`
	Changelog string `json:"changelog"`
}

// HistoryFile is one file touched by a history entry.
type HistoryFile struct {
	Path string `json:"path"`
	Op   string `json:"op"` // added | modified | deleted | write (rejected proposals)
}

// HistoryEntry is one decision or owner action in GET /v1/history.
type HistoryEntry struct {
	// Kind: applied | rejected | import | rename | bootstrap | other
	Kind      string        `json:"kind"`
	Time      time.Time     `json:"time"`
	Topic     string        `json:"topic"`
	Proposal  string        `json:"proposal,omitempty"`
	Agent     string        `json:"agent,omitempty"`
	DecidedBy string        `json:"decided_by,omitempty"`
	Commit    string        `json:"commit,omitempty"`
	Reason    string        `json:"reason,omitempty"`
	Files     []HistoryFile `json:"files,omitempty"`
}

// StatsFile names one file in StatsResp.
type StatsFile struct {
	Path  string `json:"path"`
	Words int    `json:"words"`
}

// StatsAgent is an agent with its number of applied proposals.
type StatsAgent struct {
	Name    string `json:"name"`
	Changes int    `json:"changes"`
}

// StatsResp is returned by GET /v1/stats: figures about the files at HEAD
// and about the main history.
type StatsResp struct {
	Commit     string     `json:"commit"`
	Files      int        `json:"files"`
	Words      int        `json:"words"`
	Characters int        `json:"characters"`
	Lines      int        `json:"lines"`
	Longest    *StatsFile `json:"longest,omitempty"`
	// Changes is the number of commits, First the time of the oldest one.
	Changes int       `json:"changes"`
	First   time.Time `json:"first"`
	// Activity holds the commit times (Unix seconds) of about the last year.
	// Times instead of daily counts: the browser knows its own time zone.
	Activity []int64     `json:"activity"`
	TopAgent *StatsAgent `json:"top_agent,omitempty"`
}

// HistoryResp is returned by GET /v1/history, newest first.
type HistoryResp struct {
	Entries   []HistoryEntry `json:"entries"`
	Truncated bool           `json:"truncated,omitempty"`
}
