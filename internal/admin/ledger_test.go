package admin

import (
	"context"
	"errors"
	"testing"
	"time"
)

const ledgerRoster = `{"schema": 2, "groups": [], "users": [
  {"name": "alice", "uid": 3001, "status": "active", "sso_subject": "s-alice"},
  {"name": "bob", "uid": 3002, "status": "active"},
  {"name": "carol", "uid": 3003, "status": "disabled", "sso_subject": "s-carol"}]}`

func TestLedgerReadsDeclaredSubjects(t *testing.T) {
	r := &fakeRunner{out: map[string]string{"usersync roster": ledgerRoster}}
	l := NewLedger(r, "")
	for account, want := range map[string]string{"alice": "s-alice", "bob": "", "carol": "s-carol", "nobody": ""} {
		got, err := l.Subject(t.Context(), account)
		if err != nil || got != want {
			t.Errorf("Subject(%q) = %q, %v; want %q", account, got, err, want)
		}
	}
	if len(r.calls) != 1 {
		t.Errorf("read the roster %d times for four questions", len(r.calls))
	}
}

// A read is reused for a few seconds; a failed one stands in for a minute and
// then the question fails, so a declaration added while usersync was failing
// is not ignored for ever.
func TestLedgerFailsClosedOnceTheLastReadIsOld(t *testing.T) {
	clock := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	r := &fakeRunner{out: map[string]string{"usersync roster": ledgerRoster}}
	l := NewLedger(r, "usersync")
	l.now = func() time.Time { return clock }
	if got, err := l.Subject(t.Context(), "alice"); err != nil || got != "s-alice" {
		t.Fatalf("Subject = %q, %v", got, err)
	}

	r.err = map[string]error{"usersync roster": errors.New("roster does not load")}
	clock = clock.Add(10 * time.Second)
	if got, err := l.Subject(t.Context(), "alice"); err != nil || got != "s-alice" {
		t.Errorf("within a minute of a good read: %q, %v", got, err)
	}
	calls := len(r.calls)
	clock = clock.Add(time.Second)
	if _, err := l.Subject(t.Context(), "alice"); err != nil {
		t.Errorf("a second after a failure: %v", err)
	}
	if len(r.calls) != calls {
		t.Error("a failed read was retried at once")
	}
	clock = clock.Add(time.Minute)
	if got, err := l.Subject(t.Context(), "bob"); err == nil {
		t.Errorf("more than a minute after the last good read: %q, nil", got)
	}

	delete(r.err, "usersync roster")
	clock = clock.Add(ledgerTTL)
	if got, err := l.Subject(t.Context(), "carol"); err != nil || got != "s-carol" {
		t.Errorf("after the roster recovered: %q, %v", got, err)
	}
}

func TestLedgerWithNothingReadFails(t *testing.T) {
	r := &fakeRunner{err: map[string]error{"usersync roster": errors.New("no usersync")}}
	if _, err := NewLedger(r, "").Subject(t.Context(), "alice"); err == nil {
		t.Fatal("a roster that never loaded answered")
	}
}

// ledgerRunner answers with the roster and keeps the context it was given. Like
// a real command, it fails when that context is over.
type ledgerRunner struct {
	calls    int
	err      error // the context's error while the command ran
	deadline time.Time
	bounded  bool
}

func (r *ledgerRunner) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	r.calls++
	r.err = ctx.Err()
	r.deadline, r.bounded = ctx.Deadline()
	if r.err != nil {
		return "", r.err
	}
	return ledgerRoster, nil
}

// The answer is everybody's, so whoever happened to ask cannot end the read by
// going away: they would leave a failure behind for the others.
func TestLedgerReadOutlivesTheRequestThatAsked(t *testing.T) {
	r := &ledgerRunner{}
	l := NewLedger(r, "")
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := l.Subject(gone, "alice"); err != nil || got != "s-alice" {
		t.Errorf("asked by a request that is over: %q, %v; want s-alice", got, err)
	}
	if r.err != nil {
		t.Errorf("the command was given the request's cancellation: %v", r.err)
	}
	if got, err := l.Subject(t.Context(), "alice"); err != nil || got != "s-alice" {
		t.Errorf("the next request: %q, %v; want s-alice", got, err)
	}
	if r.calls != 1 {
		t.Errorf("read the roster %d times; want the first read kept", r.calls)
	}
}

// Everybody who asks waits for the one read, so it has an end of its own, which
// no request's deadline makes longer or shorter.
func TestLedgerReadIsBounded(t *testing.T) {
	for name, ctx := range map[string]func() (context.Context, context.CancelFunc){
		"no deadline": func() (context.Context, context.CancelFunc) { return context.WithCancel(t.Context()) },
		"a longer one": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(t.Context(), time.Hour)
		},
		"a shorter one": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(t.Context(), time.Second)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := ctx()
			defer cancel()
			r := &ledgerRunner{}
			before := time.Now()
			if _, err := NewLedger(r, "").Subjects(ctx); err != nil {
				t.Fatal(err)
			}
			after := time.Now()
			if !r.bounded {
				t.Fatal("the command was given no deadline")
			}
			if r.deadline.Before(before.Add(ledgerTimeout)) || r.deadline.After(after.Add(ledgerTimeout)) {
				t.Errorf("the command has %v; want %v", r.deadline.Sub(before), ledgerTimeout)
			}
		})
	}
}

// ledgerHung is a roster command that never answers: each run takes the whole
// of its time, by the test's clock, and is then given up on.
type ledgerHung struct {
	calls int
	clock *time.Time
}

func (r *ledgerHung) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	r.calls++
	*r.clock = r.clock.Add(ledgerTimeout)
	return "", context.DeadlineExceeded
}

// A read that timed out is a failure like any other, kept from when it ended.
// Counted from when it began it would be too old to keep already, and everybody
// waiting behind it would wait out a read of their own, one after another.
func TestLedgerKeepsTheFailureOfAReadThatTimedOut(t *testing.T) {
	clock := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	r := &ledgerHung{clock: &clock}
	l := NewLedger(r, "")
	l.now = func() time.Time { return clock }
	for range 3 {
		if _, err := l.Subjects(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v; want the timeout", err)
		}
	}
	if r.calls != 1 {
		t.Errorf("ran a command that hangs %d times for three questions; want once", r.calls)
	}
	clock = clock.Add(ledgerTTL)
	if _, err := l.Subjects(t.Context()); err == nil {
		t.Fatal("a roster that never loaded answered")
	}
	if r.calls != 2 {
		t.Errorf("ran %d times once the failure was old; want it tried again", r.calls)
	}
}
