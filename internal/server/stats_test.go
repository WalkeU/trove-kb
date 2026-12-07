package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"trove/internal/api"
)

func TestCountText(t *testing.T) {
	for in, want := range map[string]textStats{
		"":                                {0, 0, 0},
		"one":                             {1, 3, 1},
		"one two\n":                       {2, 8, 1},
		"a\nb":                            {2, 3, 2},
		"\n\n":                            {0, 2, 2},
		"---\n- item\n| a | b-c |\n":      {3, 23, 3},
		"árvíztűrő tükörfúrógép, 2026.":   {3, 29, 1},
		"non breaking  (spaces)\t🙂 x\r\n": {4, 28, 1},
	} {
		if got := countText([]byte(in)); got != want {
			t.Errorf("countText(%q) = %+v, want %+v", in, got, want)
		}
	}
}

func TestStats(t *testing.T) {
	ev := newEnv(t, nil, map[string]string{
		"INDEX.md":       "# Index\n\nWelcome here\n",
		"notes/same1.md": "one two\n",
		"notes/same2.md": "one two\n",
	})
	for _, a := range []struct {
		name string
		err  error
	}{
		{"agent", func() error { _, err := ev.e.Stats(agent1); return err }()},
		{"reader", func() error { _, err := ev.e.Stats(readerA); return err }()},
	} {
		if kindOf(a.err) != KindForbidden {
			t.Errorf("%s must not see the statistics: %v", a.name, a.err)
		}
	}

	st, err := ev.e.Stats(owner)
	if err != nil {
		t.Fatal(err)
	}
	if st.Commit != ev.head() || st.Files != 3 || st.Words != 7 || st.Characters != 22+8+8 || st.Lines != 5 {
		t.Fatalf("stats = %+v", st)
	}
	if st.Longest == nil || *st.Longest != (api.StatsFile{Path: "INDEX.md", Words: 3}) {
		t.Fatalf("longest = %+v", st.Longest)
	}
	if st.Changes != 1 || len(st.Activity) != 1 || st.First.Unix() != st.Activity[0] || st.TopAgent != nil {
		t.Fatalf("history part = %+v", st)
	}
	if d := time.Since(st.First); d < -time.Minute || d > time.Hour {
		t.Fatalf("first change at %v", st.First)
	}

	// An approval moves HEAD: changed, added and deleted files are counted.
	for i, c := range []struct{ path, body string }{{"notes/same1.md", "a b c d"}, {"notes/new.md", "x"}} {
		a := agent1
		if i == 1 {
			a = agent2
		}
		p := ev.propose(a, "edit "+c.path, put(c.path, md("t", c.body)))
		if _, err := ev.e.Approve(owner, p.ID, p.Digest); err != nil {
			t.Fatal(err)
		}
	}
	p := ev.propose(agent2, "drop", del("notes/same2.md"))
	if _, err := ev.e.Approve(owner, p.ID, p.Digest); err != nil {
		t.Fatal(err)
	}
	rejected := ev.propose(agent1, "no", put("notes/no.md", md("no", "no")))
	if _, err := ev.e.Reject(owner, rejected.ID, "no"); err != nil {
		t.Fatal(err)
	}
	st, err = ev.e.Stats(owner)
	if err != nil {
		t.Fatal(err)
	}
	// The frontmatter of md() has 6 words: title: t updated: ... status: current.
	if st.Commit != ev.head() || st.Files != 3 || st.Words != 3+(6+4)+(6+1) || st.Changes != 4 || len(st.Activity) != 4 {
		t.Fatalf("after approvals = %+v", st)
	}
	if st.Longest.Path != "notes/same1.md" || st.TopAgent == nil || *st.TopAgent != (api.StatsAgent{Name: agent2.Name, Changes: 2}) {
		t.Fatalf("longest = %+v, top agent = %+v", st.Longest, st.TopAgent)
	}
	if len(ev.e.stats.blobs) != 3 {
		t.Fatalf("the cache keeps %d blobs, want only the 3 at HEAD", len(ev.e.stats.blobs))
	}

	// Old commits are counted but leave the activity list.
	ev.clock.Advance(time.Since(baseTime) + 2*statsWindow)
	ev.e.stats = statsCache{}
	st, err = ev.e.Stats(owner)
	if err != nil || st.Changes != 4 || st.Activity == nil || len(st.Activity) != 0 {
		t.Fatalf("a year later = %+v, %v", st, err)
	}
}

func TestStatsEmptyKB(t *testing.T) {
	ev := newEnv(t, nil, nil)
	st, err := ev.e.Stats(owner)
	if err != nil || st.Files != 0 || st.Changes != 0 || st.Activity == nil {
		t.Fatalf("stats = %+v, %v", st, err)
	}
}

func TestHTTPStatsRoles(t *testing.T) {
	u := newUIEnv(t, nil)
	for token, want := range map[string]int{u.owner: http.StatusOK, u.agent: http.StatusForbidden, u.reader: http.StatusForbidden, "": http.StatusUnauthorized} {
		rec := rawGet(t, u.h, http.MethodGet, "/v1/stats", token, nil)
		if rec.Code != want {
			t.Errorf("status %d, want %d: %s", rec.Code, want, rec.Body)
		}
		if want != http.StatusOK {
			continue
		}
		var st api.StatsResp
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.Files != len(defaultFiles()) || st.Words == 0 {
			t.Errorf("stats = %+v, %v", st, err)
		}
	}
}
