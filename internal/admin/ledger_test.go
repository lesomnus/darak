package admin

import (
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
