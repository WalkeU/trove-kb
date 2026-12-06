package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"trove/internal/store"
)

func put(path, content string) store.Change {
	return store.Change{Path: path, Op: store.OpPut, Content: content}
}

func rebaseFiles() map[string]string {
	return map[string]string{
		"runbooks/a.md": note("a", "one"),
		"runbooks/b.md": note("b", "one"),
		"runbooks/d.md": note("d", "one"),
		"runbooks/z.md": note("z", "one"),
	}
}

// localWork edits the mirror in every way: a will be stale, b, c and d not.
func (f *flow) localWork() {
	f.write("runbooks/a.md", note("a", "one\nmine"))
	f.write("runbooks/b.md", note("b", "mine"))
	f.write("runbooks/new/c.md", note("c", "mine"))
	if err := os.Remove(filepath.Join(f.dir, "runbooks", "d.md")); err != nil {
		f.t.Fatal(err)
	}
}

// files returns the whole mirror content without .trove.
func (f *flow) files() map[string]string {
	f.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(f.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if err == nil && d.Name() == ".trove" {
				return filepath.SkipDir
			}
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(f.dir, p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *flow) want(what string, want map[string]string) {
	f.t.Helper()
	if got := f.files(); !reflect.DeepEqual(got, want) {
		f.t.Fatalf("%s: mirror is\n%q\nwant\n%q", what, got, want)
	}
}

func afterRebase() map[string]string {
	return map[string]string{
		"runbooks/a.md":     note("a", "one\ntheirs"),
		"runbooks/b.md":     note("b", "mine"),
		"runbooks/new/c.md": note("c", "mine"),
		"runbooks/z.md":     note("z", "theirs"),
	}
}

func (f *flow) land() {
	f.approveOther(put("runbooks/a.md", note("a", "one\ntheirs")), put("runbooks/z.md", note("z", "theirs")))
}

// savedCopy returns the own old version of a file kept by the rebase.
func (f *flow) savedCopy(id, path string) string {
	return f.read(".trove/rebase/" + id + "/" + path)
}

func TestRebaseDraftFlow(t *testing.T) {
	f := newFlow(t, rebaseFiles())
	f.localWork()
	id := lastID(t, f.ok("begin", "topic"))
	f.land()
	before := f.files()
	f.fails([]string{"stale files"}, "submit", "--dry-run")
	f.fails([]string{"refusing to overwrite"}, "sync")
	f.want("after refused commands", before)

	out := f.ok("rebase", id)
	f.has(out, "carried over: 3 file(s)", "NOT carried over, to be decided: 1 file(s)", "runbooks/a.md: changed in the knowledge base", "+theirs", "+mine", "trove drop")
	f.want("after the rebase", afterRebase())
	if got := f.savedCopy(id, "runbooks/a.md"); got != note("a", "one\nmine") {
		t.Fatalf("saved copy: %q", got)
	}
	f.has(f.savedCopy(id, "DELETED.txt"), "runbooks/d.md")

	// The stale file must not silently stay out of the proposal.
	f.fails([]string{"NOT OK", "runbooks/a.md: not resolved"}, "submit", "--dry-run")
	f.fails([]string{"runbooks/a.md: not resolved"}, "submit")
	f.write("runbooks/a.md", note("a", "one\ntheirs\nmine"))
	sid := lastID(t, f.ok("submit"))
	f.approve(sid)
	f.ok("sync")
	want := afterRebase()
	want["runbooks/a.md"] = note("a", "one\ntheirs\nmine")
	f.want("after the approval", want)
	f.has(f.ok("status"), "(no proposals)")
}

func TestRebaseDrop(t *testing.T) {
	f := newFlow(t, rebaseFiles())
	f.localWork()
	id := lastID(t, f.ok("begin", "topic"))
	f.land()
	f.ok("rebase", id)
	f.fails([]string{"not part of this draft"}, "drop", "runbooks/none.md")
	f.ok("drop", "runbooks/a.md")
	d, err := f.e.Get(flowOwner, lastID(t, f.ok("submit")))
	if err != nil || len(d.Files) != 3 {
		t.Fatalf("submitted: %v %+v", err, d.Files)
	}
}

// A submitted proposal; the mirror also holds work that does not belong to it.
func TestRebasePendingFlow(t *testing.T) {
	f := newFlow(t, rebaseFiles())
	f.localWork()
	f.ok("begin", "topic")
	id := lastID(t, f.ok("submit"))
	f.fails([]string{"not stale"}, "rebase", id)
	if _, err := os.Stat(filepath.Join(f.dir, ".trove", "rebase", id)); !os.IsNotExist(err) {
		t.Fatalf("a refused rebase left copies behind: %v", err)
	}
	f.land()
	f.write("runbooks/z.md", note("z", "unrelated local work"))
	before := f.files()
	f.fails([]string{"not part of a submitted proposal", "runbooks/z.md"}, "rebase", id)
	f.want("after the refusal", before)
	if d, _ := f.e.Get(flowOwner, id); d.State != store.StatePending {
		t.Fatalf("the proposal was closed although the rebase was refused: %s", d.State)
	}
	f.write("runbooks/z.md", note("z", "one"))
	nid := ""
	for _, l := range strings.Split(f.ok("rebase", id), "\n") {
		if strings.Contains(l, "superseded; new draft") {
			nid = lastID(t, l)
		}
	}
	f.want("after the rebase", afterRebase())
	// Running it again by mistake must not touch the work in progress.
	f.write("runbooks/a.md", note("a", "one\ntheirs\nmine"))
	before = f.files()
	f.fails([]string{"already rebased", nid}, "rebase", id)
	f.want("after the second run", before)
	f.ok("submit")
}

func TestRebaseInterrupted(t *testing.T) {
	path := func(suffix, mode string) func(*http.Request) string {
		return func(r *http.Request) string {
			if strings.HasSuffix(r.URL.Path, suffix) {
				return mode
			}
			return ""
		}
	}
	for name, fault := range map[string]func(*http.Request) string{
		"request lost":    path("/rebase", "down"),
		"answer lost":     path("/rebase", "lost"),
		"snapshot failed": path("/snapshot", "down"),
	} {
		for _, pending := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				f := newFlow(t, rebaseFiles())
				f.localWork()
				id := lastID(t, f.ok("begin", "topic"))
				if pending {
					f.ok("submit")
				}
				f.land()
				before := f.files()
				f.fault.Store(&fault)
				f.fails([]string{"trove rebase " + id + " again"}, "rebase", id)
				f.fault.Store(nil)
				f.want("after the interruption", before)
				for _, cmd := range [][]string{{"sync"}, {"submit"}, {"begin", "x"}, {"drop", "runbooks/a.md"}} {
					f.fails([]string{"was interrupted", "trove rebase " + id}, cmd...)
				}
				f.has(f.ok("status"), "interrupted rebase")
				f.ok("rebase", id)
				f.want("after the second run", afterRebase())
				if got := f.savedCopy(id, "runbooks/a.md"); got != note("a", "one\nmine") {
					t.Fatalf("saved copy: %q", got)
				}
				f.write("runbooks/a.md", note("a", "one\ntheirs\nmine"))
				f.ok("submit")
			})
		}
	}
}

// The mirror was already half updated, and somebody kept editing it.
func TestRebaseHalfApplied(t *testing.T) {
	f := newFlow(t, rebaseFiles())
	f.localWork()
	id := lastID(t, f.ok("begin", "topic"))
	f.land()
	fault := func(r *http.Request) string {
		if strings.HasSuffix(r.URL.Path, "/snapshot") {
			return "down"
		}
		return ""
	}
	f.fault.Store(&fault)
	f.fails(nil, "rebase", id)
	f.fault.Store(nil)
	f.write("runbooks/a.md", note("a", "one\ntheirs")) // already new
	f.write("runbooks/b.md", note("b", "edited after the crash"))
	before := f.files()
	f.fails([]string{"edited after the rebase had started", "runbooks/b.md"}, "rebase", id)
	f.want("after the refusal", before)
	f.write("runbooks/b.md", note("b", "mine"))
	f.ok("rebase", id)
	f.want("finished", afterRebase())
}

// The new draft was closed elsewhere: the mirror must not stay locked.
func TestRebaseInterruptedAndAborted(t *testing.T) {
	f := newFlow(t, rebaseFiles())
	f.localWork()
	id := lastID(t, f.ok("begin", "topic"))
	f.land()
	fault := func(r *http.Request) string {
		if strings.HasSuffix(r.URL.Path, "/rebase") {
			return "lost"
		}
		return ""
	}
	f.fault.Store(&fault)
	before := f.files()
	f.fails(nil, "rebase", id)
	f.fault.Store(nil)
	d, err := f.e.Get(flowOwner, id)
	if err != nil {
		t.Fatal(err)
	}
	f.ok("abort", d.SupersededBy)
	f.fails([]string{"cannot be finished", "aborted", ".trove"}, "rebase", id)
	f.want("nothing was touched", before)
	f.ok("begin", "again")
	if got := f.savedCopy(id, "runbooks/a.md"); got != note("a", "one\nmine") {
		t.Fatalf("saved copy: %q", got)
	}
}
