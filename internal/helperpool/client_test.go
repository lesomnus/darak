package helperpool

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// newPeer returns a client and the bare other end of its socket, for tests that
// decide themselves when a reply comes.
func newPeer(t *testing.T) (*Client, *net.UnixConn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	var conns [2]*net.UnixConn
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "socket")
		conn, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = conn.(*net.UnixConn)
	}
	c := NewClient(conns[0])
	t.Cleanup(func() { c.Close(); conns[1].Close() })
	return c, conns[1]
}

// answerWithFile reads one request and returns a function that answers it with a
// descriptor. The descriptor is the write end of a pipe whose read end is
// returned: it reads EOF once nobody holds the other any more, which is how a
// test sees that the client closed what it was sent.
func answerWithFile(t *testing.T, peer *net.UnixConn) (r *os.File, answer func()) {
	t.Helper()
	buf := make([]byte, wire.MaxFrame)
	n, _, _, _, err := peer.ReadMsgUnix(buf, nil)
	if err != nil {
		t.Fatal(err)
	}
	req, err := wire.UnmarshalRequest(buf[:n])
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	return r, func() {
		t.Helper()
		frame, err := (&wire.Response{ID: req.ID, Has: wire.HasFD}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := peer.WriteMsgUnix(frame, unix.UnixRights(int(w.Fd())), nil); err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
}

func wantClosed(t *testing.T, r *os.File) {
	t.Helper()
	if err := r.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("the descriptor of an abandoned request is still open (read: %v)", err)
	}
}

func pendingLen(c *Client) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending)
}

// Nobody is left to close a descriptor that arrives after the caller has gone,
// so the client does. The request must not leave its entry behind either: the
// helper may never answer it.
func TestAReplyAfterTheCallerLeftIsClosed(t *testing.T) {
	c, peer := newPeer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gone := make(chan error, 1)
	go func() {
		_, _, err := c.Do(ctx, &wire.Request{Op: wire.OpOpen, Path: "f"})
		gone <- err
	}()
	r, answer := answerWithFile(t, peer)
	cancel()
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Do = %v, want context.Canceled", err)
	}
	if n := pendingLen(c); n != 0 {
		t.Errorf("%d requests are still pending after the only caller left", n)
	}

	answer()
	wantClosed(t, r)
}

// lateCtx is cancelled, but does not say so until ready returns. Do asks for
// Done as it starts to wait, so this puts whatever ready waits for before that.
type lateCtx struct {
	context.Context
	ready func()
}

func (c lateCtx) Done() <-chan struct{} {
	c.ready()
	return c.Context.Done()
}

// The reply may also have been delivered by the time the caller gives up. With
// both to choose from, select picks either: a caller that gets the reply owns
// the descriptor, and one that gets the cancellation must not leave it behind.
func TestAReplyDeliveredAsTheCallerLeavesIsClosed(t *testing.T) {
	c, peer := newPeer(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	abandoned := 0
	// The choice is random, so this repeats until it has gone the way in question
	// often enough. Missing it 200 times over does not happen.
	for i := 0; i < 200 && abandoned < 10; i++ {
		var r *os.File
		ctx := lateCtx{cancelled, func() {
			var answer func()
			r, answer = answerWithFile(t, peer)
			answer()
			for pendingLen(c) != 0 { // until readLoop has taken it
				time.Sleep(100 * time.Microsecond)
			}
		}}
		_, f, err := c.Do(ctx, &wire.Request{Op: wire.OpOpen, Path: "f"})
		if err == nil {
			f.Close()
		} else {
			abandoned++
		}
		wantClosed(t, r)
	}
	if abandoned == 0 {
		t.Fatal("no request was abandoned, so nothing was tested")
	}
	if n := pendingLen(c); n != 0 {
		t.Errorf("%d requests are still pending", n)
	}
}
