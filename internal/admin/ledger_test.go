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

// ledgerHeld is a roster command that does not answer until it is told how.
type ledgerHeld struct {
	begun  chan struct{}
	answer chan error
}

func (r *ledgerHeld) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	r.begun <- struct{}{}
	select {
	case err := <-r.answer:
		return ledgerRoster, err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// newHeldLedger returns a Ledger whose reads are held, and what tells that a
// caller is about to wait for one of them.
func newHeldLedger() (*Ledger, *ledgerHeld, chan struct{}) {
	r := &ledgerHeld{begun: make(chan struct{}, 16), answer: make(chan error, 16)}
	l := NewLedger(r, "")
	waiting := make(chan struct{}, 16)
	l.waiting = func() { waiting <- struct{}{} }
	return l, r, waiting
}

type ledgerAnswer struct {
	subject string
	err     error
}

func askLedger(ctx context.Context, l *Ledger) <-chan ledgerAnswer {
	c := make(chan ledgerAnswer, 1)
	go func() {
		s, err := l.Subject(ctx, "alice")
		c <- ledgerAnswer{s, err}
	}()
	return c
}

// ledgerWithin receives from c. The limit, well under the read's own, is only
// there so that a caller that is stuck fails the test.
func ledgerWithin[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(ledgerTimeout / 2):
		t.Fatalf("timed out: %s", what)
		panic("unreachable")
	}
}

// Whoever waits for a read that somebody else is making can go when their client
// has. The read is not theirs: it goes on, and its answer is there for the next.
func TestLedgerWaiterLeavesWhenItsRequestEnds(t *testing.T) {
	l, r, waiting := newHeldLedger()
	first := askLedger(t.Context(), l)
	ledgerWithin(t, r.begun, "the roster is not being read")

	ctx, cancel := context.WithCancel(t.Context())
	second := askLedger(ctx, l)
	ledgerWithin(t, waiting, "the second caller does not wait for the read")
	cancel()
	if got := ledgerWithin(t, second, "a caller whose request is over still waits"); !errors.Is(got.err, context.Canceled) {
		t.Errorf("a caller whose request is over: %q, %v; want %v", got.subject, got.err, context.Canceled)
	}

	r.answer <- nil
	if got := ledgerWithin(t, first, "the read does not end"); got.err != nil || got.subject != "s-alice" {
		t.Errorf("the caller that reads: %q, %v; want s-alice", got.subject, got.err)
	}
	if got := ledgerWithin(t, askLedger(t.Context(), l), "the answer was not kept"); got.err != nil || got.subject != "s-alice" {
		t.Errorf("the next caller: %q, %v; want s-alice", got.subject, got.err)
	}
	if n := len(r.begun); n != 0 {
		t.Errorf("read the roster %d more times; want the first read kept", n)
	}
}

// However long the read took, and however it ended, it is the answer for all who
// waited: one that is already too old to be reused is no reason for each of them
// to make another.
func TestLedgerCallersDuringAReadShareIt(t *testing.T) {
	broken := errors.New("roster does not load")
	for name, end := range map[string]error{"that succeeds": nil, "that fails": broken} {
		t.Run(name, func(t *testing.T) {
			l, r, waiting := newHeldLedger()
			clock := make(chan time.Time, 1)
			clock <- time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
			l.now = func() time.Time {
				now := <-clock
				clock <- now
				return now
			}

			callers := []<-chan ledgerAnswer{askLedger(t.Context(), l)}
			ledgerWithin(t, r.begun, "the roster is not being read")
			for range 5 {
				callers = append(callers, askLedger(t.Context(), l))
				ledgerWithin(t, waiting, "a caller does not wait for the read")
			}
			clock <- (<-clock).Add(ledgerTTL + time.Second)
			r.answer <- end
			for _, c := range callers {
				got := ledgerWithin(t, c, "a caller got no answer from the read it waited for")
				if !errors.Is(got.err, end) || (end == nil && got.subject != "s-alice") {
					t.Errorf("got %q, %v; want s-alice or %v", got.subject, got.err, end)
				}
			}
			if n := len(r.begun); n != 0 {
				t.Errorf("read the roster %d more times for callers that waited for the first", n)
			}
		})
	}
}

// The last good answer stands in for a roster that cannot be read. While it is
// being read that is not known yet, so a caller waits, and gets the new one.
func TestLedgerCallerDuringAReadWaitsForTheNewAnswer(t *testing.T) {
	l, r, waiting := newHeldLedger()
	l.subjects, l.at = map[string]string{"alice": "s-before"}, time.Now().Add(-ledgerTTL)
	first := askLedger(t.Context(), l)
	ledgerWithin(t, r.begun, "the roster is not being read")
	second := askLedger(t.Context(), l)
	ledgerWithin(t, waiting, "a caller with an old answer does not wait for the read")
	r.answer <- nil
	for _, c := range []<-chan ledgerAnswer{first, second} {
		if got := ledgerWithin(t, c, "the read does not end"); got.err != nil || got.subject != "s-alice" {
			t.Errorf("got %q, %v; want s-alice", got.subject, got.err)
		}
	}
}

// A read that a panic broke off is over like any other, for those who wait and
// for the next. net/http recovers a handler's panic, so the server goes on.
func TestLedgerReadThatPanicsIsOver(t *testing.T) {
	l, _, waiting := newHeldLedger()
	begun, proceed := make(chan struct{}), make(chan struct{})
	l.runner = ledgerPanics{begun, proceed}
	recovered := make(chan any, 1)
	go func() {
		defer func() { recovered <- recover() }()
		_, _ = l.Subjects(t.Context())
	}()
	ledgerWithin(t, begun, "the roster is not being read")
	second := askLedger(t.Context(), l)
	ledgerWithin(t, waiting, "the second caller does not wait for the read")
	close(proceed)
	if ledgerWithin(t, recovered, "the read does not end") == nil {
		t.Error("the panic was swallowed")
	}
	if got := ledgerWithin(t, second, "a caller waits for a read that nobody makes"); got.err == nil {
		t.Errorf("a read that was broken off answered %q", got.subject)
	}
	l.runner = &ledgerRunner{}
	if got := ledgerWithin(t, askLedger(t.Context(), l), "the next caller waits for a read that nobody makes"); got.err != nil {
		t.Errorf("the next caller: %v", got.err)
	}
}

type ledgerPanics struct{ begun, proceed chan struct{} }

func (r ledgerPanics) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	r.begun <- struct{}{}
	<-r.proceed
	panic("boom")
}
