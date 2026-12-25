package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/lesomnus/darak/internal/admin"
	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/vfs"
)

// gapPublic serves a roster with one folder of each level of openness, to a
// visitor as the given account.
func gapPublic(t *testing.T, anonymous string) (*harness, *scriptRunner) {
	t.Helper()
	h := newHarness(t, fakeAuth{ok: true})
	run := &scriptRunner{out: map[string]string{
		"usersync roster": `{"schema":2,"groups":[
			{"name":"notices","gid":10003,"description":"공지","anonymous":"read"},
			{"name":"dropbox","gid":10002,"anonymous":"write"},
			{"name":"design","gid":10001,"anonymous":"none"},
			{"name":"ops","gid":10004}
		],"users":[{"name":"alice","uid":3001,"status":"active"}]}`,
	}, err: map[string]error{}}
	adm, err := admin.New(admin.Config{Root: h.root, Runner: run, Resolver: mapResolver{}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, Admin: adm, AnonymousUser: anonymous})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	return h, run
}

// A visitor who has not signed in is told which folders are open, and nothing
// about the ones that are not: the names of teams are not public.
func TestPublicFoldersAreListedToAVisitor(t *testing.T) {
	h, _ := gapPublic(t, "nobody")

	for who, c := range map[string]*http.Cookie{"a visitor": nil, "alice": h.login("alice")} {
		rec := h.do("GET", "/api/public", nil, c)
		if rec.Code != http.StatusOK {
			t.Fatalf("as %s = %d %s", who, rec.Code, rec.Body)
		}
		var got map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"folders": []any{
			map[string]any{"name": "dropbox", "write": true},
			map[string]any{"name": "notices", "description": "공지", "write": false},
		}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("as %s = %v, want %v", who, got, want)
		}
	}
}

// The route is open because an anonymous account is configured, and is behind a
// session like any other where none is.
func TestPublicFoldersNeedASessionWithoutAnAnonymousAccount(t *testing.T) {
	h, run := gapPublic(t, "")

	rec := h.do("GET", "/api/public", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("signed out = %d %s, want 401", rec.Code, rec.Body)
	}
	if containsCall(run.calls, "usersync roster") {
		t.Error("the roster was read for somebody who was then refused")
	}
	if rec := h.do("GET", "/api/public", nil, h.login("alice")); rec.Code != http.StatusOK {
		t.Errorf("signed in = %d %s, want 200", rec.Code, rec.Body)
	}
}

// A roster that cannot be read is not a server with no public folders.
func TestPublicFoldersAre503WhileTheRosterCannotBeRead(t *testing.T) {
	h, run := gapPublic(t, "nobody")
	run.err["usersync roster"] = errors.New("exit status 1")

	rec := h.do("GET", "/api/public", nil, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("= %d %s, want 503", rec.Code, rec.Body)
	}
}

func TestPublicFoldersAreAbsentWithoutAnAdmin(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})

	rec := h.do("GET", "/api/public", nil, h.login("alice"))
	if rec.Code != http.StatusNotFound {
		t.Errorf("= %d %s, want 404", rec.Code, rec.Body)
	}
}

// Somebody's own initial password is given to them, and it is theirs whoever
// they are: the session says whose, and nothing in the request does.
func TestMyInitialPasswordIsMyOwn(t *testing.T) {
	h, run := adminHarness(t)

	rec := h.do("GET", "/api/password/initial?user=alice", nil, h.login("bob"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var got struct {
		StillInitial bool   `json:"still_initial"`
		Password     string `json:"password"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.StillInitial || got.Password != "Hd-ABCDEFGHIJKLMNOP" {
		t.Errorf("got %+v, want bob's", got)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", cc)
	}
	if containsCall(run.calls, "usersync passwd alice") {
		t.Error("somebody else's was computed")
	}
}

// Without a session there is nobody for it to belong to, and nothing is
// computed on the way to saying so.
func TestMyInitialPasswordNeedsASession(t *testing.T) {
	h, run := adminHarness(t)

	rec := h.do("GET", "/api/password/initial", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("signed out = %d, want 401", rec.Code)
	}
	if len(run.calls) != 0 {
		t.Errorf("a request with no session reached %v", run.calls)
	}
}

// What usersync prints is what the password was. Once it has been changed the
// answer is that it has, and not the old one.
func TestMyInitialPasswordIsWithheldOnceChanged(t *testing.T) {
	h, _ := adminHarnessWith(t, authFunc(func(_, password string) (bool, error) {
		return !strings.HasPrefix(password, "Hd-"), nil
	}))

	rec := h.do("GET", "/api/password/initial", nil, h.login("bob"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"still_initial": false}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Not being able to check it is not a reason to give it out unchecked.
func TestMyInitialPasswordIsWithheldWhenUnverifiable(t *testing.T) {
	h, _ := adminHarnessWith(t, authFunc(func(_, password string) (bool, error) {
		if strings.HasPrefix(password, "Hd-") {
			return false, auth.ErrUnavailable
		}
		return true, nil
	}))

	rec := h.do("GET", "/api/password/initial", nil, h.login("bob"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d; want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "Hd-") {
		t.Error("the derived value leaked in the error")
	}
}

func TestMyInitialPasswordIs503WhenItCannotBeComputed(t *testing.T) {
	h, run := adminHarness(t)
	run.err["usersync passwd bob"] = errors.New("exit status 1")

	rec := h.do("GET", "/api/password/initial", nil, h.login("bob"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d; want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "Hd-") {
		t.Error("what usersync printed leaked in the error")
	}
}

// A batch is the owner's of every team in it, or nobody's. carol owns nothing;
// bob owns team-a only.
func TestATeamBatchIsRefusedToSomebodyWhoDoesNotOwnTheTeam(t *testing.T) {
	h, store, _, evicted := liveHarness(t)

	for user, team := range map[string]string{"carol": "team-a", "bob": "team-b"} {
		rec := h.do("POST", "/api/teams/apply",
			strings.NewReader(`{"changes":[{"team":"`+team+`","user":"alice","member":true}]}`), h.login(user))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s on %s = %d %s, want 404", user, team, rec.Code, rec.Body)
		}
	}
	o, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if o.Generation != 0 || len(o.Groups) != 0 || len(*evicted) != 0 {
		t.Errorf("a refused batch left overlay %+v, evicted %v", o, *evicted)
	}
}

// One change that is refused refuses the ones beside it, wherever in the batch
// it stands and whatever it is refused for. What would have been allowed is not
// written, and nobody's helper is ended for it.
func TestATeamBatchWithOneRefusedChangeWritesNothing(t *testing.T) {
	h, store, _, evicted := liveHarness(t)
	bob := h.login("bob")

	const (
		mine     = `{"team":"team-a","user":"alice","member":true}`
		alsoMine = `{"team":"team-a","user":"bob","member":false}`
		others   = `{"team":"team-b","user":"alice","member":true}`
		noTeam   = `{"team":"team-z","user":"alice","member":true}`
		noUser   = `{"team":"team-a","user":"mallory","member":true}`
	)
	apply := func(changes ...string) int {
		t.Helper()
		return h.do("POST", "/api/teams/apply",
			strings.NewReader(`{"changes":[`+strings.Join(changes, ",")+`]}`), bob).Code
	}
	for what, changes := range map[string][]string{
		"another team last":  {mine, alsoMine, others},
		"another team first": {others, mine, alsoMine},
		"a team not there":   {mine, alsoMine, noTeam},
		"a user not there":   {mine, alsoMine, noUser},
	} {
		if got := apply(changes...); got != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", what, got)
		}
		o, err := store.Read()
		if err != nil {
			t.Fatal(err)
		}
		if o.Generation != 0 || len(o.Groups) != 0 {
			t.Errorf("%s: the overlay was written: %+v", what, o)
		}
		if len(*evicted) != 0 {
			t.Errorf("%s: ended the helper of %v", what, *evicted)
		}
	}

	// The allowed ones by themselves do write, so what held them back above was
	// the one beside them.
	if got := apply(mine, alsoMine); got != http.StatusOK {
		t.Fatalf("the allowed changes alone = %d, want 200", got)
	}
	o, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if o.Generation != 1 || len(o.Groups) != 1 || len(o.Groups[0].Members) != 2 {
		t.Errorf("overlay = %+v, want both changes in generation 1", o)
	}
}
