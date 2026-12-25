package helperpool

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/helper"
	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// newPair runs a helper over a socketpair in this process and returns a client
// for the other end.
//
// This exercises the real protocol, the real openat2 resolution and real fd
// passing; what it cannot exercise is the privilege drop, since the helper is
// running as whoever runs `go test`. The uid separation is covered by the
// container test — see internal/integration.
//
// Note that helper.New sets umask(0) process-wide, which is what makes the mode
// assertions below meaningful. It is harmless here and correct in production,
// where the helper is its own process.
func newPair(t *testing.T, root string) *Client {
	t.Helper()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	helperEnd := os.NewFile(uintptr(fds[0]), "helper")
	clientEnd := os.NewFile(uintptr(fds[1]), "client")

	h, err := helper.New(root, helperEnd)
	helperEnd.Close() // net.FileConn dup'd it
	if err != nil {
		t.Fatalf("helper.New: %v", err)
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = h.Serve() }()

	conn, err := net.FileConn(clientEnd)
	clientEnd.Close()
	if err != nil {
		t.Fatalf("FileConn: %v", err)
	}
	c := NewClient(conn.(*net.UnixConn))
	t.Cleanup(func() {
		c.Close()
		h.Close()
		<-served
	})
	return c
}

func do(t *testing.T, c *Client, req *wire.Request) (*wire.Response, *os.File) {
	t.Helper()
	resp, f, err := c.Do(context.Background(), req)
	if err != nil {
		t.Fatalf("Do(%s %q): %v", req.Op, req.Path, err)
	}
	return resp, f
}

// doSoon is do for a request that must not block: the helper's goroutine would
// stay behind for good, so the test fails rather than waiting on it.
func doSoon(t *testing.T, c *Client, req *wire.Request) (*wire.Response, *os.File) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, f, err := c.Do(ctx, req)
	if err != nil {
		t.Fatalf("Do(%s %q): %v", req.Op, req.Path, err)
	}
	return resp, f
}

func mustOK(t *testing.T, resp *wire.Response, what string) {
	t.Helper()
	if !resp.OK() {
		t.Fatalf("%s: errno %d (%v)", what, resp.Errno, unix.Errno(resp.Errno))
	}
}

func TestOpenReadWrite(t *testing.T) {
	root := t.TempDir()
	c := newPair(t, root)

	// Create with an explicit mode. umask is not consulted, so the mode is exact.
	resp, f := do(t, c, &wire.Request{
		Op:    wire.OpOpen,
		Path:  "hello.txt",
		Flags: unix.O_CREAT | unix.O_WRONLY,
		Mode:  0o640,
	})
	mustOK(t, resp, "create")
	if f == nil {
		t.Fatal("create returned no descriptor")
	}
	if _, err := f.WriteString("well hello"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	fi, err := os.Stat(filepath.Join(root, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Errorf("mode = %04o, want 0640 — the requested mode must not be filtered by a umask", fi.Mode().Perm())
	}

	resp, f = do(t, c, &wire.Request{Op: wire.OpOpen, Path: "hello.txt", Flags: unix.O_RDONLY})
	mustOK(t, resp, "open")
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "well hello" {
		t.Errorf("read %q", got)
	}
}

// Nothing in the helper inspects a path string. These all have to be refused by
// the kernel, via RESOLVE_BENEATH — which is the point of not writing the checks
// by hand, since each of these is a different way to be wrong about what a path
// means.
func TestEscapesAreRefused(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A symlink pointing straight out of the root.
	if err := os.Symlink("/etc", filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	// ...and one that climbs out with "..".
	if err := os.Symlink("../../..", filepath.Join(root, "climb")); err != nil {
		t.Fatal(err)
	}
	c := newPair(t, root)

	for _, path := range []string{
		"../etc/passwd",
		"sub/../../etc/passwd",
		"/etc/passwd",
		"escape/passwd",
		"climb/etc/passwd",
		"..",
	} {
		t.Run(path, func(t *testing.T) {
			resp, f := do(t, c, &wire.Request{Op: wire.OpOpen, Path: path, Flags: unix.O_RDONLY})
			if f != nil {
				f.Close()
			}
			if resp.OK() {
				t.Fatalf("%q was opened; it must not resolve outside the root", path)
			}
		})
	}
}

// The namespace calls do not honour openat2's resolve flags, so the escape has
// to be stopped by resolving the parent and passing a single component. A
// destination that climbs out must fail on the same terms as a read would.
func TestNamespaceOpsCannotEscape(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "src"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := newPair(t, root)

	for _, tt := range []struct {
		name string
		req  *wire.Request
	}{
		{"rename out", &wire.Request{Op: wire.OpRename, Path: "src", Path2: "../escaped"}},
		{"rename from out", &wire.Request{Op: wire.OpRename, Path: "../../etc/hosts", Path2: "stolen"}},
		{"link out", &wire.Request{Op: wire.OpLink, Path: "src", Path2: "../escaped"}},
		{"mkdir out", &wire.Request{Op: wire.OpMkdir, Path: "../escaped", Mode: 0o755}},
		{"unlink out", &wire.Request{Op: wire.OpUnlink, Path: "../something"}},
		{"mkdir dotdot", &wire.Request{Op: wire.OpMkdir, Path: "..", Mode: 0o755}},
		{"mkdir dot", &wire.Request{Op: wire.OpMkdir, Path: ".", Mode: 0o755}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp, f := do(t, c, tt.req)
			if f != nil {
				f.Close()
			}
			if resp.OK() {
				t.Fatalf("%s succeeded; it must not reach outside the root", tt.name)
			}
		})
	}
}

// mkdir(2) masks its mode down to 0777, so setgid never survives the syscall
// and normally arrives only by inheritance from the parent. A team directory is
// defined by that bit — without it, files created inside take the creator's own
// group and every teammate silently gets read-only — so the helper has to put it
// back explicitly. This asserts the whole requested mode, including the bits the
// syscall drops.
func TestMkdirModeIncludesSetgid(t *testing.T) {
	root := t.TempDir()
	c := newPair(t, root)

	resp, _ := do(t, c, &wire.Request{Op: wire.OpMkdir, Path: "team", Mode: 0o2770})
	mustOK(t, resp, "mkdir")

	fi, err := os.Stat(filepath.Join(root, "team"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o770 {
		t.Errorf("perm = %04o, want 0770", perm)
	}
	if fi.Mode()&os.ModeSetgid == 0 {
		t.Error("setgid bit was lost — mkdir(2) drops it, so it has to be set afterwards")
	}

	// A plain directory must not pick up bits nobody asked for.
	resp, _ = do(t, c, &wire.Request{Op: wire.OpMkdir, Path: "plain", Mode: 0o700})
	mustOK(t, resp, "mkdir plain")
	fi, err = os.Stat(filepath.Join(root, "plain"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode() != os.ModeDir|0o700 {
		t.Errorf("mode = %v, want drwx------", fi.Mode())
	}
}

// chmod acts on the file the name stands for, whatever its mode is now. A file
// its owner cannot read is the one a chmod is most likely to be for, so the
// helper must not need to open it for reading to change it.
func TestChmodChangesFilesTheirOwnerCannotRead(t *testing.T) {
	root := t.TempDir()
	c := newPair(t, root)

	for _, from := range []os.FileMode{0o644, 0o200, 0o000} {
		t.Run(fmt.Sprintf("%04o", from), func(t *testing.T) {
			name := fmt.Sprintf("f%04o", from)
			path := filepath.Join(root, name)
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, from); err != nil {
				t.Fatal(err)
			}

			resp, _ := do(t, c, &wire.Request{Op: wire.OpChmod, Path: name, Mode: 0o640})
			mustOK(t, resp, "chmod")
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode() != 0o640 {
				t.Errorf("mode = %v, want 0640", fi.Mode())
			}
		})
	}
}

// chmod(2) follows a link in the last component, and that is the one component
// resolving the parent beneath the root says nothing about. A link has no mode
// of its own, so there is nothing to change: not the target outside the root,
// and not one inside it either, which the caller did not name.
func TestChmodDoesNotFollowALink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	c := newPair(t, root)

	for name, target := range map[string]string{
		"outside the root": filepath.Join(outside, "target"),
		"inside the root":  filepath.Join(root, "target"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(root, "link")
			// Relative, because an absolute one is refused by the root even when
			// what it names is inside.
			rel, err := filepath.Rel(root, target)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(rel, link); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(link)

			resp, _ := do(t, c, &wire.Request{Op: wire.OpChmod, Path: "link", Mode: 0o666})
			if resp.Errno != uint32(unix.EOPNOTSUPP) {
				t.Errorf("errno = %v, want EOPNOTSUPP", unix.Errno(resp.Errno))
			}
			fi, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode() != 0o600 {
				t.Errorf("the link's target is now %v; it must keep 0600", fi.Mode())
			}
		})
	}
}

// Opening the target to chmod it must not widen what can be named: the root
// itself, and a name that ends in a slash, are refused as they are for every
// other operation that acts on a name. The slash matters most, since it makes
// the kernel follow a link that O_NOFOLLOW would otherwise stop at.
func TestChmodRefusesWhatIsNotAName(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dir", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	c := newPair(t, root)

	for _, path := range []string{"", ".", "..", "dir/..", "link/"} {
		t.Run(path, func(t *testing.T) {
			resp, _ := do(t, c, &wire.Request{Op: wire.OpChmod, Path: path, Mode: 0o777})
			if resp.Errno != uint32(unix.EINVAL) {
				t.Errorf("errno = %v, want EINVAL", unix.Errno(resp.Errno))
			}
		})
	}
}

// Opening a FIFO waits for the other end, which may never come, and no operation
// here has a use for one. Neither has it for a socket or a device. The answer
// has to be a refusal, promptly, whichever way the file is opened.
func TestSpecialFilesAreRefusedWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(root, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c := newPair(t, root)
	// Cleanups run last first. Without this a regression would fail the test and
	// then hang it, waiting for a helper that is still stuck in the open: holding
	// both ends lets go of it.
	t.Cleanup(func() {
		if fd, err := unix.Open(fifo, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0); err == nil {
			time.Sleep(50 * time.Millisecond)
			unix.Close(fd)
		}
	})

	for _, tt := range []struct {
		name string
		req  *wire.Request
	}{
		{"open for reading", &wire.Request{Op: wire.OpOpen, Path: "fifo", Flags: unix.O_RDONLY}},
		{"open for writing", &wire.Request{Op: wire.OpOpen, Path: "fifo", Flags: unix.O_WRONLY}},
		{"get xattr", &wire.Request{Op: wire.OpGetXattr, Path: "fifo", Name: "user.x"}},
		{"set xattr", &wire.Request{Op: wire.OpSetXattr, Path: "fifo", Name: "user.x", Value: []byte("v")}},
		{"open a socket", &wire.Request{Op: wire.OpOpen, Path: "sock", Flags: unix.O_RDONLY}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp, f := doSoon(t, c, tt.req)
			if f != nil {
				f.Close()
				t.Error("a descriptor was handed out")
			}
			if resp.Errno != uint32(unix.EOPNOTSUPP) {
				t.Errorf("errno = %v, want EOPNOTSUPP", unix.Errno(resp.Errno))
			}
		})
	}
}

// How the helper opens a file is its own business. What the server is handed has
// to be the plain blocking descriptor it asked for, with its other flags intact.
func TestOpenedDescriptorsAreBlocking(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	c := newPair(t, root)

	for _, tt := range []struct {
		path  string
		flags uint32
	}{
		{"file", unix.O_RDONLY},
		{"file", unix.O_WRONLY | unix.O_APPEND},
		{"dir", unix.O_RDONLY | unix.O_DIRECTORY},
		{"new", unix.O_CREAT | unix.O_EXCL | unix.O_WRONLY},
	} {
		t.Run(tt.path, func(t *testing.T) {
			req := &wire.Request{Op: wire.OpOpen, Path: tt.path, Flags: tt.flags}
			if tt.flags&unix.O_CREAT != 0 {
				req.Mode = 0o600 // openat2 refuses a mode that would go unused
			}
			resp, f := doSoon(t, c, req)
			mustOK(t, resp, "open")
			defer f.Close()

			// Through SyscallConn: Fd would itself put the descriptor in blocking
			// mode, and hide what is being asked.
			rc, err := f.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			var got int
			var gerr error
			if err := rc.Control(func(fd uintptr) { got, gerr = unix.FcntlInt(fd, unix.F_GETFL, 0) }); err != nil {
				t.Fatal(err)
			}
			if gerr != nil {
				t.Fatal(gerr)
			}
			if got&unix.O_NONBLOCK != 0 {
				t.Error("the descriptor is non-blocking")
			}
			if want := int(tt.flags & unix.O_APPEND); got&unix.O_APPEND != want {
				t.Errorf("O_APPEND = %#x, want %#x", got&unix.O_APPEND, want)
			}
		})
	}
}

// Samba and the kernel's NFS server share this tree and may hold a lease on a
// file. An ordinary open waits while the holder gives it up; a non-blocking one
// fails with EAGAIN, which must not become the answer to a request that only had
// to wait a moment.
func TestOpenWaitsForALeaseToBeGivenUp(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "file")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := newPair(t, root)

	holder, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(holder)
	if _, err := unix.FcntlInt(uintptr(holder), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
		t.Skipf("no leases on this filesystem: %v", err)
	}
	go func() {
		// The lease reads as F_UNLCK once somebody's open has asked for it back.
		for i := 0; i < 1000; i++ {
			if l, err := unix.FcntlInt(uintptr(holder), unix.F_GETLEASE, 0); err != nil || l == unix.F_UNLCK {
				break
			}
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = unix.FcntlInt(uintptr(holder), unix.F_SETLEASE, unix.F_UNLCK)
	}()

	resp, f := doSoon(t, c, &wire.Request{Op: wire.OpOpen, Path: "file", Flags: unix.O_WRONLY})
	mustOK(t, resp, "open a leased file")
	f.Close()
}

// The write protocol from the design doc: temp file, then link the old inode
// into the trash, then ONE rename. The point of the link is that the target
// never stops existing — the two-rename version has a window where a reader
// gets ENOENT.
func TestWriteProtocolLeavesNoWindow(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "report.txt"), []byte("v1"), 0o660); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".trash"), 0o700); err != nil {
		t.Fatal(err)
	}
	c := newPair(t, root)

	resp, f := do(t, c, &wire.Request{
		Op: wire.OpOpen, Path: ".upload-tmp",
		Flags: unix.O_CREAT | unix.O_WRONLY | unix.O_EXCL, Mode: 0o660,
	})
	mustOK(t, resp, "create temp")
	if _, err := f.WriteString("v2"); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	resp, _ = do(t, c, &wire.Request{Op: wire.OpLink, Path: "report.txt", Path2: ".trash/report.txt"})
	mustOK(t, resp, "link to trash")

	// The target is still there, and still the old content, between the two steps.
	if b, err := os.ReadFile(filepath.Join(root, "report.txt")); err != nil || string(b) != "v1" {
		t.Fatalf("target must remain readable and unchanged between link and rename: %q %v", b, err)
	}

	resp, _ = do(t, c, &wire.Request{Op: wire.OpRename, Path: ".upload-tmp", Path2: "report.txt"})
	mustOK(t, resp, "rename into place")

	if b, _ := os.ReadFile(filepath.Join(root, "report.txt")); string(b) != "v2" {
		t.Errorf("target = %q, want v2", b)
	}
	if b, _ := os.ReadFile(filepath.Join(root, ".trash/report.txt")); string(b) != "v1" {
		t.Errorf("trash = %q, want the overwritten v1", b)
	}
}

func TestRenameNoReplace(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(root, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := newPair(t, root)

	resp, _ := do(t, c, &wire.Request{
		Op: wire.OpRename, Path: "a", Path2: "b", Flags: unix.RENAME_NOREPLACE,
	})
	if resp.OK() {
		t.Fatal("RENAME_NOREPLACE must refuse to clobber an existing name")
	}
	if resp.Errno != uint32(unix.EEXIST) {
		t.Errorf("errno = %v, want EEXIST", unix.Errno(resp.Errno))
	}
	if b, _ := os.ReadFile(filepath.Join(root, "b")); string(b) != "b" {
		t.Errorf("b was clobbered: %q", b)
	}
}

func TestStatAndReadDir(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	c := newPair(t, root)

	resp, _ := do(t, c, &wire.Request{Op: wire.OpStat, Path: "file"})
	mustOK(t, resp, "stat")
	if resp.Stat == nil || resp.Stat.Size != 5 {
		t.Fatalf("stat = %#v, want size 5", resp.Stat)
	}

	resp, _ = do(t, c, &wire.Request{Op: wire.OpReadDir, Path: ".", Flags: wire.FlagWithStat})
	mustOK(t, resp, "readdir")
	if resp.Has&wire.HasEntries == 0 {
		t.Fatal("a listing must set HasEntries even to say it is empty")
	}

	byName := map[string]wire.DirEntry{}
	for _, e := range resp.Entries {
		byName[e.Name] = e
	}
	if len(byName) != 3 {
		t.Fatalf("entries = %v, want file/dir/dangling", byName)
	}
	if e := byName["file"]; e.Type != unix.DT_REG || e.Stat == nil || e.Stat.Size != 5 {
		t.Errorf("file entry = %#v", e)
	}
	if e := byName["dir"]; e.Type != unix.DT_DIR {
		t.Errorf("dir entry type = %d, want DT_DIR", e.Type)
	}
	// A dangling symlink must still appear, with its own stat rather than the
	// missing target's — following it would drop the row entirely.
	if e := byName["dangling"]; e.Type != unix.DT_LNK || e.Stat == nil {
		t.Errorf("dangling symlink entry = %#v; it must be listed with its own stat", e)
	}

	// Entries come back sorted, which is what makes the resume cursor work.
	for i := 1; i < len(resp.Entries); i++ {
		if resp.Entries[i-1].Name >= resp.Entries[i].Name {
			t.Fatalf("entries are not sorted: %v", resp.Entries)
		}
	}
}

// A truncated listing must resume from the last name returned and cover every
// entry exactly once.
func TestReadDirResume(t *testing.T) {
	root := t.TempDir()
	const n = 4000
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("entry-%06d-with-a-fairly-long-name-to-fill-the-frame", i)
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := newPair(t, root)

	seen := map[string]bool{}
	cursor := ""
	for rounds := 0; ; rounds++ {
		if rounds > 100 {
			t.Fatal("listing did not terminate")
		}
		resp, _ := do(t, c, &wire.Request{
			Op: wire.OpReadDir, Path: ".", Flags: wire.FlagWithStat, Name: cursor,
		})
		mustOK(t, resp, "readdir")
		if len(resp.Entries) == 0 && resp.Has&wire.HasMore != 0 {
			t.Fatal("a page with no entries must not claim there is more")
		}
		for _, e := range resp.Entries {
			if seen[e.Name] {
				t.Fatalf("%q was returned twice", e.Name)
			}
			seen[e.Name] = true
		}
		if resp.Has&wire.HasMore == 0 {
			break
		}
		if len(resp.Entries) == 0 {
			t.Fatal("no progress")
		}
		cursor = resp.Entries[len(resp.Entries)-1].Name
	}
	if len(seen) != n {
		t.Errorf("saw %d entries, want %d", len(seen), n)
	}
}

// Replies carry an id and may come back in any order, so a slow request must not
// hold up the ones behind it. With one helper per user there is nothing else to
// route around a stall.
func TestConcurrentRequestsAreMultiplexed(t *testing.T) {
	root := t.TempDir()
	const n = 200
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("f%03d", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := newPair(t, root)

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("f%03d", i)
			resp, f, err := c.Do(context.Background(), &wire.Request{
				Op: wire.OpOpen, Path: name, Flags: unix.O_RDONLY,
			})
			if err != nil {
				errs <- err
				return
			}
			if !resp.OK() {
				errs <- fmt.Errorf("%s: errno %v", name, unix.Errno(resp.Errno))
				return
			}
			defer f.Close()
			got, err := io.ReadAll(f)
			if err != nil {
				errs <- err
				return
			}
			// The wrong descriptor coming back would show up here as content from
			// another request — the failure a mismatched id would produce.
			if string(got) != name {
				errs <- fmt.Errorf("%s: got %q", name, got)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestUnknownPathReportsENOENT(t *testing.T) {
	c := newPair(t, t.TempDir())
	resp, f := do(t, c, &wire.Request{Op: wire.OpOpen, Path: "nope", Flags: unix.O_RDONLY})
	if f != nil {
		f.Close()
	}
	// The kernel's verdict is passed through untranslated; the server needs to be
	// able to tell absent from denied.
	if resp.Errno != uint32(unix.ENOENT) {
		t.Errorf("errno = %v, want ENOENT", unix.Errno(resp.Errno))
	}
}
