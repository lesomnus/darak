package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// ifMatchPut saves as alice's editor would, by whichever route target is of.
// Each of match is a header field line of its own.
func ifMatchPut(h *harness, c *http.Cookie, target, body string, match ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest("PUT", target, strings.NewReader(body))
	if strings.HasPrefix(target, "/dav/") {
		req.Header.Set("Authorization", basic("rt_all"))
	} else {
		req.AddCookie(c)
	}
	for _, m := range match {
		req.Header.Add("If-Match", m)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

// ifMatchTree is everything alice's home holds, by path, trash included.
func ifMatchTree(t *testing.T, h *harness) map[string]string {
	t.Helper()
	out := map[string]string{}
	home := filepath.Join(h.root, "homes/alice")
	err := filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == home {
			return err
		}
		rel, _ := filepath.Rel(home, p)
		if d.IsDir() {
			out[rel] = "a folder"
			return nil
		}
		b, err := os.ReadFile(p)
		out[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func ifMatchSame(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: the home holds %v, want %v", what, got, want)
		return
	}
	for p, v := range want {
		if got[p] != v {
			t.Errorf("%s: %s = %q, want %q", what, p, got[p], v)
		}
	}
}

// The version a request says it replaces is the one GET named, and what PUT
// answers is what the next GET names. An editor saves again and again with
// nothing but those answers, so a tag that was off by anything would have every
// second save refused.
func TestASaveMayNameTheVersionItReplaces(t *testing.T) {
	for _, route := range []string{"/api/files/", "/dav/"} {
		t.Run(route, func(t *testing.T) {
			h, _ := filesHarness(t, 0)
			c := h.login("alice")
			target := route + "homes/alice/f.txt"
			p := filepath.Join(h.root, "homes/alice/f.txt")
			if err := os.WriteFile(p, []byte("opened"), 0o600); err != nil {
				t.Fatal(err)
			}
			tag, _ := filesValidators(t, p)

			for _, body := range []string{"first save", "second save", ""} {
				rec := ifMatchPut(h, c, target, body, tag)
				if rec.Code != http.StatusNoContent {
					t.Fatalf("saving %q over the version it was made from = %d %s, want 204", body, rec.Code, rec.Body)
				}
				next := rec.Header().Get("ETag")
				if next == "" || next == tag {
					t.Fatalf("saving %q answered ETag %q, after %q; want a new one", body, next, tag)
				}
				get := h.do("GET", "/api/files/homes/alice/f.txt", nil, c)
				if got := get.Header().Get("ETag"); got != next || get.Body.String() != body {
					t.Errorf("GET has %q as %s; the save of %q answered %s", get.Body, got, body, next)
				}
				tag = next
			}
		})
	}
}

// Refused means nothing happened: not a changed byte, not a copy in the trash
// for a replacement that never was, not a temp file.
func TestASaveOverAnotherVersionIsRefused(t *testing.T) {
	for _, route := range []string{"/api/files/", "/dav/"} {
		t.Run(route, func(t *testing.T) {
			h, _ := filesHarness(t, 0)
			c := h.login("alice")
			target := route + "homes/alice/f.txt"
			opened := ifMatchPut(h, c, target, "opened").Header().Get("ETag")
			// Somebody else's, and what alice's is not to replace unasked.
			ifMatchPut(h, c, target, "theirs")
			before := ifMatchTree(t, h)
			now := h.do("GET", "/api/files/homes/alice/f.txt", nil, c).Header().Get("ETag")

			for name, match := range map[string][]string{
				"the version it was opened as": {opened},
				"several, none of them it":     {`"a", "b,c"`, opened},
				// RFC 9110 §13.1.1: compared strongly, and a weak tag never matches so.
				"a weak tag":                 {"W/" + now},
				"something that is no tag":   {strings.Trim(now, `"`)},
				"a header that says nothing": {""},
			} {
				rec := ifMatchPut(h, c, target, "mine", match...)
				if rec.Code != http.StatusPreconditionFailed {
					t.Errorf("%s: %d %s, want 412", name, rec.Code, rec.Body)
				}
				var said struct{ Error string }
				if err := json.Unmarshal(rec.Body.Bytes(), &said); err != nil || said.Error == "" {
					t.Errorf("%s: the refusal is %q (%v), want the error envelope", name, rec.Body, err)
				}
				ifMatchSame(t, name, ifMatchTree(t, h), before)
			}

			// And what does match, or names nothing, replaces it. Each changes the tag,
			// so the current one is asked for each time.
			for _, tt := range []struct {
				name  string
				match func(now string) []string
			}{
				{"any version", func(string) []string { return []string{"*"} }},
				{"one of a list", func(now string) []string { return []string{`"a,b" , ` + now} }},
				{"one of several lines", func(now string) []string { return []string{`"a"`, now} }},
				{"no version named, as ever", func(string) []string { return nil }},
			} {
				now := h.do("GET", "/api/files/homes/alice/f.txt", nil, c).Header().Get("ETag")
				if rec := ifMatchPut(h, c, target, "mine", tt.match(now)...); rec.Code != http.StatusNoContent {
					t.Errorf("%s: %d %s, want 204", tt.name, rec.Code, rec.Body)
				}
			}
		})
	}
}

// To name a version of something is to say that it is there. A file that was
// deleted while it was open does not come back without anybody deciding that.
func TestASaveOverAFileThatIsGoneIsRefused(t *testing.T) {
	h, _ := filesHarness(t, 0)
	c := h.login("alice")
	if err := os.Mkdir(filepath.Join(h.root, "homes/alice/folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	before := ifMatchTree(t, h)
	for _, tt := range []struct{ p, match string }{
		{"gone.txt", "*"},
		{"gone.txt", `"1-2-3.4"`},
		{"no/such/folder.txt", "*"},
		// GET gives a folder no tag, so none is its.
		{"folder", `"1-2-3.4"`},
	} {
		if rec := ifMatchPut(h, c, "/api/files/homes/alice/"+tt.p, "x", tt.match); rec.Code != http.StatusPreconditionFailed {
			t.Errorf("%s, If-Match: %s = %d %s, want 412", tt.p, tt.match, rec.Code, rec.Body)
		}
	}
	ifMatchSame(t, "after the refusals", ifMatchTree(t, h), before)
}

// What may not be looked at is refused as that. A 412 would say something of a
// file the kernel has said nothing about.
func TestIfMatchDoesNotHideARefusal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: the mode would not be enforced")
	}
	h, _ := filesHarness(t, 0)
	c := h.login("alice")
	shut := filepath.Join(h.root, "homes/alice/shut")
	if err := os.Mkdir(shut, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shut, 0o700) })
	if rec := ifMatchPut(h, c, "/api/files/homes/alice/shut/f.txt", "x", "*"); rec.Code != http.StatusForbidden {
		t.Errorf("got %d %s, want 403", rec.Code, rec.Body)
	}
}

// The tag is of what this request stored. Asking the name for it afterwards could
// get that of a version stored right behind it, and the editor that was given it
// would then replace somebody's work with the one header meant to prevent it.
func TestASaveAnswersTheTagOfItsOwnVersion(t *testing.T) {
	h, d := filesHarness(t, 0)
	c := h.login("alice")
	p := filepath.Join(h.root, "homes/alice/f.txt")
	d.before = func(req *wire.Request) (*wire.Response, *os.File) {
		// The folder is opened to be synced once the rename is done.
		if req.Op == wire.OpOpen && req.Flags&unix.O_DIRECTORY != 0 {
			if err := os.WriteFile(p+".new", []byte("theirs"), 0o600); err != nil {
				t.Error(err)
			}
			if err := os.Rename(p+".new", p); err != nil {
				t.Error(err)
			}
		}
		return nil, nil
	}
	rec := ifMatchPut(h, c, "/api/files/homes/alice/f.txt", "mine")
	d.before = nil
	if rec.Code != http.StatusNoContent {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	if again := ifMatchPut(h, c, "/api/files/homes/alice/f.txt", "mine again", rec.Header().Get("ETag")); again.Code != http.StatusPreconditionFailed {
		t.Errorf("saving over the version stored in between = %d, want 412", again.Code)
	}
}

// GET reads through a link and has the tag of the file at the end of it. A tag
// compared with the link's own would never match, and every save of such a file
// would be refused as a change by somebody else.
func TestASaveThroughALinkNamesWhatGETRead(t *testing.T) {
	for _, route := range []string{"/api/files/", "/dav/"} {
		t.Run(route, func(t *testing.T) {
			h, _ := filesHarness(t, 0)
			c := h.login("alice")
			home := filepath.Join(h.root, "homes/alice")
			if err := os.WriteFile(filepath.Join(home, "real.txt"), []byte("opened"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("real.txt", filepath.Join(home, "link.txt")); err != nil {
				t.Fatal(err)
			}
			target := route + "homes/alice/link.txt"
			tag := func() string { return h.do("GET", "/api/files/homes/alice/link.txt", nil, c).Header().Get("ETag") }

			stale := tag()
			if err := os.WriteFile(filepath.Join(home, "real.txt"), []byte("changed since"), 0o600); err != nil {
				t.Fatal(err)
			}
			if rec := ifMatchPut(h, c, target, "mine", stale); rec.Code != http.StatusPreconditionFailed {
				t.Errorf("a stale tag: %d %s, want 412", rec.Code, rec.Body)
			}
			rec := ifMatchPut(h, c, target, "mine", tag())
			if rec.Code != http.StatusNoContent {
				t.Fatalf("the tag GET gave: %d %s, want 204", rec.Code, rec.Body)
			}
			if got, want := rec.Header().Get("ETag"), tag(); got != want {
				t.Errorf("the save answered %s and GET says %s", got, want)
			}
		})
	}
}
