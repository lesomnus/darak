package identity

import (
	"path/filepath"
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
