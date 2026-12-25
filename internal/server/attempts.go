package server

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limiting how fast passwords can be tried: an account's on signing in and on
// changing it, and a share link's on its form.
//
// No account is ever locked. A lock would let anybody who knows a colleague's
// name keep them out, and here names are first.last. What there is instead is a
// wait, of a minute at most, for one account from one address, so the only person
// a wrong password holds up is whoever is sending from where it came from. It
// leaves an attacker one guess a minute from each address they have, which is
// what makes guessing a password hopeless rather than merely slow.
//
// Account and address are counted together and neither alone, on purpose. By
// address alone, an office behind one NAT is one client, and so is everybody
// where a proxy stands in front and ForwardedFor is not set: a few people's
// typos would stop all of them. By account alone, anybody could keep somebody
// else out by guessing at their name, which is the lock again.

const (
	// DefaultFreeFailures is how many times in a row a password may be wrong at
	// no cost. Somebody trying the few passwords they use gets through them all.
	DefaultFreeFailures = 5
	// DefaultMaxWait is as long as the wait gets.
	DefaultMaxWait = time.Minute

	// attemptsIdle is how long a key is remembered after its last failure.
	attemptsIdle = 15 * time.Minute
	// attemptsMost is how many keys are remembered. A name is whatever the caller
	// says it is, so without a bound anybody could make this grow.
	attemptsMost = 8192

	// checksMost is how many passwords somebody typed may be being checked at
	// once, on signing in and on changing one. Each is an ntlm_auth process, and
	// anybody can ask for one without signing in, so without a ceiling a flood of
	// them is a flood of processes on the machine that serves the files. A check is
	// short and people sign in twice a day, so eight is more than they need and few
	// enough not to be felt.
	checksMost = 8
	// revealsMost is how many initial passwords may be being worked out and checked
	// at once, for the person themselves or for an administrator. That is a usersync
	// and an ntlm_auth at least for each, and whoever has a session can ask in a loop. It is
	// apart from checksMost so that doing so keeps nobody from signing in, and small
	// because almost nobody ever asks. There is no wait after a "no" here: the
	// password is one this server derived, so a "no" is nobody's wrong guess.
	revealsMost = 2
	// guessesMost is how many passwords tried on share links may be looked at at
	// once, which is how many guesses can be made at the moment a wait runs out
	// (Server.guessShare).
	guessesMost = checksMost
)

// attempts counts failures in a row, by key, and says how long the next attempt
// has to wait. It is in memory: each replica counts for itself, and a restart
// forgets. A nil one never makes anybody wait.
type attempts struct {
	free int           // failures that cost nothing
	most time.Duration // the longest wait
	now  func() time.Time

	mu sync.Mutex
	m  map[string]*list.Element
	// few and many are the same keys, by whether they have failures left that cost
	// nothing, and each longest since a failure first. When there is no room the
	// few go before any of the many: a name can be made up and be wrong once, so
	// going by age alone, enough of those would push out a key that has to wait and
	// give whoever is guessing at it its free failures back.
	few, many *list.List
}

type attempt struct {
	key    string
	failed int
	last   time.Time // the last failure
	until  time.Time // when the next attempt is looked at
}

// newAttempts is nil, which is no limit, where either number is not positive.
func newAttempts(free int, most time.Duration) *attempts {
	if free <= 0 || most <= 0 {
		return nil
	}
	return &attempts{free: free, most: most, now: time.Now, m: map[string]*list.Element{}, few: list.New(), many: list.New()}
}

// wait is how long until an attempt for key is looked at, or 0 for one that may
// be now. Asking changes nothing: an attempt made too early does not make the
// wait longer, or somebody's phone retrying an old password would never let them
// in.
func (a *attempts) wait(key string) time.Duration {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.m[key]
	if !ok {
		return 0
	}
	return max(0, e.Value.(*attempt).until.Sub(a.now()))
}

// failed counts one failure of key.
func (a *attempts) failed(key string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for _, l := range []*list.List{a.few, a.many} {
		for e := l.Front(); e != nil && e.Value.(*attempt).idle(now); e = l.Front() {
			a.remove(e)
		}
	}
	v := &attempt{key: key}
	if e, ok := a.m[key]; ok {
		a.remove(e)
		// One that is idle is still here only for one before it that is waiting.
		if old := e.Value.(*attempt); !old.idle(now) {
			v = old
		}
	}
	for len(a.m) >= attemptsMost {
		if e := a.few.Front(); e != nil {
			a.remove(e)
		} else {
			a.remove(a.many.Front())
		}
	}
	v.failed++
	v.last = now
	v.until = now.Add(a.after(v.failed))
	a.m[key] = a.list(v).PushBack(v)
}

// passed forgets key: whoever it is knows the password.
func (a *attempts) passed(key string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.m[key]; ok {
		a.remove(e)
	}
}

// after is the wait that follows so many failures in a row.
func (a *attempts) after(failed int) time.Duration {
	if failed <= a.free {
		return 0
	}
	d := time.Second
	for n := a.free + 1; n < failed && d < a.most; n++ {
		d *= 2
	}
	return min(d, a.most)
}

// list is which of the two v is in.
func (a *attempts) list(v *attempt) *list.List {
	if v.failed <= a.free {
		return a.few
	}
	return a.many
}

func (a *attempts) remove(e *list.Element) {
	v := e.Value.(*attempt)
	a.list(v).Remove(e)
	delete(a.m, v.key)
}

// idle reports whether the attempt can be forgotten. One that is still waiting
// cannot, which matters where the longest wait is set to more than attemptsIdle.
func (v *attempt) idle(now time.Time) bool {
	return now.Sub(v.last) >= attemptsIdle && !now.Before(v.until)
}

// attemptKey is what one count is kept for: a thing with a password, from one
// client. The thing is an account name or a link's token, and neither has a NUL
// in it.
//
// addr is a whole address, as clientAddr gives it and as a log would want it. It
// becomes a client here and nowhere else: an IPv6 address is counted as the /64 it
// is in, which is what one person is given, and in which they can be at a new
// address for every guess.
func attemptKey(what, addr string) string {
	if a, err := netip.ParseAddr(addr); err == nil {
		if a = a.Unmap(); a.Is6() {
			addr = netip.PrefixFrom(a, 64).Masked().String()
		} else {
			addr = a.String()
		}
	}
	return what + "\x00" + addr
}

// turn takes one of the places there are, waiting for one as long as the request
// it is for lasts. False is a request that ended first, and then there is nobody
// to answer. Whoever gets a place gives it back with done.
func turn(ctx context.Context, places chan struct{}) (done func(), ok bool) {
	select {
	case places <- struct{}{}:
		return func() { <-places }, true
	case <-ctx.Done():
		return nil, false
	}
}

// guessPassword checks a password somebody typed for an account, and counts it.
// key is what it is counted for, and the caller has looked at its wait already. A
// wait that is not 0 means it has to wait after all, and nobody has looked at the
// password.
//
// Every route where somebody types their account's password goes through here, so
// that what is wrong on one counts on the others: whoever is guessing takes the
// one that is left open.
//
// An error is a password that could not be checked. That is not a wrong one, and
// neither is one whose request ended while it waited for its turn; neither is
// counted.
func (s *Server) guessPassword(ctx context.Context, key, user, password string) (ok bool, wait time.Duration, err error) {
	done, ok := turn(ctx, s.checks)
	if !ok {
		return false, 0, context.Cause(ctx)
	}
	defer done()
	// Again, now that it is this one's turn. Guesses sent all at once were all let
	// past the first look, before any of them had failed.
	if wait := s.signins.wait(key); wait > 0 {
		return false, wait, nil
	}

	ok, err = s.cfg.Auth.Authenticate(ctx, user, password)
	if err != nil {
		passwordUnchecked(ctx, user, err)
		return false, 0, err
	}
	if !ok {
		s.signins.failed(key)
		return false, 0, nil
	}
	s.signins.passed(key)
	return true, 0, nil
}

// passwordUnchecked says in the log that a password could not be checked.
//
// In the log as well as in the answer, or the right system is never found: the
// answer goes to somebody who cannot do anything about it. The error names what
// could not be asked and never the password (see auth.Authenticate).
func passwordUnchecked(ctx context.Context, user string, err error) {
	if !left(ctx, err) {
		slog.Error("a password could not be checked", "user", user, "err", err)
	}
}

// left reports whether something failed because whoever asked for it is gone,
// which is no news about what was asked. The request is what knows: a command
// ended along with it says that it was killed, and not why.
func left(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled)
}

// retryAfter puts a wait on an answer, and returns it in whole seconds. Rounded
// up, or whoever does as it says comes back a moment too early.
func retryAfter(w http.ResponseWriter, wait time.Duration) int {
	n := int((wait + time.Second - 1) / time.Second)
	w.Header().Set("Retry-After", strconv.Itoa(n))
	return n
}

// signInMustWait answers a sign-in that came too early. It does not say whether
// the password was right, because nobody has looked.
func signInMustWait(w http.ResponseWriter, wait time.Duration) {
	mustWait(w, wait, "로그인에 여러 번 실패했습니다.")
}

// mustWait answers a password that came too early, with what happened and how
// long is left. The code makes the page show this sentence, which has the number
// in it.
func mustWait(w http.ResponseWriter, wait time.Duration, what string) {
	n := retryAfter(w, wait)
	writeJSON(w, http.StatusTooManyRequests, map[string]string{
		"error": fmt.Sprintf("%s %d초 뒤에 다시 시도해 주세요.", what, n),
		"code":  "wait",
	})
}

// clientAddr is the address a request came from, as far as this server can know.
//
// That is the other end of the connection, unless ForwardedFor says the other end
// is always the proxy. Then it is the last entry of X-Forwarded-For, the one the
// proxy appended. The ones before it came with the request, and going by them
// would let anybody be a new address with every guess.
func (s *Server) clientAddr(r *http.Request) string {
	if s.cfg.ForwardedFor {
		// Lines of one header are one list, in order.
		all := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		last := strings.TrimSpace(all[strings.LastIndexByte(all, ',')+1:])
		if a, err := netip.ParseAddr(last); err == nil {
			return a.Unmap().String()
		}
		// Some proxies put the port there too.
		if a, err := netip.ParseAddrPort(last); err == nil {
			return a.Addr().Unmap().String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
