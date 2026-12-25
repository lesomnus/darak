package helper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// treeHelper is a helper over a root of its own, asked directly: what matters
// here is what an operation does to the disk, and not how it was sent.
func treeHelper(t *testing.T) (*Helper, string) {
	t.Helper()
	root := t.TempDir()
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return &Helper{rootFD: fd}, root
}

func treeMkdir(t *testing.T, p string) string {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func treeFile(t *testing.T, p, content string) string {
	t.Helper()
	treeMkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func treeLink(t *testing.T, to, p string) {
	t.Helper()
	treeMkdir(t, filepath.Dir(p))
	if err := os.Symlink(to, p); err != nil {
		t.Fatal(err)
	}
}

// ask sends one PURGE.
func ask(h *Helper, p string) (more bool, errno unix.Errno) {
	resp, _ := h.dispatch(&wire.Request{Op: wire.OpPurge, Path: p})
	return resp.Has&wire.HasMore != 0, unix.Errno(resp.Errno)
}

// askAll goes on asking as vfs does, and answers how many pieces it took.
func askAll(t *testing.T, h *Helper, p string) (pieces int, errno unix.Errno) {
	t.Helper()
	for pieces = 1; pieces < 10_000; pieces++ {
		if more, errno := ask(h, p); !more {
			return pieces, errno
		}
	}
	t.Fatal("there is always more")
	return
}

func treeGone(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s is still there: %v", p, err)
	}
}

func treeHolds(t *testing.T, p, want string) {
	t.Helper()
	if b, err := os.ReadFile(p); err != nil || string(b) != want {
		t.Errorf("%s = %q, %v; it must be left as it was", p, b, err)
	}
}

// Everything in the folder goes, of whatever kind, and a link goes as a link:
// what it points to is not in the folder, wherever that is.
func TestATreeGoesAndWhatItsLinksPointToStays(t *testing.T) {
	h, root := treeHelper(t)
	outside := treeFile(t, filepath.Join(t.TempDir(), "outside.txt"), "outside")
	beside := treeFile(t, filepath.Join(root, "docs/beside.txt"), "beside")

	dir := filepath.Join(root, "trash/old")
	treeFile(t, dir+"/a.txt", "a")
	treeFile(t, dir+"/sub/deeper/b.txt", "b")
	treeMkdir(t, dir+"/empty")
	treeLink(t, outside, dir+"/file-outside")
	treeLink(t, filepath.Dir(outside), dir+"/dir-outside")
	treeLink(t, "../../docs", dir+"/dir-beside")
	treeLink(t, "../../../docs/beside.txt", dir+"/sub/file-beside")
	treeLink(t, "/", dir+"/sub/top")
	treeLink(t, "nowhere", dir+"/dangling")
	if err := unix.Mkfifo(dir+"/pipe", 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mknod(dir+"/socket", unix.S_IFSOCK|0o600, 0); err != nil {
		t.Fatal(err)
	}
	neighbour := treeFile(t, filepath.Join(root, "trash/other/c.txt"), "c")

	if _, errno := askAll(t, h, "trash/old"); errno != 0 {
		t.Fatalf("errno = %v", errno)
	}
	treeGone(t, dir)
	treeHolds(t, outside, "outside")
	treeHolds(t, beside, "beside")
	treeHolds(t, neighbour, "c")
}

// What was a directory when it was listed may be anything by the time it is
// opened. Something else put there is removed as what it is, and a link is not
// gone through.
func TestADirectorySwappedBeforeItIsOpenedIsNotGoneThrough(t *testing.T) {
	for _, tt := range []struct {
		name string
		put  func(t *testing.T, root, at string)
	}{
		{"a link inside the root", func(t *testing.T, _, at string) { treeLink(t, "../../docs", at) }},
		{"a link outside it", func(t *testing.T, root, at string) { treeLink(t, filepath.Join(root, "docs"), at) }},
		{"a file", func(t *testing.T, _, at string) { treeFile(t, at, "x") }},
		{"nothing", func(*testing.T, string, string) {}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, root := treeHelper(t)
			kept := treeFile(t, filepath.Join(root, "docs/kept.txt"), "kept")
			sub := filepath.Join(root, "trash/old/sub")
			moved := treeFile(t, sub+"/a.txt", "a")
			aside := filepath.Join(root, "aside")

			swapped := 0
			h.opening = func(name string) {
				if name != "sub" || swapped > 0 {
					return
				}
				swapped++
				if err := os.Rename(sub, aside); err != nil {
					t.Fatal(err)
				}
				tt.put(t, root, sub)
			}
			if _, errno := askAll(t, h, "trash/old"); errno != 0 {
				t.Errorf("errno = %v", errno)
			}
			if swapped != 1 {
				t.Fatalf("swapped %d times; the walk did not get to it", swapped)
			}
			treeGone(t, filepath.Dir(sub))
			treeHolds(t, kept, "kept")
			treeHolds(t, filepath.Join(aside, filepath.Base(moved)), "a")
		})
	}
}

// The directories far above are closed on the way down and opened again by name
// on the way back, and a name may be a link by then.
func TestTheWayBackUpDoesNotGoThroughALink(t *testing.T) {
	h, root := treeHelper(t)
	const depth = 3 * treeDirs
	old := treeMkdir(t, filepath.Join(root, "trash/old"))
	p := old
	for i := range depth {
		p = filepath.Join(p, fmt.Sprintf("d%d", i))
	}
	treeFile(t, p+"/a.txt", "a")
	// What the way back would find behind the link: the same names, where they
	// are not to be removed.
	live := filepath.Join(root, "docs")
	treeFile(t, filepath.Join(live, "d6/d7/kept.txt"), "kept")

	h.opening = func(name string) {
		if name != fmt.Sprintf("d%d", depth-1) {
			return
		}
		h.opening = nil
		d5 := filepath.Join(old, "d0/d1/d2/d3/d4/d5")
		if err := os.Rename(d5, filepath.Join(root, "aside")); err != nil {
			t.Fatal(err)
		}
		treeLink(t, live, d5)
	}
	if _, errno := askAll(t, h, "trash/old"); errno != 0 {
		t.Errorf("errno = %v", errno)
	}
	if h.opening != nil {
		t.Fatal("the walk did not get to the bottom")
	}
	treeGone(t, old)
	treeHolds(t, filepath.Join(live, "d6/d7/kept.txt"), "kept")
}

// How deep a tree is is up to whoever made it, and must not decide how many
// descriptors the helper needs: the user's other requests need some too.
//
// This deep it can be made anywhere: docker confines a build and a container with
// an AppArmor profile, which goes by paths and refuses one of some 8 KB.
func TestADeepTreeIsRemovedWithFewDescriptors(t *testing.T) {
	removeDeep(t, 1_500)
}

// The way back up is walked again from the top for every stretch of it, so this
// is where that would show if it did not come to an end.
func TestAVeryDeepTreeIsRemovedWithFewDescriptors(t *testing.T) {
	removeDeep(t, 10_000)
}

// removeDeep removes a tree of so many levels, and skips the test where one that
// deep cannot be made.
func removeDeep(t *testing.T, depth int) {
	t.Helper()
	h, root := treeHelper(t)
	treeMkdir(t, filepath.Join(root, "trash"))
	at, err := unix.Openat(h.rootFD, "trash", unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range depth {
		if err := unix.Mkdirat(at, "d", 0o755); err != nil {
			unix.Close(at)
			// Not for the depth that is to hold everywhere.
			if err == unix.ENAMETOOLONG && i > 1_500 {
				t.Skipf("a tree of %d levels cannot be made here: level %d is refused: %v", depth, i+1, err)
			}
			t.Fatal(err)
		}
		next, err := unix.Openat(at, "d", unix.O_PATH|unix.O_CLOEXEC, 0)
		unix.Close(at)
		if err != nil {
			t.Fatal(err)
		}
		at = next
	}
	unix.Close(at)

	open := func() int {
		ents, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(ents)
	}
	before, most, entered := open(), 0, 0
	h.opening = func(string) {
		if entered++; entered%100 == 0 {
			most = max(most, open()-before)
		}
	}
	pieces, errno := askAll(t, h, "trash/d")
	if errno != 0 {
		t.Fatalf("errno = %v", errno)
	}
	treeGone(t, filepath.Join(root, "trash/d"))
	// The parent of the folder is held besides.
	if most > treeDirs+1 {
		t.Errorf("held %d descriptors; want no more than %d", most, treeDirs+1)
	}
	if after := open(); after > before {
		t.Errorf("%d descriptors were left open", after-before)
	}
	t.Logf("%d pieces, %d descriptors", pieces, most)
}

// One request does a bounded amount and says that there is more.
func TestALargeTreeIsRemovedInPieces(t *testing.T) {
	h, root := treeHelper(t)
	for i := range treeEntries + treeEntries/2 {
		treeFile(t, filepath.Join(root, "trash/old", fmt.Sprint(i%3), fmt.Sprint(i)), "")
	}
	left := func() (n int) {
		_ = filepath.WalkDir(filepath.Join(root, "trash/old"), func(_ string, d os.DirEntry, _ error) error {
			if d != nil && !d.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	before := left()
	more, errno := ask(h, "trash/old")
	if !more || errno != 0 {
		t.Fatalf("more = %v, errno = %v; want more", more, errno)
	}
	if n := before - left(); n == 0 || n > treeEntries {
		t.Errorf("one piece removed %d files; want some, and no more than %d", n, treeEntries)
	}
	if _, errno := askAll(t, h, "trash/old"); errno != 0 {
		t.Fatalf("errno = %v", errno)
	}
	treeGone(t, filepath.Join(root, "trash/old"))
}

// A refusal is about what was refused. The rest goes, and the answer is the
// reason and not that some directory is not empty.
func TestWhatMayNotBeRemovedStaysAndTheRestGoes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may remove anything")
	}
	h, root := treeHelper(t)
	old := filepath.Join(root, "trash/old")
	treeFile(t, old+"/a.txt", "a")
	treeFile(t, old+"/z/b.txt", "b")
	kept := treeFile(t, old+"/locked/c.txt", "c")
	// In the directory whose names may not change, one whose names may.
	inner := treeFile(t, old+"/locked/open/d.txt", "d")
	if err := os.Chmod(old+"/locked", 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(old+"/locked", 0o755) })

	if _, errno := askAll(t, h, "trash/old"); errno != unix.EACCES {
		t.Errorf("errno = %v, want EACCES", errno)
	}
	treeHolds(t, kept, "c")
	treeGone(t, inner)
	treeGone(t, old+"/a.txt")
	treeGone(t, old+"/z")
}

// It is for what is at the very path that was asked about, and takes no path that
// leads elsewhere, for a file no more than for a folder.
func TestARemovalForGoodIsOfWhatIsAtThatVeryPath(t *testing.T) {
	h, root := treeHelper(t)
	kept := treeFile(t, filepath.Join(root, "docs/sub/kept.txt"), "kept")
	live := treeFile(t, filepath.Join(root, "docs/live.txt"), "live")
	file := treeFile(t, filepath.Join(root, "file"), "file")
	treeLink(t, "../docs", filepath.Join(root, "team/.trash"))

	for _, tt := range []struct {
		p    string
		want []unix.Errno
	}{
		{"", []unix.Errno{unix.EINVAL}},
		{".", []unix.Errno{unix.EINVAL}},
		{"docs/..", []unix.Errno{unix.EINVAL}},
		{"docs/", []unix.Errno{unix.EINVAL}},
		{"none", []unix.Errno{unix.ENOENT}},
		{"file/", []unix.Errno{unix.EINVAL}},
		{"file/x", []unix.Errno{unix.ENOTDIR}},
		// The helper would open these paths for anything else. Here they are not
		// the place that was decided about.
		{"team/.trash/sub", []unix.Errno{unix.ELOOP}},
		{"team/.trash/live.txt", []unix.Errno{unix.ELOOP}},
		{"../" + filepath.Base(root) + "/docs", []unix.Errno{unix.EXDEV}},
		{filepath.Join(root, "docs"), []unix.Errno{unix.EXDEV}},
	} {
		more, errno := ask(h, tt.p)
		ok := false
		for _, w := range tt.want {
			ok = ok || errno == w
		}
		if more || !ok {
			t.Errorf("%q: more = %v, errno = %v; want %v", tt.p, more, errno, tt.want)
		}
	}
	treeHolds(t, kept, "kept")
	treeHolds(t, live, "live")
	treeHolds(t, file, "file")
}

// What is not a folder goes at once, and a link as a link, one to a folder
// included.
func TestAFileOrALinkIsRemovedForGoodAsItself(t *testing.T) {
	h, root := treeHelper(t)
	kept := treeFile(t, filepath.Join(root, "docs/kept.txt"), "kept")
	file := treeFile(t, filepath.Join(root, "trash/a.txt"), "a")
	treeLink(t, "../docs/kept.txt", filepath.Join(root, "trash/to-file"))
	treeLink(t, "../docs", filepath.Join(root, "trash/to-folder"))
	if err := unix.Mkfifo(filepath.Join(root, "trash/pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.txt", "to-file", "to-folder", "pipe"} {
		if more, errno := ask(h, "trash/"+name); more || errno != 0 {
			t.Errorf("%s: more = %v, errno = %v", name, more, errno)
		}
		treeGone(t, filepath.Join(root, "trash", name))
	}
	treeGone(t, file)
	treeHolds(t, kept, "kept")
}
