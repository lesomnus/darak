package statefile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// store is a tiny caller: a map behind the load/marshal callbacks, standing in
// for the share and identity stores.
type store struct {
	g *Guard
	m map[string]string
}

func newStore(path string) *store {
	return &store{g: New(path), m: map[string]string{}}
}

func (s *store) load(data []byte) error {
	s.m = map[string]string{}
	if len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, &s.m)
}

func (s *store) marshal() ([]byte, error) { return json.Marshal(s.m) }

func (s *store) set(k, v string) error {
	return s.g.Write(s.load, func() (bool, error) { s.m[k] = v; return true, nil }, s.marshal)
}

func (s *store) get(k string) (string, error) {
	if err := s.g.Fresh(s.load); err != nil {
		return "", err
	}
	return s.m[k], nil
}

func TestFreshSeesAnotherReplicasWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	a := newStore(path)
	b := newStore(path)

	if err := a.set("k", "v1"); err != nil {
		t.Fatal(err)
	}
	// b never loaded this; Fresh must pull it from disk.
	if got, err := b.get("k"); err != nil || got != "v1" {
		t.Fatalf("b.get = %q, %v; want v1", got, err)
	}
}

func TestWriteDoesNotClobberAConcurrentWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	a := newStore(path)
	b := newStore(path)

	// Both replicas load the (empty) starting state, then each writes a
	// different key. Without reload-before-write, whichever wrote second would
	// erase the other's key.
	if _, err := a.get("x"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.get("y"); err != nil {
		t.Fatal(err)
	}
	if err := a.set("x", "1"); err != nil {
		t.Fatal(err)
	}
	if err := b.set("y", "2"); err != nil {
		t.Fatal(err)
	}

	// The file on disk must hold both.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	final := map[string]string{}
	if err := json.Unmarshal(data, &final); err != nil {
		t.Fatal(err)
	}
	if final["x"] != "1" || final["y"] != "2" {
		t.Fatalf("file = %v; want both x=1 and y=2", final)
	}
}

func TestFreshSkipsReloadWhenUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	a := newStore(path)
	if err := a.set("k", "v"); err != nil {
		t.Fatal(err)
	}
	// Corrupt the in-memory map behind Fresh's back, then Fresh with no on-disk
	// change: it must NOT reload (the point of the stat shortcut), so the
	// corruption is still visible. This pins the shortcut as a shortcut.
	a.m["k"] = "corrupt"
	if got, _ := a.get("k"); got != "corrupt" {
		t.Fatalf("Fresh reloaded despite no change: got %q", got)
	}
}

func TestNilGuardIsInMemory(t *testing.T) {
	s := &store{g: nil, m: map[string]string{}}
	if err := s.set("k", "v"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.get("k"); err != nil || got != "v" {
		t.Fatalf("nil-guard get = %q, %v; want v", got, err)
	}
}

func TestFreshInitializesEmptyStore(t *testing.T) {
	// A path that does not exist yet: the first Fresh must load(nil) so the store
	// starts empty rather than never being initialized.
	path := filepath.Join(t.TempDir(), "missing.json")
	a := newStore(path)
	a.m["stale"] = "should be cleared by load(nil)"
	if got, err := a.get("stale"); err != nil || got != "" {
		t.Fatalf("get on missing file = %q, %v; want empty", got, err)
	}
}

// onDisk is what a replica that starts now would load.
func onDisk(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// A change that could not be stored is not kept in memory either: the caller
// was told it failed, so this replica must neither go on serving it nor commit
// it along with its next write. That holds wherever the write failed.
func TestAFailedWriteIsNotKeptInMemory(t *testing.T) {
	boom := errors.New("boom")
	for name, c := range map[string]struct {
		// base is the state file's name.
		base    string
		mutate  error
		marshal error
	}{
		"mutate":  {base: "state.json", mutate: boom},
		"marshal": {base: "state.json", marshal: boom},
		// The longest name that leaves room for ".lock" has none for the temp
		// file's longer suffix, so replace fails, and fails for root as well.
		"replace": {base: strings.Repeat("s", 250)},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), c.base)
			if err := os.WriteFile(path, []byte(`{"k":"stored"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			a := newStore(path)
			if got, err := a.get("k"); err != nil || got != "stored" {
				t.Fatalf("get = %q, %v; want stored", got, err)
			}

			err := a.g.Write(a.load, func() (bool, error) {
				a.m["k"] = "failed"
				return c.mutate == nil, c.mutate
			}, func() ([]byte, error) {
				if c.marshal != nil {
					return nil, c.marshal
				}
				return a.marshal()
			})
			if err == nil {
				t.Fatal("the write succeeded; this test needs it to fail")
			}
			if got, err := a.get("k"); err != nil || got != "stored" {
				t.Errorf("after a failed write, get = %q, %v; want what the file holds, stored", got, err)
			}
		})
	}
}

// The next write that succeeds starts from the file, with no read in between to
// put the memory right first.
func TestAFailedWriteIsNotCommittedByTheNext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	a := newStore(path)
	if err := a.set("k", "stored"); err != nil {
		t.Fatal(err)
	}
	err := a.g.Write(a.load, func() (bool, error) { a.m["k"] = "failed"; return true, nil },
		func() ([]byte, error) { return nil, errors.New("boom") })
	if err == nil {
		t.Fatal("the write succeeded; this test needs it to fail")
	}
	if err := a.set("other", "1"); err != nil {
		t.Fatal(err)
	}
	if got := onDisk(t, path); got["k"] != "stored" || got["other"] != "1" {
		t.Errorf("file = %v; want k=stored and other=1", got)
	}
}

// With no file yet, nothing is committed, and that is what a failed first write
// goes back to.
func TestAFailedFirstWriteLeavesNothing(t *testing.T) {
	a := newStore(filepath.Join(t.TempDir(), "state.json"))
	err := a.g.Write(a.load, func() (bool, error) { a.m["k"] = "failed"; return true, nil },
		func() ([]byte, error) { return nil, errors.New("boom") })
	if err == nil {
		t.Fatal("the write succeeded; this test needs it to fail")
	}
	if got, err := a.get("k"); err != nil || got != "" {
		t.Errorf("get = %q, %v; want nothing", got, err)
	}
}

// collide has two replicas load the same file, then has b rewrite it so that
// neither the mtime nor the size tells a that it changed. A coarse clock does
// this by chance; setting the mtime back does it every time.
func collide(t *testing.T) (path string, a, b *store) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "state.json")
	a, b = newStore(path), newStore(path)
	if err := a.set("k", "old"); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.set("k", "new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Fatalf("the rewrite shows: mtime %v and %v, size %d and %d",
			before.ModTime(), after.ModTime(), before.Size(), after.Size())
	}
	return path, a, b
}

// A write builds on what the file holds, not on what a stat says about it:
// otherwise a rewrite within one mtime tick is erased by the next replica's.
func TestWriteBuildsOnARewriteAStatCannotTell(t *testing.T) {
	path, a, _ := collide(t)
	if err := a.set("other", "1"); err != nil {
		t.Fatal(err)
	}
	if got := onDisk(t, path); got["k"] != "new" || got["other"] != "1" {
		t.Errorf("file = %v; want k=new, as the other replica wrote, and other=1", got)
	}
}

// Nor does a write rely on the inode, which can come round again: here the file
// is rewritten in place, so nothing a stat says has changed at all.
func TestWriteReadsTheFileWhateverAStatSays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	a := newStore(path)
	if err := a.set("k", "old"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"k":"new"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := a.set("other", "1"); err != nil {
		t.Fatal(err)
	}
	if got := onDisk(t, path); got["k"] != "new" || got["other"] != "1" {
		t.Errorf("file = %v; want k=new and other=1", got)
	}
}

// A read notices the same rewrite, by the inode: every write renames a new file
// into place.
func TestFreshNoticesARewriteOfTheSameTickAndSize(t *testing.T) {
	_, a, _ := collide(t)
	if got, err := a.get("k"); err != nil || got != "new" {
		t.Errorf("get = %q, %v; want new, as the other replica wrote", got, err)
	}
}

// A filesystem that has no way to sync a directory does not fail every write.
// procfs is one, and refuses root like anybody else.
func TestSyncDirWhereDirectoriesCannotBeSynced(t *testing.T) {
	const dir = "/proc/self"
	d, err := os.Open(dir)
	if err != nil {
		t.Skipf("no procfs here: %v", err)
	}
	defer d.Close()
	if err := d.Sync(); !errors.Is(err, syscall.EINVAL) {
		t.Skipf("syncing %s says %v; this test needs it to be refused with EINVAL", dir, err)
	}
	if err := syncDir(dir); err != nil {
		t.Errorf("syncDir = %v; want the refusal passed over", err)
	}
}

// watchSteps records what a write syncs and renames, in order, by the paths it
// does it to, and has syncing the directory fail with dirErr.
func watchSteps(t *testing.T, path string, dirErr error) *[]string {
	t.Helper()
	steps := &[]string{}
	realSync, realRename := syncFile, renameFile
	t.Cleanup(func() { syncFile, renameFile = realSync, realRename })

	what := func(name string) string {
		switch {
		case name == path:
			return "the state file"
		case name == filepath.Dir(path):
			return "the directory"
		case strings.HasPrefix(name, path+".tmp-"):
			return "the new file"
		}
		return name
	}
	syncFile = func(f *os.File) error {
		*steps = append(*steps, "sync "+what(f.Name()))
		if f.Name() == filepath.Dir(path) && dirErr != nil {
			return dirErr
		}
		return realSync(f)
	}
	renameFile = func(from, to string) error {
		*steps = append(*steps, "rename "+what(from)+" to "+what(to))
		return realRename(from, to)
	}
	return steps
}

// What makes a write last is an order: the content is on disk before the name
// points at it, and the name is before anybody is told. A directory synced before
// the rename has nothing in it yet to keep, and one that is not synced lets a
// power loss bring back a share link whose owner was told it is revoked.
func TestAWriteIsReportedOnceItsRenameIsOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	steps := watchSteps(t, path, nil)

	if err := newStore(path).set("k", "v"); err != nil {
		t.Fatal(err)
	}
	*steps = append(*steps, "report")

	want := []string{
		"sync the new file",
		"rename the new file to the state file",
		"sync the directory",
		"report",
	}
	if !slices.Equal(*steps, want) {
		t.Errorf("the write did:\n  %s\nwant:\n  %s", strings.Join(*steps, "\n  "), strings.Join(want, "\n  "))
	}
}

// A directory that could not be synced is a change that may not last, and whoever
// asked for it is told.
func TestAWriteWhoseRenameMayNotLastIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	watchSteps(t, path, syscall.EIO)
	if err := newStore(path).set("k", "v"); !errors.Is(err, syscall.EIO) {
		t.Errorf("err = %v; want %v", err, syscall.EIO)
	}
}
