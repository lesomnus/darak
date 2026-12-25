package helperpool

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/lesomnus/darak/internal/wire"
)

// Defaults for Config.
const (
	DefaultIdleTimeout = 5 * time.Minute
	DefaultMaxHelpers  = 64
	DefaultCredsTTL    = 30 * time.Second
	DefaultSettle      = 30 * time.Second
)

// Config tunes a Pool.
type Config struct {
	// Bin is the darak-helper binary; Root is the tree it serves.
	Bin  string
	Root string

	// IdleTimeout is how long an unused helper is kept. A helper is a process
	// and a few descriptors, so keeping one costs little and starting one costs
	// a fork+exec on the first request of every burst.
	IdleTimeout time.Duration

	// MaxHelpers caps concurrently running helpers. Reaching it evicts the least
	// recently used idle helper; if every helper is busy the request fails rather
	// than queueing behind an unrelated user. Set it above the expected number of
	// concurrent users.
	MaxHelpers int

	// CredsTTL is how long a credential lookup is reused before being refreshed.
	//
	// It is the delay between a team membership changing and the affected user
	// seeing it, so it trades staleness against an NSS round trip per request.
	// Group changes are rare and requests are not.
	CredsTTL time.Duration

	// Settle is how long after Evict every request of that user looks their
	// credentials up again, as if CredsTTL had run out.
	//
	// An eviction says that what the name service says of the user is about to
	// change, not that it has: whoever asks for one writes the change down first,
	// and something else applies it a second or two later. A request in between
	// finds the old groups, and kept for CredsTTL they would let somebody who was
	// taken out of a team go on in it for that long, just by being active at the
	// time.
	//
	// It costs a lookup per request, for that one user and that long. It ends
	// because a pool cannot know when the change has arrived, or whether it ever
	// will. One that comes later still is noticed within CredsTTL, like a change
	// nobody announced.
	//
	// Zero turns it off, and is not replaced by a default as it is in the other
	// fields. A server that evicts wants DefaultSettle.
	Settle time.Duration

	// Resolver looks up uid/gid/groups. Defaults to NSSResolver.
	Resolver Resolver

	// now is overridable so a test can let time pass without waiting for it.
	now func() time.Time

	// spawn is overridable so the pool's own tests can run without root. It is
	// called without the pool's lock, for several users at once.
	spawn func(Spec) (*Helper, error)

	// unlocked, if set, runs in acquire where it has let go of the lock, so a
	// test can put an eviction exactly there.
	unlocked func()

	// waiting, if set, runs where something is about to wait for a start that is
	// not its own, with the lock let go, so a test can tell that it has got there.
	waiting func()
}

type entry struct {
	user   string
	helper *Helper

	// inUse is the number of requests currently in flight. A helper is never
	// stopped while this is above zero: doing so would fail an operation that
	// has already been permitted, for a reason unrelated to it.
	inUse int

	idleSince time.Time
	creds     Creds
	credsAt   time.Time
	elem      *list.Element // position in lru
}

// starting stands for a helper that is being started. It is not an entry, and is
// kept in a map of its own, because there is nothing in it to hand out, stop or
// call idle: whatever walks the helpers cannot take it for one of them.
type starting struct {
	// done is closed, with the pool's lock held, once the start is over, however
	// it ended. It carries no outcome: whoever waited takes the lock, by which
	// time a helper that may be used is in the pool, and looks again.
	done chan struct{}
}

// Pool keeps one helper per user.
//
// One per user is not an optimisation, it is the model: a helper IS a user's
// credentials, so two users cannot share one and one user gains nothing from
// two. What the pool adds is deciding when to start, replace, and stop them.
type Pool struct {
	cfg Config

	mu      sync.Mutex
	helpers map[string]*entry
	// starts holds the users whose helper is being started, which happens without
	// the lock. A user is never in both: a start is entered only where there is no
	// helper, and nothing else puts one in helpers.
	starts map[string]*starting
	lru    *list.List // *entry, most recently used at the front
	closed bool

	// evictions counts Evict calls per user, so a lookup, and the start of a
	// helper with what it found, can tell that one happened while it ran. It outlives the entry on purpose: a user with no
	// helper yet is exactly the one whose first lookup may be overtaken. Per user,
	// so that a change to a whole team does not send everybody else back.
	evictions map[string]uint64

	// unsettled holds the users evicted within the last Settle, and when that is
	// over for each.
	unsettled map[string]time.Time
}

// New builds a Pool. Bin and Root are required.
func New(cfg Config) (*Pool, error) {
	if cfg.Bin == "" || cfg.Root == "" {
		return nil, fmt.Errorf("helperpool: Bin and Root are required")
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	if cfg.MaxHelpers <= 0 {
		cfg.MaxHelpers = DefaultMaxHelpers
	}
	if cfg.CredsTTL <= 0 {
		cfg.CredsTTL = DefaultCredsTTL
	}
	if cfg.Resolver == nil {
		cfg.Resolver = NSSResolver{}
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.spawn == nil {
		cfg.spawn = Spawn
	}
	return &Pool{
		cfg:     cfg,
		helpers: map[string]*entry{},
		starts:  map[string]*starting{},
		lru:     list.New(),

		evictions: map[string]uint64{},
		unsettled: map[string]time.Time{},
	}, nil
}

// Do runs one request as user.
func (p *Pool) Do(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error) {
	e, err := p.acquire(ctx, user)
	if err != nil {
		return nil, nil, err
	}
	defer p.release(e)
	return e.helper.Do(ctx, req)
}

// acquireAttempts bounds how often acquire starts over. One more try is enough
// for an entry that went away and for an eviction; needing several means the same
// user is being evicted faster than the name service answers.
const acquireAttempts = 5

// errOvertaken is tryAcquire finding that the pool changed while it was not
// holding the lock, in a way that leaves it without credentials it may use.
var errOvertaken = errors.New("helperpool: credentials changed while they were being looked up or a helper was being started with them")

// errWaited is tryAcquire having waited for a start that was not its own. It is
// not counted against acquireAttempts, because nothing went wrong. Nor is it a
// way to go on for ever: every wait ends with a start, and of those that waited
// for one that failed, one goes on to make its own and answers with that.
var errWaited = errors.New("helperpool: waited for a helper being started")

// acquire returns a helper for user, starting or replacing one as needed, with
// its in-flight count already incremented.
func (p *Pool) acquire(ctx context.Context, user string) (*entry, error) {
	for attempts := 0; attempts < acquireAttempts; {
		e, err := p.tryAcquire(ctx, user)
		switch err {
		case errWaited:
		case errOvertaken:
			attempts++
		default:
			return e, err
		}
	}
	return nil, fmt.Errorf("%w, %d times in a row for %q", errOvertaken, acquireAttempts, user)
}

func (p *Pool) tryAcquire(ctx context.Context, user string) (*entry, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrClosed
	}
	if s, ok := p.starts[user]; ok {
		p.mu.Unlock()
		if err := p.wait(ctx, s); err != nil {
			return nil, err
		}
		return nil, errWaited
	}
	e, cached := p.helpers[user]
	now := p.cfg.now()
	needCreds := !cached || now.Sub(e.credsAt) >= p.cfg.CredsTTL || now.Before(p.unsettled[user])
	evictions := p.evictions[user]
	p.mu.Unlock()
	if p.cfg.unlocked != nil {
		p.cfg.unlocked()
	}

	// Resolve outside the lock: it may shell out to NSS, which on a domain-joined
	// host can block on the network, and holding the pool lock through that would
	// stall every other user.
	var creds Creds
	var credsAt time.Time
	if needCreds {
		var err error
		if creds, err = p.cfg.Resolver.Resolve(ctx, user); err != nil {
			return nil, err
		}
		// From when they were found: what comes between here and their being used,
		// a wait for another start or the start itself, makes them no newer.
		credsAt = p.cfg.now()
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if p.closed {
			return nil, ErrClosed
		}

		if needCreds && p.evictions[user] != evictions {
			// The lookup began before the eviction, so it may hold the very groups the
			// eviction was there to take away.
			return nil, errOvertaken
		}

		e, cached = p.helpers[user]
		if !cached && !needCreds {
			// The entry seen above was evicted, reaped or pushed out in between.
			// Nothing was looked up, so creds is empty, which reads as root.
			return nil, errOvertaken
		}

		s, ok := p.starts[user]
		if !ok {
			break
		}
		// Somebody else's lookup came back first and a helper is being started with
		// what it found. That may differ from what was found here, and nothing says
		// which is the newer: a request that comes during a start does not look
		// anything up, so both had been asked for before it. An eviction is told
		// apart from that by its count. So the start is let be, and what was found
		// here is kept and held against the helper once there is one, which is what
		// would have happened had this lookup come back just after the start.
		p.mu.Unlock()
		err := p.wait(ctx, s)
		p.mu.Lock()
		if err != nil {
			return nil, err
		}
	}
	if cached {
		if !needCreds {
			return p.checkout(e), nil
		}
		e.creds, e.credsAt = creds, credsAt
		if creds.SameGroups(e.helper.Creds()) {
			return p.checkout(e), nil
		}
		// The user's memberships changed. The running helper holds the old set for
		// its whole life, so a new team would be invisible — and, worse, a removed
		// one would still work. Replace it. It is out of the pool before the lock is
		// let go below, so a request that comes while the new one is being started
		// waits for that and cannot get this one.
		p.retire(e)
	}

	if err := p.makeRoom(); err != nil {
		return nil, err
	}
	h, err := p.start(user, creds)
	if err != nil {
		return nil, err
	}
	// The lock was let go for that, so the questions from before it are asked
	// again. A helper that fails them was never in the pool, so nobody else has it
	// and nobody else would stop it.
	if p.closed {
		go h.Stop()
		return nil, ErrClosed
	}
	if p.evictions[user] != evictions {
		// It runs with what the eviction may have been there to take away, and
		// would for its whole life.
		go h.Stop()
		return nil, errOvertaken
	}
	e = &entry{user: user, helper: h, creds: creds, credsAt: credsAt}
	e.elem = p.lru.PushFront(e)
	p.helpers[user] = e
	return p.checkout(e), nil
}

// start starts a helper for user, letting go of the lock while it does: a fork
// and an exec take as long as the host makes them, and nobody else's request has
// anything to do with that. The user is in starts meanwhile, which keeps a second
// request from starting a second helper and has makeRoom count this one.
//
// The caller holds the lock and holds it again when this returns. It must then
// put the helper in the pool or stop it before letting go, because by then the
// user is out of starts and nothing but the caller knows that it runs.
func (p *Pool) start(user string, creds Creds) (*Helper, error) {
	s := &starting{done: make(chan struct{})}
	p.starts[user] = s
	p.mu.Unlock()
	// Deferred so that nothing, a panic included, leaves the user in starts, where
	// every later request of theirs would wait for a start that is not going on.
	defer func() {
		p.mu.Lock()
		delete(p.starts, user)
		close(s.done)
	}()
	return p.cfg.spawn(Spec{Bin: p.cfg.Bin, Root: p.cfg.Root, Creds: creds})
}

// wait waits for somebody else's start to be over, or for ctx, whichever is
// first. The caller does not hold the lock.
func (p *Pool) wait(ctx context.Context, s *starting) error {
	if p.cfg.waiting != nil {
		p.cfg.waiting()
	}
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// checkout marks an entry busy and most-recently-used. Caller holds the lock.
func (p *Pool) checkout(e *entry) *entry {
	e.inUse++
	p.lru.MoveToFront(e.elem)
	return e
}

func (p *Pool) release(e *entry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e.inUse--
	if e.inUse == 0 {
		e.idleSince = p.cfg.now()
		// A helper retired while it was busy is stopped by whoever drops the last
		// reference, so an in-flight request is never cut off mid-operation. The
		// question is about this entry: its user may have a new one by now.
		if p.helpers[e.user] != e {
			go e.helper.Stop()
		}
	}
}

// Evict ends user's helper now rather than when its credentials next expire.
//
// A helper keeps the groups it started with for its whole life, and the pool
// only notices a change when it re-resolves them (CredsTTL). That is fine for
// a grant — the next minute is soon enough — and not for a revocation, where
// the person must lose access when the operator says so. An in-flight request
// finishes; the next one starts a helper with the groups NSS has now. A lookup
// that is already running is told by the count, and its answer is not used. So is
// a helper that is being started: it is stopped as soon as it is there, without
// having served anybody.
//
// NSS may not have the change yet, so for Settle after this every request looks
// the groups up again: the first one after NSS has it finds the helper to be
// stale and replaces it. Another Evict starts that time over.
func (p *Pool) Evict(user string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.evictions[user]++
	if p.cfg.Settle > 0 {
		// Here as well as in Reap, so that what is kept is never more than was
		// evicted within one Settle, whether or not anybody calls that, and whether
		// or not there is such a user.
		p.forgetSettled()
		p.unsettled[user] = p.cfg.now().Add(p.cfg.Settle)
	}
	e, ok := p.helpers[user]
	if !ok {
		return
	}
	p.retire(e)
}

// forgetSettled drops the users whose eviction is long enough ago. Caller holds
// the lock.
func (p *Pool) forgetSettled() {
	now := p.cfg.now()
	for user, until := range p.unsettled {
		if !now.Before(until) {
			delete(p.unsettled, user)
		}
	}
}

// retire removes an entry from the pool, stopping it once it is idle. Caller
// holds the lock.
func (p *Pool) retire(e *entry) {
	delete(p.helpers, e.user)
	p.lru.Remove(e.elem)
	if e.inUse == 0 {
		go e.helper.Stop()
	}
}

// makeRoom enforces MaxHelpers, counting the helpers that are being started: they
// are about to run. Caller holds the lock.
func (p *Pool) makeRoom() error {
	p.reapLocked()
	for len(p.helpers)+len(p.starts) >= p.cfg.MaxHelpers {
		victim := p.lruIdle()
		if victim == nil {
			// Every helper is serving something, or is being started and will be
			// serving whoever started it. Failing here is better than
			// queueing: the caller would be waiting on an unrelated user's work,
			// with no bound on how long.
			return fmt.Errorf("helperpool: all %d helpers are in use", p.cfg.MaxHelpers)
		}
		p.retire(victim)
	}
	return nil
}

// lruIdle returns the least recently used entry with nothing in flight.
func (p *Pool) lruIdle() *entry {
	for el := p.lru.Back(); el != nil; el = el.Prev() {
		if e := el.Value.(*entry); e.inUse == 0 {
			return e
		}
	}
	return nil
}

// Reap stops helpers that have been idle longer than IdleTimeout. Call it
// periodically; acquire also reaps before starting a new helper, so a pool that
// keeps being used stays trimmed on its own.
func (p *Pool) Reap() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reapLocked()
	p.forgetSettled()
}

func (p *Pool) reapLocked() {
	cutoff := p.cfg.now().Add(-p.cfg.IdleTimeout)
	for el := p.lru.Back(); el != nil; {
		e := el.Value.(*entry)
		el = el.Prev()
		if e.inUse == 0 && e.idleSince.Before(cutoff) {
			p.retire(e)
		}
	}
}

// Len reports how many helpers are currently running. One that is being started
// is not among them yet.
func (p *Pool) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.helpers)
}

// Close stops every helper. In-flight requests are not interrupted; their
// helpers are stopped as they finish.
//
// A helper that is being started cannot be stopped yet. Whoever started it stops
// it when it is there, and Close waits for that, so that once it returns no
// helper is running that has not been told to stop or is not finishing a request.
// The wait has no limit, but it is only for the starts that were already going
// on: a closed pool begins no other.
func (p *Pool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for el := p.lru.Back(); el != nil; {
		e := el.Value.(*entry)
		el = el.Prev()
		p.retire(e)
	}
	for len(p.starts) > 0 {
		for _, s := range p.starts {
			// Taking the lock again after it is what waits for the helper to have
			// been stopped: the starter does not let go in between.
			p.mu.Unlock()
			_ = p.wait(context.Background(), s)
			p.mu.Lock()
			break
		}
	}
	return nil
}
