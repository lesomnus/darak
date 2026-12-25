package identity

import (
	"bytes"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Two file-backed stores over one path stand in for two replicas. A sign-in on
// one must be what a key on the other is matched by, and two sign-ins on
// different replicas must both survive rather than one clobbering the other.
func TestLoginReplicasAgree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sso-logins.json")
	a, _, err := OpenLogins(path, "", idp)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := OpenLogins(path, "", idp)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.Record("alice", idp, "s-alice", now); err != nil {
		t.Fatal(err)
	}
	if got, ok := b.BySubject(idp, "s-alice"); !ok || got != "alice" {
		t.Fatalf("replica B does not see alice's sign-in: %q, %v", got, ok)
	}
	if _, err := b.Record("bob", idp, "s-bob", now); err != nil {
		t.Fatal(err)
	}
	c, _, err := OpenLogins(path, "", idp)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.BySubject(idp, "s-alice"); !ok {
		t.Error("alice was lost when bob signed in on another replica")
	}
	if _, ok := c.BySubject(idp, "s-bob"); !ok {
		t.Error("bob's sign-in did not persist")
	}
}

// logged collects what the test logs through slog, and puts the default back
// after. Setting a default also points the log package at it, so that is put
// back as well.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	was, out, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	t.Cleanup(func() {
		slog.SetDefault(was)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	return &b
}

// rejected is a sign-in record whose third entry names nobody. The two before
// it are good, and neither is what openGood recorded.
const rejected = `[
  {"account": "dave", "issuer": "` + idp + `", "subject": "s-dave"},
  {"account": "alice", "issuer": "` + idp + `", "subject": "s-other"},
  {"account": "bob", "issuer": "` + idp + `", "subject": ""}
]`

// openGood opens a store that has read a good record of alice and bob.
func openGood(t *testing.T) (string, *Logins) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sso-logins.json")
	s, _, err := OpenLogins(path, "", idp)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"alice", "bob"} {
		if _, err := s.Record(account, idp, "s-"+account, now); err != nil {
			t.Fatal(err)
		}
	}
	return path, s
}

// A record that fails validation changes nothing: the accounts answer as they
// did, rather than as the entries ahead of the bad one say. It is reported once
// and not read again until the file changes, and then a good one is taken up.
func TestARejectedRecordLeavesTheLastOneInPlace(t *testing.T) {
	path, s := openGood(t)
	logs := logged(t)
	if err := os.WriteFile(path, []byte(rejected), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		for _, account := range []string{"alice", "bob"} {
			if got, ok := s.BySubject(idp, "s-"+account); !ok || got != account {
				t.Errorf("BySubject(s-%s) = %q, %v; want %q as before", account, got, ok, account)
			}
			if got, ok := s.SubjectOf(account, idp); !ok || got != "s-"+account {
				t.Errorf("SubjectOf(%s) = %q, %v; want s-%s as before", account, got, ok, account)
			}
		}
		if got, ok := s.BySubject(idp, "s-dave"); ok {
			t.Errorf("an entry of the rejected record answers: s-dave is %q", got)
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("the rejected record was reported %d times; want once:\n%s", n, logs)
	}

	good := `[{"account": "carol", "issuer": "` + idp + `", "subject": "s-carol"}]`
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.BySubject(idp, "s-carol"); !ok || got != "carol" {
		t.Errorf("a good record that followed was not taken up: %q, %v", got, ok)
	}
	if _, ok := s.BySubject(idp, "s-alice"); ok {
		t.Error("an account the good record does not have still answers")
	}
}

// A read goes on with the last record, but a write does not put it over a file
// it could not read: what is in there is for a person to look at.
func TestAWriteDoesNotReplaceARejectedRecord(t *testing.T) {
	path, s := openGood(t)
	logged(t)
	if err := os.WriteFile(path, []byte(rejected), 0o600); err != nil {
		t.Fatal(err)
	}
	// Once with the file not looked at yet, and once after a read has given up
	// on it.
	for range 2 {
		if _, err := s.Record("carol", idp, "s-carol", now); err == nil {
			t.Error("a sign-in was recorded over a file that does not load")
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != rejected {
			t.Fatalf("the file was replaced: %s, %v", b, err)
		}
		if _, ok := s.BySubject(idp, "s-carol"); ok {
			t.Error("a sign-in that was not recorded answers")
		}
	}
}
