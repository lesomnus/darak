package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lesomnus/darak/internal/admin"
	"github.com/lesomnus/darak/internal/vfs"
)

// shareHarness serves a tree where design shares proj with ops, mounted at
// teams/ops/collab/proj. alice is on design, bob on ops.
//
// No mount can be made unprivileged, so the two ends are separate plain
// directories. That is enough to see what the server does with a share — where
// it routes a request and where it puts the trash — which is the part a mount
// boundary would punish if it were wrong.
func shareHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, fakeAuth{ok: true})
	run := &scriptRunner{out: map[string]string{
		"getent group admin": "admin:x:2000:\n",
		"usersync roster": `{"schema":2,"groups":[
			{"name":"design","gid":10001,"members":["alice"],"shares":[{"path":"proj","to":"ops","at":"collab/proj"}]},
			{"name":"ops","gid":10002,"members":["bob"]}
		],"users":[{"name":"alice","uid":3001,"status":"active"},{"name":"bob","uid":3002,"status":"active"}]}`,
	}, err: map[string]error{}}
	adm, err := admin.New(admin.Config{Root: h.root, Runner: run, Resolver: mapResolver{}})
	if err != nil {
		t.Fatal(err)
	}
	fs := &vfs.FS{Pool: h.doer, Reroute: adm.ReroutePath, Shares: adm.ShareRoots}
	s, err := New(Config{FS: fs, Auth: fakeAuth{ok: true}, Admin: adm})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	for _, d := range []string{"teams/design/proj", "teams/ops/collab/proj"} {
		if err := os.MkdirAll(filepath.Join(h.root, d), 0o2770); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func TestListingMarksBothEndsOfAShare(t *testing.T) {
	h := shareHarness(t)
	c := h.login("alice")
	for _, tc := range []struct{ dir, name, with string }{
		{"teams/design", "proj", "ops"},
		{"teams/ops/collab", "proj", "design"},
	} {
		rec := h.do("GET", "/api/files/"+tc.dir, nil, c)
		if rec.Code != http.StatusOK {
			t.Fatalf("list %s: %d %s", tc.dir, rec.Code, rec.Body)
		}
		var got struct{ Entries []Entry }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		var found *Entry
		for i := range got.Entries {
			if got.Entries[i].Name == tc.name {
				found = &got.Entries[i]
			}
		}
		if found == nil || found.Share == nil {
			t.Fatalf("%s/%s carries no share mark: %+v", tc.dir, tc.name, got.Entries)
		}
		if found.Share.Owner != "design" || len(found.Share.With) != 1 || found.Share.With[0] != tc.with {
			t.Errorf("%s/%s mark = %+v", tc.dir, tc.name, *found.Share)
		}
	}
}

// The interface opens a folder's trash from the domain the listing reports;
// inside a share that is the share, which the path alone does not say.
func TestListingReportsTheShareAsTheDomain(t *testing.T) {
	h := shareHarness(t)
	c := h.login("alice")
	for dir, want := range map[string]string{
		"teams/design":          "teams/design",
		"teams/design/proj":     "teams/design/proj",
		"teams/ops/collab":      "teams/ops",
		"teams/ops/collab/proj": "teams/ops/collab/proj",
	} {
		rec := h.do("GET", "/api/files/"+dir, nil, c)
		var got struct{ Domain string }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Domain != want {
			t.Errorf("list %s: domain %q (%v); want %q", dir, got.Domain, err, want)
		}
	}
}

// bob asks for the owner's path; it is served from the mount, and what he
// deletes stays inside the share rather than crossing to a team trash.
func TestARecipientDeletesThroughTheShare(t *testing.T) {
	h := shareHarness(t)
	c := h.login("bob")
	if err := os.WriteFile(filepath.Join(h.root, "teams/ops/collab/proj/run.txt"), []byte("x"), 0o660); err != nil {
		t.Fatal(err)
	}
	if rec := h.do("DELETE", "/api/files/teams/design/proj/run.txt", nil, c); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	ents, err := os.ReadDir(filepath.Join(h.root, "teams/ops/collab/proj", vfs.TrashDir))
	if err != nil || len(ents) != 1 {
		t.Fatalf("share trash = %v (%v); want the deleted file", ents, err)
	}
	for _, d := range []string{"teams/ops", "teams/design"} {
		if _, err := os.Stat(filepath.Join(h.root, d, vfs.TrashDir)); err == nil {
			t.Errorf("%s grew a trash; a mount boundary would have refused it", d)
		}
	}
}

func TestShareRootsAndCrossingsAreConflicts(t *testing.T) {
	h := shareHarness(t)
	c := h.login("alice")
	if err := os.WriteFile(filepath.Join(h.root, "teams/design/plan.txt"), []byte("x"), 0o660); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ what, method, target, body string }{
		{"deleting the shared folder", "DELETE", "/api/files/teams/design/proj", ""},
		{"renaming it", "POST", "/api/rename/teams/design/proj", `{"name":"proj2"}`},
		{"moving a file into it", "POST", "/api/move/teams/design/plan.txt", `{"dir":"teams/design/proj"}`},
	} {
		rec := h.do(tc.method, tc.target, strings.NewReader(tc.body), c)
		if rec.Code != http.StatusConflict {
			t.Errorf("%s: %d %s; want 409", tc.what, rec.Code, rec.Body)
		}
	}
	if _, err := os.Stat(filepath.Join(h.root, "teams/design/proj")); err != nil {
		t.Error("the shared folder must still be there")
	}
}
