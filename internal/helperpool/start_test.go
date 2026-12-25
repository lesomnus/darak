package helperpool

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/wire"
)

// startGate holds starts where the pool has let go of its lock for them, so a
// test can do something exactly there.
type startGate struct {
	begun   chan Spec     // a start has begun, and is held
	proceed chan error    // lets one held start go on, or fail with what is sent
	waiting chan struct{} // something is about to wait for a start
	closed  chan struct{} // the test is over
}

// holdStarts has every start of a helper with uid wait to be let go. Others go
// straight through to sp.
func holdStarts(t *testing.T, p *Pool, sp *fakeSpawner, uid uint32) *startGate {
	t.Helper()
	g := &startGate{
		begun:   make(chan Spec, 16),
		proceed: make(chan error),
		waiting: make(chan struct{}, 16),
		closed:  make(chan struct{}),
	}
	p.cfg.spawn = func(spec Spec) (*Helper, error) {
		if spec.Creds.UID == uid {
			g.begun <- spec
			select {
			case err := <-g.proceed:
				if err != nil {
					return nil, err
				}
			case <-g.closed:
				return nil, errors.New("the test is over")
			}
		}
		return sp.spawn(spec)
	}
	p.cfg.waiting = func() { g.waiting <- struct{}{} }
	// Before the pool is closed, which waits for a start that is held.
	t.Cleanup(func() { close(g.closed) })
	return g
}

// within receives from c. The limit is only there so that a pool that never gets
// there fails the test instead of hanging it.
func within[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out: %s", what)
		panic("unreachable")
	}
}

// send lets one held start go on.
func (g *startGate) send(t *testing.T, err error) {
	t.Helper()
	select {
	case g.proceed <- err:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out: no start is held")
	}
}

// goDo runs a request as user and delivers how it ended.
func goDo(ctx context.Context, p *Pool, user string) <-chan error {
	done := make(chan error, 1)
	go func() {
		resp, _, err := p.Do(ctx, user, &wire.Request{Op: wire.OpStat, Path: "."})
		if err == nil && !resp.OK() {
			err = errors.New("refused by the helper")
		}
		done <- err
	}()
	return done
}

func (p *Pool) credsOf(user string) Creds {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.helpers[user]; ok {
		return e.helper.Creds()
	}
	return Creds{}
}

// Starting a process takes as long as the host makes it, and none of the others
// has anything to do with it: they take a helper, give it back, start their own
// and are evicted as if nothing was going on.
func TestAStartHoldsUpNobodyElse(t *testing.T) {
	p, sp, _ := newPool(t, Config{})
	statDot(t, p, "bob")
	busy, err := p.acquire(t.Context(), "bob")
	if err != nil {
		t.Fatal(err)
	}
	g := holdStarts(t, p, sp, 3001)
	alice := goDo(t.Context(), p, "alice")
	within(t, g.begun, "alice's helper is not being started")

	if err := within(t, goDo(t.Context(), p, "bob"), "bob's request waits for alice's helper"); err != nil {
		t.Errorf("bob: %v", err)
	}
	if err := within(t, goDo(t.Context(), p, "carol"), "carol's helper waits for alice's to start"); err != nil {
		t.Errorf("carol: %v", err)
	}
	others := make(chan int, 1)
	go func() {
		p.release(busy)
		p.Evict("bob")
		p.Reap()
		others <- p.Len()
	}()
	if n := within(t, others, "releasing, evicting and reaping wait for alice's helper"); n != 1 {
		t.Errorf("Len = %d, want 1: carol's, and not the one that is not there yet", n)
	}

	g.send(t, nil)
	if err := within(t, alice, "alice's request does not end"); err != nil {
		t.Errorf("alice: %v", err)
	}
}

// A second request that finds no helper must not make a second one, whether it
// comes when the start is already going on or had its own lookup under way.
func TestTwoRequestsOfOneUserMakeOneStart(t *testing.T) {
	for name, lookups := range map[string]int{
		"the second comes during the start": 1,
		"both had looked up":                2,
	} {
		t.Run(name, func(t *testing.T) {
			p, sp, res := newPool(t, Config{CredsTTL: time.Hour})
			g := holdStarts(t, p, sp, 3001)

			var first, second <-chan error
			if lookups == 2 {
				// Neither gets its answer before both have asked.
				asked, answer := make(chan struct{}, 2), make(chan struct{})
				p.cfg.Resolver = resolverFunc(func(ctx context.Context, user string) (Creds, error) {
					asked <- struct{}{}
					<-answer
					return res.Resolve(ctx, user)
				})
				first, second = goDo(t.Context(), p, "alice"), goDo(t.Context(), p, "alice")
				within(t, asked, "nobody looks alice up")
				within(t, asked, "only one request looks alice up")
				close(answer)
				within(t, g.begun, "no helper is being started")
			} else {
				first = goDo(t.Context(), p, "alice")
				within(t, g.begun, "no helper is being started")
				second = goDo(t.Context(), p, "alice")
			}
			within(t, g.waiting, "the second request does not wait for the start")

			g.send(t, nil)
			for _, c := range []<-chan error{first, second} {
				if err := within(t, c, "a request does not end"); err != nil {
					t.Error(err)
				}
			}
			if sp.count() != 1 {
				t.Errorf("started %d helpers for one user, want 1", sp.count())
			}
			if res.calls != lookups {
				t.Errorf("looked up %d times, want %d", res.calls, lookups)
			}
		})
	}
}

// Two lookups that ran at once may disagree. The one that comes back during the
// start is not lost: the helper is held against it, like any that is running.
func TestALookupThatComesBackDuringAStartIsHeldAgainstTheHelper(t *testing.T) {
	p, sp, _ := newPool(t, Config{CredsTTL: time.Hour})
	g := holdStarts(t, p, sp, 3001)
	asked := make(chan struct{}, 2)
	answers := make(chan Creds)
	p.cfg.Resolver = resolverFunc(func(context.Context, string) (Creds, error) {
		asked <- struct{}{}
		return <-answers, nil
	})
	first, second := goDo(t.Context(), p, "alice"), goDo(t.Context(), p, "alice")
	within(t, asked, "nobody looks alice up")
	within(t, asked, "only one request looks alice up")

	answers <- Creds{UID: 3001, GID: 3001, Groups: []uint32{3001, 10001}}
	within(t, g.begun, "no helper is being started")
	fewer := Creds{UID: 3001, GID: 3001, Groups: []uint32{3001}}
	answers <- fewer
	within(t, g.waiting, "the second request does not wait for the start")
	g.send(t, nil)

	if spec := within(t, g.begun, "the helper was not replaced"); !spec.Creds.SameGroups(fewer) {
		t.Errorf("the replacement is started with groups %v, want %v", spec.Creds.Groups, fewer.Groups)
	}
	g.send(t, nil)
	for _, c := range []<-chan error{first, second} {
		if err := within(t, c, "a request does not end"); err != nil {
			t.Error(err)
		}
	}
	if got := p.credsOf("alice"); !got.SameGroups(fewer) {
		t.Errorf("the helper holds groups %v, want %v", got.Groups, fewer.Groups)
	}
	waitStopped(t, sp, 0, "the replaced helper is still running")
}

// A helper that is being started has the groups it will keep for its whole life.
// An eviction then is as much about it as about one that runs: it must not serve
// anybody, neither who started it nor who waits for it.
func TestEvictDuringAStartDiscardsTheHelper(t *testing.T) {
	p, sp, res := newPool(t, Config{CredsTTL: time.Hour})
	g := holdStarts(t, p, sp, 3001)
	first := goDo(t.Context(), p, "alice")
	within(t, g.begun, "no helper is being started")
	second := goDo(t.Context(), p, "alice")
	within(t, g.waiting, "the second request does not wait for the start")

	after := Creds{UID: 3001, GID: 3001, Groups: []uint32{3001}}
	res.set("alice", after)
	evicted := make(chan struct{})
	go func() { p.Evict("alice"); close(evicted) }()
	within(t, evicted, "the eviction waits for the start")
	g.send(t, nil)

	if spec := within(t, g.begun, "no other helper is started"); !spec.Creds.SameGroups(after) {
		t.Errorf("the next helper is started with groups %v, want %v as they are after the eviction", spec.Creds.Groups, after.Groups)
	}
	waitStopped(t, sp, 0, "the helper that was being started is still running")
	select {
	case err := <-first:
		t.Errorf("the first request was served by a helper that was evicted: %v", err)
	case err := <-second:
		t.Errorf("the second request was served by a helper that was evicted: %v", err)
	default:
	}

	g.send(t, nil)
	for _, c := range []<-chan error{first, second} {
		if err := within(t, c, "a request does not end"); err != nil {
			t.Error(err)
		}
	}
	if sp.count() != 2 {
		t.Errorf("started %d helpers, want 2", sp.count())
	}
}

// Nothing would ever stop a helper that turned up in a pool that is closed. So
// it is stopped by who started it, and Close does not return before that.
func TestCloseDuringAStartLeavesNoHelper(t *testing.T) {
	p, sp, _ := newPool(t, Config{})
	g := holdStarts(t, p, sp, 3001)
	first := goDo(t.Context(), p, "alice")
	within(t, g.begun, "no helper is being started")
	second := goDo(t.Context(), p, "alice")
	within(t, g.waiting, "the second request does not wait for the start")

	closed := make(chan error, 1)
	go func() { closed <- p.Close() }()
	within(t, g.waiting, "Close does not wait for the start")
	select {
	case <-closed:
		t.Error("Close returned with a helper still being started")
	default:
	}

	g.send(t, nil)
	if err := within(t, closed, "Close does not return"); err != nil {
		t.Errorf("Close = %v", err)
	}
	for _, c := range []<-chan error{first, second} {
		if err := within(t, c, "a request does not end"); !errors.Is(err, ErrClosed) {
			t.Errorf("a request in a closed pool: %v, want %v", err, ErrClosed)
		}
	}
	if sp.count() != 1 || p.Len() != 0 {
		t.Errorf("started %d helpers and kept %d, want 1 and 0", sp.count(), p.Len())
	}
	waitStopped(t, sp, 0, "the helper that was being started is still running")
}

// A failure is the answer to the request that ran into it. Whoever waited tries
// for themselves: what failed may have passed, and nothing is left of it.
func TestAFailedStartIsLeftToTheWaiterToTryAgain(t *testing.T) {
	p, sp, _ := newPool(t, Config{MaxHelpers: 1})
	g := holdStarts(t, p, sp, 3001)
	first := goDo(t.Context(), p, "alice")
	within(t, g.begun, "no helper is being started")
	second := goDo(t.Context(), p, "alice")
	within(t, g.waiting, "the second request does not wait for the start")

	boom := errors.New("no more processes")
	g.send(t, boom)
	if err := within(t, first, "the request whose start failed does not end"); !errors.Is(err, boom) {
		t.Errorf("the request whose start failed: %v, want %v", err, boom)
	}
	within(t, g.begun, "the waiter does not start a helper of its own")
	g.send(t, nil)
	if err := within(t, second, "the waiter does not end"); err != nil {
		t.Errorf("the waiter: %v", err)
	}
}

// Whatever way a start ends, the user is not left as one whose helper is on its
// way, or every later request of theirs would wait for it. net/http recovers a
// handler's panic, so the server would go on like that.
func TestAStartThatPanicsLeavesNothingBehind(t *testing.T) {
	p, sp, _ := newPool(t, Config{MaxHelpers: 1})
	p.cfg.spawn = func(Spec) (*Helper, error) { panic("boom") }
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		_, _ = p.acquire(t.Context(), "alice")
	}()
	p.cfg.spawn = sp.spawn
	if err := within(t, goDo(t.Context(), p, "alice"), "the next request waits for ever"); err != nil {
		t.Error(err)
	}
}

// The bound is on processes, and one that is being started is about to be one.
func TestHelpersBeingStartedCountTowardsTheBound(t *testing.T) {
	t.Run("nothing to push out", func(t *testing.T) {
		p, sp, _ := newPool(t, Config{MaxHelpers: 1})
		g := holdStarts(t, p, sp, 3001)
		alice := goDo(t.Context(), p, "alice")
		within(t, g.begun, "no helper is being started")

		// The same answer as when every helper is busy, and as soon.
		if err := within(t, goDo(t.Context(), p, "bob"), "bob waits for alice's helper"); err == nil {
			t.Error("bob was served beyond the bound")
		}
		if sp.count() != 0 {
			t.Errorf("started %d helpers next to the one being started", sp.count())
		}
		g.send(t, nil)
		if err := within(t, alice, "alice's request does not end"); err != nil {
			t.Errorf("alice: %v", err)
		}
	})
	t.Run("an idle one is pushed out", func(t *testing.T) {
		p, sp, _ := newPool(t, Config{MaxHelpers: 2, IdleTimeout: time.Hour})
		statDot(t, p, "bob")
		g := holdStarts(t, p, sp, 3001)
		alice := goDo(t.Context(), p, "alice")
		within(t, g.begun, "no helper is being started")

		if err := within(t, goDo(t.Context(), p, "carol"), "carol waits for alice's helper"); err != nil {
			t.Errorf("carol: %v", err)
		}
		waitStopped(t, sp, 0, "bob's idle helper was not stopped for carol's")
		g.send(t, nil)
		if err := within(t, alice, "alice's request does not end"); err != nil {
			t.Errorf("alice: %v", err)
		}
		if p.Len() != 2 {
			t.Errorf("Len = %d, want 2 (the cap)", p.Len())
		}
	})
}

// A request that waits for somebody else's start is still its client's, and has
// nothing to clean up when that goes away.
func TestAWaiterWhoseRequestEndsLeavesAtOnce(t *testing.T) {
	p, sp, _ := newPool(t, Config{})
	g := holdStarts(t, p, sp, 3001)
	first := goDo(t.Context(), p, "alice")
	within(t, g.begun, "no helper is being started")

	ctx, cancel := context.WithCancel(t.Context())
	second := goDo(ctx, p, "alice")
	within(t, g.waiting, "the second request does not wait for the start")
	cancel()
	if err := within(t, second, "a request that is over still waits for the start"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want %v", err, context.Canceled)
	}

	g.send(t, nil)
	if err := within(t, first, "the first request does not end"); err != nil {
		t.Errorf("the first request: %v", err)
	}
}

// While a helper is being replaced there is none to give out. The old one still
// runs for the request that has it, and it is the one that must not be used.
func TestARequestDuringAReplacementDoesNotGetTheOldHelper(t *testing.T) {
	p, sp, res := newPool(t, Config{CredsTTL: time.Nanosecond})
	old, err := p.acquire(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	after := Creds{UID: 3001, GID: 3001, Groups: []uint32{3001}}
	res.set("alice", after)
	g := holdStarts(t, p, sp, 3001)
	first := goDo(t.Context(), p, "alice")
	within(t, g.begun, "the helper is not being replaced")

	second := make(chan *entry, 1)
	go func() {
		e, err := p.acquire(t.Context(), "alice")
		if err != nil {
			t.Errorf("a request during the replacement: %v", err)
		}
		second <- e
	}()
	within(t, g.waiting, "a request during the replacement does not wait for it")

	// The old one is finished with and stopped without waiting for the new.
	if sp.stopped(0) {
		t.Error("the old helper was stopped with a request still in flight")
	}
	released := make(chan struct{})
	go func() { p.release(old); close(released) }()
	within(t, released, "the old helper cannot be released during the start")
	waitStopped(t, sp, 0, "the old helper is still running after its last request ended")

	g.send(t, nil)
	if err := within(t, first, "the first request does not end"); err != nil {
		t.Errorf("the first request: %v", err)
	}
	e := within(t, second, "the second request does not end")
	if e == nil {
		return
	}
	defer p.release(e)
	if e == old || !e.helper.Creds().SameGroups(after) {
		t.Errorf("a request during the replacement got a helper with groups %v, want %v", e.helper.Creds().Groups, after.Groups)
	}
}
