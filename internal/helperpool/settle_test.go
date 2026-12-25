package helperpool

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// fakeClock is time that passes when a test says so.
type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{at: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func (p *Pool) unsettledUsers() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.unsettled)
}

// The eviction comes before the change it is for: the name service gets that a
// second or two later. Somebody who sends a request in between gets a helper with
// the groups they are losing, and it must not outlast the change for CredsTTL.
func TestARequestBeforeTheChangeArrivesDoesNotKeepTheOldGroups(t *testing.T) {
	c := newFakeClock()
	p, sp, res := newPool(t, Config{CredsTTL: 30 * time.Second, Settle: 30 * time.Second, now: c.now})
	statDot(t, p, "alice")

	p.Evict("alice")
	c.pass(time.Second)
	statDot(t, p, "alice")
	if got := p.credsOf("alice"); len(got.Groups) != 2 {
		t.Fatalf("before the change the helper holds groups %v; this test needs the old ones", got.Groups)
	}

	after := Creds{UID: 3001, GID: 3001, Groups: []uint32{3001}}
	res.set("alice", after)
	c.pass(time.Second)
	statDot(t, p, "alice")

	if got := p.credsOf("alice"); !got.SameGroups(after) {
		t.Errorf("a request after the change was served with groups %v, want %v", got.Groups, after.Groups)
	}
	if sp.count() != 3 {
		t.Fatalf("started %d helpers, want 3: one before, one in between and one after", sp.count())
	}
	waitStopped(t, sp, 1, "the helper with the old groups is still running")
}

// Only the one who was evicted is looked up for every request, only for a while,
// and with no more helpers started than before.
func TestCredentialsAreNotReusedUntilTheEvictionHasSettled(t *testing.T) {
	for _, tt := range []struct {
		name   string
		settle time.Duration
		// lookups is how many alice's requests have cost by the end of each step.
		inWindow, extended, after int
	}{
		{"for a while", 10 * time.Second, 3, 5, 5},
		{"not at all", 0, 1, 2, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeClock()
			p, sp, res := newPool(t, Config{CredsTTL: time.Hour, Settle: tt.settle, now: c.now})
			lookups := func(want int, when string) {
				t.Helper()
				if res.calls != want {
					t.Errorf("%s: looked up %d times, want %d", when, res.calls, want)
				}
			}
			statDot(t, p, "bob")
			res.calls = 0
			p.Evict("alice")
			for range 3 {
				statDot(t, p, "alice")
				statDot(t, p, "bob")
			}
			lookups(tt.inWindow, "three requests after the eviction")
			if sp.count() != 2 {
				t.Errorf("started %d helpers for two users whose groups did not change", sp.count())
			}

			// Evicted again just before the first time is over. The first request after
			// that has no helper and looks up anyway; the second does so only because
			// the time started over.
			c.pass(9 * time.Second)
			p.Evict("alice")
			statDot(t, p, "alice")
			c.pass(9 * time.Second)
			statDot(t, p, "alice")
			lookups(tt.extended, "two requests within the time of the second eviction")

			c.pass(time.Second)
			statDot(t, p, "alice")
			statDot(t, p, "alice")
			lookups(tt.after, "requests after it")
		})
	}
}

// A user does not have to exist to be evicted, so what is remembered of it must
// go by itself: with the reaping, and where nobody reaps, with the next eviction.
func TestAnEvictionIsForgottenOnceItHasSettled(t *testing.T) {
	c := newFakeClock()
	p, _, _ := newPool(t, Config{Settle: 10 * time.Second, now: c.now})

	for i := range 1000 {
		p.Evict(fmt.Sprintf("nobody-%d", i))
		c.pass(time.Second)
		if n := p.unsettledUsers(); n > 10 {
			t.Fatalf("remembers %d evictions, one a second, that settle in ten", n)
		}
	}
	c.pass(10 * time.Second)
	p.Reap()
	if n := p.unsettledUsers(); n != 0 {
		t.Errorf("remembers %d evictions after they settled", n)
	}
}

// Requests that come together after an eviction still share one start. They do
// not share a lookup: one that waited for the start looks up for itself.
func TestABurstAfterAnEvictionMakesOneStart(t *testing.T) {
	p, sp, res := newPool(t, Config{CredsTTL: time.Hour, Settle: time.Hour})
	p.Evict("alice")
	g := holdStarts(t, p, sp, 3001)
	const burst = 10
	var done []<-chan error
	done = append(done, goDo(t.Context(), p, "alice"))
	within(t, g.begun, "no helper is being started")
	for range burst - 1 {
		done = append(done, goDo(t.Context(), p, "alice"))
		within(t, g.waiting, "a request does not wait for the start")
	}
	if res.calls != 1 {
		t.Errorf("looked up %d times during the start, want 1", res.calls)
	}
	g.send(t, nil)
	for _, c := range done {
		if err := within(t, c, "a request does not end"); err != nil {
			t.Error(err)
		}
	}
	if sp.count() != 1 || res.calls != burst {
		t.Errorf("%d requests made %d starts and %d lookups, want 1 and %d", burst, sp.count(), res.calls, burst)
	}
}
