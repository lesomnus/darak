package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreKeepsBothFilesOnConflictAndTakesAnotherName(t *testing.T) {
	h, _, _, recorded := keyHarness(t)
	const old = "homes/alice/.trash/2026-01-02T03-04-05_note.txt"
	const live = "homes/alice/docs/note.txt"
	mustWrite(t, filepath.Join(h.root, old))
	mustWrite(t, filepath.Join(h.root, live))
	if err := os.WriteFile(filepath.Join(h.root, live), []byte("current"), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := func(name string, want int) {
		t.Helper()
		rec := h.with("POST", "/api/restore/"+old, "Bearer rt_all",
			`{"dir":"homes/alice/docs","name":"`+name+`"}`, nil)
		if rec.Code != want || want == http.StatusConflict && !strings.Contains(rec.Body.String(), "restore-name-taken") {
			t.Fatalf("restore as %s: %d %s", name, rec.Code, rec.Body)
		}
	}
	check := func(name, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(h.root, name))
		if err != nil || string(b) != want {
			t.Fatalf("read %s = %q, %v; want %q", name, b, err, want)
		}
	}

	restore("note.txt", http.StatusConflict)
	check(old, "x")
	check(live, "current")
	restore("예전 사본.txt", http.StatusNoContent)
	check("homes/alice/docs/예전 사본.txt", "x")
	check(live, "current")
	if h.there(old) || len(*recorded) != 1 || (*recorded)[0] != "alice rename "+old+" key=k-all" {
		t.Fatalf("left in trash: %v, recorded %v; want one rename", h.there(old), *recorded)
	}
}

func TestRestoreFolderStaysInTheShare(t *testing.T) {
	h := shareHarness(t)
	c := h.login("bob")
	const mount = "teams/ops/collab/proj/"
	const item = "teams/design/proj/.trash/old"
	mustWrite(t, filepath.Join(h.root, mount, ".trash/old/sub/a.txt"))
	restore := func(dir string, want int) {
		t.Helper()
		rec := h.do("POST", "/api/restore/"+item, strings.NewReader(`{"dir":"`+dir+`","name":"new"}`), c)
		if rec.Code != want {
			t.Fatalf("restore into %s: %d %s", dir, rec.Code, rec.Body)
		}
	}
	restore("teams/design", http.StatusConflict)
	restore("teams/ops", http.StatusConflict)
	restore("teams/design/proj", http.StatusNoContent)
	if !h.there(mount+"new/sub/a.txt") || h.there(mount+".trash/old") {
		t.Fatal("the folder and its contents should have moved together on the recipient's mount")
	}
}

func TestRestoreOnlyFromTheTrashIntoALiveFolder(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")
	const home = "homes/alice/"
	for _, item := range []string{".trash/old", ".trash/gone/a", "live/.trash/old"} {
		mustWrite(t, filepath.Join(h.root, home, item))
	}
	if err := os.Symlink("live", filepath.Join(h.root, home, "link")); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		item, dir, name string
		want            int
	}{
		{"live/.trash/old", "live", "x", 400},
		{".trash/gone/a", "live", "x", 400},
		{".trash/old", "live", "../x", 400},
		{".trash/old", "live", ".upload-x", 400},
		{".trash/old", "live", strings.Repeat("x", 256), 400},
		{".trash/old", "live/../live", "x", 400},
		{".trash/old", ".trash", "x", 400},
		{".trash/old", ".trash/gone", "x", 400},
		{".trash/old", "missing", "x", 404},
		{".trash/old", "link", "x", 400},
	} {
		rec := h.do("POST", "/api/restore/"+home+tt.item,
			strings.NewReader(`{"dir":"`+home+tt.dir+`","name":"`+tt.name+`"}`), c)
		if rec.Code != tt.want || !h.there(home+tt.item) {
			t.Errorf("restore %+v: %d %s, want refusal with item intact", tt, rec.Code, rec.Body)
		}
	}
	// A link in place of the trash itself would make a live item look deleted.
	if err := os.Rename(filepath.Join(h.root, home, ".trash"), filepath.Join(h.root, home, "saved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("live/.trash", filepath.Join(h.root, home, ".trash")); err != nil {
		t.Fatal(err)
	}
	rec := h.do("POST", "/api/restore/"+home+".trash/old", strings.NewReader(`{"dir":"homes/alice","name":"old"}`), c)
	if rec.Code != http.StatusBadRequest || !h.there(home+"live/.trash/old") {
		t.Errorf("restored through a link: %d %s", rec.Code, rec.Body)
	}
}
