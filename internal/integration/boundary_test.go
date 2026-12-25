//go:build integration

package integration

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// A link in the tree must not carry a chmod out of it. The target here is
// alice's own, so the kernel would allow the change: only the helper not
// following the link keeps it from happening. It also shows that changing a mode
// through /proc/self/fd works for a process that was dropped to an ordinary user.
func TestChmodDoesNotLeaveTheRootThroughALink(t *testing.T) {
	setupWorld(t)

	// Not under t.TempDir(): alice has to be able to reach the target, or the
	// refusal would be about permission rather than about the link.
	target := "/srv/alice-outside.txt"
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(target) })
	if err := os.Chown(target, aliceUID, aliceGID); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dataRoot, "homes", "alice", "way-out")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(link) })

	alice := spawn(t, aliceUID, aliceGID, []uint32{aliceGID, teamGID})
	resp, _ := do(t, alice, &wire.Request{Op: wire.OpChmod, Path: "homes/alice/way-out", Mode: 0o666})
	if resp.Errno != uint32(unix.EOPNOTSUPP) {
		t.Errorf("errno = %v, want EOPNOTSUPP", unix.Errno(resp.Errno))
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode() != 0o600 {
		t.Errorf("the file outside the root is now %v; it must keep 0600", fi.Mode())
	}

	// A file of hers that is not a link still changes, one she cannot read
	// included, so the refusal above is about the link.
	own := filepath.Join(dataRoot, "homes", "alice", "locked.txt")
	if err := os.WriteFile(own, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(own) })
	if err := os.Chown(own, aliceUID, aliceGID); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(own, 0); err != nil {
		t.Fatal(err)
	}
	resp, _ = do(t, alice, &wire.Request{Op: wire.OpChmod, Path: "homes/alice/locked.txt", Mode: 0o640})
	if !resp.OK() {
		t.Fatalf("alice cannot chmod her own file: %v", unix.Errno(resp.Errno))
	}
	if fi, err = os.Stat(own); err != nil {
		t.Fatal(err)
	}
	if fi.Mode() != 0o640 {
		t.Errorf("mode = %v, want 0640", fi.Mode())
	}
}

// Someone with a shell can leave a FIFO in a team folder. Opening it must not
// keep a teammate's helper: the request is refused at once, and the helper still
// exits when it is told to rather than being held by the open.
func TestAFIFODoesNotHoldTheHelper(t *testing.T) {
	setupWorld(t)

	fifo := filepath.Join(dataRoot, "teams", "team-a", "pipe")
	if err := unix.Mkfifo(fifo, 0o660); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(fifo) })
	if err := os.Chown(fifo, bobUID, teamGID); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fifo, 0o660); err != nil {
		t.Fatal(err)
	}

	alice := spawn(t, aliceUID, aliceGID, []uint32{aliceGID, teamGID})
	for _, req := range []*wire.Request{
		{Op: wire.OpOpen, Path: "teams/team-a/pipe", Flags: unix.O_RDONLY},
		{Op: wire.OpGetXattr, Path: "teams/team-a/pipe", Name: "system.posix_acl_access"},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		resp, f, err := alice.Do(ctx, req)
		cancel()
		if f != nil {
			f.Close()
		}
		if err != nil {
			t.Errorf("%s: %v", req.Op, err)
			continue
		}
		if resp.Errno != uint32(unix.EOPNOTSUPP) {
			t.Errorf("%s: errno = %v, want EOPNOTSUPP", req.Op, unix.Errno(resp.Errno))
		}
	}

	stopped := make(chan error, 1)
	go func() { stopped <- alice.Stop() }()
	select {
	case err := <-stopped:
		// An error here is the helper having been killed for not exiting.
		if err != nil {
			t.Errorf("stop: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("the helper did not stop")
	}
}
