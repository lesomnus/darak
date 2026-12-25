package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lesomnus/darak/internal/share"
	"github.com/lesomnus/darak/internal/vfs"
)

// unlockReplicas is two servers over the same files, links and cookie key file,
// or none, and a protected link to a file.
func unlockReplicas(t *testing.T, keyFile string) (a, b *harness, link shareView) {
	t.Helper()
	key, err := ReadCookieKey(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	links := share.NewStore()
	h := newHarness(t, fakeAuth{ok: true})
	replica := func() *harness {
		s, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, Shares: links, CookieKey: key})
		if err != nil {
			t.Fatal(err)
		}
		return &harness{t: t, srv: s.Handler(), root: h.root, doer: h.doer}
	}
	a, b = replica(), replica()
	alice := a.login("alice")
	hardenUpload(t, a, alice, "the file")
	return a, b, createShare(t, a, alice, "homes/alice/f.txt", "openme")
}

func unlockKeyFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cookie.key")
	if err := os.WriteFile(path, []byte(epochTestKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// unlockGive gives the link's password to h and returns the cookie for it.
func unlockGive(t *testing.T, h *harness, link shareView) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest("POST", "/s/"+link.Token, strings.NewReader("password=openme"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if strings.HasPrefix(c.Name, "darak_unlock_") {
			return c
		}
	}
	t.Fatalf("the right password = %d %s, and no unlock cookie", rec.Code, rec.Body)
	return nil
}

// unlockServes reports whether h serves the file to who has c, and not the form.
func unlockServes(h *harness, link shareView, c *http.Cookie) bool {
	rec := h.do("GET", "/s/"+link.Token, nil, c)
	return rec.Code == http.StatusOK && rec.Body.String() == "the file"
}

// The answer to the right password is a redirect, and behind a load balancer it
// may be followed to the other replica. That one must not ask again.
func TestAPasswordGivenToOneReplicaIsGivenToAll(t *testing.T) {
	a, b, link := unlockReplicas(t, unlockKeyFile(t))
	for name, at := range map[string][2]*harness{"a to b": {a, b}, "b to a": {b, a}} {
		c := unlockGive(t, at[0], link)
		if !unlockServes(at[0], link, c) || !unlockServes(at[1], link, c) {
			t.Errorf("%s: the cookie is not good on both", name)
		}
	}
}

// With no key to share, each server has one of its own, as its sessions do.
func TestWithoutASharedKeyAnUnlockIsForOneServer(t *testing.T) {
	a, b, link := unlockReplicas(t, "")
	c := unlockGive(t, a, link)
	if !unlockServes(a, link, c) {
		t.Error("the cookie is not good where it was given")
	}
	if unlockServes(b, link, c) {
		t.Error("the cookie is good on a server that shares no key")
	}
}

// Both cookies come from the one key file, and neither is worth anything as the
// other: a link's password opens a file and not an account, and an account is no
// way past a link's password.
func TestAnUnlockAndASessionAreNotEachOther(t *testing.T) {
	a, _, link := unlockReplicas(t, unlockKeyFile(t))
	unlock, session := unlockGive(t, a, link), a.login("alice")

	_, mac, _ := strings.Cut(session.Value, ".")
	// The link's token signed as a session is signed, which is what the cookie
	// would be if the key itself had been used.
	signed := NewSessions(0, []byte(epochTestKey), nil).sign(link.Token)
	for name, v := range map[string]string{"a session": session.Value, "a session's signature": mac, "the session key's signature": signed} {
		if unlockServes(a, link, &http.Cookie{Name: unlock.Name, Value: v}) {
			t.Errorf("%s unlocks the link", name)
		}
	}
	msg, _, _ := strings.Cut(session.Value, ".")
	for name, v := range map[string]string{"the cookie": unlock.Value, "it as a signature": msg + "." + unlock.Value} {
		if rec := a.do("GET", "/api/whoami", nil, &http.Cookie{Name: CookieName, Value: v}); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s is a session: %d %s", name, rec.Code, rec.Body)
		}
	}
}
