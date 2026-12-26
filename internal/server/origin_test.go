package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lesomnus/darak/internal/share"
	"github.com/lesomnus/darak/internal/vfs"
)

const (
	formType    = "application/x-www-form-urlencoded"
	trustedPage = "https://files.example.org"
)

// originHarness has every way in there is: a session, a visitor, a key and a
// share. trustedPage is trusted.
func originHarness(t *testing.T) (*harness, *share.Store) {
	t.Helper()
	h := newHarness(t, fakeAuth{ok: true})
	keyed, _, _ := withKeys(t)
	st := share.NewStore()
	cfg := Config{
		FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, AnonymousUser: "nobody", Shares: st,
		TrustedOrigins: []string{trustedPage},
	}
	keyed(&cfg)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	return h, st
}

// from sends a request with the given headers, as pairs, and a session if c is set.
func (h *harness) from(method, target, body string, c *http.Cookie, headers ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	if c != nil {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

func (h *harness) there(name string) bool {
	h.t.Helper()
	_, err := os.Lstat(filepath.Join(h.root, name))
	return err == nil
}

// refusedOrigin checks that an answer is the refusal of this check and not
// another route's 403, and that it left the browser's cookies as they were.
func refusedOrigin(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "another site") {
		t.Errorf("%s = %d %s, want 403 for where it came from", what, rec.Code, rec.Body)
	}
	if got := rec.Header().Values("Set-Cookie"); len(got) != 0 {
		t.Errorf("%s: a refusal set cookies: %q", what, got)
	}
	for k, want := range hardenHeaders {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("%s: %s = %q, want %q", what, k, got, want)
		}
	}
}

// What a browser says of where a request came from, and whether it is then
// honoured. The Host of these requests is example.com.
var origins = []struct {
	what    string
	headers []string
	ok      bool
}{
	{"the page itself", []string{"Sec-Fetch-Site", "same-origin", "Origin", "https://example.com"}, true},
	{"a sibling host", []string{"Sec-Fetch-Site", "same-site", "Origin", "https://wiki.example.com"}, false},
	{"another site", []string{"Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example"}, false},
	{"the address bar", []string{"Sec-Fetch-Site", "none"}, true},
	{"an old browser, another site", []string{"Origin", "https://evil.example"}, false},
	{"an old browser, a page with no origin", []string{"Origin", "null"}, false},
	{"an old browser, the page itself", []string{"Origin", "https://example.com"}, true},
	{"no browser", nil, true},
	{"a trusted origin", []string{"Sec-Fetch-Site", "cross-site", "Origin", trustedPage}, true},
	{"an old browser, a trusted origin", []string{"Origin", trustedPage}, true},
}

// SameSite does not stop a page on a sibling host, whose requests carry the
// cookie. So a change is honoured by where it was asked for as well, and one that
// is not has done nothing.
func TestAChangeAnotherOriginAskedForIsNotMade(t *testing.T) {
	for _, tc := range origins {
		t.Run(tc.what, func(t *testing.T) {
			h, shares := originHarness(t)
			alice := h.login("alice")
			hardenUpload(t, h, alice, "x")

			if rec := h.from("POST", "/api/shares", `{"path":"homes/alice/f.txt"}`, alice, tc.headers...); !tc.ok {
				refusedOrigin(t, "a share", rec)
				if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
					t.Errorf("refused as %q", got)
				}
				// The page has words of its own for a 403, about folders.
				if !strings.Contains(rec.Body.String(), `"code":"cross-origin"`) {
					t.Errorf("refused with %s, want its code", rec.Body)
				}
			} else if rec.Code != http.StatusOK {
				t.Errorf("a share = %d %s", rec.Code, rec.Body)
			}
			if got := len(shares.ListByOwner("alice")); (got == 1) != tc.ok {
				t.Errorf("there are %d links", got)
			}

			// Routes that read no body, which a form can post to with none.
			if rec := h.from("POST", "/api/dirs/homes/alice/d", "", alice, tc.headers...); !tc.ok {
				refusedOrigin(t, "a folder", rec)
			} else if rec.Code != http.StatusNoContent {
				t.Errorf("a folder = %d %s", rec.Code, rec.Body)
			}
			if h.there("homes/alice/d") != tc.ok {
				t.Errorf("a folder is there: %v", !tc.ok)
			}
			if rec := h.from("POST", "/api/logout", "", alice, tc.headers...); !tc.ok {
				refusedOrigin(t, "a sign-out", rec)
			} else if rec.Code != http.StatusNoContent || len(rec.Result().Cookies()) != 1 {
				t.Errorf("a sign-out = %d, cookies %v", rec.Code, rec.Result().Cookies())
			}
		})
	}
}

// The other changes to files, each of which leaves the file as it was.
func TestAFileIsNotChangedForAnotherOrigin(t *testing.T) {
	h, _ := originHarness(t)
	alice := h.login("alice")
	hardenUpload(t, h, alice, "x")
	if rec := h.do("POST", "/api/dirs/homes/alice/d", nil, alice); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	for _, tt := range []struct{ method, target, body string }{
		{"POST", "/api/rename/homes/alice/f.txt", `{"name":"g.txt"}`},
		{"POST", "/api/move/homes/alice/f.txt", `{"dir":"homes/alice/d"}`},
		{"POST", "/api/restore/homes/alice/.trash/old", `{"dir":"homes/alice","name":"old"}`},
		{"DELETE", "/api/files/homes/alice/f.txt", ""},
		{"PUT", "/api/files/homes/alice/f.txt", "overwritten"},
	} {
		refusedOrigin(t, tt.method+" "+tt.target, h.from(tt.method, tt.target, tt.body, alice, "Sec-Fetch-Site", "same-site"))
		if b, err := os.ReadFile(filepath.Join(h.root, "homes/alice/f.txt")); err != nil || string(b) != "x" {
			t.Fatalf("after %s %s the file is %q, %v", tt.method, tt.target, b, err)
		}
	}
}

// A visitor has no cookie to borrow, but a browser inside the network does
// reach this server, which a page elsewhere may not.
func TestAVisitorsChangeIsNotMadeForAnotherOrigin(t *testing.T) {
	h, _ := originHarness(t)
	refusedOrigin(t, "a visitor", h.from("POST", "/api/dirs/homes/alice/v", "", nil, "Sec-Fetch-Site", "cross-site"))
	if h.there("homes/alice/v") {
		t.Error("a folder was made")
	}
	if rec := h.from("POST", "/api/dirs/homes/alice/v", "", nil, "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusNoContent {
		t.Errorf("from the page itself = %d %s", rec.Code, rec.Body)
	}
}

// Signing somebody in as somebody else, and guessing at a share's password, are
// nothing another page may have a browser do.
func TestSigningInAndTheShareFormAreForTheirOwnPages(t *testing.T) {
	h, _ := originHarness(t)
	alice := h.login("alice")
	hardenUpload(t, h, alice, "x")
	link := createShare(t, h, alice, "homes/alice/f.txt", "pw")

	for _, tc := range origins {
		in := h.from("POST", "/api/login", `{"user":"alice","password":"pw"}`, nil, tc.headers...)
		form := h.from("POST", "/s/"+link.Token, "password=pw", nil, append([]string{"Content-Type", formType}, tc.headers...)...)
		if !tc.ok {
			refusedOrigin(t, tc.what+": a sign-in", in)
			refusedOrigin(t, tc.what+": a share's form", form)
			if got := form.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
				t.Errorf("%s: the form was refused as %q", tc.what, got)
			}
			continue
		}
		if in.Code != http.StatusOK || len(in.Result().Cookies()) != 1 {
			t.Errorf("%s: a sign-in = %d %s", tc.what, in.Code, in.Body)
		}
		if form.Code != http.StatusSeeOther || len(form.Result().Cookies()) != 1 {
			t.Errorf("%s: a share's form = %d %s", tc.what, form.Code, form.Body)
		}
	}
}

// No browser puts a key on a request by itself, so where one came from says
// nothing, and a script or an app that passes such headers on still works.
func TestAKeyIsHonouredWhereverItCameFrom(t *testing.T) {
	for _, tc := range origins {
		t.Run(tc.what, func(t *testing.T) {
			h, _ := originHarness(t)
			// With a session beside it too: the key is what answers.
			for i, c := range []*http.Cookie{nil, h.login("alice")} {
				name := []string{"alone", "beside"}[i]
				bearer := append([]string{"Authorization", "Bearer rt_all"}, tc.headers...)
				if rec := h.from("POST", "/api/dirs/homes/alice/"+name, "", c, bearer...); rec.Code != http.StatusNoContent || !h.there("homes/alice/"+name) {
					t.Errorf("a key %s = %d %s", name, rec.Code, rec.Body)
				}
				dav := append([]string{"Authorization", basic("rt_all")}, tc.headers...)
				if rec := h.from("MKCOL", "/dav/homes/alice/dav-"+name, "", c, dav...); rec.Code != http.StatusCreated || !h.there("homes/alice/dav-"+name) {
					t.Errorf("a key over WebDAV %s = %d %s", name, rec.Code, rec.Body)
				}
			}
		})
	}
}

// An Authorization header lets a request off only where it is what answers it.
// Anything a route would pass over for the cookie leaves the check in place.
func TestAJunkAuthorizationDoesNotLetACookieThrough(t *testing.T) {
	h, _ := originHarness(t)
	alice := h.login("alice")
	for _, junk := range []string{"junk", "Basic YTpi", basic("rt_all"), "Bearerrt_all", "Digest x"} {
		refusedOrigin(t, junk, h.from("POST", "/api/dirs/homes/alice/d", "", alice, "Authorization", junk, "Sec-Fetch-Site", "same-site"))
	}
	// This one is a key, if a bad one, and is answered as that whatever is beside it.
	if rec := h.from("POST", "/api/dirs/homes/alice/d", "", alice, "Authorization", "Bearer junk", "Sec-Fetch-Site", "same-site"); rec.Code != http.StatusUnauthorized {
		t.Errorf("a key that is none = %d %s", rec.Code, rec.Body)
	}
	if h.there("homes/alice/d") {
		t.Error("a folder was made")
	}

	// Without a key service nothing reads the header, so nothing is let off by it.
	plain := newHarness(t, fakeAuth{ok: true})
	refusedOrigin(t, "a key nobody reads", plain.from("POST", "/api/dirs/homes/alice/d", "", plain.login("alice"), "Authorization", "Bearer rt_all", "Sec-Fetch-Site", "same-site"))
	if plain.there("homes/alice/d") {
		t.Error("a folder was made without a key service")
	}
}

// The routes that never look for a key are answered without one, so a key does
// not let a request to them off. Read from the source, so that a new one that is
// left out of the exceptions is found here.
func TestAKeyLetsNothingOffWhereItIsNotRead(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	h, _ := originHarness(t)
	alice := h.login("alice")
	n := 0
	// patient is not a gate: it is around a route that takes an upload, and what
	// decides who is answered is whatever it is around.
	for _, m := range regexp.MustCompile(`mux\.HandleFunc\("(?:(\w+) )?([^"]+)", s\.(?:patient\(s\.)?(\w+)`).FindAllStringSubmatch(string(src), -1) {
		method, target, by := m[1], m[2], m[3]
		if method == "GET" || by == "keyed" || by == "authed" || by == "authedOrAnon" || by == "handleDav" {
			continue
		}
		n++
		refusedOrigin(t, method+" "+target, h.from(method, target, "", alice, "Authorization", "Bearer rt_all", "Sec-Fetch-Site", "same-site"))
	}
	if n < 3 {
		t.Fatalf("read %d routes; the pattern no longer fits", n)
	}
}

// Following a link here from anywhere is what links are for, and reading
// changes nothing.
func TestReadingIsNeverRefusedForWhereItCameFrom(t *testing.T) {
	h, _ := originHarness(t)
	alice := h.login("alice")
	hardenUpload(t, h, alice, "x")
	link := createShare(t, h, alice, "homes/alice/f.txt", "")
	for _, tc := range origins {
		for _, target := range []string{"/api/whoami", "/api/files/homes/alice/f.txt", "/s/" + link.Token} {
			for _, method := range []string{"GET", "HEAD"} {
				if rec := h.from(method, target, "", alice, tc.headers...); rec.Code != http.StatusOK {
					t.Errorf("%s: %s %s = %d", tc.what, method, target, rec.Code)
				}
			}
		}
	}
}

// A value that could never match is a deployment that finds out from its users.
func TestATrustedOriginThatIsNotOneIsRefusedAtTheStart(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	for _, v := range []string{"", "files.example.org", "https://files.example.org/", "https://"} {
		if _, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, TrustedOrigins: []string{v}}); err == nil {
			t.Errorf("%q was accepted", v)
		}
	}
}
