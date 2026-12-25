package server

import (
	"encoding/json"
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
				del := func(p string) *httptest.ResponseRecorder { return h.delete(route, p, c) }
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
				if len(in) != 1 || d.asked(wire.OpPurge) {
					t.Fatalf("the trash holds %v; want the folder with everything in it", in)
				}
				name := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(in[0]))))

				// The trash itself is not something that is deleted.
				if rec := del(domain + "/.trash"); rec.Code != http.StatusBadRequest || d.asked(wire.OpPurge) {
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

// delete sends the same DELETE over either route.
func (h *harness) delete(route, p string, c *http.Cookie) *httptest.ResponseRecorder {
	h.t.Helper()
	if route == "/dav/" {
		return h.dav("DELETE", route+p, "rt_all", "")
	}
	return h.do("DELETE", route+p, nil, c)
}

// A file in the trash is removed for good by one delete, and noted once.
func TestDeletingAFileInTheTrashRemovesIt(t *testing.T) {
	for _, route := range []string{"/api/files/", "/dav/"} {
		t.Run(route, func(t *testing.T) {
			h, recorded := davHarness(t)
			c := h.login("alice")
			trash := filepath.Join(h.root, "homes/alice/.trash")
			if err := os.Mkdir(trash, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"a.txt", "left.txt"} {
				if err := os.WriteFile(filepath.Join(trash, name), []byte("x"), 0); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("left.txt", filepath.Join(trash, "link")); err != nil {
				t.Fatal(err)
			}
			for _, tt := range []struct {
				p    string
				want int
			}{
				{"a.txt", http.StatusNoContent},
				{"a.txt", http.StatusNotFound},
				{"link", http.StatusNoContent},
				{"left.txt/x", http.StatusNotFound},
			} {
				if rec := h.delete(route, "homes/alice/.trash/"+tt.p, c); rec.Code != tt.want {
					t.Errorf("%s: %d %s, want %d", tt.p, rec.Code, rec.Body, tt.want)
				}
			}
			// A path has to end in a name. WebDAV's may end in a slash, which it takes off.
			for _, end := range []string{"/", "%2F", "/%2e", "/%2e%2e%2fleft.txt%2f"} {
				if rec := h.do("DELETE", "/api/files/homes/alice/.trash/left.txt"+end, nil, c); rec.Code != http.StatusBadRequest {
					t.Errorf("left.txt%s: %d %s, want 400", end, rec.Code, rec.Body)
				}
			}
			ents, err := os.ReadDir(trash)
			if err != nil || len(ents) != 1 || ents[0].Name() != "left.txt" {
				t.Errorf("the trash holds %v, %v; want left.txt", ents, err)
			}
			var got []string
			for _, r := range *recorded {
				if strings.HasPrefix(r, "alice delete ") {
					got = append(got, strings.Fields(r)[2])
				}
			}
			if want := []string{"homes/alice/.trash/a.txt", "homes/alice/.trash/link"}; !slices.Equal(got, want) {
				t.Errorf("recorded %q, want %q", got, want)
			}
		})
	}
}

// One member of a team can put a link where its trash was. What another then
// deletes there is live, a file as much as a folder.
func TestNothingIsRemovedThroughATrashThatIsALink(t *testing.T) {
	for _, route := range []string{"/api/files/", "/dav/"} {
		t.Run(route, func(t *testing.T) {
			h, _ := filesHarness(t, 1<<20)
			c := h.login("alice")
			live := filepath.Join(h.root, "teams/design/live")
			if err := os.MkdirAll(live+"/docs", 0o755); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{"/a.txt", "/docs/b.txt"} {
				if err := os.WriteFile(live+p, []byte("live"), 0o660); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("live", filepath.Join(h.root, "teams/design/.trash")); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"a.txt", "docs"} {
				if rec := h.delete(route, "teams/design/.trash/"+name, c); rec.Code != http.StatusBadRequest {
					t.Errorf("%s: %d %s, want 400", name, rec.Code, rec.Body)
				}
			}
			for _, p := range []string{"/a.txt", "/docs/b.txt"} {
				if b, err := os.ReadFile(live + p); err != nil || string(b) != "live" {
					t.Errorf("live%s = %q, %v", p, b, err)
				}
			}
		})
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
		if d.asked(wire.OpPurge) {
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
		writeFSError(rec, &vfs.Errno{Op: "purge", Path: "teams/design/.trash/old", Err: errno})
		if rec.Code != want {
			t.Errorf("%v = %d %s, want %d", errno, rec.Code, rec.Body, want)
		}
	}
}

// Two refusals are both 400 and need different words from whoever shows them, so
// each is named.
func TestARefusalToActOnIsNamed(t *testing.T) {
	for errno, want := range map[unix.Errno]string{
		unix.ENAMETOOLONG: "name-too-long",
		unix.ELOOP:        "through-a-link",
		unix.EINVAL:       "",
	} {
		rec := httptest.NewRecorder()
		writeFSError(rec, &vfs.Errno{Op: "purge", Path: "homes/alice/.trash/old", Err: errno})
		var got struct{ Error, Code string }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest || got.Code != want || got.Error == "" {
			t.Errorf("%v = %d %s, want 400 with the code %q", errno, rec.Code, rec.Body, want)
		}
	}
}
