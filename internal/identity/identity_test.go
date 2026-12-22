package identity

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

const idp = "https://idp.example.com"

func TestRecordFirstSignIn(t *testing.T) {
	s := NewLogins()
	got, err := s.Record("alice", idp, "s-alice", now)
	if err != nil {
		t.Fatal(err)
	}
	if got != (Recorded{New: true}) {
		t.Errorf("first sign-in recorded %+v", got)
	}
	if account, ok := s.BySubject(idp, "s-alice"); !ok || account != "alice" {
		t.Errorf("BySubject = %q, %v", account, ok)
	}
	list := s.List()
	if len(list) != 1 || list[0] != (Login{Account: "alice", Issuer: idp, Subject: "s-alice", Since: now, Last: now}) {
		t.Errorf("List = %+v", list)
	}
}

func TestRecordSameSubjectKeepsSince(t *testing.T) {
	s := NewLogins()
	if _, err := s.Record("alice", idp, "s-alice", now); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Hour)
	got, err := s.Record("alice", idp, "s-alice", later)
	if err != nil {
		t.Fatal(err)
	}
	if got.New || got.Was != "" || got.From != "" {
		t.Errorf("a repeat sign-in recorded %+v", got)
	}
	if l := s.List()[0]; !l.Since.Equal(now) || !l.Last.Equal(later) {
		t.Errorf("since %v last %v; want %v and %v", l.Since, l.Last, now, later)
	}
}

// Another person signing in to an account takes over its record: the old
// subject no longer reaches it. This is also what a reassigned address looks
// like, so the caller is told what it replaced.
func TestRecordAnotherSubjectTakesOver(t *testing.T) {
	s := NewLogins()
	if _, err := s.Record("alice", idp, "s-old", now); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Hour)
	got, err := s.Record("alice", idp, "s-new", later)
	if err != nil {
		t.Fatal(err)
	}
	if got != (Recorded{New: true, Was: "s-old"}) {
		t.Errorf("takeover recorded %+v", got)
	}
	if _, ok := s.BySubject(idp, "s-old"); ok {
		t.Error("the replaced subject still reaches the account")
	}
	if l := s.List()[0]; l.Subject != "s-new" || !l.Since.Equal(later) {
		t.Errorf("record = %+v", l)
	}
}

// One person answers for one account: signing in to another moves them.
func TestRecordMovesASubject(t *testing.T) {
	s := NewLogins()
	if _, err := s.Record("alice", idp, "s1", now); err != nil {
		t.Fatal(err)
	}
	got, err := s.Record("bob", idp, "s1", now)
	if err != nil {
		t.Fatal(err)
	}
	if got != (Recorded{New: true, From: "alice"}) {
		t.Errorf("move recorded %+v", got)
	}
	if account, _ := s.BySubject(idp, "s1"); account != "bob" {
		t.Errorf("s1 reaches %q", account)
	}
	if list := s.List(); len(list) != 1 || list[0].Account != "bob" {
		t.Errorf("List = %+v", list)
	}
}

func TestIssuerIsPartOfTheSubject(t *testing.T) {
	s := NewLogins()
	if _, err := s.Record("alice", idp, "same", now); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.BySubject("https://other.example.com", "same"); ok {
		t.Error("a subject at another issuer reached the account")
	}
}

func TestRecordRefusesNobody(t *testing.T) {
	s := NewLogins()
	for _, c := range []struct{ account, issuer, subject string }{
		{"alice", idp, ""},
		{"alice", "", "s"},
		{"Not An Account", idp, "s"},
		{"../x", idp, "s"},
	} {
		if _, err := s.Record(c.account, c.issuer, c.subject, now); err == nil {
			t.Errorf("Record(%q, %q, %q) was accepted", c.account, c.issuer, c.subject)
		}
	}
	if len(s.List()) != 0 {
		t.Errorf("something was recorded: %+v", s.List())
	}
}

func TestForget(t *testing.T) {
	s := NewLogins()
	if _, err := s.Record("alice", idp, "s1", now); err != nil {
		t.Fatal(err)
	}
	if err := s.Forget("alice"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.BySubject(idp, "s1"); ok {
		t.Error("a forgotten record still reaches the account")
	}
	if err := s.Forget("alice"); err == nil {
		t.Error("forgetting nothing succeeded")
	}
}

func TestOpenLoginsRefusesAContradictoryFile(t *testing.T) {
	for name, body := range map[string]string{
		"not json":       `{`,
		"twice":          `[{"account":"a","issuer":"i","subject":"s1"},{"account":"a","issuer":"i","subject":"s2"}]`,
		"shared subject": `[{"account":"a","issuer":"i","subject":"s"},{"account":"b","issuer":"i","subject":"s"}]`,
		"bad account":    `[{"account":"A B","issuer":"i","subject":"s"}]`,
		"nobody":         `[{"account":"a","issuer":"i","subject":""}]`,
	} {
		path := filepath.Join(t.TempDir(), "sso-logins.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := OpenLogins(path, "", idp); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The file darak kept before: one account pinned under the old issuer only, one
// linked to the new one beside it, one pinned under the new one, one never
// signed in.
const oldMappings = `[
  {"account": "alice", "emails": ["alice@example.com"], "issuer": "https://old", "subject": "old-alice",
   "others": [{"issuer": "` + idp + `", "subject": "new-alice", "at": "2026-12-21T01:00:00Z"}],
   "approved_by": "trust-email", "approved_at": "2026-08-16T00:00:00Z", "updated_at": "2026-12-21T01:00:00Z"},
  {"account": "bob", "emails": ["bob@example.com"], "issuer": "https://old", "subject": "old-bob",
   "approved_at": "2026-08-18T00:00:00Z", "updated_at": "2026-08-18T00:00:00Z"},
  {"account": "carol", "emails": ["carol@example.com"], "issuer": "` + idp + `", "subject": "new-carol",
   "approved_at": "2026-12-10T00:00:00Z", "updated_at": "2026-12-11T00:00:00Z"},
  {"account": "dave", "emails": ["dave@example.com"], "approved_at": "2026-12-10T00:00:00Z"}
]`

func TestFromPins(t *testing.T) {
	got, err := FromPins([]byte(oldMappings), idp)
	if err != nil {
		t.Fatal(err)
	}
	want := []Login{
		{Account: "alice", Issuer: idp, Subject: "new-alice", Since: time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC), Last: time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)},
		{Account: "carol", Issuer: idp, Subject: "new-carol", Since: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), Last: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)},
	}
	if len(got) != len(want) {
		t.Fatalf("FromPins = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %+v; want %+v", i, got[i], want[i])
		}
	}
	if _, err := FromPins([]byte(`{`), idp); err == nil {
		t.Error("a malformed file was read")
	}
}

// The record starts from the old pins once, and the old file is left exactly
// as it was, for an older darak to find.
func TestOpenLoginsImportsOnce(t *testing.T) {
	dir := t.TempDir()
	path, legacy := filepath.Join(dir, "sso-logins.json"), filepath.Join(dir, "identities.json")
	if err := os.WriteFile(legacy, []byte(oldMappings), 0o600); err != nil {
		t.Fatal(err)
	}
	s, added, err := OpenLogins(path, legacy, idp)
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 2 {
		t.Errorf("imported %+v", added)
	}
	if account, ok := s.BySubject(idp, "new-alice"); !ok || account != "alice" {
		t.Errorf("alice's key does not reach her account: %q, %v", account, ok)
	}
	if _, ok := s.BySubject("https://old", "old-bob"); ok {
		t.Error("a pin at the old issuer was imported")
	}
	if b, _ := os.ReadFile(legacy); !bytes.Equal(b, []byte(oldMappings)) {
		t.Error("the old file was changed")
	}

	// Once there is a record, the old file is not read again: a person forgotten
	// since must not come back at the next restart.
	if err := s.Forget("alice"); err != nil {
		t.Fatal(err)
	}
	s, added, err = OpenLogins(path, legacy, idp)
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 0 {
		t.Errorf("imported again: %+v", added)
	}
	if _, ok := s.BySubject(idp, "new-alice"); ok {
		t.Error("a forgotten record came back from the old file")
	}
}

func TestOpenLoginsWithNoOldFile(t *testing.T) {
	dir := t.TempDir()
	s, added, err := OpenLogins(filepath.Join(dir, "sso-logins.json"), filepath.Join(dir, "identities.json"), idp)
	if err != nil || len(added) != 0 || len(s.List()) != 0 {
		t.Fatalf("s %+v, added %+v, err %v", s.List(), added, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenLogins(filepath.Join(dir, "other.json"), filepath.Join(dir, "broken.json"), idp); err == nil || !strings.Contains(err.Error(), "broken.json") {
		t.Errorf("a malformed old file: err = %v", err)
	}
}
