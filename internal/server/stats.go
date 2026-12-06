package server

import (
	"context"
	"time"
	"unicode"
	"unicode/utf8"

	"trove/internal/api"
	"trove/internal/auth"
	"trove/internal/store"
)

// statsWindow is how far back the activity list goes: a little more than
// the 53 weeks the home page can show in any time zone.
const statsWindow = 54 * 7 * 24 * time.Hour

// textStats are the counts of one file version.
type textStats struct{ words, chars, lines int }

// statsCache holds the last answer (valid while HEAD does not move) and the
// counts of every blob it was made from, so after a change only the new
// file versions are read.
type statsCache struct {
	resp  api.StatsResp
	blobs map[string]textStats
}

// Stats returns figures about the files at HEAD and the times of the recent
// changes. Owner only, like the history the activity comes from.
func (e *Engine) Stats(a auth.Actor) (api.StatsResp, error) {
	if a.Role != auth.RoleApprover {
		return api.StatsResp{}, newErr(KindForbidden, "only the owner can see the statistics")
	}
	// One computation at a time; it does not hold the engine mutex.
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	ctx, cancel := gitCtx()
	defer cancel()
	head, err := e.repo.Head(ctx)
	if err != nil {
		return api.StatsResp{}, newErr(KindInternal, "%v", err)
	}
	if head == "" {
		return api.StatsResp{Activity: []int64{}}, nil
	}
	if e.stats.resp.Commit != head {
		c, err := e.computeStats(ctx, head)
		if err != nil {
			return api.StatsResp{}, newErr(KindInternal, "%v", err)
		}
		e.stats = c
	}
	return e.stats.resp, nil
}

func (e *Engine) computeStats(ctx context.Context, head string) (statsCache, error) {
	c := statsCache{resp: api.StatsResp{Commit: head, Activity: []int64{}}, blobs: map[string]textStats{}}
	tree, err := e.tree(ctx, head)
	if err != nil {
		return c, err
	}
	var missing []string
	for _, ent := range tree {
		if _, ok := c.blobs[ent.ID]; ok || !ent.IsRegular() {
			continue
		}
		s, ok := e.stats.blobs[ent.ID]
		if !ok {
			missing = append(missing, ent.ID)
		}
		c.blobs[ent.ID] = s
	}
	err = e.repo.ReadBlobs(ctx, missing, func(i int, content []byte) error {
		c.blobs[missing[i]] = countText(content)
		return nil
	})
	if err != nil {
		return c, err
	}
	r := &c.resp
	for path, ent := range tree {
		if !ent.IsRegular() {
			continue
		}
		s := c.blobs[ent.ID]
		r.Files++
		r.Words += s.words
		r.Characters += s.chars
		r.Lines += s.lines
		if l := r.Longest; l == nil || s.words > l.Words || (s.words == l.Words && path < l.Path) {
			r.Longest = &api.StatsFile{Path: path, Words: s.words}
		}
	}

	commits, err := e.repo.LogMessages(ctx, head)
	if err != nil {
		return c, err
	}
	r.Changes = len(commits)
	since := e.now().Add(-statsWindow)
	agents := map[string]int{}
	for _, cm := range commits {
		if r.First.IsZero() || cm.Time.Before(r.First) {
			r.First = cm.Time
		}
		if cm.Time.After(since) {
			r.Activity = append(r.Activity, cm.Time.Unix())
		}
		t := parseTrailers(cm.Message)
		if name := validName(t[TrailerAgent]); name != "" && store.ValidID(first(t[TrailerProposal])) {
			agents[name]++
		}
	}
	for name, n := range agents {
		if t := r.TopAgent; t == nil || n > t.Changes || (n == t.Changes && name < t.Name) {
			r.TopAgent = &api.StatsAgent{Name: name, Changes: n}
		}
	}
	return c, nil
}

// countText counts characters (Unicode code points), lines and words. A word
// is a run without white space that has a letter or a digit, so markdown
// marks such as "-", "|" or "---" are not words.
func countText(b []byte) textStats {
	var s textStats
	counted := false // the current run is already counted
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if len(b) == n && r != '\n' {
			s.lines++ // last line without a line break
		}
		b = b[n:]
		s.chars++
		switch {
		case unicode.IsSpace(r):
			counted = false
			if r == '\n' {
				s.lines++
			}
		case !counted && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			counted = true
			s.words++
		}
	}
	return s
}
