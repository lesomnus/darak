package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// A roster that never matches the live layer is a conflict the caller may try
// again, not a server that is down.
func TestAChangeAgainstAMovingRosterIsAConflict(t *testing.T) {
	h, run := adminHarness(t)
	run.out["usersync roster"] = strings.TrimSuffix(run.out["usersync roster"], "}") +
		`,"source":{"roster_sha256":"abc","overlay_generation":7}}`

	rec := h.do("POST", "/api/teams/team-a/members", strings.NewReader(`{"user":"alice","member":true}`), h.login("bob"))
	if rec.Code != http.StatusConflict {
		t.Errorf("= %d %s, want 409", rec.Code, rec.Body)
	}
}

// "Cannot tell whether you are an admin" is 503 on both the operator's routes
// and the team ones. A 404 would tell an administrator the page is not there.
func TestAFailedAdminLookupIsUnavailableNotMissing(t *testing.T) {
	h, run := adminHarness(t)
	alice := h.login("alice")
	run.out["getent group admin"] = ""
	run.err["getent group admin"] = errors.New("getent group admin: signal: killed")

	for _, rt := range []struct{ method, path, body string }{
		{"GET", "/api/admin/users", ""},
		{"POST", "/api/teams/team-a/members", `{"user":"alice","member":true}`},
	} {
		if rec := h.do(rt.method, rt.path, strings.NewReader(rt.body), alice); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s = %d %s, want 503", rt.method, rt.path, rec.Code, rec.Body)
		}
	}
}

// What the pods report names them, their errors and the accounts whose sessions
// they closed. It is for whoever can make a change to follow, and to everybody
// else the route is not there — whatever they put in the query.
func TestTheStatusStreamIsForThoseWhoCanMakeAChange(t *testing.T) {
	h, _ := adminHarness(t)
	for user, want := range map[string]int{
		"alice": http.StatusOK, // an administrator who owns no team
		"bob":   http.StatusOK, // an owner who is no administrator
		"carol": http.StatusNotFound,
	} {
		rec := h.do("GET", "/api/teams/status?generation=1", nil, h.login(user))
		if rec.Code != want {
			t.Errorf("status as %s = %d %s, want %d", user, rec.Code, rec.Body, want)
		}
		if got := strings.HasPrefix(rec.Body.String(), "data: {"); got != (want == http.StatusOK) {
			t.Errorf("status as %s streamed an event = %v: %q", user, got, rec.Body)
		}
	}
	if rec := h.do("GET", "/api/teams/status?generation=x", nil, h.login("carol")); rec.Code != http.StatusNotFound {
		t.Errorf("a stranger's bad query = %d, want 404", rec.Code)
	}
}

// Not being able to tell who owns what is not the same as owning nothing.
func TestTheStatusStreamIsUnavailableWhenNobodyCanSayWhoMayReadIt(t *testing.T) {
	for _, tc := range []struct{ what, user, fails string }{
		{"the admin group cannot be looked up", "alice", "getent group admin"},
		{"the roster cannot be read", "bob", "usersync roster"},
	} {
		h, run := adminHarness(t)
		session := h.login(tc.user)
		run.out[tc.fails] = ""
		run.err[tc.fails] = errors.New("signal: killed")
		if rec := h.do("GET", "/api/teams/status?generation=1", nil, session); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: %d %s, want 503", tc.what, rec.Code, rec.Body)
		}
	}
}
