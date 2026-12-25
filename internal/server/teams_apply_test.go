package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/live"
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

// An owner who is no administrator learns whether their change took, and not who
// lost access where: the report has every team's. The stream goes on after its
// first event, so that is asked of each.
func TestAnOwnersStatusStreamNamesNobody(t *testing.T) {
	h, _, dir, _ := liveHarness(t)
	reports := func(gen uint64, ok bool) {
		for _, pod := range []string{"darak", "usersync-smb"} {
			b, _ := json.Marshal(live.PodStatus{Name: pod, Generation: gen, OK: ok, Error: "mount /srv/secret: denied", ClosedSessions: []string{"dave"}, RosterSHA256: "abc", At: time.Now()})
			// In one step, as usersync does: the stream is reading meanwhile.
			tmp := filepath.Join(dir, "."+pod)
			if err := os.WriteFile(tmp, b, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, filepath.Join(dir, pod+".json")); err != nil {
				t.Fatal(err)
			}
		}
	}
	srv := hardenServe(t, h.srv)
	stream := func(user string) (events []string) {
		t.Helper()
		reports(1, false)
		req, err := http.NewRequest("GET", srv.URL+"/api/teams/status?generation=2", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(h.login(user))
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		lines := bufio.NewScanner(res.Body)
		for lines.Scan() {
			if ev, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				if events = append(events, ev); len(events) == 1 {
					reports(2, false)
				}
			}
		}
		if len(events) < 2 {
			t.Fatalf("%s was sent %q, want more than one event", user, events)
		}
		return events
	}

	secrets := []string{"dave", "closed_sessions", "secret", "darak", "smb"}
	for _, ev := range stream("alice") { // the administrator
		for _, v := range secrets {
			if !strings.Contains(ev, v) {
				t.Errorf("an administrator is not told of %q: %s", v, ev)
			}
		}
	}
	events := stream("bob")
	for _, ev := range events {
		for _, v := range secrets {
			if strings.Contains(ev, v) {
				t.Errorf("an owner is told of %q: %s", v, ev)
			}
		}
	}
	const want = `{"generation":2,"pods":[{"name":"서버 1","generation":2,"ok":false,"error":"적용하지 못했습니다"},{"name":"서버 2","generation":2,"ok":false,"error":"적용하지 못했습니다"}],"stage":"failed"}`
	if got := events[len(events)-1]; got != want {
		t.Errorf("an owner is told\n %s, want\n %s", got, want)
	}
}
