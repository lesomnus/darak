package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lesomnus/darak/internal/vfs"
	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// Deleting a folder twice removes it, over either route: the first puts it in
// the trash and the second removes it from there, whatever is in it.
func TestDeletingAFolderInTheTrashRemovesIt(t *testing.T) {
	for _, route := range []string{"/api/files/", "/dav/"} {
		for _, domain := range []string{"homes/alice", "teams/design"} {
			t.Run(route+domain, func(t *testing.T) {
				h, d := filesHarness(t, 1<<20)
				c := h.login("alice")
				del := func(p string) *httptest.ResponseRecorder {
					if route == "/dav/" {
						return h.dav("DELETE", route+p, "rt_all", "")
					}
					return h.do("DELETE", route+p, nil, c)
				}
				for _, f := range []string{"a.txt", "sub/deeper/b.txt"} {
					p := filepath.Join(h.root, domain, "old", f)
					if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p, []byte("x"), 0o660); err != nil {
						t.Fatal(err)
					}
				}

				if rec := del(domain + "/old"); rec.Code != http.StatusNoContent {
					t.Fatalf("to the trash: %d %s", rec.Code, rec.Body)
				}
				in, _ := filepath.Glob(filepath.Join(h.root, domain, ".trash/*_old/sub/deeper/b.txt"))
				if len(in) != 1 || d.asked(wire.OpRemoveTree) {
					t.Fatalf("the trash holds %v; want the folder with everything in it", in)
				}
				name := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(in[0]))))

				// The trash itself is not something that is deleted.
				if rec := del(domain + "/.trash"); rec.Code != http.StatusBadRequest || d.asked(wire.OpRemoveTree) {
					t.Errorf("the trash itself: %d %s, want 400", rec.Code, rec.Body)
				}
				if rec := del(domain + "/.trash/" + name); rec.Code != http.StatusNoContent {
					t.Errorf("out of the trash: %d %s", rec.Code, rec.Body)
				}
				if _, err := os.Lstat(filepath.Join(h.root, domain, ".trash", name)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the folder is still there: %v", err)
				}
			})
		}
	}
}

// No other route may remove a tree: not one that writes, moves or lists, and not
// a delete of anything that is not in the trash.
func TestNoOtherRouteRemovesATree(t *testing.T) {
	h, d := filesHarness(t, 1<<20)
	c := h.login("alice")
	for _, f := range []string{"docs/a.txt", "docs/.trash/in/b.txt", ".trash/old/c.txt", ".trash/old/in/d.txt"} {
		p := filepath.Join(h.root, "homes/alice", f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct{ method, target, body string }{
		{"PUT", "/api/files/homes/alice/.trash/old", "x"},
		{"POST", "/api/dirs/homes/alice/.trash/old", ""},
		{"POST", "/api/rename/homes/alice/.trash/old", `{"name":"docs"}`},
		{"POST", "/api/move/homes/alice/.trash/old", `{"dir":"homes/alice/docs"}`},
		{"GET", "/api/files/homes/alice/.trash", ""},
		{"DELETE", "/api/files/homes/alice/docs/.trash/in", ""},
		{"DELETE", "/api/files/homes/alice/docs", ""},
	} {
		var rec *httptest.ResponseRecorder
		if tt.method == "PUT" {
			rec = filesPut(h, tt.target, tt.body, false, c)
		} else {
			rec = h.do(tt.method, tt.target, strings.NewReader(tt.body), c)
		}
		if d.asked(wire.OpRemoveTree) {
			t.Fatalf("%s %s = %d and removed a tree", tt.method, tt.target, rec.Code)
		}
	}
	left := 0
	_ = filepath.WalkDir(filepath.Join(h.root, "homes/alice"), func(_ string, e os.DirEntry, _ error) error {
		if e != nil && slices.Contains([]string{"a.txt", "b.txt", "c.txt", "d.txt"}, e.Name()) {
			left++
		}
		return nil
	})
	if left != 4 {
		t.Errorf("%d of the 4 files are left", left)
	}
}

// Why a folder could not be removed is something to act on, and not a fault.
func TestARefusedTreeIsNotAServerFault(t *testing.T) {
	for errno, want := range map[unix.Errno]int{
		unix.EACCES:    http.StatusForbidden,
		unix.EPERM:     http.StatusForbidden,
		unix.ENOTEMPTY: http.StatusConflict,
		unix.EBUSY:     http.StatusConflict,
		unix.ELOOP:     http.StatusBadRequest,
	} {
		rec := httptest.NewRecorder()
		writeFSError(rec, &vfs.Errno{Op: "removetree", Path: "teams/design/.trash/old", Err: errno})
		if rec.Code != want {
			t.Errorf("%v = %d %s, want %d", errno, rec.Code, rec.Body, want)
		}
	}
}
