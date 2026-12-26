package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lesomnus/darak/internal/helper"
	"github.com/lesomnus/darak/internal/helperpool"
	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// oneUser adapts a single helper to the Doer interface. The write protocol does
// not care which user it runs as — that is the pool's concern — so the tests
// drive one real helper and check the order of operations it receives.
type oneUser struct{ c *helperpool.Client }

func (o oneUser) Do(ctx context.Context, _ string, req *wire.Request) (*wire.Response, *os.File, error) {
	return o.c.Do(ctx, req)
}

func newFS(t *testing.T) (*FS, string) {
	t.Helper()
	root := t.TempDir()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	helperEnd := os.NewFile(uintptr(fds[0]), "helper")
	clientEnd := os.NewFile(uintptr(fds[1]), "client")

	h, err := helper.New(root, helperEnd)
	helperEnd.Close()
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = h.Serve() }()

	conn, err := net.FileConn(clientEnd)
	clientEnd.Close()
	if err != nil {
		t.Fatal(err)
	}
	c := helperpool.NewClient(conn.(*net.UnixConn))
	t.Cleanup(func() { c.Close(); h.Close() })

	// A fixed clock so trash names are predictable.
	at := time.Date(2026, 8, 8, 13, 22, 5, 0, time.UTC)
	fs := &FS{Pool: oneUser{c}, Now: func() time.Time { return at }}

	// The layout the domain rules assume.
	for _, d := range []string{"homes", "homes/alice", "teams", "teams/design"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return fs, root
}

func read(t *testing.T, root, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, p))
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func trashOf(t *testing.T, root, domain string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(root, domain, TrashDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func TestWriteCreatesWithExactMode(t *testing.T) {
	fs, root := newFS(t)
	ctx := context.Background()

	if _, err := fs.Write(ctx, "alice", "homes/alice/notes.txt", strings.NewReader("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := read(t, root, "homes/alice/notes.txt"); got != "v1" {
		t.Errorf("content = %q", got)
	}
	fi, err := os.Stat(filepath.Join(root, "homes/alice/notes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %04o, want 0600", fi.Mode().Perm())
	}
	// Nothing was overwritten, so there is nothing to keep.
	for _, n := range trashOf(t, root, "homes/alice") {
		t.Errorf("trash should be empty for a first write, found %q", n)
	}
	// The temp file must not survive.
	assertNoTempFiles(t, root, "homes/alice")
}

// The point of the link-then-rename order: the old version is preserved AND the
// target never stops existing. Renaming the old file out of the way first would
// leave a window in which a reader gets ENOENT rather than either version.
func TestOverwriteKeepsTheOldVersion(t *testing.T) {
	fs, root := newFS(t)
	ctx := context.Background()

	if _, err := fs.Write(ctx, "alice", "teams/design/report.txt", strings.NewReader("draft"), 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Write(ctx, "alice", "teams/design/report.txt", strings.NewReader("final"), 0o660); err != nil {
		t.Fatal(err)
	}

	if got := read(t, root, "teams/design/report.txt"); got != "final" {
		t.Errorf("target = %q, want final", got)
	}
	names := trashOf(t, root, "teams/design")
	if len(names) != 1 {
		t.Fatalf("trash = %v, want exactly the overwritten version", names)
	}
	if got := read(t, root, filepath.Join("teams/design", TrashDir, names[0])); got != "draft" {
		t.Errorf("trashed copy = %q, want the version that was replaced", got)
	}
	assertNoTempFiles(t, root, "teams/design")
}

// A team file's previous version has to land where the team can reach it. Put in
// the author's home it would be invisible to everyone else, so the colleague who
// needs to restore it could not.
func TestTrashGoesToThePermissionDomain(t *testing.T) {
	fs, root := newFS(t)
	ctx := context.Background()

	if _, err := fs.Write(ctx, "alice", "teams/design/a.txt", strings.NewReader("1"), 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Write(ctx, "alice", "teams/design/a.txt", strings.NewReader("2"), 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Write(ctx, "alice", "homes/alice/b.txt", strings.NewReader("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Write(ctx, "alice", "homes/alice/b.txt", strings.NewReader("2"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := trashOf(t, root, "teams/design"); len(got) != 1 || !strings.HasSuffix(got[0], "_a.txt") {
		t.Errorf("team trash = %v, want the team's own file", got)
	}
	if got := trashOf(t, root, "homes/alice"); len(got) != 1 || !strings.HasSuffix(got[0], "_b.txt") {
		t.Errorf("home trash = %v, want the home's own file", got)
	}
}

// The trash is visible over SMB, and Windows cannot open a file whose name
// contains a colon — the entry would be there and unreachable from the client
// that most often needs it.
func TestTrashNamesAreUsableFromWindows(t *testing.T) {
	fs, root := newFS(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := fs.Write(ctx, "alice", "homes/alice/x.txt", strings.NewReader("v"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	names := trashOf(t, root, "homes/alice")
	if len(names) != 1 {
		t.Fatalf("trash = %v", names)
	}
	for _, bad := range []string{":", "<", ">", "\"", "|", "?", "*", "\\"} {
		if strings.Contains(names[0], bad) {
			t.Errorf("trash name %q contains %q, which Windows cannot open", names[0], bad)
		}
	}
	if !strings.HasPrefix(names[0], "2026-08-08T13-22-05_") {
		t.Errorf("trash name = %q, want a readable timestamp prefix", names[0])
	}
}

// Both overwrites and deletes have to fit the timestamp and any collision
// suffix into the same filename limit as the name that was accepted.
func TestLongTrashNames(t *testing.T) {
	const domain = "teams/design"
	const prefix = "2026-08-08T13-22-05_"
	for _, size := range []int{219, 235, 236, 255} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			fs, root := newFS(t)
			ctx := t.Context()
			// The available space for a shortened stem is not a multiple
			// of three, so a byte slice alone would cut a Korean letter.
			const ext = ".txt"
			n := size - len(ext)
			name := strings.Repeat("가", n/3) + strings.Repeat("x", n%3) + ext
			p := domain + "/" + name
			for _, v := range []string{"first", "second", "third"} {
				if _, err := fs.Write(ctx, "alice", p, strings.NewReader(v), 0o660); err != nil {
					t.Fatal(err)
				}
			}
			if err := fs.Remove(ctx, "alice", p); err != nil {
				t.Fatal(err)
			}
			names := trashOf(t, root, domain)
			if size <= 235 && !slices.Contains(names, prefix+name) {
				t.Errorf("shortened a name that fits: %v", names)
			}
			var got []string
			for _, entry := range names {
				if len(entry) > 255 || !utf8.ValidString(entry) ||
					!strings.HasPrefix(entry, prefix+"가") || !strings.HasSuffix(entry, ext) {
					t.Errorf("bad trash name %q (%d bytes)", entry, len(entry))
				}
				got = append(got, read(t, root, path.Join(domain, TrashDir, entry)))
			}
			slices.Sort(got)
			if !slices.Equal(got, []string{"first", "second", "third"}) {
				t.Errorf("trash holds %v", got)
			}
		})
	}
}

func TestLongFoldersKeepDistinctTrashNames(t *testing.T) {
	fs, root := newFS(t)
	const domain = "homes/alice"
	for _, id := range []string{"a", "b"} {
		// Same prefix, same second, and too long even for the extension.
		dir := path.Join(domain, id, "."+strings.Repeat("x", 253)+id)
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "file"), []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := fs.Remove(t.Context(), "alice", dir); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, name := range trashOf(t, root, domain) {
		got = append(got, read(t, root, path.Join(domain, TrashDir, name, "file")))
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("trash holds %v, want both folders and their contents", got)
	}
}

// Two overwrites within the same second must not collide into one entry, or the
// second one silently destroys the record of the first.
func TestTwoOverwritesInOneSecondBothSurvive(t *testing.T) {
	fs, root := newFS(t) // fixed clock: every call has the same timestamp
	ctx := context.Background()

	for _, v := range []string{"v1", "v2", "v3"} {
		if _, err := fs.Write(ctx, "alice", "homes/alice/x.txt", strings.NewReader(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	names := trashOf(t, root, "homes/alice")
	if len(names) != 2 {
		t.Fatalf("trash = %v, want both replaced versions", names)
	}
	kept := map[string]bool{}
	for _, n := range names {
		kept[read(t, root, filepath.Join("homes/alice", TrashDir, n))] = true
	}
	if !kept["v1"] || !kept["v2"] {
		t.Errorf("trash holds %v, want v1 and v2", kept)
	}
}

// A failure part-way through must leave the target exactly as it was. The write
// is only visible at the rename, so there is no state in which a reader sees a
// truncated upload.
func TestFailedWriteLeavesTheTargetAlone(t *testing.T) {
	fs, root := newFS(t)
	ctx := context.Background()

	if _, err := fs.Write(ctx, "alice", "homes/alice/x.txt", strings.NewReader("original"), 0o600); err != nil {
		t.Fatal(err)
	}

	boom := errors.New("upload aborted")
	_, err := fs.Write(ctx, "alice", "homes/alice/x.txt", io.MultiReader(
		strings.NewReader("partial"), errReader{boom},
	), 0o600)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the reader's error", err)
	}

	if got := read(t, root, "homes/alice/x.txt"); got != "original" {
		t.Errorf("target = %q, want it untouched", got)
	}
	// The old version was never linked away, so nothing should be in the trash.
	if names := trashOf(t, root, "homes/alice"); len(names) != 0 {
		t.Errorf("trash = %v, want empty: nothing was replaced", names)
	}
	assertNoTempFiles(t, root, "homes/alice")
}

// doerFunc is a Doer that steps in front of another: a disk that is full, or a
// reply that never comes, is not something a real helper can be asked for.
type doerFunc func(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error)

func (f doerFunc) Do(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error) {
	return f(ctx, user, req)
}

func TestPublishLockCanBeRetriedOrCancelled(t *testing.T) {
	for _, cancelWait := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelWait), func(t *testing.T) {
			fs, root := newFS(t)
			const dir = "homes/alice"
			const p = dir + "/f"
			if err := os.WriteFile(filepath.Join(root, p), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			lock, err := os.Open(filepath.Join(root, dir))
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			under := fs.Pool
			attempts := 0
			fs.Pool = doerFunc(func(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error) {
				resp, file, err := under.Do(ctx, user, req)
				if req.Op == wire.OpPublish {
					attempts++
					if attempts == 1 {
						if err != nil || resp.Errno != uint32(unix.EWOULDBLOCK) {
							t.Fatalf("first publish = %+v, %v, want a busy lock", resp, err)
						}
						if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
							t.Fatal(err)
						}
						if cancelWait {
							cancel()
						}
					}
				}
				return resp, file, err
			})
			_, err = fs.Write(ctx, "alice", p, strings.NewReader("new"), 0o600)
			names := trashOf(t, root, dir)
			if cancelWait {
				if !errors.Is(err, context.Canceled) || attempts != 1 || len(names) != 0 || read(t, root, p) != "old" {
					t.Errorf("cancel: err=%v, attempts=%d, trash=%v", err, attempts, names)
				}
			} else if err != nil || attempts != 2 || len(names) != 1 || read(t, root, p) != "new" ||
				read(t, root, path.Join(dir, TrashDir, names[0])) != "old" {
				t.Errorf("retry: err=%v, attempts=%d, trash=%v", err, attempts, names)
			}
			assertNoTempFiles(t, root, dir)
		})
	}
}

// A disk that fills up while the content is being copied is the kernel's verdict
// as much as one that refuses the create, and has to reach the caller as one.
// It comes from the descriptor and not from the helper, so nothing had put it in
// the form the rest of them have.
func TestDiskFullDuringTheCopyIsAnErrno(t *testing.T) {
	fs, root := newFS(t)
	under := fs.Pool
	var created, unlinked []string
	fs.Pool = doerFunc(func(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error) {
		resp, file, err := under.Do(ctx, user, req)
		switch {
		case req.Op == wire.OpOpen && req.Flags&unix.O_CREAT != 0 && file != nil:
			created = append(created, req.Path)
			file.Close()
			// Opens like any file, and every write to it is ENOSPC.
			if file, err = os.OpenFile("/dev/full", os.O_WRONLY, 0); err != nil {
				t.Fatal(err)
			}
		case req.Op == wire.OpUnlink:
			unlinked = append(unlinked, req.Path)
		}
		return resp, file, err
	})

	const p = "homes/alice/x.txt"
	_, err := fs.Write(context.Background(), "alice", p, strings.NewReader("content"), 0o600)
	var e *Errno
	if !errors.As(err, &e) {
		t.Fatalf("err = %#v, want an *Errno", err)
	}
	if e.Err != unix.ENOSPC || e.Op != "write" || e.Path != p {
		t.Errorf("err = %+v, want ENOSPC from writing %s", e, p)
	}
	if len(created) != 1 || !slices.Equal(created, unlinked) {
		t.Errorf("created %v and removed %v; want the one temp file, removed", created, unlinked)
	}
	assertNoTempFiles(t, root, "homes/alice")
}

// The commonest failed upload is a client that went away, and then the request's
// context is over by the time there is something to clean up. The temp file has
// to go all the same, so the unlink cannot be sent on that context.
func TestAnInterruptedUploadRemovesItsTempFile(t *testing.T) {
	const p = "homes/alice/x.txt"

	for _, tt := range []struct {
		name     string
		inCreate bool // else while the content is being copied
	}{
		{"during the copy", false},
		// The helper made the file, and the reply was no longer waited for.
		{"during the create", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs, root := newFS(t)
			under := fs.Pool
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var created, unlinked []string
			fs.Pool = doerFunc(func(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error) {
				if req.Op == wire.OpUnlink {
					unlinked = append(unlinked, req.Path)
					if err := ctx.Err(); err != nil {
						t.Errorf("the unlink was sent on a context already over: %v", err)
					}
					if _, ok := ctx.Deadline(); !ok {
						t.Error("the unlink has no time limit: a helper that never answers would hold the request for good")
					}
				}
				resp, file, err := under.Do(ctx, user, req)
				if req.Op == wire.OpOpen && req.Flags&unix.O_CREAT != 0 {
					created = append(created, req.Path)
					if tt.inCreate {
						file.Close()
						cancel()
						return nil, nil, ctx.Err()
					}
				}
				return resp, file, err
			})

			_, err := fs.Write(ctx, "alice", p, io.MultiReader(
				strings.NewReader("partial"), cancelReader{ctx, cancel},
			), 0o600)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want the cancellation", err)
			}
			if len(created) != 1 || !slices.Equal(created, unlinked) {
				t.Errorf("created %v and removed %v; want the one temp file, removed", created, unlinked)
			}
			assertNoTempFiles(t, root, "homes/alice")
		})
	}
}

// cancelReader is the body of a client that went away.
type cancelReader struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (r cancelReader) Read([]byte) (int, error) {
	r.cancel()
	return 0, r.ctx.Err()
}

func TestRemoveMovesToTrashAndEmptyingActuallyDeletes(t *testing.T) {
	fs, root := newFS(t)
	ctx := context.Background()

	if _, err := fs.Write(ctx, "alice", "homes/alice/x.txt", strings.NewReader("bye"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fs.Remove(ctx, "alice", "homes/alice/x.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "homes/alice/x.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the file should have left its original name")
	}
	names := trashOf(t, root, "homes/alice")
	if len(names) != 1 {
		t.Fatalf("trash = %v, want the deleted file", names)
	}
	// A delete has to be as recoverable as an overwrite: the argument for
	// accepting last-write-wins is that losing work is always undoable, and that
	// does not hold if delete is exempt.
	if got := read(t, root, filepath.Join("homes/alice", TrashDir, names[0])); got != "bye" {
		t.Errorf("trashed copy = %q", got)
	}

	// Emptying the trash must really remove things, or it fills up forever.
	if err := fs.Remove(ctx, "alice", filepath.Join("homes/alice", TrashDir, names[0])); err != nil {
		t.Fatal(err)
	}
	if got := trashOf(t, root, "homes/alice"); len(got) != 0 {
		t.Errorf("trash = %v, want empty", got)
	}
}

// Only the domain's own trash is where a delete is for good. Anybody can have a
// folder called `.trash` further down — made over SMB, or carried in with a tree
// copied from elsewhere — and deleting from that one is deleting a file, which
// has to be as recoverable as deleting it from anywhere else.
func TestOnlyADomainsOwnTrashDeletesForGood(t *testing.T) {
	fs, root := shareFS(t)
	ctx := context.Background()
	put := func(p, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, path.Dir(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(content), 0o660); err != nil {
			t.Fatal(err)
		}
	}

	for _, tt := range []struct{ name, p, domain string }{
		{"a folder that only has the name", "teams/design/sub/.trash/a.txt", "teams/design"},
		{"one inside a share", "teams/design/proj/sub/.trash/b.txt", "teams/design/proj"},
		// Not where a deleted file is put, so not a second delete of one either.
		{"a folder inside the trash", "homes/alice/.trash/old/c.txt", "homes/alice"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			put(tt.p, "kept")
			if err := fs.Remove(ctx, "alice", tt.p); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, tt.p)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s is still there: %v", tt.p, err)
			}
			kept, _ := filepath.Glob(filepath.Join(root, tt.domain, TrashDir, "*_"+path.Base(tt.p)))
			if len(kept) != 1 {
				t.Fatalf("%s holds %v; want the deleted %s", tt.domain+"/"+TrashDir, trashOf(t, root, tt.domain), tt.p)
			}
			if b, err := os.ReadFile(kept[0]); err != nil || string(b) != "kept" {
				t.Errorf("trashed copy = %q, %v", b, err)
			}
		})
	}

	for _, tt := range []struct{ name, p, domain string }{
		{"a team's trash", "teams/ops/.trash/a.txt", "teams/ops"},
		{"however it is spelled", "teams/ops//.trash/./a.txt", "teams/ops"},
		{"a share's trash", "teams/ops/collab/proj/.trash/b.txt", "teams/ops/collab/proj"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			put(tt.p, "gone")
			if err := fs.Remove(ctx, "alice", tt.p); err != nil {
				t.Fatal(err)
			}
			if got := trashOf(t, root, tt.domain); len(got) != 0 {
				t.Errorf("%s = %v; want it empty", tt.domain+"/"+TrashDir, got)
			}
		})
	}
}

func TestDomainRoot(t *testing.T) {
	for in, want := range map[string]string{
		"homes/alice/notes.txt":      "homes/alice",
		"homes/alice":                "homes/alice",
		"teams/design/sub/deep/x":    "teams/design",
		"teams/design/.trash/old.md": "teams/design",
	} {
		got, err := DomainRoot(in)
		if err != nil {
			t.Errorf("DomainRoot(%q): %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("DomainRoot(%q) = %q, want %q", in, got, want)
		}
	}
	// Anything outside the two domains has no correct trash location, so writing
	// there must be refused rather than guessed at.
	for _, in := range []string{"", ".", "x.txt", "homes", "teams", "other/thing/x", "homes/../etc/passwd"} {
		if got, err := DomainRoot(in); err == nil {
			t.Errorf("DomainRoot(%q) = %q, want an error", in, got)
		}
	}
}

func TestWriteOutsideADomainIsRefused(t *testing.T) {
	fs, root := newFS(t)
	if _, err := fs.Write(context.Background(), "alice", "stray.txt", strings.NewReader("x"), 0o600); err == nil {
		t.Fatal("a path with no permission domain must be refused")
	}
	if _, err := os.Stat(filepath.Join(root, "stray.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Error("nothing should have been created")
	}
}

func TestReadDirCollectsEveryPage(t *testing.T) {
	fs, root := newFS(t)
	ctx := context.Background()

	const n = 3000
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("file-%05d-padded-out-so-the-listing-needs-several-frames", i)
		if err := os.WriteFile(filepath.Join(root, "homes/alice", name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ents, err := fs.ReadDir(ctx, "alice", "homes/alice", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != n {
		t.Fatalf("got %d entries, want %d — the resume loop dropped some", len(ents), n)
	}
	seen := map[string]bool{}
	for _, e := range ents {
		if seen[e.Name] {
			t.Fatalf("%q appeared twice", e.Name)
		}
		seen[e.Name] = true
		if e.Stat == nil {
			t.Fatalf("%q has no stat", e.Name)
		}
	}
}

func TestErrnoIsPassedThrough(t *testing.T) {
	fs, _ := newFS(t)
	_, err := fs.Open(context.Background(), "alice", "homes/alice/missing")
	var e *Errno
	if !errors.As(err, &e) {
		t.Fatalf("err = %v, want an *Errno", err)
	}
	// The distinction between absent and denied is the kernel's, and a caller
	// needs it to answer 404 rather than 403.
	if e.Err != unix.ENOENT {
		t.Errorf("errno = %v, want ENOENT", e.Err)
	}
	if !errors.Is(err, unix.ENOENT) {
		t.Error("errors.Is should reach the errno")
	}
}

func assertNoTempFiles(t *testing.T, root, dir string) {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(root, dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			t.Errorf("temp file left behind: %s/%s", dir, e.Name())
		}
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// The two access paths must produce identical modes, or "same data, same
// permission rules" is false exactly where users would notice: a file uploaded
// through the web that a teammate cannot edit, while the one they dragged into
// the SMB share is fine.
func TestModesMirrorTheSambaMasks(t *testing.T) {
	for p, want := range map[string]uint32{
		"homes/alice/x.txt":    0o600,
		"teams/design/x.txt":   0o660,
		"teams/design/a/b.txt": 0o660,
	} {
		got, err := CreateMode(p)
		if err != nil {
			t.Fatalf("CreateMode(%q): %v", p, err)
		}
		if got != want {
			t.Errorf("CreateMode(%q) = %04o, want %04o", p, got, want)
		}
	}
	for p, want := range map[string]uint32{
		"homes/alice/sub":  0o700,
		"teams/design/sub": 0o2770,
	} {
		got, err := DirMode(p)
		if err != nil {
			t.Fatalf("DirMode(%q): %v", p, err)
		}
		if got != want {
			t.Errorf("DirMode(%q) = %04o, want %04o", p, got, want)
		}
	}
	// A team directory without setgid would put files created inside it in the
	// creator's own group, and every teammate would be read-only on them.
	if m, _ := DirMode("teams/design/sub"); m&0o2000 == 0 {
		t.Error("a team directory must be setgid")
	}
	if _, err := CreateMode("stray.txt"); err == nil {
		t.Error("a path outside any domain has no defined mode and must be refused")
	}
}

func TestIsTempName(t *testing.T) {
	if !IsTempName(tmpPrefix + "abc") {
		t.Error("a partial upload must be recognised so listings can hide it")
	}
	if IsTempName("report.txt") || IsTempName(".trash") {
		t.Error("ordinary names must not be hidden")
	}
}

// The trash is a directory this package creates on its own, so it is the one
// place the domain's mode has to be applied by hand — and the only place it was
// forgotten. Created 0700 in a team folder it belongs to whoever overwrote
// something first, and every other member's next write fails at the link step
// with EACCES: the file untouched, the error opaque, and the cause a directory
// nobody thinks to look at. That is the exact failure the setgid layout exists
// to prevent, reintroduced one level down.
func TestTrashDirectoryModeFollowsTheDomain(t *testing.T) {
	fs, root := newFS(t)
	ctx := context.Background()

	for _, tt := range []struct {
		path string
		want os.FileMode
	}{
		{"teams/design/x.txt", os.ModeSetgid | 0o770},
		{"homes/alice/x.txt", 0o700},
	} {
		// Two writes: the second is what creates the trash.
		for i := 0; i < 2; i++ {
			if _, err := fs.Write(ctx, "alice", tt.path, strings.NewReader("v"), 0o660); err != nil {
				t.Fatal(err)
			}
		}
		domain, err := DomainRoot(tt.path)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(filepath.Join(root, domain, TrashDir))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode() &^ os.ModeDir; got != tt.want {
			t.Errorf("%s trash mode = %v, want %v", domain, got, tt.want)
		}
	}
}

// The trash directory is this package's bookkeeping on the way to a delete.
// Recording its creation would put a `.trash` entry above every first deletion
// in a folder, attributed to whoever happened to delete something first.
func TestTrashCreationIsNotRecorded(t *testing.T) {
	fs, _ := newFS(t)
	ctx := context.Background()

	var recorded []string
	fs.Record = func(_ context.Context, user, action, p, to string) {
		recorded = append(recorded, action+" "+p)
	}

	if _, err := fs.Write(ctx, "alice", "homes/alice/doc.txt", strings.NewReader("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fs.Remove(ctx, "alice", "homes/alice/doc.txt"); err != nil {
		t.Fatal(err)
	}

	for _, r := range recorded {
		if strings.Contains(r, TrashDir) {
			t.Errorf("the trash directory was recorded: %q (all: %v)", r, recorded)
		}
	}
	// The delete itself IS recorded, and as a delete rather than the rename it
	// physically is: what the person did was delete the file.
	want := map[string]bool{"write homes/alice/doc.txt": true, "delete homes/alice/doc.txt": true}
	for _, r := range recorded {
		delete(want, r)
	}
	if len(want) != 0 {
		t.Errorf("recorded = %v, missing %v", recorded, want)
	}
}

// The trash name has one-second resolution, and a plain rename replaces its
// destination without complaining. Together those meant that deleting two
// things with the same base name inside the same second destroyed the first
// copy, returned success, and told nobody.
//
// The whole design accepts last-write-wins on the grounds that the previous
// version is in the trash. That argument does not survive the trash losing a
// version, so this is the one case that has to be a test rather than a comment.
func TestTrashDoesNotOverwriteAnEarlierDeletion(t *testing.T) {
	fs, _ := newFS(t)
	ctx := context.Background()
	const dir = "homes/alice"

	for _, content := range []string{"first", "second"} {
		if _, err := fs.Write(ctx, "alice", dir+"/collide.txt", strings.NewReader(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := fs.Remove(ctx, "alice", dir+"/collide.txt"); err != nil {
			t.Fatal(err)
		}
	}

	ents, err := fs.ReadDir(ctx, "alice", dir+"/"+TrashDir, false)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, e := range ents {
		if strings.Contains(e.Name, "collide.txt") {
			found = append(found, e.Name)
		}
	}
	if len(found) != 2 {
		t.Fatalf("trash holds %v; both deleted versions must survive", found)
	}

	// And both are actually readable, with the contents they had.
	seen := map[string]bool{}
	for _, name := range found {
		f, err := fs.Open(ctx, "alice", dir+"/"+TrashDir+"/"+name)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		seen[string(b)] = true
	}
	if !seen["first"] || !seen["second"] {
		t.Errorf("trash contents = %v, want both versions", seen)
	}
}

// shareFS is newFS with one share in force: teams/design/proj is shared with
// ops and mounted at teams/ops/collab/proj. A mount cannot be made here
// unprivileged, so both ends are plain directories; what is checked is where
// the protocol PUTS things, which is what decides whether a rename would cross
// the mount boundary.
func shareFS(t *testing.T) (*FS, string) {
	t.Helper()
	fs, root := newFS(t)
	for _, d := range []string{"teams/design/proj", "teams/ops", "teams/ops/collab", "teams/ops/collab/proj"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fs.Shares = func(context.Context) []string {
		return []string{"teams/design/proj", "teams/ops/collab/proj"}
	}
	return fs, root
}

// A share is a mount; the team folder's trash is on the other side of it, and a
// rename into it would be EXDEV. So a share keeps its own trash, on both ends.
func TestShareKeepsItsTrashInsideItself(t *testing.T) {
	fs, root := shareFS(t)
	ctx := context.Background()

	for _, p := range []string{"teams/design/proj/a.txt", "teams/ops/collab/proj/b.txt"} {
		if _, err := fs.Write(ctx, "alice", p, strings.NewReader("1"), 0o660); err != nil {
			t.Fatal(err)
		}
		if _, err := fs.Write(ctx, "alice", p, strings.NewReader("2"), 0o660); err != nil {
			t.Fatal(err)
		}
		if err := fs.Remove(ctx, "alice", p); err != nil {
			t.Fatal(err)
		}
	}
	if got := trashOf(t, root, "teams/design/proj"); len(got) != 2 {
		t.Errorf("owner end trash = %v; want the overwritten and the deleted a.txt", got)
	}
	if got := trashOf(t, root, "teams/ops/collab/proj"); len(got) != 2 {
		t.Errorf("mount end trash = %v; want the overwritten and the deleted b.txt", got)
	}
	for _, d := range []string{"teams/design", "teams/ops"} {
		if got := trashOf(t, root, d); len(got) != 0 {
			t.Errorf("%s trash = %v; nothing from a share belongs there", d, got)
		}
	}
	// Outside the share the team folder is its own domain as before.
	if d, _ := fs.domainRoot(ctx, "teams/design/project/x"); d != "teams/design" {
		t.Errorf("a sibling sharing the prefix is in %q", d)
	}
}

// Moving into a shared folder would open a file to another team; moving out
// would take one away from them. Both are a change of access, which a rename
// must never be.
func TestMoveDoesNotCrossAShare(t *testing.T) {
	fs, root := shareFS(t)
	ctx := context.Background()
	for _, p := range []string{"teams/design/plan.txt", "teams/design/proj/run.txt"} {
		if err := os.WriteFile(filepath.Join(root, p), []byte("x"), 0o660); err != nil {
			t.Fatal(err)
		}
	}
	if err := fs.Move(ctx, "alice", "teams/design/plan.txt", "teams/design/proj/plan.txt"); !errors.Is(err, ErrCrossDomain) {
		t.Errorf("into a share: %v; want ErrCrossDomain", err)
	}
	if err := fs.Move(ctx, "alice", "teams/design/proj/run.txt", "teams/design/run.txt"); !errors.Is(err, ErrCrossDomain) {
		t.Errorf("out of a share: %v; want ErrCrossDomain", err)
	}
	if err := fs.Move(ctx, "alice", "teams/design/proj/run.txt", "teams/design/proj/run2.txt"); err != nil {
		t.Errorf("within a share: %v", err)
	}
}

// The share is declared by path and mounted at boot; its folder moving breaks
// the next mount, and deleting a folder that holds the mount point would take
// the mount into the trash with it.
func TestShareRootsCannotBeMovedOrDeleted(t *testing.T) {
	fs, _ := shareFS(t)
	ctx := context.Background()
	for _, p := range []string{
		"teams/design/proj",     // the shared folder
		"teams/ops/collab/proj", // the mount point
		"teams/ops/collab",      // a folder holding the mount point
		"teams/design/proj/",    // however it is spelled
	} {
		if err := fs.Remove(ctx, "alice", p); !errors.Is(err, ErrShareRoot) {
			t.Errorf("Remove(%q) = %v; want ErrShareRoot", p, err)
		}
		if err := fs.Move(ctx, "alice", p, path.Join(path.Dir(path.Clean(p)), "renamed")); !errors.Is(err, ErrShareRoot) {
			t.Errorf("Move(%q) = %v; want ErrShareRoot", p, err)
		}
	}
}

// EOPNOTSUPP has two readings, and this one is not a refusal: a filesystem that
// cannot store an ACL has a file without one.
func TestAFilesystemWithoutACLsHasNone(t *testing.T) {
	fs := &FS{Pool: doerFunc(func(context.Context, string, *wire.Request) (*wire.Response, *os.File, error) {
		return &wire.Response{Errno: uint32(unix.EOPNOTSUPP)}, nil, nil
	})}
	if has, err := fs.HasACL(context.Background(), "alice", "homes/alice/x.txt"); has || err != nil {
		t.Errorf("HasACL = %v, %v; want no ACL and no error", has, err)
	}
}
