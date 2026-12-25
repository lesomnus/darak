//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/helperpool"
	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// treeWorld is setupWorld with an empty trash for alice and one for the team, as
// darak makes them.
func treeWorld(t *testing.T) (home, team string) {
	t.Helper()
	setupWorld(t)
	home = filepath.Join(dataRoot, "homes/alice/.trash")
	team = filepath.Join(dataRoot, "teams/team-a/.trash")
	clear := func() {
		if err := errors.Join(os.RemoveAll(home), os.RemoveAll(team)); err != nil {
			t.Fatal(err)
		}
	}
	clear()
	t.Cleanup(clear)
	plantDir(t, home, aliceUID, aliceGID, 0o700)
	plantDir(t, team, bobUID, teamGID, os.ModeSetgid|0o770)
	return home, team
}

func plantDir(t *testing.T, p string, uid, gid int, mode os.FileMode) {
	t.Helper()
	// Chmod after Chown: changing the owner clears setgid.
	if err := errors.Join(os.MkdirAll(p, 0o700), os.Chown(p, uid, gid), os.Chmod(p, mode)); err != nil {
		t.Fatal(err)
	}
}

func plantFile(t *testing.T, p, content string, uid, gid int, mode os.FileMode) {
	t.Helper()
	if err := errors.Join(os.WriteFile(p, []byte(content), 0o600), os.Chown(p, uid, gid), os.Chmod(p, mode)); err != nil {
		t.Fatal(err)
	}
}

// snapshot is every name under a directory, what it is and what is in it.
func snapshot(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		line := p + " " + fi.Mode().String()
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			line += " " + string(b)
		}
		out = append(out, line)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// removeTree asks for a tree to be removed until there is no more of it.
func removeTree(t *testing.T, h *helperpool.Helper, p string) (pieces int, errno unix.Errno) {
	t.Helper()
	for pieces = 1; ; pieces++ {
		resp, _ := do(t, h, &wire.Request{Op: wire.OpPurge, Path: p})
		if resp.Has&wire.HasMore == 0 {
			return pieces, unix.Errno(resp.Errno)
		}
	}
}

func wantGone(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s is still there: %v", p, err)
	}
}

func alicesHelper(t *testing.T) *helperpool.Helper {
	return spawn(t, aliceUID, aliceGID, []uint32{aliceGID, teamGID})
}

// Over HTTP, as the person: a folder with one of everything in it is gone, and
// nothing that was linked from it is touched. The places the links point to are
// ones alice may write to, so that only the link not being followed protects
// them.
func TestAFolderInTheTrashGoesWithEverythingButWhatItLinksTo(t *testing.T) {
	home, _ := treeWorld(t)
	s := newStack(t)
	alice := s.client("alice")

	live := filepath.Join(dataRoot, "homes/alice/live")
	plantDir(t, live, aliceUID, aliceGID, 0o700)
	plantFile(t, live+"/kept.txt", "kept, byte for byte", aliceUID, aliceGID, 0o600)
	plantDir(t, live+"/sub", aliceUID, aliceGID, 0o700)
	plantFile(t, live+"/sub/kept.txt", "this one too", aliceUID, aliceGID, 0o600)
	outside := "/srv/alices-outside"
	plantDir(t, outside, aliceUID, aliceGID, 0o700)
	plantFile(t, outside+"/kept.txt", "not even in the root", aliceUID, aliceGID, 0o600)
	bobs := filepath.Join(dataRoot, "homes/bob")
	plantFile(t, bobs+"/diary.txt", "bob's", bobUID, bobGID, 0o600)
	t.Cleanup(func() { os.RemoveAll(live); os.RemoveAll(outside) })

	old := home + "/2026-08-08T13-22-05_old"
	plantDir(t, old, aliceUID, aliceGID, 0o700)
	plantDir(t, old+"/sub", aliceUID, aliceGID, 0o700)
	plantDir(t, old+"/empty", aliceUID, aliceGID, 0o700)
	plantFile(t, old+"/a.txt", "a", aliceUID, aliceGID, 0o600)
	plantFile(t, old+"/sub/b.txt", "b", aliceUID, aliceGID, 0)
	for name, to := range map[string]string{
		"file":          "../../live/kept.txt",
		"dir":           "../../live",
		"sub/dir":       live,
		"outside-file":  outside + "/kept.txt",
		"outside":       outside,
		"sub/top":       "/",
		"root":          dataRoot,
		"bob":           bobs,
		"sub/bob-below": "../../../../bob",
	} {
		if err := os.Symlink(to, filepath.Join(old, name)); err != nil {
			t.Fatal(err)
		}
	}
	for name, node := range map[string]struct {
		mode uint32
		dev  uint64
	}{
		"pipe":   {unix.S_IFIFO, 0},
		"socket": {unix.S_IFSOCK, 0},
		"null":   {unix.S_IFCHR, unix.Mkdev(1, 3)},
		"disk":   {unix.S_IFBLK, unix.Mkdev(7, 0)},
	} {
		if err := unix.Mknod(filepath.Join(old, name), node.mode|0o600, int(node.dev)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	before := slices.Concat(snapshot(t, live), snapshot(t, outside), snapshot(t, bobs))
	resp := s.do(alice, "DELETE", "/api/files/homes/alice/.trash/"+url.PathEscape(filepath.Base(old)), nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("DELETE = %d, want 204", resp.StatusCode)
	}
	wantGone(t, old)
	if after := slices.Concat(snapshot(t, live), snapshot(t, outside), snapshot(t, bobs)); !slices.Equal(before, after) {
		t.Errorf("what the links point to changed:\n before %q\n after  %q", before, after)
	}
}

// The kernel decides about each name, as alice. What bob keeps to himself in the
// team's folder stays, the rest goes, and she is told.
func TestWhatIsSomebodyElsesStaysInTheTrash(t *testing.T) {
	_, team := treeWorld(t)
	s := newStack(t)
	alice := s.client("alice")

	old := team + "/old"
	plantDir(t, old, bobUID, teamGID, os.ModeSetgid|0o770)
	plantFile(t, old+"/shared.txt", "bob's, in a folder of the team's", bobUID, teamGID, 0o600)
	plantDir(t, old+"/z", aliceUID, teamGID, os.ModeSetgid|0o770)
	plantFile(t, old+"/z/hers.txt", "alice's", aliceUID, teamGID, 0o660)
	// Can be read and not changed, and one that cannot be read either.
	plantDir(t, old+"/bobs", bobUID, bobGID, 0o755)
	plantFile(t, old+"/bobs/kept.txt", "kept", bobUID, bobGID, 0o644)
	plantDir(t, old+"/private", bobUID, bobGID, 0o700)
	plantFile(t, old+"/private/kept.txt", "kept too", bobUID, bobGID, 0o600)

	resp := s.do(alice, "DELETE", "/api/files/teams/team-a/.trash/old", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("DELETE = %d, want 403", resp.StatusCode)
	}
	var left []string
	for _, l := range snapshot(t, old) {
		left = append(left, strings.Fields(strings.TrimPrefix(l, old))[0])
	}
	if want := []string{"/bobs", "/bobs/kept.txt", "/private", "/private/kept.txt"}; !slices.Equal(left[1:], want) {
		t.Errorf("left %q, want %q", left[1:], want)
	}

	// Bob may, and finishes it.
	resp = s.do(s.client("bob"), "DELETE", "/api/files/teams/team-a/.trash/old", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("DELETE as bob = %d, want 204", resp.StatusCode)
	}
	wantGone(t, old)
}

// The depth is held against a helper that may open 100 descriptors, which is a
// limit it meets for real, and not a count of what it happens to use.
func TestATreeDeeperThanTheDescriptorLimitIsRemoved(t *testing.T) {
	home, _ := treeWorld(t)
	at, err := unix.Open(home, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Not the 10,000 of internal/helper: AppArmor, which docker confines a
	// container with, goes by paths and refuses one longer than PATH_MAX.
	const depth = 2_000
	for range depth {
		if err := unix.Mkdirat(at, "d", 0o700); err != nil {
			t.Fatal(err)
		}
		next, err := unix.Openat(at, "d", unix.O_PATH|unix.O_CLOEXEC, 0)
		if err == nil {
			err = unix.Fchownat(at, "d", aliceUID, aliceGID, unix.AT_SYMLINK_NOFOLLOW)
		}
		unix.Close(at)
		if err != nil {
			t.Fatal(err)
		}
		at = next
	}
	unix.Close(at)

	few := "/usr/local/bin/darak-helper-few"
	if err := os.WriteFile(few, []byte("#!/bin/sh\nulimit -n 100 || exit 1\nexec "+helperBin+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(few) })
	h, err := helperpool.Spawn(helperpool.Spec{
		Bin: few, Root: dataRoot,
		Creds: helperpool.Creds{UID: aliceUID, GID: aliceGID, Groups: []uint32{aliceGID, teamGID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Stop() })

	pieces, errno := removeTree(t, h, "homes/alice/.trash/d")
	if errno != 0 {
		t.Errorf("errno = %v", errno)
	}
	wantGone(t, home+"/d")
	t.Logf("%d levels in %d pieces", depth, pieces)
}

// More than one piece's worth, and nobody waits for it: while the tree is being
// removed the same user's other requests are answered.
func TestALargeTreeDoesNotHoldUpItsUser(t *testing.T) {
	home, _ := treeWorld(t)
	const files = 25_000
	for i := range files {
		dir := fmt.Sprintf("%s/big/%d", home, i%5)
		if i < 5 {
			plantDir(t, home+"/big", aliceUID, aliceGID, 0o700)
			plantDir(t, dir, aliceUID, aliceGID, 0o700)
		}
		if err := os.WriteFile(fmt.Sprintf("%s/%d", dir, i), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	alice := alicesHelper(t)

	resp, _ := do(t, alice, &wire.Request{Op: wire.OpPurge, Path: "homes/alice/.trash/big"})
	if !resp.OK() || resp.Has&wire.HasMore == 0 {
		t.Fatalf("the first piece: errno = %v, has = %b; want more", unix.Errno(resp.Errno), resp.Has)
	}
	stop, asked, slowest := make(chan struct{}), 0, time.Duration(0)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			resp, _, err := alice.Do(context.Background(), &wire.Request{Op: wire.OpStat, Path: "homes/alice"})
			if err != nil || !resp.OK() {
				t.Errorf("stat: %v", err)
				return
			}
			asked++
			slowest = max(slowest, time.Since(start))
		}
	})
	start := time.Now()
	pieces, errno := removeTree(t, alice, "homes/alice/.trash/big")
	took := time.Since(start)
	close(stop)
	wg.Wait()
	if errno != 0 {
		t.Errorf("errno = %v", errno)
	}
	wantGone(t, home+"/big")
	if asked < 10 {
		t.Errorf("only %d other requests were answered in %v", asked, took)
	}
	t.Logf("%d more pieces in %v; %d other requests meanwhile, the slowest %v", pieces, took, asked, slowest)
}

// Bob, who may write to the team's trash, keeps exchanging a directory in it for
// a link to a place only alice can write to. Whenever her helper looks, it must
// not empty that place.
//
// The moment that matters, between listing and opening, is put exactly there by
// TestADirectorySwappedBeforeItIsOpenedIsNotGoneThrough in internal/helper. This
// is the helper that ships, as a real user, with one name being a directory and
// a link in turn for as long as it takes. There are others to go into in
// between, so in a good part of the rounds the name is listed as the one and
// opened as the other. A round may miss that, but none can fail by chance.
func TestALinkExchangedForADirectoryDoesNotLeadToAlicesFiles(t *testing.T) {
	_, team := treeWorld(t)
	live := filepath.Join(dataRoot, "homes/alice/live")
	plantDir(t, live, aliceUID, aliceGID, 0o700)
	plantFile(t, live+"/kept.txt", "kept", aliceUID, aliceGID, 0o600)
	t.Cleanup(func() { os.RemoveAll(live) })
	before := snapshot(t, live)

	alice := alicesHelper(t)
	aside := filepath.Join(dataRoot, "teams/team-a/aside")
	t.Cleanup(func() { os.RemoveAll(aside) })
	exchanged := 0
	for round := range 200 {
		old := team + "/old"
		plantDir(t, old, bobUID, teamGID, os.ModeSetgid|0o770)
		for i := range 20 {
			plantDir(t, fmt.Sprintf("%s/s%d", old, i), bobUID, teamGID, os.ModeSetgid|0o770)
			plantFile(t, fmt.Sprintf("%s/s%d/f", old, i), "x", bobUID, teamGID, 0o660)
		}
		os.RemoveAll(aside)
		if err := os.Symlink("../../../../homes/alice/live", aside); err != nil {
			t.Fatal(err)
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if unix.Renameat2(unix.AT_FDCWD, aside, unix.AT_FDCWD, old+"/s10", unix.RENAME_EXCHANGE) == nil {
					exchanged++
				}
			}
		})
		_, errno := removeTree(t, alice, "teams/team-a/.trash/old")
		close(stop)
		wg.Wait()
		// Not empty is a fair answer: something was put there while it ran.
		if errno != 0 && errno != unix.ENOTEMPTY {
			t.Errorf("round %d: errno = %v", round, errno)
		}
		if after := snapshot(t, live); !slices.Equal(before, after) {
			t.Fatalf("round %d: alice's files changed:\n before %q\n after  %q", round, before, after)
		}
		os.RemoveAll(old)
	}
	if exchanged == 0 {
		t.Error("nothing was exchanged while the helper ran")
	}
	t.Logf("%d exchanges", exchanged)
}

// Bob puts a link where the team's trash was. What alice then removes "from the
// trash" would be a folder of her own, or a file.
func TestATrashThatIsALinkIsNotEmptied(t *testing.T) {
	_, team := treeWorld(t)
	s := newStack(t)
	live := filepath.Join(dataRoot, "homes/alice/live")
	plantDir(t, live, aliceUID, aliceGID, 0o700)
	plantDir(t, live+"/photos", aliceUID, aliceGID, 0o700)
	plantFile(t, live+"/photos/kept.txt", "kept", aliceUID, aliceGID, 0o600)
	plantFile(t, live+"/note.txt", "kept too", aliceUID, aliceGID, 0o600)
	t.Cleanup(func() { os.RemoveAll(live) })
	before := snapshot(t, live)

	if err := errors.Join(os.Remove(team), os.Symlink("../../homes/alice/live", team)); err != nil {
		t.Fatal(err)
	}
	alice := s.client("alice")
	for _, p := range []string{"photos", "note.txt"} {
		resp := s.do(alice, "DELETE", "/api/files/teams/team-a/.trash/"+p, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("DELETE %s = %d, want 400", p, resp.StatusCode)
		}
	}
	if after := snapshot(t, live); !slices.Equal(before, after) {
		t.Errorf("alice's files changed:\n before %q\n after  %q", before, after)
	}
}

// A folder shared with another team is a bind mount, which has the same st_dev
// as what is around it. One left inside a folder in the trash is still the other
// team's live folder.
//
// Mounting needs a privilege the container is not given by default:
//
//	docker run --rm --cap-add SYS_ADMIN --security-opt apparmor=unconfined <image>
func TestARemovalStopsAtAMount(t *testing.T) {
	home, _ := treeWorld(t)
	live := filepath.Join(dataRoot, "homes/alice/live")
	plantDir(t, live, aliceUID, aliceGID, 0o700)
	plantFile(t, live+"/kept.txt", "kept", aliceUID, aliceGID, 0o600)
	t.Cleanup(func() { os.RemoveAll(live) })
	old := home + "/old"
	plantDir(t, old, aliceUID, aliceGID, 0o700)
	plantDir(t, old+"/share", aliceUID, aliceGID, 0o700)
	if err := unix.Mount(live, old+"/share", "", unix.MS_BIND, ""); err != nil {
		t.Skipf("cannot mount here: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(old+"/share", unix.MNT_DETACH) })
	var a, b unix.Stat_t
	if err := errors.Join(unix.Stat(old, &a), unix.Stat(old+"/share", &b)); err != nil || a.Dev != b.Dev {
		t.Fatalf("st_dev is %d and %d (%v); the point is that they are equal", a.Dev, b.Dev, err)
	}

	alice := alicesHelper(t)
	if _, errno := removeTree(t, alice, "homes/alice/.trash/old"); errno != unix.EBUSY {
		t.Errorf("a mount inside: errno = %v, want EBUSY", errno)
	}
	if _, errno := removeTree(t, alice, "homes/alice/.trash/old/share"); errno != unix.EBUSY {
		t.Errorf("the mount itself: errno = %v, want EBUSY", errno)
	}
	if b, err := os.ReadFile(live + "/kept.txt"); err != nil || string(b) != "kept" {
		t.Errorf("the live file is %q, %v", b, err)
	}
}
