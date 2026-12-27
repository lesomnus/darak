package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lesomnus/darak/internal/admin"
	"github.com/lesomnus/darak/internal/vfs"
)

// folderHarness serves a roster where `public` gives its `reports` folder to
// team-a (usersync#54). The helper here is a fake and checks no permission, so
// what these tests pin is where the trash goes — which is the part the kernel
// would punish: the trash of teams/public is not team-a's to write.
func folderHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, fakeAuth{ok: true})
	run := &scriptRunner{out: map[string]string{
		"getent group admin": "admin:x:2000:\n",
		"usersync roster": `{"schema":2,"groups":[
			{"name":"public","gid":19999,"members":["alice"],"anonymous":"read","folders":[{"path":"reports","group":"team-a"}]},
			{"name":"team-a","gid":10001,"members":["bob"]}
		],"users":[{"name":"alice","uid":3001,"status":"active"},{"name":"bob","uid":3002,"status":"active"}]}`,
	}, err: map[string]error{}}
	adm, err := admin.New(admin.Config{Root: h.root, Runner: run, Resolver: mapResolver{}})
	if err != nil {
		t.Fatal(err)
	}
	fs := &vfs.FS{Pool: h.doer, Reroute: adm.ReroutePath, Shares: adm.DomainRoots}
	s, err := New(Config{FS: fs, Auth: fakeAuth{ok: true}, Admin: adm})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	if err := os.MkdirAll(filepath.Join(h.root, "teams/public/reports"), 0o2775); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestDeclaredFolderKeepsItsOwnTrash(t *testing.T) {
	h := folderHarness(t)
	c := h.login("bob")
	for _, f := range []string{"teams/public/reports/a.txt", "teams/public/beside.txt"} {
		if err := os.WriteFile(filepath.Join(h.root, f), []byte("x"), 0o664); err != nil {
			t.Fatal(err)
		}
	}

	rec := h.do("DELETE", "/api/files/teams/public/reports/a.txt", nil, c)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete inside the folder: %d %s", rec.Code, rec.Body)
	}
	if got := trashed(t, h.root, "teams/public/reports/.trash"); len(got) != 1 {
		t.Errorf("the folder's trash holds %v; want the one file", got)
	}
	if _, err := os.Stat(filepath.Join(h.root, "teams/public/.trash")); !os.IsNotExist(err) {
		t.Errorf("the trash of the team around the folder was used: %v", err)
	}

	// Beside the folder nothing changes: that is the team's own trash.
	rec = h.do("DELETE", "/api/files/teams/public/beside.txt", nil, c)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete beside the folder: %d %s", rec.Code, rec.Body)
	}
	if got := trashed(t, h.root, "teams/public/.trash"); len(got) != 1 {
		t.Errorf("the team's trash holds %v; want the one file", got)
	}
}

func TestDeclaredFolderCannotBeMovedOrDeleted(t *testing.T) {
	h := folderHarness(t)
	c := h.login("alice")
	rec := h.do("DELETE", "/api/files/teams/public/reports", nil, c)
	if rec.Code != http.StatusConflict {
		t.Errorf("delete the folder: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "지정된 폴더") {
		t.Errorf("the refusal does not say why: %s", rec.Body)
	}
	if _, err := os.Stat(filepath.Join(h.root, "teams/public/reports")); err != nil {
		t.Errorf("the folder is gone: %v", err)
	}
}

// trashed lists what a trash holds, by name.
func trashed(t *testing.T, root, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(root, dir))
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}
