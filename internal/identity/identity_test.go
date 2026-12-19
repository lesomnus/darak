package identity

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var now = time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)

func approved(t *testing.T, account string, emails ...string) *Store {
	t.Helper()
	s := NewStore()
	if _, err := s.Approve(account, "https://idp", "", emails, "admin", now); err != nil {
		t.Fatalf("approve: %v", err)
	}
	return s
}

func TestByEmailIsCaseInsensitive(t *testing.T) {
	s := approved(t, "alice", "Alice@Example.COM")

	for _, in := range []string{"alice@example.com", "ALICE@EXAMPLE.COM", " alice@example.com "} {
		if got, ok := s.ByEmail(in); !ok || got != "alice" {
			t.Errorf("ByEmail(%q) = %q, %v; want alice, true", in, got, ok)
		}
	}
}

// An address answering for two accounts is not something to render as a
// warning: whichever way it resolved, one of the two would be somebody signing
// in as another person.
func TestLoadRefusesADuplicateAddress(t *testing.T) {
	s := NewStore()
	err := s.Load([]byte(`[
		{"account":"alice","emails":["shared@example.com"]},
		{"account":"bob","emails":["shared@example.com"]}
	]`))
	if err == nil {
		t.Fatal("loaded a file where one address answers for two accounts")
	}
}

func TestLoadRefusesAnImpossibleAccountName(t *testing.T) {
	s := NewStore()
	if err := s.Load([]byte(`[{"account":"-rf","emails":["a@example.com"]}]`)); err == nil {
		t.Fatal("loaded a mapping for a name that could never be an account")
	}
}

// The point of pinning: the address is only trusted until the directory object
// behind it is known, and after that a different object presenting the same
// address is refused rather than inheriting the account.
func TestPinRefusesADifferentSubject(t *testing.T) {
	s := approved(t, "alice", "alice@example.com")

	if err := s.Pin("alice", "https://idp", "object-1", now); err != nil {
		t.Fatalf("first pin: %v", err)
	}
	// Same object again is idempotent, not a conflict: this is every sign-in
	// after the first.
	if err := s.Pin("alice", "https://idp", "object-1", now); err != nil {
		t.Fatalf("re-pin of the same subject: %v", err)
	}
	err := s.Pin("alice", "https://idp", "object-2", now)
	if !errors.Is(err, ErrSubjectPinned) {
		t.Fatalf("second subject: err = %v; want ErrSubjectPinned", err)
	}
	if got, ok := s.BySubject("https://idp", "object-1"); !ok || got != "alice" {
		t.Errorf("BySubject after the refused pin = %q, %v; want alice, true", got, ok)
	}
	if _, ok := s.BySubject("https://idp", "object-2"); ok {
		t.Error("the refused subject was recorded anyway")
	}
}

// A subject is only unique within its issuer, so a second provider's subjects
// must not resolve against the first one's.
func TestSubjectIsScopedToItsIssuer(t *testing.T) {
	s := approved(t, "alice", "alice@example.com")
	if err := s.Pin("alice", "https://idp-a", "shared-id", now); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.BySubject("https://idp-b", "shared-id"); ok {
		t.Error("a subject from another issuer resolved")
	}
}

func TestAttachEmailRefusesOneThatAnswersElsewhere(t *testing.T) {
	s := approved(t, "alice", "alice@example.com")
	if _, err := s.Approve("bob", "https://idp", "", []string{"bob@example.com"}, "admin", now); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachEmail("alice", "bob@example.com", now); !errors.Is(err, ErrTaken) {
		t.Fatalf("err = %v; want ErrTaken", err)
	}
	if got, _ := s.ByEmail("bob@example.com"); got != "bob" {
		t.Errorf("bob's address now answers for %q", got)
	}
}

func TestApproveRefusesAnAddressTakenByAnother(t *testing.T) {
	s := approved(t, "alice", "alice@example.com")
	_, err := s.Approve("bob", "https://idp", "obj", []string{"alice@example.com"}, "admin", now)
	if !errors.Is(err, ErrTaken) {
		t.Fatalf("err = %v; want ErrTaken", err)
	}
	// Nothing may have been half-written: bob must not exist with a pinned
	// subject and no address.
	if _, ok := s.Get("bob"); ok {
		t.Error("the refused approval left a mapping behind")
	}
	if _, ok := s.BySubject("https://idp", "obj"); ok {
		t.Error("the refused approval pinned the subject anyway")
	}
}

func TestForgetRemovesEveryIndex(t *testing.T) {
	s := approved(t, "alice", "alice@example.com", "a@example.com")
	if err := s.Pin("alice", "https://idp", "obj", now); err != nil {
		t.Fatal(err)
	}
	if err := s.Forget("alice"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ByEmail("alice@example.com"); ok {
		t.Error("an address still resolves after Forget")
	}
	if _, ok := s.BySubject("https://idp", "obj"); ok {
		t.Error("the subject still resolves after Forget")
	}
}

func TestCheckReportsAccountsTheRosterDoesNotHave(t *testing.T) {
	s := approved(t, "alice", "alice@example.com")
	if _, err := s.Approve("erin", "https://idp", "", []string{"erin@example.com"}, "admin", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve("ghost", "https://idp", "", []string{"ghost@example.com"}, "admin", now); err != nil {
		t.Fatal(err)
	}

	got := s.Check(map[string]string{"alice": "active", "erin": "disabled"})
	want := []Problem{{Account: "erin", Code: "disabled"}, {Account: "ghost", Code: "unknown"}}
	if len(got) != len(want) {
		t.Fatalf("Check() = %+v; want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Check()[%d] = %+v; want %+v", i, got[i], want[i])
		}
	}
}

// Persistence has to survive a restart with every index intact, because the
// indexes are what the sign-in path reads.
func TestFileStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "identities.json")

	s, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve("alice", "https://idp", "obj", []string{"alice@example.com"}, "admin.kim", now); err != nil {
		t.Fatal(err)
	}

	back, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := back.ByEmail("alice@example.com"); !ok || got != "alice" {
		t.Errorf("ByEmail after reload = %q, %v", got, ok)
	}
	if got, ok := back.BySubject("https://idp", "obj"); !ok || got != "alice" {
		t.Errorf("BySubject after reload = %q, %v", got, ok)
	}
	m, _ := back.Get("alice")
	if m.ApprovedBy != "admin.kim" {
		t.Errorf("ApprovedBy = %q; want admin.kim", m.ApprovedBy)
	}
}

func TestFileStoreRefusesAMalformedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identities.json")
	if err := os.WriteFile(path, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStore(path); err == nil {
		t.Fatal("a malformed store loaded as empty, silently revoking every approval")
	}
}

const (
	oldIssuer = "https://old.example/v2.0"
	newIssuer = "https://new.example"
)

// The deployment changes its issuer: the account is found by who its person was
// at the old one, and answers to both names from then on -- the old one so that
// changing back is a change of configuration and nothing else.
func TestLinkKeepsWhoTheyWereAndAddsWhoTheyAre(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identities.json")
	s, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve("alice", oldIssuer, "old-alice", []string{"alice@example.com"}, "admin", now); err != nil {
		t.Fatal(err)
	}

	account, err := s.Link(Pin{Issuer: oldIssuer, Subject: "old-alice"}, newIssuer, "new-alice", now)
	if err != nil || account != "alice" {
		t.Fatalf("Link = %q, %v; want alice", account, err)
	}
	// Twice is once: every later sign-in says the same.
	if _, err := s.Link(Pin{Issuer: oldIssuer, Subject: "old-alice"}, newIssuer, "new-alice", now); err != nil {
		t.Fatalf("linking again: %v", err)
	}

	// As another replica, or after a restart, reads it.
	again, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for issuer, subject := range map[string]string{oldIssuer: "old-alice", newIssuer: "new-alice"} {
		if got, ok := again.BySubject(issuer, subject); !ok || got != "alice" {
			t.Errorf("BySubject(%q) = %q, %v; want alice", issuer, got, ok)
		}
	}
	m, _ := again.Get("alice")
	if m.Issuer != oldIssuer || m.Subject != "old-alice" {
		t.Errorf("the first pin was replaced: %q %q", m.Issuer, m.Subject)
	}
	if len(m.Others) != 1 {
		t.Fatalf("others = %v; want the new issuer once", m.Others)
	}

	// A darak from before this field drops it on its next write, which has to
	// leave a file that still signs people in through the old issuer.
	if err := again.Forget("alice"); err != nil {
		t.Fatal(err)
	}
	for issuer, subject := range map[string]string{oldIssuer: "old-alice", newIssuer: "new-alice"} {
		if got, ok := again.BySubject(issuer, subject); ok {
			t.Errorf("a forgotten mapping still answers for %q as %q", issuer, got)
		}
	}
}

func TestLinkRefusesAnybodyItCannotBeSureOf(t *testing.T) {
	s := NewStore()
	for account, subject := range map[string]string{"alice": "old-alice", "bob": "old-bob"} {
		if _, err := s.Approve(account, oldIssuer, subject, nil, "admin", now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Link(Pin{Issuer: oldIssuer, Subject: "old-alice"}, newIssuer, "new-alice", now); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		was     Pin
		subject string
		want    error
	}{
		"nobody was pinned as that":            {Pin{Issuer: oldIssuer, Subject: "old-carol"}, "new-carol", ErrNoMapping},
		"the same name at another issuer":      {Pin{Issuer: "https://elsewhere", Subject: "old-bob"}, "new-bob", ErrNoMapping},
		"somebody else is already that person": {Pin{Issuer: oldIssuer, Subject: "old-alice"}, "new-mallory", ErrSubjectPinned},
		"that person is already somebody else": {Pin{Issuer: oldIssuer, Subject: "old-bob"}, "new-alice", ErrTaken},
	} {
		t.Run(name, func(t *testing.T) {
			before, _ := s.Marshal()
			if _, err := s.Link(tc.was, newIssuer, tc.subject, now); !errors.Is(err, tc.want) {
				t.Errorf("Link: %v; want %v", err, tc.want)
			}
			if after, _ := s.Marshal(); string(after) != string(before) {
				t.Error("a refused link changed the mappings")
			}
		})
	}
	if _, err := s.Link(Pin{Issuer: oldIssuer}, newIssuer, "x", now); err == nil {
		t.Error("linked by an empty subject")
	}
	if _, err := s.Link(Pin{Issuer: oldIssuer, Subject: "old-bob"}, newIssuer, "", now); err == nil {
		t.Error("linked to an empty subject")
	}
}

// Pin and Approve meet an account that answers to two names.
func TestALinkedAccountIsPinnedAtBoth(t *testing.T) {
	s := NewStore()
	if _, err := s.Approve("alice", oldIssuer, "old-alice", nil, "admin", now); err != nil {
		t.Fatal(err)
	}
	if err := s.Pin("alice", newIssuer, "new-alice", now); !errors.Is(err, ErrSubjectPinned) {
		t.Fatalf("Pin under another issuer, by an address alone: %v; want it refused", err)
	}
	if _, err := s.Link(Pin{Issuer: oldIssuer, Subject: "old-alice"}, newIssuer, "new-alice", now); err != nil {
		t.Fatal(err)
	}
	for _, subject := range []string{"new-alice", "new-mallory"} {
		err := s.Pin("alice", newIssuer, subject, now)
		_, err2 := s.Approve("alice", newIssuer, subject, nil, "admin", now)
		if want := subject != "new-alice"; errors.Is(err, ErrSubjectPinned) != want || errors.Is(err2, ErrSubjectPinned) != want {
			t.Errorf("%s: Pin %v, Approve %v", subject, err, err2)
		}
	}
	m, _ := s.Get("alice")
	if m.Subject != "old-alice" || len(m.Others) != 1 {
		t.Errorf("approving again changed the pins: %+v", m)
	}
}

func TestLoadRefusesPinsThatContradict(t *testing.T) {
	for name, data := range map[string]string{
		"one person, two accounts": `[{"account":"alice","issuer":"i","subject":"a","others":[{"issuer":"n","subject":"x"}]},
			{"account":"bob","issuer":"i","subject":"b","others":[{"issuer":"n","subject":"x"}]}]`,
		"two people, one account": `[{"account":"alice","issuer":"i","subject":"a","others":[{"issuer":"i","subject":"x"}]}]`,
		"nobody":                  `[{"account":"alice","issuer":"i","subject":"a","others":[{"issuer":"n","subject":""}]}]`,
	} {
		if err := NewStore().Load([]byte(data)); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

func TestSubjectAtIsWhoAnAccountIsAtOneIssuer(t *testing.T) {
	s := NewStore()
	now := time.Now()
	if _, err := s.Approve("alice", "https://old", "o-alice", nil, "test", now); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.SubjectAt("alice", "https://new"); ok {
		t.Error("an account is somebody at an issuer it never signed in through")
	}
	if _, err := s.Link(Pin{Issuer: "https://old", Subject: "o-alice"}, "https://new", "n-alice", now); err != nil {
		t.Fatal(err)
	}
	for issuer, want := range map[string]string{"https://old": "o-alice", "https://new": "n-alice"} {
		if got, ok := s.SubjectAt("alice", issuer); !ok || got != want {
			t.Errorf("at %s = %q, %v", issuer, got, ok)
		}
	}
	if _, ok := s.SubjectAt("nobody", "https://old"); ok {
		t.Error("nobody is somebody")
	}
}
