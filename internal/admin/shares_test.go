package admin

import (
	"context"
	"slices"
	"testing"
	"time"
)

// The roster the share tests reason about.
//
//	robotics   alice is a member; shares proj with vision at collab/proj,
//	           until the end of 2027-03-31
//	vision     bob is a member; also READS robotics
//	vision-ro  (reader group only, so robotics has a reader to fall back to)
//	ops        carol is a member; robotics shared old with ops, expired
//
// Plus malformed shares that must be dropped.
const shareRoster = `{"schema":2,"paths":{"home":"/srv/data/homes","groups":"/srv/data/teams","views":"/srv/data/views"},"groups":[
	{"name":"robotics","gid":10001,"members":["alice"],"readers":["vision"],"shares":[
		{"path":"proj","to":"vision","at":"collab/proj","until":"2027-04-01T00:00:00+09:00"},
		{"path":"old","to":"ops","at":"old"   ,"until":"2026-01-01T00:00:00+09:00"},
		{"path":"../etc","to":"vision","at":"x"},
		{"path":"a","to":"vision","at":"/abs"},
		{"path":"b","to":"nobody","at":"b"},
		{"path":"c","to":"robotics","at":"c"},
		{"path":"d/.trash","to":"vision","at":"d"}
	]},
	{"name":"vision","gid":10002,"members":["bob"],"views":[{"team":"robotics","path":"/srv/data/views/vision/robotics"}]},
	{"name":"ops","gid":10003,"members":["carol"]}
],"users":[{"name":"alice","uid":3001},{"name":"bob","uid":3002},{"name":"carol","uid":3003}]}`

var shareNow = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

func shareAdmin(t *testing.T) *Admin {
	t.Helper()
	a := newTestAdmin(t, &fakeRunner{out: map[string]string{"usersync roster": shareRoster}}, fakeResolver{})
	a.cfg.Now = func() time.Time { return shareNow }
	return a
}

func TestSharesDropMalformedAndExpired(t *testing.T) {
	got, err := shareAdmin(t).Shares(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("Shares() = %+v; want only robotics/proj", got)
	}
	s := got[0]
	if s.Source() != "teams/robotics/proj" || s.Mount() != "teams/vision/collab/proj" {
		t.Errorf("share joins %q and %q", s.Source(), s.Mount())
	}
}

func TestShareExpiresAtItsInstant(t *testing.T) {
	a := shareAdmin(t)
	until := time.Date(2027, 4, 1, 0, 0, 0, 0, time.FixedZone("KST", 9*3600))
	ctx := context.Background()

	a.cfg.Now = func() time.Time { return until.Add(-time.Second) }
	if got := a.ReroutePath(ctx, "bob", "teams/robotics/proj/a"); got != "teams/vision/collab/proj/a" {
		t.Errorf("a second before the end: %q", got)
	}
	a.cfg.Now = func() time.Time { return until }
	// From the instant it ends bob is back to reading robotics through the
	// reader view — no longer writing it.
	if got := a.ReroutePath(ctx, "bob", "teams/robotics/proj/a"); got != "views/vision/robotics/proj/a" {
		t.Errorf("at the end: %q", got)
	}
	if roots := a.ShareRoots(ctx); len(roots) != 0 {
		t.Errorf("an expired share is still a domain: %v", roots)
	}
}

func TestReroutePathThroughAShare(t *testing.T) {
	a := shareAdmin(t)
	ctx := context.Background()
	for _, tc := range []struct {
		what, user, in, want string
	}{
		{"the recipient reaches the owner's path through the mount",
			"bob", "teams/robotics/proj", "teams/vision/collab/proj"},
		{"and everything under it",
			"bob", "teams/robotics/proj/run/1.bag", "teams/vision/collab/proj/run/1.bag"},
		{"the share wins over the read-only view of the same team",
			"bob", "teams/robotics/proj/x", "teams/vision/collab/proj/x"},
		{"outside the shared folder the reader view still applies",
			"bob", "teams/robotics/other", "views/vision/robotics/other"},
		{"a sibling with the same prefix is not inside the share",
			"bob", "teams/robotics/project", "views/vision/robotics/project"},
		{"the owner keeps their own path",
			"alice", "teams/robotics/proj/x", "teams/robotics/proj/x"},
		{"the mount itself is already where it should go",
			"bob", "teams/vision/collab/proj/x", "teams/vision/collab/proj/x"},
		{"an expired share routes nowhere",
			"carol", "teams/robotics/old/x", "teams/robotics/old/x"},
		{"somebody on neither team is left to be refused",
			"carol", "teams/robotics/proj", "teams/robotics/proj"},
	} {
		if got := a.ReroutePath(ctx, tc.user, tc.in); got != tc.want {
			t.Errorf("%s: ReroutePath(%q, %q) = %q; want %q", tc.what, tc.user, tc.in, got, tc.want)
		}
	}
}

func TestShareRouteIsStableAndPrefersTheDeepest(t *testing.T) {
	shares := []Share{
		{Team: "a", Path: "p", To: "y", At: "from-a"},
		{Team: "a", Path: "p", To: "x", At: "from-a"},
		{Team: "a", Path: "p/deep", To: "z", At: "deep"},
	}
	mine := map[string]bool{"x": true, "y": true, "z": true}
	if got := shareRoute(shares, mine, "teams/a/p/f"); got != "teams/x/from-a/f" {
		t.Errorf("tie: %q, want the first receiving team by name", got)
	}
	if got := shareRoute(shares, mine, "teams/a/p/deep/f"); got != "teams/z/deep/f" {
		t.Errorf("nested: %q, want the deepest share", got)
	}
}

func TestShareMarksLabelBothEnds(t *testing.T) {
	marks, err := shareAdmin(t).ShareMarks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	src, ok := marks["teams/robotics/proj"]
	if !ok || src.Owner != "robotics" || !slices.Equal(src.With, []string{"vision"}) || src.Until == nil {
		t.Errorf("source mark = %+v", src)
	}
	dst, ok := marks["teams/vision/collab/proj"]
	if !ok || dst.Owner != "robotics" || !slices.Equal(dst.With, []string{"robotics"}) {
		t.Errorf("mount mark = %+v", dst)
	}
	if len(marks) != 2 {
		t.Errorf("marks = %v; want exactly the two ends", marks)
	}
}

func TestManageableTeamsShowSharesOnBothTeams(t *testing.T) {
	r := &fakeRunner{out: map[string]string{
		"usersync roster":    shareRoster,
		"getent group admin": "admin:x:2000:root\n",
	}}
	// gid 2000 is the admin group, so root sees every team.
	a := newTestAdmin(t, r, fakeResolver{"root": {UID: 0, GID: 0, Groups: []uint32{0, 2000}}})
	a.cfg.Now = func() time.Time { return shareNow }
	view, err := a.ManageableTeams(context.Background(), "root")
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]TeamView{}
	for _, tv := range view.Teams {
		byName[tv.Name] = tv
	}
	if n := len(byName["robotics"].Shares); n != 2 {
		t.Errorf("robotics shows %d shares; want proj and the expired old", n)
	}
	if v := byName["vision"].Shares; len(v) != 1 || v[0].Team != "robotics" {
		t.Errorf("vision shows %+v; want the one it receives", v)
	}
	if o := byName["ops"].Shares; len(o) != 1 || !o[0].Expired {
		t.Errorf("ops shows %+v; want the expired share, marked", o)
	}
}
