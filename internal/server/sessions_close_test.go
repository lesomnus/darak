package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/share"
	"github.com/lesomnus/darak/internal/vfs"
)

// sessionBreak makes the record of closed sessions at path one that reads and
// cannot be written, and returns what mends it. A directory sits where the
// store's lock goes, because opening that fails for root as well; a permission
// taken away would not.
func sessionBreak(t *testing.T, path string) (mend func()) {
	t.Helper()
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(path + ".lock"); err != nil {
			t.Fatal(err)
		}
	}
}

// sessionHarness is liveHarness with the record of closed sessions in a file of
// its own, so that a test can break it.
func sessionHarness(t *testing.T, opts ...func(*Config)) (h *harness, epochs string, evicted *[]string) {
	t.Helper()
	epochs = filepath.Join(t.TempDir(), "epochs.json")
	h, _, _, evicted = liveHarness(t, append(opts, func(c *Config) { c.SessionEpochPath = epochs })...)
	return h, epochs, evicted
}

// sessionIs asks who a cookie is, the way every page does first.
func sessionIs(t *testing.T, h *harness, c *http.Cookie, want int, when string) {
	t.Helper()
	if rec := h.do("GET", "/api/whoami", nil, c); rec.Code != want {
		t.Errorf("%s: the cookie answered %d %s, want %d", when, rec.Code, rec.Body, want)
	}
}

// sessionPost does an operation after every cookie issued so far, not within the
// millisecond they were issued in.
func sessionPost(t *testing.T, h *harness, by *http.Cookie, path, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	time.Sleep(2 * time.Millisecond)
	rec := h.do("POST", path, strings.NewReader(body), by)
	if rec.Code != want {
		t.Fatalf("POST %s %s = %d %s, want %d", path, body, rec.Code, rec.Body, want)
	}
	return rec
}

// sessionStillOpen checks that an answer says the operation was done and the
// sessions were not closed. The code is what makes the page show the sentence:
// without one it explains the 503 in words of its own, about something else.
func sessionStillOpen(t *testing.T, rec *httptest.ResponseRecorder, did string) {
	t.Helper()
	var v struct{ Error, Code string }
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(v.Error, did) || !strings.Contains(v.Error, "세션은 닫지 못했습니다") || v.Code != "sessions-open" {
		t.Errorf("answer = %+v; want it to say %q and that the sessions are open", v, did)
	}
}

// The password was changed; the other sign-ins were not closed. Somebody who
// changed it because it leaked has to be told the second as well as the first.
func TestAPasswordChangeSaysWhenOtherSessionsStayOpen(t *testing.T) {
	runner := &recordingRunner{}
	s := passwordServer(t, authFunc(func(_, password string) (bool, error) {
		return password == "old-password", nil
	}), runner)
	elsewhere, _ := s.sessions.Create("alice")
	mend := sessionBreak(t, s.sessions.epochs.path)
	errs := epochCountErrors(t)

	closed := func(current, next string) (bool, *httptest.ResponseRecorder) {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		w := change(t, s, "alice", "", current, next)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", w.Code, w.Body)
		}
		var v map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		b, ok := v["sessions_closed"].(bool)
		if !ok {
			t.Fatalf("answer = %s", w.Body)
		}
		return b, w
	}

	did, w := closed("old-password", "a-new-password")
	if did {
		t.Error("the answer says the other sessions were closed")
	}
	if runner.stdin == "" {
		t.Error("the password was not changed")
	}
	if errs.count() != 1 {
		t.Errorf("logged %d errors, want one", errs.count())
	}
	epochWants(t, s.sessions, elsewhere, true, "another sign-in, as the answer says")
	if cs := w.Result().Cookies(); len(cs) != 1 {
		t.Errorf("cookies = %v, want the caller's own re-issued", cs)
	} else {
		epochWants(t, s.sessions, cs[0].Value, true, "the caller's own")
	}

	mend()
	if did, _ := closed("old-password", "a-newer-password"); !did {
		t.Error("the answer says they were not closed when they were")
	}
	epochWants(t, s.sessions, elsewhere, false, "another sign-in, closed")
}

// A suspension that left the account's cookies working is not a success, and the
// answer is what the administrator goes by. Asking again is the retry.
func TestASuspensionThatCouldNotCloseSessionsSaysSo(t *testing.T) {
	h, epochs, evicted := sessionHarness(t)
	alice, bob := h.login("alice"), h.login("bob")
	mend := sessionBreak(t, epochs)
	const path, body = "/api/admin/users/bob/suspend", `{"suspended":true,"reason":"퇴사"}`

	rec := sessionPost(t, h, alice, path, body, http.StatusServiceUnavailable)
	sessionStillOpen(t, rec, "정지는 기록했습니다")
	// What did not need the record was still done.
	if len(*evicted) != 1 || (*evicted)[0] != "bob" {
		t.Errorf("evicted = %v, want bob's helper ended", *evicted)
	}
	sessionIs(t, h, bob, http.StatusOK, "not closed, as the answer says")

	mend()
	sessionPost(t, h, alice, path, body, http.StatusOK)
	sessionIs(t, h, bob, http.StatusUnauthorized, "after the retry")
	sessionIs(t, h, alice, http.StatusOK, "the administrator")
}

// The keys of a suspended account stop at once whether or not its sessions could
// be closed: the two do not depend on each other.
func TestASuspensionThatCouldNotCloseSessionsStillStopsKeys(t *testing.T) {
	keyed, _, _ := withKeys(t)
	h, epochs, _ := sessionHarness(t, keyed)
	alice := h.login("alice")
	sessionBreak(t, epochs)
	if rec := h.with("GET", "/api/whoami", "Bearer rt_carol", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("before = %d %s", rec.Code, rec.Body)
	}
	sessionPost(t, h, alice, "/api/admin/users/carol/suspend", `{"suspended":true}`, http.StatusServiceUnavailable)
	if rec := h.with("GET", "/api/whoami", "Bearer rt_carol", "", nil); rec.Code != http.StatusForbidden {
		t.Errorf("after = %d %s, want 403", rec.Code, rec.Body)
	}
}

// An administrator resets a password because it may have leaked, and whoever has
// it may be signed in already. The administrator's own reset is no different,
// except that they stay on the page they did it from.
func TestAnAdministratorsResetClosesTheAccountsSessions(t *testing.T) {
	h, _, _ := sessionHarness(t)
	alice, bob, carol := h.login("alice"), h.login("bob"), h.login("carol")

	rec := sessionPost(t, h, alice, "/api/admin/users/bob/password", `{"password":"a-new-password"}`, http.StatusNoContent)
	sessionIs(t, h, bob, http.StatusUnauthorized, "whose password was reset")
	sessionIs(t, h, carol, http.StatusOK, "somebody else")
	sessionIs(t, h, alice, http.StatusOK, "the administrator")
	if cs := rec.Result().Cookies(); len(cs) != 0 {
		t.Errorf("resetting somebody else's password set %v", cs)
	}

	rec = sessionPost(t, h, alice, "/api/admin/users/alice/password", `{"password":"a-new-password"}`, http.StatusNoContent)
	sessionIs(t, h, alice, http.StatusUnauthorized, "the administrator's sign-in from before their own reset")
	cs := rec.Result().Cookies()
	if len(cs) != 1 || cs[0].Name != CookieName {
		t.Fatalf("cookies = %v, want the administrator's own re-issued", cs)
	}
	sessionIs(t, h, cs[0], http.StatusOK, "the administrator after their own reset")
}

// A reset that was refused changed nothing, and closes nothing. One that breaks the
// rules is the caller's mistake and never gets as far as a command: a 503 would
// tell a script to send it again.
func TestAResetThatFailedClosesNoSessions(t *testing.T) {
	const target, reset = "/api/admin/users/bob/password", "smbpasswd -s -a bob"
	h, run := adminHarness(t)
	alice, bob := h.login("alice"), h.login("bob")

	for _, password := range []string{"", "short", `line-one\nline-two`} {
		rec := sessionPost(t, h, alice, target, `{"password":"`+password+`"}`, http.StatusBadRequest)
		if got := saidOf(t, rec); got.code != "password-rule" {
			t.Errorf("%q = %+v, want the code password-rule", password, got)
		}
		if containsCall(run.calls, reset) {
			t.Fatalf("%q got as far as smbpasswd", password)
		}
		sessionIs(t, h, bob, http.StatusOK, "after a reset that was refused")
	}

	run.err[reset] = errors.New("exit status 1")
	rec := sessionPost(t, h, alice, target, `{"password":"a-new-password"}`, http.StatusServiceUnavailable)
	if got := saidOf(t, rec); got.code != "password-not-changed" {
		t.Errorf("one that failed = %+v, want the code password-not-changed", got)
	}
	sessionIs(t, h, bob, http.StatusOK, "after a reset that failed")

	// And the one that works does close them, or the above says nothing.
	delete(run.err, reset)
	sessionPost(t, h, alice, target, `{"password":"a-new-password"}`, http.StatusNoContent)
	sessionIs(t, h, bob, http.StatusUnauthorized, "after a reset")
}

// Locking an account shuts every way in, as suspending it does: the cookies it
// has, its keys before the gate would next be asked, and the helper that is
// running. Unlocking lets the gate be asked again, and brings no cookie back.
func TestLockingAnAccountShutsEveryWayIn(t *testing.T) {
	keyed, _, _ := withKeys(t)
	// bob: this harness has a Samba account for alice and for him, and no one may
	// lock their own. His key reaches the account once he has signed in with SSO.
	h, _, evicted := sessionHarness(t, keyed, func(c *Config) {
		if _, err := c.Logins.Record("bob", keyIssuer, "p-bob", time.Now()); err != nil {
			t.Fatal(err)
		}
	})
	alice, bob := h.login("alice"), h.login("bob")
	key := func(want int, when string) {
		t.Helper()
		if rec := h.with("GET", "/api/whoami", "Bearer rt_bob", "", nil); rec.Code != want {
			t.Errorf("%s: a key answered %d %s, want %d", when, rec.Code, rec.Body, want)
		}
	}
	key(http.StatusOK, "before")

	sessionPost(t, h, alice, "/api/admin/users/bob/smb", `{"enabled":false}`, http.StatusNoContent)
	sessionIs(t, h, bob, http.StatusUnauthorized, "locked")
	key(http.StatusForbidden, "locked")
	if len(*evicted) != 1 || (*evicted)[0] != "bob" {
		t.Errorf("evicted = %v, want bob's helper ended", *evicted)
	}

	sessionPost(t, h, alice, "/api/admin/users/bob/smb", `{"enabled":true}`, http.StatusNoContent)
	key(http.StatusOK, "unlocked")
	sessionIs(t, h, bob, http.StatusUnauthorized, "a sign-in from before the lock, unlocked")
	if len(*evicted) != 1 {
		t.Errorf("evicted = %v, want nothing ended by unlocking", *evicted)
	}
}

// Both were done and neither did what it was for. The answer says both, and
// asking again is the retry.
func TestAResetOrLockThatCouldNotCloseSessionsSaysSo(t *testing.T) {
	for _, tt := range []struct{ op, body, did string }{
		{"password", `{"password":"a-new-password"}`, "비밀번호는 재설정했습니다"},
		{"smb", `{"enabled":false}`, "계정은 잠갔습니다"},
	} {
		t.Run(tt.op, func(t *testing.T) {
			h, epochs, evicted := sessionHarness(t)
			alice, bob := h.login("alice"), h.login("bob")
			mend := sessionBreak(t, epochs)
			path := "/api/admin/users/bob/" + tt.op

			rec := sessionPost(t, h, alice, path, tt.body, http.StatusServiceUnavailable)
			sessionStillOpen(t, rec, tt.did)
			sessionIs(t, h, bob, http.StatusOK, "not closed, as the answer says")
			if tt.op == "smb" && len(*evicted) != 1 {
				t.Errorf("evicted = %v, want the helper ended all the same", *evicted)
			}

			mend()
			sessionPost(t, h, alice, path, tt.body, http.StatusNoContent)
			sessionIs(t, h, bob, http.StatusUnauthorized, "after the retry")
		})
	}
}

// Not being able to tell whether a session was closed is a reason not to serve
// it, and none to destroy it: a state volume that could not be read for a moment
// would sign out everybody who asked for something in that moment. So a good
// cookie is a 503 that leaves it alone — also where a visitor would be served,
// because answering its owner as nobody would show them the public folders for
// their own — and one that was never good is refused as it always is.
func TestAnUnreadableRecordKeepsTheCookiesItCannotJudge(t *testing.T) {
	epochs := filepath.Join(t.TempDir(), "epochs.json")
	h := newHarness(t, fakeAuth{ok: true})
	s, err := New(Config{
		FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, Shares: share.NewStore(),
		AnonymousUser: "nobody", CookieKey: []byte(epochTestKey), SessionEpochPath: epochs,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	// One that only takes somebody signed in, and one that takes a visitor too.
	const signedIn, visitor = "/api/shares", "/api/whoami"

	good := h.login("alice")
	forged := &http.Cookie{Name: CookieName, Value: good.Value + "x"}
	old, _ := NewSessions(time.Millisecond, []byte(epochTestKey), nil).Create("alice")
	expired := &http.Cookie{Name: CookieName, Value: old}
	time.Sleep(5 * time.Millisecond)

	ask := func(path string, c *http.Cookie, want int, when string) *httptest.ResponseRecorder {
		t.Helper()
		rec := h.do("GET", path, nil, c)
		if rec.Code != want {
			t.Errorf("%s, %s = %d %s, want %d", when, path, rec.Code, rec.Body, want)
		}
		return rec
	}
	ask(signedIn, good, http.StatusOK, "before")

	epochWrite(t, epochs, `{"bob":`)
	errs := epochCountErrors(t)
	for _, path := range []string{signedIn, visitor} {
		rec := ask(path, good, http.StatusServiceUnavailable, "a good cookie")
		if c := rec.Header().Values("Set-Cookie"); len(c) != 0 {
			t.Errorf("%s set %v; want the cookie left alone", path, c)
		}
		// Without a code the page says what a 503 is in its own words, and here
		// they are the right ones.
		if strings.Contains(rec.Body.String(), `"code"`) {
			t.Errorf("%s answered %s; want no code", path, rec.Body)
		}
	}
	ask(signedIn, forged, http.StatusUnauthorized, "a forged cookie")
	ask(signedIn, expired, http.StatusUnauthorized, "an expired cookie")
	ask(signedIn, nil, http.StatusUnauthorized, "no cookie")
	for when, c := range map[string]*http.Cookie{"no cookie": nil, "a forged cookie": forged, "an expired cookie": expired} {
		if rec := ask(visitor, c, http.StatusOK, when); !strings.Contains(rec.Body.String(), `"nobody"`) {
			t.Errorf("%s, %s answered %s; want the visitor", when, visitor, rec.Body)
		}
	}
	if n := errs.count(); n != 1 {
		t.Errorf("logged %d errors, want one for the file and none for a request", n)
	}

	epochWrite(t, epochs, `{}`)
	for _, path := range []string{signedIn, visitor} {
		ask(path, good, http.StatusOK, "the same cookie once it can be read")
	}
}

// The retry need not say why again, and what was said the first time stays. The
// sessions are closed by it all the same, though nothing is written.
func TestTryingASuspensionAgainClosesSessionsAndKeepsTheReason(t *testing.T) {
	h, epochs, _ := sessionHarness(t)
	alice, bob := h.login("alice"), h.login("bob")
	reason := func() any {
		t.Helper()
		var st struct {
			Overlay struct {
				Users []struct{ Name, Reason, At string }
			}
		}
		if err := json.Unmarshal(h.do("GET", "/api/admin/live", nil, alice).Body.Bytes(), &st); err != nil || len(st.Overlay.Users) != 1 {
			t.Fatalf("live = %+v, %v", st, err)
		}
		return st.Overlay.Users[0]
	}
	const path = "/api/admin/users/bob/suspend"
	mend := sessionBreak(t, epochs)
	sessionPost(t, h, alice, path, `{"suspended":true,"reason":"퇴사"}`, http.StatusServiceUnavailable)
	was := reason()
	sessionIs(t, h, bob, http.StatusOK, "not closed")

	mend()
	sessionPost(t, h, alice, path, `{"suspended":true}`, http.StatusOK)
	sessionIs(t, h, bob, http.StatusUnauthorized, "after the retry")
	if now := reason(); now != was {
		t.Errorf("the suspension is %+v after the retry, and was %+v", now, was)
	}
}
