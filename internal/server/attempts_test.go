package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/share"
	"github.com/lesomnus/darak/internal/vfs"
)

// attemptsClock is a clock a test turns by hand.
type attemptsClock struct {
	mu sync.Mutex
	at time.Time
}

func newAttemptsClock() *attemptsClock { return &attemptsClock{at: time.Unix(1_800_000_000, 0)} }

func (c *attemptsClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *attemptsClock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func attemptsLimiter() (*attempts, *attemptsClock) {
	c := newAttemptsClock()
	a := newAttempts(DefaultFreeFailures, DefaultMaxWait)
	a.now = c.now
	return a, c
}

// attemptsPassword is a credential store with one password for everybody, which
// counts how often it is asked.
type attemptsPassword struct{ asked atomic.Int32 }

func (a *attemptsPassword) Authenticate(_ context.Context, _, password string) (bool, error) {
	a.asked.Add(1)
	return password == "right", nil
}

// attemptsServer limits as the command does by default, on a clock of the test's.
func attemptsServer(t *testing.T, opts ...func(*Config)) (*harness, *attemptsClock, *attemptsPassword) {
	t.Helper()
	store := &attemptsPassword{}
	h := newHarness(t, fakeAuth{ok: true})
	cfg := Config{
		FS: &vfs.FS{Pool: h.doer}, Auth: store, Shares: share.NewStore(),
		FreeFailures: DefaultFreeFailures, MaxWait: DefaultMaxWait,
	}
	for _, o := range opts {
		o(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := newAttemptsClock()
	for _, a := range []*attempts{s.signins, s.unlocks} {
		if a != nil {
			a.now = c.now
		}
	}
	h.srv = s.Handler()
	return h, c, store
}

// attemptsFrom is a request from an address, with X-Forwarded-For lines on it.
func attemptsFrom(h *harness, target, kind, body, remote string, forwarded ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", target, strings.NewReader(body))
	req.Header.Set("Content-Type", kind)
	req.RemoteAddr = remote
	for _, f := range forwarded {
		req.Header.Add("X-Forwarded-For", f)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

const attemptsHere = "192.0.2.1:1000"

func attemptsSignIn(h *harness, user, password, remote string, forwarded ...string) *httptest.ResponseRecorder {
	return attemptsFrom(h, "/api/login", "application/json",
		fmt.Sprintf(`{"user":%q,"password":%q}`, user, password), remote, forwarded...)
}

func attemptsWants(t *testing.T, rec *httptest.ResponseRecorder, want int, when string) {
	t.Helper()
	if rec.Code != want {
		t.Errorf("%s = %d %s, want %d", when, rec.Code, rec.Body, want)
	}
}

// attemptsShut fails to sign user in until that has to wait.
func attemptsShut(t *testing.T, h *harness, user, remote string, forwarded ...string) {
	t.Helper()
	for i := range DefaultFreeFailures + 1 {
		attemptsWants(t, attemptsSignIn(h, user, "wrong", remote, forwarded...), http.StatusUnauthorized, fmt.Sprintf("failure %d", i+1))
	}
}

// Five failures cost nothing: that is somebody trying the passwords they have.
// From the sixth on each doubles the wait before the next, up to a minute.
func TestTheWaitAfterFailuresDoublesUpToAMinute(t *testing.T) {
	a, c := attemptsLimiter()
	for i := range 5 {
		a.failed("k")
		if d := a.wait("k"); d != 0 {
			t.Fatalf("after %d failures the wait is %v, want none", i+1, d)
		}
	}
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60, 60} {
		want *= time.Second
		a.failed("k")
		if d := a.wait("k"); d != want {
			t.Fatalf("after %d failures the wait is %v, want %v", i+6, d, want)
		}
		c.pass(want - time.Nanosecond)
		if d := a.wait("k"); d != time.Nanosecond {
			t.Fatalf("just before the end the wait is %v", d)
		}
		c.pass(time.Nanosecond)
		if d := a.wait("k"); d != 0 {
			t.Fatalf("at the end the wait is %v", d)
		}
	}
}

// A key left alone for a quarter of an hour starts over, and until then it does
// not: waiting out the last wait is not being forgiven.
func TestAKeyLeftAloneIsForgotten(t *testing.T) {
	a, c := attemptsLimiter()
	for range 6 {
		a.failed("k")
	}
	c.pass(attemptsIdle - time.Nanosecond)
	a.failed("k")
	if d := a.wait("k"); d != 2*time.Second {
		t.Errorf("just inside the time, the wait is %v, want 2s", d)
	}
	c.pass(attemptsIdle)
	if d := a.wait("k"); d != 0 {
		t.Errorf("the wait is %v, want none", d)
	}
	a.failed("k")
	if d := a.wait("k"); d != 0 {
		t.Errorf("after one failure since, the wait is %v, want none", d)
	}
	// And it is not held on to for somebody to ask about.
	c.pass(attemptsIdle)
	a.failed("another")
	if n := len(a.m); n != 1 {
		t.Errorf("%d keys are kept, want the one", n)
	}
}

// A wait longer than the time a key is kept for is still waited out.
func TestAKeyIsNotForgottenWhileItWaits(t *testing.T) {
	c := newAttemptsClock()
	a := newAttempts(1, 24*time.Hour)
	a.now = c.now
	for range 13 {
		a.failed("k") // 1 s, doubled eleven times
	}
	c.pass(attemptsIdle)
	a.failed("another")
	if d, want := a.wait("k"), 2048*time.Second-attemptsIdle; d != want {
		t.Errorf("the wait is %v, want %v", d, want)
	}
}

// Making up names does not make the server remember without end, and is no way to
// make it forget either: a name that has to wait stays when made-up ones, each
// wrong once, fill what room there is. Those make way for each other.
func TestMadeUpNamesDoNotPushOutOneThatWaits(t *testing.T) {
	a, _ := attemptsLimiter()
	for range 6 {
		a.failed("guessed")
	}
	a.failed("oldest")
	for i := range attemptsMost {
		a.failed(strconv.Itoa(i))
		if n := len(a.m); n > attemptsMost {
			t.Fatalf("%d keys are kept, want at most %d", n, attemptsMost)
		}
	}
	if n := len(a.m); n != attemptsMost {
		t.Errorf("%d keys are kept, want %d", n, attemptsMost)
	}
	if d := a.wait("guessed"); d != time.Second {
		t.Errorf("the wait is %v, want the 1s it was", d)
	}
	if _, ok := a.m["oldest"]; ok {
		t.Error("the oldest of the others was kept")
	}
	if _, ok := a.m[strconv.Itoa(attemptsMost-1)]; !ok {
		t.Error("the newest of the others was not")
	}
}

// Where every key has to wait there is still only so much room, and it is the one
// that failed longest ago that goes.
func TestWhenEveryKeyWaitsTheOldestGoes(t *testing.T) {
	a, _ := attemptsLimiter()
	for i := range attemptsMost {
		for range 6 {
			a.failed(strconv.Itoa(i))
		}
	}
	a.failed("0") // no longer the oldest
	a.failed("one more")
	if n := len(a.m); n != attemptsMost {
		t.Errorf("%d keys are kept, want %d", n, attemptsMost)
	}
	if a.wait("1") != 0 || a.wait("0") == 0 || a.wait("2") == 0 {
		t.Error("the one let go of is not the one that failed longest ago")
	}
}

// The sixth failure is answered as the ones before it. The attempt after it is
// not looked at, right password or not, and saying so is all that tells it from
// a server that is down.
func TestTooManyFailedSignInsHaveToWait(t *testing.T) {
	h, c, store := attemptsServer(t)
	attemptsShut(t, h, "alice", attemptsHere)
	attemptsWants(t, attemptsSignIn(h, "alice", "wrong", attemptsHere), http.StatusTooManyRequests, "the seventh")
	c.pass(time.Second)
	attemptsWants(t, attemptsSignIn(h, "alice", "wrong", attemptsHere), http.StatusUnauthorized, "after a second")

	asked := store.asked.Load()
	c.pass(200 * time.Millisecond)
	for _, password := range []string{"wrong", "right"} {
		rec := attemptsSignIn(h, "alice", password, attemptsHere)
		attemptsWants(t, rec, http.StatusTooManyRequests, password+", during the wait")
		// 1.8 seconds are left. Rounded down, the next attempt would be early.
		if got := rec.Header().Get("Retry-After"); got != "2" {
			t.Errorf("Retry-After = %q, want 2", got)
		}
		if signinSession(rec) != nil {
			t.Error("a session was issued")
		}
		// The page shows the sentence because there is a code.
		var v struct{ Error, Code string }
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v.Code != "wait" || !strings.Contains(v.Error, "2초") {
			t.Errorf("answer = %s, %v", rec.Body, err)
		}
	}
	if n := store.asked.Load(); n != asked {
		t.Errorf("the password was checked %d times during the wait", n-asked)
	}

	// Two seconds from the failure, however often it was tried meanwhile.
	c.pass(1800 * time.Millisecond)
	attemptsWants(t, attemptsSignIn(h, "alice", "right", attemptsHere), http.StatusOK, "after the wait")
	// And from there it is as if nothing had failed.
	attemptsShut(t, h, "alice", attemptsHere)
}

// A wait is one account's from one address. Nobody can make it anybody else's,
// which is why no account is ever locked.
func TestAWaitIsForOneAccountFromOneAddress(t *testing.T) {
	h, _, _ := attemptsServer(t)
	attemptsShut(t, h, "alice", attemptsHere)
	attemptsWants(t, attemptsSignIn(h, "alice", "right", "192.0.2.1:2000"), http.StatusTooManyRequests, "the same address, another connection")
	attemptsWants(t, attemptsSignIn(h, "bob", "right", attemptsHere), http.StatusOK, "another account")
	attemptsWants(t, attemptsSignIn(h, "alice", "right", "192.0.2.2:1000"), http.StatusOK, "another address")
}

// A name no account could have is refused without asking anybody, and made-up
// names share one count, so making up another is no way around it. It is not the
// count of the people who sign in from there.
func TestImpossibleNamesAreCountedTogether(t *testing.T) {
	h, _, store := attemptsServer(t)
	for i := range DefaultFreeFailures + 1 {
		attemptsWants(t, attemptsSignIn(h, fmt.Sprintf("Not A Name %d", i), "right", attemptsHere), http.StatusUnauthorized, "an impossible name")
	}
	attemptsWants(t, attemptsSignIn(h, "Nor This", "right", attemptsHere), http.StatusTooManyRequests, "one more")
	attemptsWants(t, attemptsSignIn(h, "Nor This", "right", "192.0.2.2:1000"), http.StatusUnauthorized, "from another address")
	if n := store.asked.Load(); n != 0 {
		t.Errorf("the credential store was asked %d times", n)
	}
	attemptsWants(t, attemptsSignIn(h, "alice", "right", attemptsHere), http.StatusOK, "somebody from the same address")
}

// Behind a proxy every connection is the proxy's. What it was told of the client
// is the last entry of the header; the rest is what the client sent.
func TestBehindAProxyTheAddressIsTheOneItAppended(t *testing.T) {
	const proxy = "10.0.0.1:1000"
	h, _, _ := attemptsServer(t, func(c *Config) { c.ForwardedFor = true })
	attemptsShut(t, h, "alice", proxy, "198.51.100.7, 203.0.113.5")
	for name, tc := range map[string]struct {
		forwarded []string
		want      int
	}{
		"the same client":                      {[]string{"203.0.113.5"}, 429},
		"the same, claiming to be another":     {[]string{"198.51.100.8, 203.0.113.5"}, 429},
		"the same, on a line of the proxy's":   {[]string{"198.51.100.8", "203.0.113.5"}, 429},
		"the same, with a port":                {[]string{"203.0.113.5:4711"}, 429},
		"the same, written as IPv6":            {[]string{"::ffff:203.0.113.5"}, 429},
		"another client":                       {[]string{"203.0.113.6"}, 200},
		"another, claiming to be the first":    {[]string{"203.0.113.5, 203.0.113.6"}, 200},
		"no header, so the proxy's own":        {nil, 200},
		"nothing readable, so the proxy's own": {[]string{"203.0.113.5, unknown"}, 200},
	} {
		attemptsWants(t, attemptsSignIn(h, "alice", "right", proxy, tc.forwarded...), tc.want, name)
	}
	// The two that fall back are counted together, under the connection.
	attemptsShut(t, h, "bob", proxy, "unknown")
	attemptsWants(t, attemptsSignIn(h, "bob", "right", proxy), http.StatusTooManyRequests, "the proxy's own address")
}

// Whoever has an IPv6 address has the /64 it is in, which is more addresses than
// there are guesses to make. So it is the /64 that waits. An IPv4 address is one
// client, however it is written.
func TestAnIPv6ClientIsCountedByItsNetwork(t *testing.T) {
	const proxy = "10.0.0.1:1000"
	for name, tc := range map[string]struct{ first, same, other string }{
		"IPv6":                 {"2001:db8:1:2::1", "2001:db8:1:2:ffff::9", "2001:db8:1:3::1"},
		"IPv4":                 {"203.0.113.5", "203.0.113.5", "203.0.113.6"},
		"IPv4 written as IPv6": {"::ffff:203.0.113.5", "203.0.113.5", "::ffff:203.0.113.6"},
	} {
		check := func(how string, h *harness, from func(addr string) (string, []string)) {
			t.Helper()
			remote, forwarded := from(tc.first)
			attemptsShut(t, h, "alice", remote, forwarded...)
			remote, forwarded = from(tc.same)
			attemptsWants(t, attemptsSignIn(h, "alice", "right", remote, forwarded...), http.StatusTooManyRequests, name+", "+how+": the same client")
			remote, forwarded = from(tc.other)
			attemptsWants(t, attemptsSignIn(h, "alice", "right", remote, forwarded...), http.StatusOK, name+", "+how+": another")
		}
		direct, _, _ := attemptsServer(t)
		check("connected", direct, func(addr string) (string, []string) { return net.JoinHostPort(addr, "1000"), nil })
		behind, _, _ := attemptsServer(t, func(c *Config) { c.ForwardedFor = true })
		check("forwarded", behind, func(addr string) (string, []string) { return proxy, []string{addr} })
	}
}

// With no proxy to append to it, the header is only what somebody typed.
func TestAForgedAddressIsNotBelieved(t *testing.T) {
	h, _, _ := attemptsServer(t)
	for i := range DefaultFreeFailures + 1 {
		attemptsWants(t, attemptsSignIn(h, "alice", "wrong", attemptsHere, fmt.Sprintf("203.0.113.%d", i)), http.StatusUnauthorized, "a failure")
	}
	attemptsWants(t, attemptsSignIn(h, "alice", "right", attemptsHere, "203.0.113.99"), http.StatusTooManyRequests, "from yet another claimed address")
	attemptsWants(t, attemptsSignIn(h, "alice", "right", "192.0.2.2:1000", "192.0.2.1"), http.StatusOK, "somebody else claiming to be there")
}

// Either flag at zero is the limiter off.
func TestTheLimitCanBeTurnedOff(t *testing.T) {
	for name, off := range map[string]func(*Config){
		"no count": func(c *Config) { c.FreeFailures = 0 },
		"no wait":  func(c *Config) { c.MaxWait = 0 },
	} {
		h, _, _ := attemptsServer(t, off)
		for range 20 {
			attemptsWants(t, attemptsSignIn(h, "alice", "wrong", attemptsHere), http.StatusUnauthorized, name)
		}
	}
}

// attemptsHeld is a credential store whose every answer waits to be let go.
type attemptsHeld struct {
	started chan struct{}
	release chan struct{}
	asked   atomic.Int32
}

func (a *attemptsHeld) Authenticate(context.Context, string, string) (bool, error) {
	a.asked.Add(1)
	a.started <- struct{}{}
	<-a.release
	return false, nil
}

// Each check of a password is a process, and anybody can ask for one. Beyond a
// few at once they wait their turn, and one that stops waiting has not got a
// password wrong.
func TestOnlySoManyPasswordsAreCheckedAtOnce(t *testing.T) {
	held := &attemptsHeld{started: make(chan struct{}, 100), release: make(chan struct{})}
	h, _, _ := attemptsServer(t, func(c *Config) { c.Auth = held })
	var wg sync.WaitGroup
	for i := range checksMost {
		wg.Go(func() { attemptsSignIn(h, fmt.Sprintf("user%d", i), "x", attemptsHere) })
	}
	for range checksMost {
		<-held.started
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 2 * DefaultFreeFailures {
		req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"user":"alice","password":"x"}`)).WithContext(ctx)
		h.srv.ServeHTTP(httptest.NewRecorder(), req)
	}
	if n := held.asked.Load(); n != checksMost {
		t.Errorf("%d passwords were checked, want the %d there is room for", n, checksMost)
	}

	ninth := make(chan int, 1)
	go func() { ninth <- attemptsSignIn(h, "alice", "x", attemptsHere).Code }()
	select {
	case <-held.started:
		t.Error("the ninth did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	held.release <- struct{}{}
	select {
	case <-held.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the ninth was not let through when one finished")
	}
	close(held.release)
	// Not 429: the ones that gave up were not failures.
	if code := <-ninth; code != http.StatusUnauthorized {
		t.Errorf("the ninth = %d, want 401", code)
	}
	wg.Wait()
}

// Sent all at once, guesses reach the limiter before any of them has failed. The
// ones still waiting for their turn are looked at again when it comes, or a
// thousand connections would be a thousand guesses.
func TestGuessesSentAtOnceDoNotAllCount(t *testing.T) {
	held := &attemptsHeld{started: make(chan struct{}, 100), release: make(chan struct{})}
	h, _, _ := attemptsServer(t, func(c *Config) { c.Auth = held })
	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() { attemptsSignIn(h, "alice", "x", attemptsHere) })
	}
	for range checksMost {
		<-held.started
	}
	time.Sleep(50 * time.Millisecond) // for the rest to be waiting; late ones are refused sooner
	close(held.release)
	wg.Wait()
	if n, most := int(held.asked.Load()), DefaultFreeFailures+checksMost; n > most {
		t.Errorf("%d of 60 guesses were checked, want at most %d", n, most)
	}
}

// Whoever has a link can try passwords on it, and is held to the same. It is
// counted for the link and the address, and only for those who do not have the
// password already.
func TestTooManyWrongSharePasswordsHaveToWait(t *testing.T) {
	h, c, _ := attemptsServer(t)
	alice := func() *http.Cookie {
		return signinSession(attemptsSignIn(h, "alice", "right", attemptsHere))
	}()
	hardenUpload(t, h, alice, "x")
	link := createShare(t, h, alice, "homes/alice/f.txt", "right")
	other := createShare(t, h, alice, "homes/alice/f.txt", "right")
	try := func(token, password, remote string) *httptest.ResponseRecorder {
		return attemptsFrom(h, "/s/"+token, "application/x-www-form-urlencoded", "password="+password, remote)
	}
	opened := try(link.Token, "right", attemptsHere)
	attemptsWants(t, opened, http.StatusSeeOther, "the right one")

	for i := range 6 {
		// Drawing the form is not an attempt.
		attemptsWants(t, h.do("GET", "/s/"+link.Token, nil, nil), http.StatusOK, "the form")
		attemptsWants(t, try(link.Token, "wrong", attemptsHere), http.StatusUnauthorized, fmt.Sprintf("failure %d", i+1))
	}
	for _, password := range []string{"wrong", "right"} {
		rec := try(link.Token, password, attemptsHere)
		attemptsWants(t, rec, http.StatusTooManyRequests, password+", during the wait")
		if got := rec.Header().Get("Retry-After"); got != "1" {
			t.Errorf("Retry-After = %q, want 1", got)
		}
		// Plain, as its other errors are.
		if kind := rec.Header().Get("Content-Type"); !strings.HasPrefix(kind, "text/plain") {
			t.Errorf("Content-Type = %q", kind)
		}
	}
	attemptsWants(t, try(other.Token, "right", attemptsHere), http.StatusSeeOther, "another link")
	attemptsWants(t, try(link.Token, "right", "192.0.2.2:1000"), http.StatusSeeOther, "another address")
	// A browser that has given the password goes on as before.
	attemptsWants(t, h.do("GET", "/s/"+link.Token, nil, opened.Result().Cookies()[0]), http.StatusOK, "one let in earlier")

	c.pass(time.Second)
	attemptsWants(t, try(link.Token, "right", attemptsHere), http.StatusSeeOther, "the right one after the wait")
	attemptsWants(t, try(link.Token, "wrong", attemptsHere), http.StatusUnauthorized, "and a wrong one after that")

	// A link that is gone is gone, whoever was waiting for it.
	for range 6 {
		try(link.Token, "wrong", attemptsHere)
	}
	if rec := h.do("DELETE", "/api/shares/"+link.Token, nil, alice); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	attemptsWants(t, try(link.Token, "right", attemptsHere), http.StatusNotFound, "a revoked link")
}

// attemptsBurst sends n wrong passwords for a link at once, and returns how many
// were looked at. The turns are all taken until the whole burst has arrived, so
// that every one of them is past the first look at the wait.
func attemptsBurst(h *harness, guesses chan struct{}, token string, n int) int {
	for range cap(guesses) {
		guesses <- struct{}{}
	}
	var looked atomic.Int32
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			rec := attemptsFrom(h, "/s/"+token, "application/x-www-form-urlencoded", "password=wrong", attemptsHere)
			if rec.Code == http.StatusUnauthorized {
				looked.Add(1)
			}
		})
	}
	time.Sleep(50 * time.Millisecond) // for the rest to be waiting; late ones are refused sooner
	for range cap(guesses) {
		<-guesses
	}
	wg.Wait()
	return int(looked.Load())
}

// Checking a link's password takes no time at all, so guesses sent at once would
// be looked at in their thousands before the first is known to be wrong. They
// take turns too, and are looked at again when theirs comes: at the start, and
// each time a wait has run out.
func TestSharePasswordsSentAtOnceAreNotAllLookedAt(t *testing.T) {
	links := share.NewStore()
	h := newHarness(t, fakeAuth{ok: true})
	s, err := New(Config{
		FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, Shares: links,
		FreeFailures: DefaultFreeFailures, MaxWait: DefaultMaxWait,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := newAttemptsClock()
	s.unlocks.now = c.now
	h.srv = s.Handler()
	link, err := links.Create("alice", "homes/alice/f.txt", "right", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if n, most := attemptsBurst(h, s.guesses, link.Token, 60), DefaultFreeFailures+guessesMost; n > most {
		t.Errorf("%d of 60 guesses were looked at, want at most %d", n, most)
	}
	c.pass(DefaultMaxWait)
	n := attemptsBurst(h, s.guesses, link.Token, 60)
	if n < 1 || n > guessesMost {
		t.Errorf("after the wait %d of 60 guesses were looked at, want at least one and at most %d", n, guessesMost)
	}

	// A flood of these holds up no sign-in: the turns are not the same ones.
	for range guessesMost {
		s.guesses <- struct{}{}
	}
	h.login("alice")
	// And one that gives up waiting has got nothing wrong.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	other, err := links.Create("alice", "homes/alice/f.txt", "right", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for range DefaultFreeFailures + 1 {
		req := httptest.NewRequest("POST", "/s/"+other.Token, strings.NewReader("password=wrong")).WithContext(ctx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		h.srv.ServeHTTP(httptest.NewRecorder(), req)
	}
	for range guessesMost {
		<-s.guesses
	}
	attemptsWants(t, attemptsFrom(h, "/s/"+other.Token, "application/x-www-form-urlencoded", "password=right", "192.0.2.1:1"), http.StatusSeeOther, "after giving up")
}

// attemptsPasswords lets the server change passwords, by a command that does
// nothing.
func attemptsPasswords(c *Config) {
	c.Passwords = &auth.PasswordStore{Runner: &recordingRunner{}, Path: "smbpasswd"}
}

// attemptsChange changes the password of whoever the cookie is, from an address.
func attemptsChange(ctx context.Context, h *harness, c *http.Cookie, current, next, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/password", strings.NewReader(fmt.Sprintf(`{"current":%q,"new":%q}`, current, next))).WithContext(ctx)
	req.RemoteAddr = remote
	req.AddCookie(c)
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

// Whoever has somebody's cookie can guess at the password that would let them
// keep the account. They are held to what a sign-in is.
func TestAPasswordChangeAfterTooManyWrongOnesHasToWait(t *testing.T) {
	h, c, store := attemptsServer(t, attemptsPasswords)
	alice := signinSession(attemptsSignIn(h, "alice", "right", attemptsHere))
	try := func(current, remote string) *httptest.ResponseRecorder {
		return attemptsChange(t.Context(), h, alice, current, "a-new-password", remote)
	}
	for i := range DefaultFreeFailures + 1 {
		attemptsWants(t, try("wrong", attemptsHere), http.StatusUnauthorized, fmt.Sprintf("failure %d", i+1))
	}

	asked := store.asked.Load()
	for _, current := range []string{"wrong", "right"} {
		rec := try(current, attemptsHere)
		attemptsWants(t, rec, http.StatusTooManyRequests, current+", during the wait")
		if got := rec.Header().Get("Retry-After"); got != "1" {
			t.Errorf("Retry-After = %q, want 1", got)
		}
		var v struct{ Error, Code string }
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v.Code != "wait" || !strings.Contains(v.Error, "1초") {
			t.Errorf("answer = %s, %v", rec.Body, err)
		}
	}
	if n := store.asked.Load(); n != asked {
		t.Errorf("the password was checked %d times during the wait", n-asked)
	}
	// The rules for the new one are answered as ever: nobody has to be asked.
	attemptsWants(t, attemptsChange(t.Context(), h, alice, "wrong", "short", attemptsHere), http.StatusBadRequest, "one that is too short, during the wait")
	// The person whose account it is, at their own desk, waits for nobody.
	attemptsWants(t, try("right", "192.0.2.2:1000"), http.StatusOK, "from another address")

	c.pass(time.Second)
	alice = signinSession(attemptsSignIn(h, "alice", "right", attemptsHere))
	attemptsWants(t, try("right", attemptsHere), http.StatusOK, "after the wait")
}

// A new password that is refused for what it is was no guess at the old one.
func TestANewPasswordThatIsRefusedIsNoGuess(t *testing.T) {
	h, _, store := attemptsServer(t, attemptsPasswords)
	alice := signinSession(attemptsSignIn(h, "alice", "right", attemptsHere))
	asked := store.asked.Load()
	for range 2 * DefaultFreeFailures {
		attemptsWants(t, attemptsChange(t.Context(), h, alice, "wrong", "short", attemptsHere), http.StatusBadRequest, "one that is too short")
	}
	if n := store.asked.Load(); n != asked {
		t.Errorf("the password was checked %d times", n-asked)
	}
	attemptsWants(t, attemptsChange(t.Context(), h, alice, "wrong", "a-new-password", attemptsHere), http.StatusUnauthorized, "the first guess")
}

// It is one password, so it is one count: five here and five there would be ten.
func TestWrongPasswordsCountTogetherWhereverTheyAreTyped(t *testing.T) {
	h, _, _ := attemptsServer(t, attemptsPasswords)
	alice := signinSession(attemptsSignIn(h, "alice", "right", attemptsHere))
	for i := range DefaultFreeFailures + 1 {
		if i%2 == 0 {
			attemptsWants(t, attemptsChange(t.Context(), h, alice, "wrong", "a-new-password", attemptsHere), http.StatusUnauthorized, fmt.Sprintf("failure %d, a change", i+1))
		} else {
			attemptsWants(t, attemptsSignIn(h, "alice", "wrong", attemptsHere), http.StatusUnauthorized, fmt.Sprintf("failure %d, a sign-in", i+1))
		}
	}
	attemptsWants(t, attemptsChange(t.Context(), h, alice, "right", "a-new-password", attemptsHere), http.StatusTooManyRequests, "a change")
	attemptsWants(t, attemptsSignIn(h, "alice", "right", attemptsHere), http.StatusTooManyRequests, "a sign-in")
	attemptsWants(t, attemptsSignIn(h, "bob", "right", attemptsHere), http.StatusOK, "somebody else from there")
}

func TestARightPasswordChangeClearsTheCount(t *testing.T) {
	h, _, _ := attemptsServer(t, attemptsPasswords)
	for range DefaultFreeFailures {
		attemptsWants(t, attemptsSignIn(h, "alice", "wrong", attemptsHere), http.StatusUnauthorized, "a failure to sign in")
	}
	// From elsewhere, or signing in would have cleared it.
	alice := signinSession(attemptsSignIn(h, "alice", "right", "192.0.2.2:1000"))
	attemptsWants(t, attemptsChange(t.Context(), h, alice, "right", "a-new-password", attemptsHere), http.StatusOK, "the change")
	attemptsShut(t, h, "alice", attemptsHere)
}

// A store that cannot be asked has not said no, and a server that is broken for a
// minute must not leave everybody waiting. It is in the log, for whoever can do
// something about it, and a client that left is not.
func TestAPasswordChangeThatCouldNotBeCheckedIsNotCounted(t *testing.T) {
	var down, gone error = auth.ErrUnavailable, fmt.Errorf("%w: %w", auth.ErrUnavailable, context.Canceled)
	var says error
	h, _, _ := attemptsServer(t, attemptsPasswords, func(c *Config) {
		c.Auth = authFunc(func(_, password string) (bool, error) { return password == "right", says })
	})
	alice := signinSession(attemptsSignIn(h, "alice", "right", attemptsHere))

	var log bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })

	for _, says = range []error{down, gone} {
		log.Reset()
		for range 2 * DefaultFreeFailures {
			attemptsWants(t, attemptsChange(t.Context(), h, alice, "typed-this", "a-new-password", attemptsHere), http.StatusServiceUnavailable, "while it is down")
		}
		if got, want := strings.Contains(log.String(), "a password could not be checked"), !errors.Is(says, context.Canceled); got != want {
			t.Errorf("%v: said in the log = %v, want %v: %s", says, got, want, log.String())
		}
		if strings.Contains(log.String(), "typed-this") {
			t.Errorf("what was typed is in the log: %s", log.String())
		}
	}
	says = nil
	attemptsWants(t, attemptsChange(t.Context(), h, alice, "wrong", "a-new-password", attemptsHere), http.StatusUnauthorized, "the first guess")
}

// Sent all at once, guesses here are looked at a few at a time and again when
// their turn comes, and it is sign-in's turns they take: there are not eight more
// processes for whoever has a cookie.
func TestPasswordChangesSentAtOnceAreNotAllLookedAt(t *testing.T) {
	held := &attemptsHeld{started: make(chan struct{}, 100), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(held.release) })
	defer release()
	h, _, _ := attemptsServer(t, attemptsPasswords, func(c *Config) {
		c.Auth = held
		c.CookieKey = []byte("test-key-test-key-test-key-test!")
	})
	token, err := NewSessions(time.Hour, []byte("test-key-test-key-test-key-test!"), nil).Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	alice := &http.Cookie{Name: CookieName, Value: token}

	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() { attemptsChange(t.Context(), h, alice, "x", "a-new-password", attemptsHere) })
	}
	for range checksMost {
		<-held.started
	}
	time.Sleep(50 * time.Millisecond) // for the rest to be waiting; late ones are refused sooner
	if n := held.asked.Load(); n != checksMost {
		t.Fatalf("%d passwords are being checked at once, want the %d there is room for", n, checksMost)
	}
	// One that stops waiting has got nothing wrong.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 2 * DefaultFreeFailures {
		attemptsChange(ctx, h, alice, "x", "a-new-password", "192.0.2.2:1000")
	}
	release()
	wg.Wait()
	if n, most := int(held.asked.Load()), DefaultFreeFailures+checksMost; n > most {
		t.Errorf("%d of 60 guesses were checked, want at most %d", n, most)
	}
	attemptsWants(t, attemptsChange(t.Context(), h, alice, "x", "a-new-password", "192.0.2.2:1000"), http.StatusUnauthorized, "after giving up")
}

// attemptsReveals is a credential store that takes its time over the passwords
// this server derives, and none over the ones people type. It keeps the most it
// was ever asked at once.
type attemptsReveals struct {
	started, release chan struct{}
	now, most        atomic.Int32
}

func (a *attemptsReveals) Authenticate(_ context.Context, _, password string) (bool, error) {
	if !strings.HasPrefix(password, "Hd-") {
		return true, nil
	}
	n := a.now.Add(1)
	defer a.now.Add(-1)
	for most := a.most.Load(); n > most && !a.most.CompareAndSwap(most, n); most = a.most.Load() {
	}
	a.started <- struct{}{}
	<-a.release
	return true, nil
}

// Showing somebody their initial password starts processes, and whoever has a
// session can ask in a loop. They get the two turns there are for it between
// them, and none of the ones people sign in by.
func TestAskingForInitialPasswordsHoldsUpNoSignIn(t *testing.T) {
	store := &attemptsReveals{started: make(chan struct{}, 100), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(store.release) })
	defer release()
	h, _ := adminHarnessWith(t, store)
	alice := h.login("alice") // an administrator

	codes := make(chan int, 100)
	var wg sync.WaitGroup
	for range 2 * checksMost {
		for _, target := range []string{"/api/password/initial", "/api/admin/users/bob/initial-password"} {
			wg.Go(func() { codes <- h.do("GET", target, nil, alice).Code })
		}
	}
	for range revealsMost {
		<-store.started
	}
	time.Sleep(50 * time.Millisecond) // for the rest to have got as far as they get
	if n := store.most.Load(); n != revealsMost {
		t.Errorf("%d were being checked at once, want %d", n, revealsMost)
	}

	in := make(chan int, 1)
	go func() { in <- attemptsSignIn(h, "bob", "right", attemptsHere).Code }()
	select {
	case code := <-in:
		if code != http.StatusOK {
			t.Errorf("a sign-in meanwhile = %d, want 200", code)
		}
	case <-time.After(10 * time.Second):
		t.Error("a sign-in waited for them")
	}

	// Waiting ends with the request, or this would not come back.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, target := range []string{"/api/password/initial", "/api/admin/users/bob/initial-password"} {
		req := httptest.NewRequest("GET", target, nil).WithContext(ctx)
		req.AddCookie(alice)
		gone := make(chan struct{})
		go func() { h.srv.ServeHTTP(httptest.NewRecorder(), req); close(gone) }()
		select {
		case <-gone:
		case <-time.After(10 * time.Second):
			t.Errorf("%s went on waiting for a turn when nobody was left to answer", target)
		}
	}

	release()
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Errorf("one that waited its turn = %d, want 200", code)
		}
	}
	if n := store.most.Load(); n != revealsMost {
		t.Errorf("%d were checked at once, want %d", n, revealsMost)
	}
}
