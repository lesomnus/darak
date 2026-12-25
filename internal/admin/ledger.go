package admin

import (
	"context"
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
	// roster should, and no longer because everybody who asks waits behind the one
	// read. A command that hangs has to be given up on rather than waited for.
	ledgerTimeout = 10 * time.Second
)

// Ledger answers whose an account is, as the roster declares it.
type Ledger struct {
	runner run.Runner
	bin    string
	now    func() time.Time

	mu       sync.Mutex
	subjects map[string]string
	at       time.Time // when subjects was read
	failed   time.Time // when a failed read last ended, so a broken roster is not re-run on every request
	err      error
}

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
func (l *Ledger) Subjects(ctx context.Context) (map[string]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.subjects != nil && now.Sub(l.at) < ledgerTTL {
		return l.subjects, nil
	}
	if l.err == nil || now.Sub(l.failed) >= ledgerTTL {
		// The answer is for everybody, so the read does not end with the request
		// that happened to ask: a client that disconnected would kill the command,
		// and its failure would be kept as if the roster itself could not be read.
		// Without the request's end it needs one of its own.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerTimeout)
		defer cancel()
		d, err := ReadDeclaration(ctx, l.runner, l.bin)
		if err == nil {
			subjects := map[string]string{}
			for _, u := range d.Users {
				if u.SSOSubject != "" {
					subjects[u.Name] = u.SSOSubject
				}
			}
			l.subjects, l.at, l.err = subjects, now, nil
			return subjects, nil
		}
		// From when it ended: a read that timed out took longer than a failure is
		// kept, and counted from its start would be tried again by everyone waiting.
		l.failed, l.err = l.now(), err
	}
	if l.subjects != nil && now.Sub(l.at) < ledgerStale {
		return l.subjects, nil
	}
	return nil, fmt.Errorf("admin: whose each account is cannot be read: %w", l.err)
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
