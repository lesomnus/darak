package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/vfs"
)

// logoutReplicas is two servers sharing the record at path and the key, as two
// pods do.
func logoutReplicas(t *testing.T, path string) (a, b *harness) {
	t.Helper()
	replica := func() *harness {
		h := newHarness(t, fakeAuth{ok: true})
		s, err := New(Config{
			FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true},
			CookieKey: []byte(epochTestKey), SessionEpochPath: path,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.srv = s.Handler()
		return h
	}
	return replica(), replica()
}

// logoutAnother signs in again, not within the millisecond of the last time:
// two cookies of one account from one instant are the same cookie.
func logoutAnother(h *harness, user string) *http.Cookie {
	h.t.Helper()
	time.Sleep(2 * time.Millisecond)
	return h.login(user)
}

// logoutClears checks that an answer takes the cookie out of the browser.
func logoutClears(t *testing.T, cs []*http.Cookie) {
	t.Helper()
	if len(cs) != 1 || cs[0].Name != CookieName || cs[0].MaxAge >= 0 {
		t.Errorf("cookies = %v, want the session's deleted", cs)
	}
}

// logoutRecord is what the file at path holds.
func logoutRecord(t *testing.T, path string) map[string]int64 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]int64{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("the record is %s: %v", b, err)
	}
	return m
}

// A cookie somebody copied before the sign-out is as dead as the one the browser
// threw away, on whichever replica it is tried. The account's other device is
// not what was signed out of.
func TestSigningOutEndsThatSessionOnEveryReplica(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	a, b := logoutReplicas(t, path)
	here, elsewhere := logoutAnother(a, "alice"), logoutAnother(a, "alice")
	for _, h := range []*harness{a, b} {
		sessionIs(t, h, here, http.StatusOK, "before")
	}

	rec := a.do("POST", "/api/logout", nil, here)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout = %d %s, want 204", rec.Code, rec.Body)
	}
	logoutClears(t, rec.Result().Cookies())
	for name, h := range map[string]*harness{"the same server": a, "another replica": b} {
		sessionIs(t, h, here, http.StatusUnauthorized, "signed out, on "+name)
		sessionIs(t, h, elsewhere, http.StatusOK, "the other device, on "+name)
	}

	// The file says which session ended without being a way into it.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	msg, mac, _ := strings.Cut(here.Value, ".")
	if strings.Contains(string(raw), msg) || strings.Contains(string(raw), mac) {
		t.Errorf("the record %s holds part of the cookie", raw)
	}
}

// The part of a cookie before the dot can be written in more than one way and
// still be read as the same session, so a copy is not let off for being spelled
// differently from the one that was signed out.
func TestARespelledCookieIsStillSignedOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	s := epochSessions(path)
	tok, _ := s.Create("alice")
	respelled := tok[:4] + "\n" + tok[4:]
	epochWants(t, s, respelled, true, "before")
	s.Delete(tok)
	epochWants(t, s, tok, false, "signed out")
	epochWants(t, s, respelled, false, "signed out, spelled differently")
}

// What has no session to end is answered as ever, and leaves nothing behind:
// anybody can send these, and a record of them would be anybody's to grow.
func TestSigningOutOfNothingRecordsNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	h, _ := logoutReplicas(t, path)
	good := h.login("alice")
	old, _ := NewSessions(time.Millisecond, []byte(epochTestKey), nil).Create("alice")
	time.Sleep(5 * time.Millisecond)
	for name, c := range map[string]*http.Cookie{
		"no cookie":         nil,
		"a forged cookie":   {Name: CookieName, Value: good.Value + "x"},
		"an expired cookie": {Name: CookieName, Value: old},
	} {
		rec := h.do("POST", "/api/logout", nil, c)
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s: logout = %d %s, want 204", name, rec.Code, rec.Body)
		}
		logoutClears(t, rec.Result().Cookies())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the record was written (%v)", err)
	}
	// Twice is once: the second finds a session that has ended already.
	for range 2 {
		if rec := h.do("POST", "/api/logout", nil, good); rec.Code != http.StatusNoContent {
			t.Errorf("logout = %d %s, want 204", rec.Code, rec.Body)
		}
	}
	if m := logoutRecord(t, path); len(m) != 1 {
		t.Errorf("the record holds %v, want the one session", m)
	}
}

// Somebody who signs out of a shared machine walks away from it. If the session
// goes on, they are told; the browser's own copy goes all the same.
func TestASignOutThatCouldNotBeRecordedSaysSo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	h, _ := logoutReplicas(t, path)
	c := h.login("alice")

	fails := func(when string) {
		t.Helper()
		rec := h.do("POST", "/api/logout", nil, c)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: logout = %d %s, want 503", when, rec.Code, rec.Body)
		}
		logoutClears(t, rec.Result().Cookies())
		// The code is what makes the page show this sentence and not its own for
		// a 503.
		var v struct{ Error, Code string }
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v.Code != "sign-out-not-recorded" || v.Error == "" {
			t.Errorf("%s: answer = %s, %v", when, rec.Body, err)
		}
	}

	mend := sessionBreak(t, path)
	fails("the record cannot be written")
	sessionIs(t, h, c, http.StatusOK, "not signed out, as the answer says")
	mend()

	epochWrite(t, path, `{"bob":`)
	fails("the record cannot be read")
	// Not "no session": that would take the cookie away from everybody else too.
	sessionIs(t, h, c, http.StatusServiceUnavailable, "while it cannot be read")

	epochWrite(t, path, `{}`)
	if rec := h.do("POST", "/api/logout", nil, c); rec.Code != http.StatusNoContent {
		t.Fatalf("logout = %d %s, want 204", rec.Code, rec.Body)
	}
	sessionIs(t, h, c, http.StatusUnauthorized, "signed out")
}

// An ended session is kept for as long as its cookie would have worked. After
// that the cookie is refused for its age, and the entry is only weight.
func TestAnEndedSessionIsForgottenOnceItWouldHaveExpired(t *testing.T) {
	past, ahead := time.Now().Add(-time.Second).UnixMilli(), time.Now().Add(time.Hour).UnixMilli()
	body := fmt.Sprintf(`{"bob":17000,"ended:old":%d,"ended:current":%d}`, past, ahead)
	for name, write := range map[string]func(s *Sessions, tok string){
		"signing out":               func(s *Sessions, tok string) { s.Delete(tok) },
		"closing all of somebody's": func(s *Sessions, _ string) { s.DeleteOthers("alice", "") },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "epochs.json")
			epochWrite(t, path, body)
			s := epochSessions(path)
			tok, _ := s.Create("alice")
			write(s, tok)
			m := logoutRecord(t, path)
			if _, ok := m["ended:old"]; ok {
				t.Errorf("the record still holds the one that expired: %v", m)
			}
			if m["ended:current"] != ahead || m["bob"] != 17000 || len(m) != 3 {
				t.Errorf("the record holds %v, want the rest kept and one thing added", m)
			}
		})
	}
}

// Signing in and out in a loop fills the record up to a point. Past it a
// sign-out still ends the session, by the means that takes no room: all of the
// account's at once. Nobody else's are touched.
func TestAFullRecordClosesTheAccountsSessionsInstead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	full := map[string]int64{}
	for i := range endedMost {
		full[fmt.Sprintf("ended:%d", i)] = time.Now().Add(time.Hour).UnixMilli()
	}
	b, _ := json.Marshal(full)
	epochWrite(t, path, string(b))

	s := epochSessions(path)
	elsewhere, _ := s.Create("alice")
	bob, _ := s.Create("bob")
	time.Sleep(2 * time.Millisecond)
	here, _ := s.Create("alice")
	s.Delete(here) // at once: the instant it was issued in is no way past this
	for name, r := range map[string]*Sessions{"here": s, "another replica": epochSessions(path)} {
		epochWants(t, r, here, false, name+", signed out")
		epochWants(t, r, elsewhere, false, name+", the account's other session")
		epochWants(t, r, bob, true, name+", somebody else's")
	}
	if m := logoutRecord(t, path); len(m) != endedMost+1 {
		t.Errorf("the record holds %d entries, want the %d and one epoch", len(m), endedMost)
	}
	time.Sleep(2 * time.Millisecond)
	again, _ := s.Create("alice")
	epochWants(t, s, again, true, "signed in again")
}

// A record from before there was anything but epochs is read as it is, and what
// is added to it is something the version that wrote it can read too: a map from
// names to numbers. That version goes on closing what it closed, does not know a
// session that was signed out of, and keeps the entry for the one that does.
func TestTheRecordIsReadableByTheVersionBefore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	s := epochSessions(path)
	bob, _ := s.Create("bob")
	alice, _ := s.Create("alice")
	epochWrite(t, path, fmt.Sprintf(`{"bob":%d}`, time.Now().Add(time.Second).UnixMilli()))
	epochWants(t, s, bob, false, "closed in an old record")
	epochWants(t, s, alice, true, "not closed in it")

	s.Delete(alice)
	m := logoutRecord(t, path)
	if len(m) != 2 || m["bob"] == 0 {
		t.Fatalf("the record holds %v, want bob's epoch and one more", m)
	}
	// What the version before does to it: reads the map, sets one, writes it whole.
	m["carol"] = 17000
	b, _ := json.Marshal(m)
	epochWrite(t, path, string(b))
	epochWants(t, s, alice, false, "signed out, after the older version wrote")
}

// With no file the record is this process's own, and it works the same there.
func TestSigningOutWorksWithNoRecordConfigured(t *testing.T) {
	s := NewSessions(time.Hour, nil, nil)
	tok, _ := s.Create("alice")
	s.Delete(tok)
	epochWants(t, s, tok, false, "signed out")
}
