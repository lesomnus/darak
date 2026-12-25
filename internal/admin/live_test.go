package admin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/helperpool"
	"github.com/lesomnus/darak/internal/live"
)

// The effective roster the live tests reason about, as usersync prints it with
// a live layer applied:
//
//	team-a  git: alice, carol.  live: bob added, carol revoked → alice, bob
//	team-b  git: carol, readers team-a.  live entries for carol and bob, if
//	        any, are redundant: git already says what they say
//	dave    suspended by the live layer
//	erin    suspended in git
const liveDecl = `{
  "schema": 2,
  "groups": [
    {"name":"team-a","gid":10001,"owners":["alice"],"members":["alice","bob"],
     "live":{"members":{"added":["bob"],"removed":["carol"]},"owners":{},"readers":{}}},
    {"name":"team-b","gid":10002,"owners":[],"members":["carol"],"readers":["team-a"]},
    {"name":"everyone","gid":10050,"all":true,"members":["alice","bob","carol"]}
  ],
  "users": [
    {"name":"alice","uid":3001,"status":"active"},
    {"name":"bob","uid":3002,"status":"active"},
    {"name":"carol","uid":3003,"status":"active"},
    {"name":"dave","uid":3004,"status":"disabled","status_origin":"live"},
    {"name":"erin","uid":3005,"status":"disabled"}
  ],
  "source": {"roster_sha256":"abc","overlay_generation":%d,
             "issues":[{"kind":"redundant","group":"team-b","field":"members","name":"carol"},
                       {"kind":"redundant","group":"team-b","field":"members","name":"bob"}]}
}`

// liveRunner answers `usersync roster` as usersync does, with the generation of
// the overlay it merged: the store's own when it is asked, less however far
// behind the test says that read is.
type liveRunner struct {
	*fakeRunner
	store *live.Store
	// behind is how many generations each successive read of the roster lags;
	// reads past the end are current.
	behind []uint64
	reads  int
}

func (r *liveRunner) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	out, err := r.fakeRunner.Run(ctx, stdin, name, args...)
	if err != nil || name != "usersync" || !slices.Equal(args, []string{"roster"}) {
		return out, err
	}
	o, err := r.store.Read()
	if err != nil {
		return "", err
	}
	gen := o.Generation
	if r.reads < len(r.behind) {
		gen -= r.behind[r.reads]
	}
	r.reads++
	return fmt.Sprintf(out, gen), nil
}

// liveAdmin is an admin (gid 2000) "root" and an owner of team-a "alice".
func liveAdmin(t *testing.T) *Admin {
	t.Helper()
	a, _ := liveAdminBehind(t)
	return a
}

// liveAdminBehind is liveAdmin whose first reads of the roster lag the overlay
// by the given numbers of generations.
func liveAdminBehind(t *testing.T, behind ...uint64) (*Admin, *liveRunner) {
	t.Helper()
	r, res := inventoryFixture()
	r.out["usersync roster"] = liveDecl
	res["root"] = helperpool.Creds{UID: 0, GID: 0, Groups: []uint32{0, 2000}}
	res["alice"] = helperpool.Creds{UID: 3001, GID: 3001, Groups: []uint32{3001, 10001}}
	a := newTestAdmin(t, r, res)
	lr := &liveRunner{fakeRunner: r, store: a.cfg.Live, behind: behind}
	a.cfg.Runner = lr
	return a, lr
}

func entriesOf(o live.Overlay, team string, f live.Field) map[string]live.Op {
	out := map[string]live.Op{}
	for _, g := range o.Groups {
		if g.Name != team {
			continue
		}
		var l []live.Entry
		switch f {
		case live.Members:
			l = g.Members
		case live.Owners:
			l = g.Owners
		default:
			l = g.Readers
		}
		for _, e := range l {
			out[e.Name] = e.Op
		}
	}
	return out
}

// Each change becomes the least the live layer can hold to produce it.
func TestGrantsBecomeTheSmallestOverlay(t *testing.T) {
	a := liveAdmin(t)
	ctx := context.Background()
	// Seed what the declaration says the live layer already holds.
	if _, err := a.cfg.Live.Update(func(o *live.Overlay) (bool, error) {
		o.Set("team-a", live.Members, live.Entry{Name: "bob", Op: live.Add})
		o.Set("team-a", live.Members, live.Entry{Name: "carol", Op: live.Remove})
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		what string
		g    Grant
		want map[string]live.Op // team-a members after
	}{
		{"revoking a git member writes a remove",
			Grant{Team: "team-a", Field: live.Members, Name: "alice", On: false},
			map[string]live.Op{"alice": live.Remove, "bob": live.Add, "carol": live.Remove}},
	} {
		if _, err := a.SetGrants(ctx, "root", []Grant{tc.g}, "test"); err != nil {
			t.Fatalf("%s: %v", tc.what, err)
		}
		if got := entriesOf(overlayOf(t, a), "team-a", live.Members); !equalOps(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.what, got, tc.want)
		}
	}

	// The declaration is fixed in this test, so each of the rest is checked
	// from the same starting point: re-seed before each.
	for _, tc := range []struct {
		what string
		g    Grant
		want map[string]live.Op
	}{
		{"re-granting a revoked git member drops the revocation",
			Grant{Team: "team-a", Field: live.Members, Name: "carol", On: true},
			map[string]live.Op{"bob": live.Add}},
		{"revoking a live add drops the add",
			Grant{Team: "team-a", Field: live.Members, Name: "bob", On: false},
			map[string]live.Op{"carol": live.Remove}},
		{"granting what is already there writes nothing",
			Grant{Team: "team-a", Field: live.Members, Name: "alice", On: true},
			map[string]live.Op{"bob": live.Add, "carol": live.Remove}},
	} {
		a := liveAdmin(t)
		if _, err := a.cfg.Live.Update(func(o *live.Overlay) (bool, error) {
			o.Set("team-a", live.Members, live.Entry{Name: "bob", Op: live.Add})
			o.Set("team-a", live.Members, live.Entry{Name: "carol", Op: live.Remove})
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		before := overlayOf(t, a).Generation
		gen, err := a.SetGrants(ctx, "root", []Grant{tc.g}, "")
		if err != nil {
			t.Fatalf("%s: %v", tc.what, err)
		}
		if got := entriesOf(overlayOf(t, a), "team-a", live.Members); !equalOps(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.what, got, tc.want)
		}
		if tc.what == "granting what is already there writes nothing" && gen != before {
			t.Errorf("a no-op bumped the generation to %d", gen)
		}
	}
}

func equalOps(a, b map[string]live.Op) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// An owner manages members and nothing else; an administrator, everything.
func TestOwnersMayOnlyChangeMembers(t *testing.T) {
	a := liveAdmin(t)
	ctx := context.Background()
	for _, g := range []Grant{
		{Team: "team-a", Field: live.Owners, Name: "bob", On: true},
		{Team: "team-b", Field: live.Readers, Name: "team-a", On: false},
	} {
		if _, err := a.SetGrants(ctx, "alice", []Grant{g}, ""); !errors.Is(err, ErrNotOwner) {
			t.Errorf("owner changing %s of %s = %v, want ErrNotOwner", g.Field, g.Team, err)
		}
	}
	gen, err := a.SetGrants(ctx, "root", []Grant{{Team: "team-b", Field: live.Readers, Name: "team-a", On: false}}, "")
	if err != nil || gen != 1 {
		t.Fatalf("admin revoking a reader = %d, %v", gen, err)
	}
	if got := entriesOf(overlayOf(t, a), "team-b", live.Readers); got["team-a"] != live.Remove {
		t.Errorf("readers = %v", got)
	}
}

func TestInvalidGrantsAreRefused(t *testing.T) {
	a := liveAdmin(t)
	ctx := context.Background()
	for _, g := range []Grant{
		{Team: "everyone", Field: live.Members, Name: "dave", On: true},  // an `all` group
		{Team: "team-b", Field: live.Readers, Name: "team-b", On: true},  // reading itself
		{Team: "team-b", Field: live.Readers, Name: "nowhere", On: true}, // no such group
		{Team: "team-b", Field: live.Field("gid"), Name: "x", On: true},  // not a live field
	} {
		if _, err := a.SetGrants(ctx, "root", []Grant{g}, ""); !errors.Is(err, ErrInvalidGrant) {
			t.Errorf("%+v = %v, want ErrInvalidGrant", g, err)
		}
	}
	if o := overlayOf(t, a); o.Generation != 0 {
		t.Errorf("a refusal wrote generation %d", o.Generation)
	}
}

// A write prunes what usersync said git now agrees with, so the live layer
// does not grow into a second roster.
func TestAWritePrunesRedundantEntries(t *testing.T) {
	a := liveAdmin(t)
	if _, err := a.cfg.Live.Update(func(o *live.Overlay) (bool, error) {
		o.Set("team-b", live.Members, live.Entry{Name: "carol", Op: live.Add})
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetGrants(context.Background(), "root",
		[]Grant{{Team: "team-a", Field: live.Members, Name: "alice", On: false}}, ""); err != nil {
		t.Fatal(err)
	}
	if got := entriesOf(overlayOf(t, a), "team-b", live.Members); len(got) != 0 {
		t.Errorf("redundant entry survived: %v", got)
	}
}

// Pruning clears what git already agreed with, never the decision being written.
// usersync names an entry it calls redundant by group, field and name alone, so
// a change to that same name must still be in the file afterwards — otherwise a
// revocation reads as applied while git goes on giving the access.
func TestAWriteToARedundantNameSurvivesThePrune(t *testing.T) {
	for _, tc := range []struct {
		what  string
		name  string
		stale live.Op // the entry git has since caught up with
		on    bool
		want  live.Op
	}{
		{"revoking a name git now lists too", "carol", live.Add, false, live.Remove},
		{"granting a name git no longer lists either", "bob", live.Remove, true, live.Add},
	} {
		a := liveAdmin(t)
		if _, err := a.cfg.Live.Update(func(o *live.Overlay) (bool, error) {
			o.Set("team-b", live.Members, live.Entry{Name: tc.name, Op: tc.stale})
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.SetGrants(context.Background(), "root",
			[]Grant{{Team: "team-b", Field: live.Members, Name: tc.name, On: tc.on}}, ""); err != nil {
			t.Fatalf("%s: %v", tc.what, err)
		}
		got := entriesOf(overlayOf(t, a), "team-b", live.Members)
		if want := map[string]live.Op{tc.name: tc.want}; !equalOps(got, want) {
			t.Errorf("%s: %v, want %v", tc.what, got, want)
		}
	}
}

// seedBob puts the live add of bob the declaration describes in the overlay.
func seedBob(t *testing.T, a *Admin) {
	t.Helper()
	if _, err := a.cfg.Live.Update(func(o *live.Overlay) (bool, error) {
		o.Set("team-a", live.Members, live.Entry{Name: "bob", Op: live.Add})
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// What to write is only ever decided from a roster that merged the overlay
// being written. One that never catches up ends in an error that says so, and
// in nothing written.
func TestARosterThatNeverCatchesUpWritesNothing(t *testing.T) {
	a, r := liveAdminBehind(t, 1, 1, 1, 1, 1, 1)
	seedBob(t, a)
	_, err := a.SetGrants(context.Background(), "root",
		[]Grant{{Team: "team-a", Field: live.Members, Name: "alice", On: false}}, "")
	if !errors.Is(err, ErrRosterMoved) {
		t.Fatalf("= %v, want ErrRosterMoved", err)
	}
	// Which two generations disagree is what tells an operator whether this was
	// a race or two different files.
	for _, want := range []string{"merged generation 0", "is at 1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
	if r.reads != 3 {
		t.Errorf("the roster was read %d times, want 3", r.reads)
	}
	o := overlayOf(t, a)
	if o.Generation != 1 {
		t.Errorf("a stale roster wrote generation %d", o.Generation)
	}
	if got := entriesOf(o, "team-a", live.Members); !equalOps(got, map[string]live.Op{"bob": live.Add}) {
		t.Errorf("the overlay changed: %v", got)
	}
}

// Losing the race once is not the operator's problem: the roster is read again
// and the change is made against that.
func TestAStaleRosterIsReadAgain(t *testing.T) {
	a, r := liveAdminBehind(t, 1)
	seedBob(t, a)
	gen, err := a.SetGrants(context.Background(), "root",
		[]Grant{{Team: "team-a", Field: live.Members, Name: "alice", On: false}}, "")
	if err != nil || gen != 2 {
		t.Fatalf("SetGrants = %d, %v, want generation 2", gen, err)
	}
	if r.reads != 2 {
		t.Errorf("the roster was read %d times, want 2", r.reads)
	}
	want := map[string]live.Op{"bob": live.Add, "alice": live.Remove}
	if got := entriesOf(overlayOf(t, a), "team-a", live.Members); !equalOps(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}
}

// Suspension is administrators' only; the live layer may lift its own, never
// one git made.
func TestSuspendAndResume(t *testing.T) {
	a := liveAdmin(t)
	ctx := context.Background()
	if _, err := a.Suspend(ctx, "alice", "bob", ""); !errors.Is(err, ErrNotAdmin) {
		t.Errorf("owner suspending = %v, want ErrNotAdmin", err)
	}
	gen, err := a.Suspend(ctx, "root", "bob", "퇴사")
	if err != nil || gen != 1 {
		t.Fatalf("Suspend = %d, %v", gen, err)
	}
	o := overlayOf(t, a)
	if len(o.Users) != 1 || o.Users[0].Name != "bob" || o.Users[0].Status != live.Suspended ||
		o.Users[0].By != "root" || o.Users[0].Reason != "퇴사" {
		t.Fatalf("users = %+v", o.Users)
	}
	if _, err := a.Resume(ctx, "root", "erin"); !errors.Is(err, ErrGitSuspended) {
		t.Errorf("resuming a git suspension = %v, want ErrGitSuspended", err)
	}
	// dave is suspended by the live layer (per the declaration); seed it so
	// there is an entry to lift.
	if _, err := a.cfg.Live.Update(func(o *live.Overlay) (bool, error) {
		o.Suspend(live.User{Name: "dave"})
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Resume(ctx, "root", "dave"); err != nil {
		t.Fatalf("resuming a live suspension: %v", err)
	}
	for _, u := range overlayOf(t, a).Users {
		if u.Name == "dave" {
			t.Error("dave is still suspended in the live layer")
		}
	}
	if _, err := a.Suspend(ctx, "root", "nobody", ""); !errors.Is(err, ErrUnknownUser) {
		t.Errorf("suspending nobody = %v", err)
	}
}

func TestWithoutALiveLayerChangesAreRefused(t *testing.T) {
	r, res := inventoryFixture()
	r.out["usersync roster"] = liveDecl
	res["root"] = helperpool.Creds{UID: 0, GID: 0, Groups: []uint32{0, 2000}}
	a, err := New(Config{Root: "/srv/data", Runner: r, Resolver: res})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetTeamMembership(context.Background(), "root", "team-a", "carol", true); !errors.Is(err, ErrNoLive) {
		t.Errorf("= %v, want ErrNoLive", err)
	}
	if _, err := a.Suspend(context.Background(), "root", "bob", ""); !errors.Is(err, ErrNoLive) {
		t.Errorf("= %v, want ErrNoLive", err)
	}
}

// Suspending an account that is suspended already is how an administrator tries
// again to close its sessions, and says nothing new about why or since when. A
// reason that is given does, and replaces only the reason.
func TestSuspendingAgainKeepsWhenAndWhy(t *testing.T) {
	a := liveAdmin(t)
	ctx := context.Background()
	first := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a.cfg.Now = func() time.Time { return first }
	gen, err := a.Suspend(ctx, "root", "bob", "퇴사")
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.Now = func() time.Time { return first.Add(time.Hour) }

	for _, tc := range []struct {
		reason, want string
		wrote        bool
	}{
		{"", "퇴사", false},
		{"  ", "퇴사", false},
		{"퇴사", "퇴사", false},
		{"계정 도용", "계정 도용", true},
		{"", "계정 도용", false},
	} {
		if tc.wrote {
			gen++
		}
		got, err := a.Suspend(ctx, "root", "bob", tc.reason)
		if err != nil || got != gen {
			t.Errorf("again with %q = generation %d, %v; want %d", tc.reason, got, err, gen)
		}
		us := overlayOf(t, a).Users
		if len(us) != 1 || us[0].Reason != tc.want || !us[0].At.Equal(first) || us[0].By != "root" || us[0].Status != live.Suspended {
			t.Errorf("again with %q: %+v, want %q since %v", tc.reason, us, tc.want, first)
		}
	}
}
