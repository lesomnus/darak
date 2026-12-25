package helperpool

import (
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Closing the socket only asks a helper to exit. One that is stuck in the kernel
// never gets around to it, and waiting for it without a limit would keep the
// process, and the goroutine that waits, for as long as the server runs.
func TestStopKillsAHelperThatDoesNotExit(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	childEnd := os.NewFile(uintptr(fds[0]), "child")
	parentEnd := os.NewFile(uintptr(fds[1]), "parent")
	defer childEnd.Close()
	conn, err := net.FileConn(parentEnd)
	parentEnd.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Any process that never looks at the socket will do. Spawn itself needs root
	// to drop privileges, so the process is started here.
	cmd := exec.Command("sleep", "60")
	cmd.ExtraFiles = []*os.File{childEnd}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	h := &Helper{Client: NewClient(conn.(*net.UnixConn)), cmd: cmd}

	stopped := make(chan error, 1)
	go func() { stopped <- h.Stop() }()
	select {
	case err := <-stopped:
		if err == nil {
			t.Error("Stop reported a clean exit for a helper that had to be killed")
		}
	case <-time.After(stopTimeout + 5*time.Second):
		t.Fatal("Stop is still waiting for a helper that does not exit")
	}
	if cmd.ProcessState == nil {
		t.Error("the helper process was not reaped")
	}
}
