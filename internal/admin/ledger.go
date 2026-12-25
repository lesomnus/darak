package admin

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/lesomnus/darak/internal/run"
)

// Whose an account is, as the roster says.
//
// A sign-in with the company account reaches the account its address names
// (internal/server). Where the roster also declares the person — `sso_subject`,
// their `sub` at the identity provider — the sign-in has to be that person as
// well. This reads those declarations for the sign-in and for every request
// that comes with a key, which is far too often for a subprocess each time. So
// it keeps the last answer for a few seconds, as routing does (views.go).
//
// Unlike routing, it does not go on serving an old answer for ever when the
// roster cannot be read: a declaration added while usersync was failing would
// never be enforced. The last answer is good for a minute, and after that the
// question fails, and whatever asked it refuses.

const (
	// ledgerTTL is how long a roster read is reused.
	ledgerTTL = 5 * time.Second
	// ledgerStale is how long the last good read stands in for one that failed.
	ledgerStale = time.Minute
	// ledgerTimeout is how long one read may take: far longer than printing the
	// roster should, and no longer because everybody who asks waits for the one
	// read. A command that hangs has to be given up on rather than waited for.
	ledgerTimeout = 10 * time.Second
)

// Ledger answers whose an account is, as the roster declares it.
type Ledger struct {
	runner run.Runner
	bin    string
	now    func() time.Time

	// waiting, if set, runs where a caller is about to wait for a read that is not
	// its own, so a test can tell that it has got there.
	waiting func()

	// mu guards what follows and is not held while the roster is read.
	mu       sync.Mutex
	subjects map[string]string
	at       time.Time // when subjects was read
	failed   time.Time // when a failed read last ended, so a broken roster is not re-run on every request
	err      error
	reading  *ledgerRead // the read that is under way, if one is
}

// ledgerRead is one read of the roster and, once done is closed, how it ended.
type ledgerRead struct {
	done     chan struct{}
	subjects map[string]string
	err      error
}

// errLedgerUnfinished is how a read ended that never came to an end, which only
// a panic does to one.
var errLedgerUnfinished = errors.New("the read of the roster was broken off")

// NewLedger reads the roster with usersyncBin ("usersync" if empty) through
// runner (run.Exec if nil).
func NewLedger(runner run.Runner, usersyncBin string) *Ledger {
	if runner == nil {
		runner = run.Exec{}
	}
	if usersyncBin == "" {
		usersyncBin = "usersync"
	}
	return &Ledger{runner: runner, bin: usersyncBin, now: time.Now}
}

// Subjects returns the declared subject of every account that has one, keyed by
// account. The map is shared: do not change it.
//
// One read is made at a time, by the caller that found it was needed, and whoever
// comes while it is under way waits for its answer. They wait even if the last
// good one could still stand in: that is for a roster that cannot be read, and
// this one may be about to answer, with a declaration that was just added. Those
// who wait leave when ctx ends, with its error, which says nothing about the
// roster and is not kept. The one who reads stays to the end of the read, because
// there is nobody else to finish it.
func (l *Ledger) Subjects(ctx context.Context) (map[string]string, error) {
	l.mu.Lock()
	now := l.now()
	if l.subjects != nil && now.Sub(l.at) < ledgerTTL {
		defer l.mu.Unlock()
		return l.subjects, nil
	}
	if l.err != nil && now.Sub(l.failed) < ledgerTTL {
		defer l.mu.Unlock()
		return l.standIn(now, l.err)
	}
	if r := l.reading; r != nil {
		l.mu.Unlock()
		return l.wait(ctx, r)
	}
	r := &ledgerRead{done: make(chan struct{}), err: errLedgerUnfinished}
	l.reading = r
	l.mu.Unlock()

	// Deferred so that a panic does not leave a read that everybody waits for and
	// nobody is making.
	defer func() {
		l.mu.Lock()
		l.reading = nil
		l.mu.Unlock()
		close(r.done)
	}()
	r.subjects, r.err = l.read(ctx)

	l.mu.Lock()
	defer l.mu.Unlock()
	if r.err != nil {
		// From when it ended: a read that timed out took longer than a failure is
		// kept, and counted from its start would be tried again by whoever is next.
		l.failed, l.err = l.now(), r.err
		return l.standIn(now, r.err)
	}
	l.subjects, l.at, l.err = r.subjects, now, nil
	return r.subjects, nil
}

// wait returns the answer of a read somebody else is making, or ctx's error if
// that is over first.
//
// The answer is taken from the read and not from what is kept: one that took
// longer than ledgerTTL is already too old to be reused, and everybody who waited
// for it would go and make another, one after the other.
func (l *Ledger) wait(ctx context.Context, r *ledgerRead) (map[string]string, error) {
	if l.waiting != nil {
		l.waiting()
	}
	select {
	case <-r.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if r.err == nil {
		return r.subjects, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.standIn(l.now(), r.err)
}

// read asks usersync for the roster and picks the declarations out of it.
//
// The answer is for everybody, so the read does not end with the request that
// happened to ask: a client that disconnected would kill the command, and its
// failure would be kept as if the roster itself could not be read. Without the
// request's end it needs one of its own.
func (l *Ledger) read(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerTimeout)
	defer cancel()
	d, err := ReadDeclaration(ctx, l.runner, l.bin)
	if err != nil {
		return nil, err
	}
	subjects := map[string]string{}
	for _, u := range d.Users {
		if u.SSOSubject != "" {
			subjects[u.Name] = u.SSOSubject
		}
	}
	return subjects, nil
}

// standIn answers for a read that failed with err: with the last good one while
// that is recent enough, and with the failure after that. Caller holds the lock.
func (l *Ledger) standIn(now time.Time, err error) (map[string]string, error) {
	if l.subjects != nil && now.Sub(l.at) < ledgerStale {
		return l.subjects, nil
	}
	return nil, fmt.Errorf("admin: whose each account is cannot be read: %w", err)
}

// Subject returns the subject the roster declares for account, or "" when it
// declares none.
func (l *Ledger) Subject(ctx context.Context, account string) (string, error) {
	subjects, err := l.Subjects(ctx)
	if err != nil {
		return "", err
	}
	return subjects[account], nil
}
