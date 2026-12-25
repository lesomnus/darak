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
