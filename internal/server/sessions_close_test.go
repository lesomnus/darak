package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
