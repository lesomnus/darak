package server

import (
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
