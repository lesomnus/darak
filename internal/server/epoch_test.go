package server

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/vfs"
)

const epochTestKey = "key-one-key-one-key-one-key-one!"

// epochSessions is one replica's sessions over the record at path.
func epochSessions(path string) *Sessions {
	return NewSessions(time.Hour, []byte(epochTestKey), newEpochStore(path))
}

// epochWrite puts body at path the way an operator would, and makes sure the
// file reads as changed even where two writes land in one tick of the clock the
// filesystem stamps with.
func epochWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	epochStamp += time.Second
	at := time.Now().Add(epochStamp)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

var epochStamp time.Duration

func epochWants(t *testing.T, s *Sessions, tok string, want bool, when string) {
	t.Helper()
	if _, ok := s.Lookup(tok); ok != want {
		t.Errorf("%s: the cookie verified = %v, want %v", when, ok, want)
	}
}

// epochErrors counts what is logged at error level while a test runs.
type epochErrors struct {
	mu sync.Mutex
	n  int
}

func (e *epochErrors) Enabled(context.Context, slog.Level) bool { return true }
func (e *epochErrors) WithAttrs([]slog.Attr) slog.Handler       { return e }
func (e *epochErrors) WithGroup(string) slog.Handler            { return e }
func (e *epochErrors) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		e.mu.Lock()
		e.n++
		e.mu.Unlock()
	}
	return nil
}

func (e *epochErrors) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.n
}

func epochCountErrors(t *testing.T) *epochErrors {
	t.Helper()
	e := &epochErrors{}
	was := slog.Default()
	slog.SetDefault(slog.New(e))
	t.Cleanup(func() { slog.SetDefault(was) })
	return e
}

// Closing one person's sessions must not re-open everybody else's: a record that
// does not parse is left exactly as it is, for an operator to look at, and the
// bump says it failed.
func TestABumpNeverReplacesARecordItCannotRead(t *testing.T) {
	for name, body := range map[string]string{
		"truncated": `{"bob":17000`,
		"empty":     ``,
		"null":      `null`,
		"not a map": `["bob"]`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "epochs.json")
			epochWrite(t, path, body)
			ep := newEpochStore(path)
			// Twice: the second time the bytes have been seen before, and having
			// seen them is not having read them.
			for i := range 2 {
				if err := ep.bump("alice", time.Now()); err == nil {
					t.Errorf("bump %d over a record that does not parse succeeded", i+1)
				}
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, []byte(body)) {
				t.Errorf("the record is now %q, %v; want it untouched", got, err)
			}
		})
	}
}

// The same where the store had a good record in memory when the file broke: what
// it remembers is not a licence to write over what it cannot read.
func TestABumpDoesNotRewriteABrokenRecordFromMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	ep := newEpochStore(path)
	if err := ep.bump("bob", time.Now()); err != nil {
		t.Fatal(err)
	}
	epochWrite(t, path, `{"bob":`)
	// Looked at by a request first, which is what makes the bad bytes ones the
	// store has already seen.
	s := NewSessions(time.Hour, []byte(epochTestKey), ep)
	tok, _ := s.Create("alice")
	epochWants(t, s, tok, false, "broken")
	if err := ep.bump("alice", time.Now()); err == nil {
		t.Error("the bump succeeded")
	}
	if got, _ := os.ReadFile(path); string(got) != `{"bob":` {
		t.Errorf("the record is now %q; want it untouched", got)
	}
}

// Not knowing whether a session was closed is not knowing that it is open. The
// refusal ends by itself once the record can be read — whether it was repaired
// or deleted, which are the two things an operator can do about it.
func TestSessionsAreRefusedWhileTheRecordCannotBeRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	epochWrite(t, path, `{}`)
	s := epochSessions(path)
	tok, _ := s.Create("alice")
	epochWants(t, s, tok, true, "before")

	epochWrite(t, path, `{"bob":17000`)
	epochWants(t, s, tok, false, "broken")
	epochWants(t, s, tok, false, "still broken")
	epochWants(t, epochSessions(path), tok, false, "broken, to a process that just started")

	epochWrite(t, path, `{"bob":17000}`)
	epochWants(t, s, tok, true, "repaired")

	epochWrite(t, path, `nonsense`)
	epochWants(t, s, tok, false, "broken again")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	epochWants(t, s, tok, true, "deleted")
	time.Sleep(2 * time.Millisecond)
	s.DeleteOthers("alice", "")
	epochWants(t, s, tok, false, "closed after the record was deleted")
}

// A record that cannot even be looked for is the same: here its directory is a
// file, which is an error for root too. Nothing about the record changes when
// the way to it comes back, so that must not be what the store waits for.
func TestSessionsAreRefusedWhileTheRecordCannotBeReached(t *testing.T) {
	root := t.TempDir()
	dir, aside := filepath.Join(root, "state"), filepath.Join(root, "aside")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "epochs.json")
	epochWrite(t, path, `{"bob":17000}`)
	s := epochSessions(path)
	tok, _ := s.Create("alice")
	epochWants(t, s, tok, true, "before")

	if err := os.Rename(dir, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	epochWants(t, s, tok, false, "out of reach")
	epochWants(t, epochSessions(path), tok, false, "out of reach, to a process that just started")
	if err := s.epochs.bump("alice", time.Now()); err == nil {
		t.Error("a bump with nowhere to write succeeded")
	}

	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(aside, dir); err != nil {
		t.Fatal(err)
	}
	epochWants(t, s, tok, true, "back")
}

// Every request looks the record up. One bad file is one line in the log, and a
// different bad file is another.
func TestAnUnreadableRecordIsLoggedOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	epochWrite(t, path, `{"bob":`)
	errs := epochCountErrors(t)
	s := epochSessions(path)
	tok, _ := s.Create("alice")
	for range 50 {
		s.Lookup(tok)
	}
	if n := errs.count(); n != 1 {
		t.Errorf("logged %d times for one bad file, want once", n)
	}
	epochWrite(t, path, `["bob"]`)
	for range 50 {
		s.Lookup(tok)
	}
	if n := errs.count(); n != 2 {
		t.Errorf("logged %d times for two bad files, want twice", n)
	}
}

// Two replicas' clocks differ, and the one that is behind must not re-open what
// the other closed.
func TestABumpNeverMovesAnEpochBackwards(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	a, b := epochSessions(path), epochSessions(path)
	now := time.Now()
	if err := a.epochs.bump("alice", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := b.epochs.bump("alice", now); err != nil {
		t.Fatal(err)
	}
	// Issued between the two: closed by the first bump, whatever the second says.
	tok, _ := a.Create("alice")
	for _, s := range []*Sessions{a, b, epochSessions(path)} {
		epochWants(t, s, tok, false, "after a bump from a slower clock")
	}
}

// What one replica closes is closed on the other, and neither loses the other's.
func TestReplicasSeeEachOthersBumps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	a, b := epochSessions(path), epochSessions(path)
	alice, _ := a.Create("alice")
	bob, _ := b.Create("bob")
	for _, s := range []*Sessions{a, b} {
		epochWants(t, s, alice, true, "alice before")
		epochWants(t, s, bob, true, "bob before")
	}
	time.Sleep(2 * time.Millisecond)
	a.DeleteOthers("alice", "")
	b.DeleteOthers("bob", "")
	for _, s := range []*Sessions{a, b, epochSessions(path)} {
		epochWants(t, s, alice, false, "alice after")
		epochWants(t, s, bob, false, "bob after")
	}
}

// A bump that could not be written is not half made: this replica goes on
// saying what the record says, which is what the caller is told as well.
func TestAFailedBumpChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	s := epochSessions(path)
	tok, _ := s.Create("alice")
	time.Sleep(2 * time.Millisecond)
	// A directory where the lock goes: the record reads, and cannot be written.
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.epochs.bump("alice", time.Now()); err == nil {
		t.Fatal("the bump succeeded")
	}
	epochWants(t, s, tok, true, "after a bump that failed")
	if err := os.Remove(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	if err := s.epochs.bump("alice", time.Now()); err != nil {
		t.Fatal(err)
	}
	epochWants(t, s, tok, false, "after one that did not")
}

// With no file configured the record is this process's own. A single replica
// still closes sessions; what it loses is only their being closed after a
// restart.
func TestWithNoRecordConfiguredSessionsAreStillClosed(t *testing.T) {
	srv, err := New(Config{FS: &vfs.FS{}, Auth: fakeAuth{ok: true}, CookieKey: []byte(epochTestKey)})
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]*Sessions{
		"a server":     srv.Sessions(),
		"bare session": NewSessions(time.Hour, nil, nil),
	} {
		tok, _ := s.Create("alice")
		bob, _ := s.Create("bob")
		time.Sleep(2 * time.Millisecond)
		s.DeleteOthers("alice", "")
		epochWants(t, s, tok, false, name+", closed")
		epochWants(t, s, bob, true, name+", somebody else's")
		again, _ := s.Create("alice")
		epochWants(t, s, again, true, name+", signed in again")
	}
}
