package server

import (
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lesomnus/darak/internal/token"
)

func basic(password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("whoever:"+password))
}

// dav sends a request as alice's tool would, with more headers as pairs.
func (h *harness) dav(method, target, key, body string, more ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", basic(key))
	}
	for i := 0; i+1 < len(more); i += 2 {
		req.Header.Set(more[i], more[i+1])
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

type multistatus struct {
	XMLName   xml.Name `xml:"DAV: multistatus"`
	Responses []struct {
		Href     string `xml:"DAV: href"`
		Propstat []struct {
			Status string `xml:"DAV: status"`
			Prop   struct {
				Name       *string `xml:"DAV: displayname"`
				Length     *string `xml:"DAV: getcontentlength"`
				ETag       *string `xml:"DAV: getetag"`
				Modified   *string `xml:"DAV: getlastmodified"`
				Type       *string `xml:"DAV: getcontenttype"`
				Collection *struct {
					Is *struct{} `xml:"DAV: collection"`
				} `xml:"DAV: resourcetype"`
				Any []struct{ XMLName xml.Name } `xml:",any"`
			} `xml:"DAV: prop"`
		} `xml:"DAV: propstat"`
	} `xml:"DAV: response"`
}

func (h *harness) propfind(target, depth, body string) multistatus {
	h.t.Helper()
	rec := h.dav("PROPFIND", target, "rt_read", body, "Depth", depth)
	if rec.Code != http.StatusMultiStatus {
		h.t.Fatalf("PROPFIND %s = %d %s", target, rec.Code, rec.Body)
	}
	var v multistatus
	if err := xml.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		h.t.Fatalf("PROPFIND %s: %v\n%s", target, err, rec.Body)
	}
	return v
}

func (v multistatus) hrefs() []string {
	var out []string
	for _, r := range v.Responses {
		out = append(out, r.Href)
	}
	slices.Sort(out)
	return out
}

func davHarness(t *testing.T) (*harness, *[]string) {
	t.Helper()
	h, _, _, recorded := keyHarness(t)
	for name, body := range map[string]string{"a.txt": "hello", "보고서 #1 (50%).pdf": "x", "<b>&.txt": "y", ".upload-123": "half"} {
		if err := os.WriteFile(filepath.Join(h.root, "homes/alice", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for d, mode := range map[string]os.FileMode{"homes/alice/sub": 0o700, "homes/alice/shut": 0, "views": 0o755} {
		if err := os.Mkdir(filepath.Join(h.root, d), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(h.root, d), mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(h.root, "homes/alice/shut"), 0o700) })
	return h, recorded
}

// A key as the password, and nothing that is not one.
func TestDavIsForKeysAlone(t *testing.T) {
	h, _ := davHarness(t)
	session := h.login("alice")
	before := len(h.doer.seen())
	for name, tt := range map[string]struct {
		authorization string
		cookie        *http.Cookie
		code          int
	}{
		"nobody, where a visitor may look at the files": {"", nil, http.StatusUnauthorized},
		"somebody's session":                            {"", session, http.StatusUnauthorized},
		"the password of the account":                   {basic("pw"), session, http.StatusUnauthorized},
		"a key that is none":                            {basic("rt_made-up"), session, http.StatusUnauthorized},
		"no password":                                   {basic(""), session, http.StatusUnauthorized},
		"a key of somebody with no account":             {basic("rt_bob"), nil, http.StatusForbidden},
	} {
		for _, method := range []string{"GET", "HEAD", "PROPFIND", "PUT", "DELETE", "MKCOL", "MOVE"} {
			req := httptest.NewRequest(method, "/dav/homes/alice/a.txt", nil)
			req.Header.Set("Depth", "0")
			req.Header.Set("Destination", "/dav/homes/alice/b.txt")
			if tt.authorization != "" {
				req.Header.Set("Authorization", tt.authorization)
			}
			if tt.cookie != nil {
				req.AddCookie(tt.cookie)
			}
			rec := httptest.NewRecorder()
			h.srv.ServeHTTP(rec, req)
			if rec.Code != tt.code {
				t.Errorf("%s: %s = %d %s; want %d", name, method, rec.Code, rec.Body, tt.code)
			}
			// What makes a tool send what it was given, or ask for it.
			if tt.code == http.StatusUnauthorized && !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Basic ") {
				t.Errorf("%s: %s asks with %q", name, method, rec.Header().Get("WWW-Authenticate"))
			}
		}
	}
	if got := h.doer.seen(); len(got) != before {
		t.Errorf("the filesystem was touched: %v", got[before:])
	}
	// Either way of sending one.
	for _, v := range []string{basic("rt_read"), "Bearer rt_read"} {
		if rec := h.with("GET", "/dav/homes/alice/a.txt", v, "", nil); rec.Code != http.StatusOK || rec.Body.String() != "hello" {
			t.Errorf("%.10s… = %d %s", v, rec.Code, rec.Body)
		}
	}
	// A key for reading changes nothing.
	for _, method := range []string{"PUT", "DELETE", "MKCOL", "MOVE"} {
		if rec := h.dav(method, "/dav/homes/alice/a.txt", "rt_read", "", "Destination", "/dav/homes/alice/b.txt"); rec.Code != http.StatusForbidden {
			t.Errorf("%s with a key for reading = %d", method, rec.Code)
		}
	}
	// And there is none of it where there are no keys.
	bare := newHarness(t, fakeAuth{ok: true})
	if rec := bare.dav("PROPFIND", "/dav/homes/alice", "rt_read", "", "Depth", "0"); rec.Code != http.StatusNotFound {
		t.Errorf("without keys = %d", rec.Code)
	}
}

// The same paths, asked of both. Whatever one shows or refuses, so does the other:
// it is one filesystem and one person.
func TestDavAnswersWhatTheFileRoutesDo(t *testing.T) {
	h, _ := davHarness(t)
	list := func(p string) []string {
		rec := h.with("GET", "/api/files/"+p, "Bearer rt_all", "", nil)
		var v struct{ Entries []struct{ Name string } }
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatalf("%s: %s", p, rec.Body)
		}
		var out []string
		for _, e := range v.Entries {
			out = append(out, e.Name)
		}
		slices.Sort(out)
		return out
	}
	for _, p := range []string{"homes/alice", "homes/alice/sub", "teams/design", "teams"} {
		var got []string
		for i, r := range h.propfind("/dav/"+p+"/", "1", "").Responses {
			if i > 0 {
				got = append(got, *r.Propstat[0].Prop.Name)
			}
		}
		slices.Sort(got)
		if want := list(p); !slices.Equal(got, want) {
			t.Errorf("%s shows %q; /api/files shows %q", p, got, want)
		}
	}
	if !slices.Contains(list("homes/alice"), "a.txt") || slices.Contains(list("homes/alice"), ".upload-123") {
		t.Error("the list compared against is not what it was meant to be")
	}

	for _, p := range []string{
		"homes/alice/a.txt", "homes/alice/none.txt", "homes/alice/a.txt/under", "homes/alice/shut/x", "homes/bob/x", "homes/alice/%2e%2e/%2e%2e/%2e%2e/etc/passwd",
	} {
		for _, method := range []string{"GET", "DELETE"} {
			if method == "DELETE" && p == "homes/alice/a.txt" {
				continue // it would be gone for the other
			}
			a := h.with(method, "/api/files/"+p, "Bearer rt_all", "", nil)
			d := h.dav(method, "/dav/"+p, "rt_all", "")
			if a.Code != d.Code {
				t.Errorf("%s %s = %d; /api/files says %d", method, p, d.Code, a.Code)
			}
		}
	}
	// As a file, the two are one answer: its bytes, ranges, and which version it is.
	a := h.with("GET", "/api/files/homes/alice/a.txt", "Bearer rt_all", "", nil)
	d := h.dav("GET", "/dav/homes/alice/a.txt", "rt_all", "", "Range", "bytes=1-3")
	if d.Code != http.StatusPartialContent || d.Body.String() != "ell" || d.Header().Get("ETag") != a.Header().Get("ETag") {
		t.Errorf("a range = %d %q %s", d.Code, d.Body, d.Header().Get("ETag"))
	}
}

func TestPropfind(t *testing.T) {
	h, _ := davHarness(t)
	// The top is the two places there are, and not what else is on the disk.
	if got := h.propfind("/dav/", "1", "").hrefs(); !slices.Equal(got, []string{"/dav/", "/dav/homes/", "/dav/teams/"}) {
		t.Errorf("the top holds %q", got)
	}
	if got := h.propfind("/dav", "0", "").hrefs(); !slices.Equal(got, []string{"/dav/"}) {
		t.Errorf("the top, without its slash = %q", got)
	}

	// Every name comes back as an address that opens it.
	v := h.propfind("/dav/homes/alice", "1", "")
	want := []string{"/dav/homes/alice/", "/dav/homes/alice/%3Cb%3E&.txt", "/dav/homes/alice/a.txt", "/dav/homes/alice/shut/", "/dav/homes/alice/sub/", "/dav/homes/alice/" + url.PathEscape("보고서 #1 (50%).pdf")}
	slices.Sort(want)
	if got := v.hrefs(); !slices.Equal(got, want) {
		t.Errorf("hrefs\n %q\nwant\n %q", got, want)
	}
	for _, r := range v.Responses {
		p := r.Propstat[0].Prop
		dir := strings.HasSuffix(r.Href, "/")
		if (p.Collection.Is != nil) != dir || p.Modified == nil || (p.Length == nil) != dir || (p.ETag == nil) != dir || len(r.Propstat) != 1 {
			t.Errorf("%s: %+v", r.Href, p)
		}
		if dir {
			continue
		}
		rec := h.dav("GET", r.Href, "rt_read", "")
		if rec.Code != http.StatusOK || rec.Header().Get("ETag") != *p.ETag || rec.Header().Get("Last-Modified") != *p.Modified {
			t.Errorf("%s = %d, %s; listed as %s", r.Href, rec.Code, rec.Header().Get("ETag"), *p.ETag)
		}
	}

	// What is asked for and not there is said not to be, under its own name.
	v = h.propfind("/dav/homes/alice/a.txt", "0", `<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:prop><d:getcontentlength/><d:quota-used-bytes/><oc:checksums/></d:prop></d:propfind>`)
	if r := v.Responses[0]; len(v.Responses) != 1 || len(r.Propstat) != 2 || *r.Propstat[0].Prop.Length != "5" || r.Propstat[0].Prop.Name != nil ||
		!strings.Contains(r.Propstat[1].Status, "404") || len(r.Propstat[1].Prop.Any) != 2 ||
		r.Propstat[1].Prop.Any[1].XMLName != (xml.Name{Space: "http://owncloud.org/ns", Local: "checksums"}) {
		t.Errorf("%+v", v)
	}
	v = h.propfind("/dav/homes/alice/a.txt", "0", `<propfind xmlns="DAV:"><propname/></propfind>`)
	if p := v.Responses[0].Propstat[0].Prop; p.Length == nil || *p.Length != "" {
		t.Errorf("only the names = %+v", p)
	}

	// Everything under here at once is not something to be asked for.
	for _, depth := range []string{"", "infinity", "2"} {
		if rec := h.dav("PROPFIND", "/dav/homes/alice", "rt_read", "", "Depth", depth); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "propfind-finite-depth") {
			t.Errorf("Depth %q = %d %s", depth, rec.Code, rec.Body)
		}
	}
	for body, code := range map[string]int{"<nonsense": 400, `<x xmlns="DAV:"/>`: 400, "not xml": 400} {
		if rec := h.dav("PROPFIND", "/dav/homes/alice", "rt_read", body, "Depth", "0"); rec.Code != code {
			t.Errorf("%q = %d", body, rec.Code)
		}
	}
	for p, code := range map[string]int{"homes/alice/none": 404, "homes/alice/shut": 403, "homes/bob": 404} {
		if code == http.StatusForbidden && os.Geteuid() == 0 {
			continue // nothing is shut to root, which is who builds the image
		}
		if rec := h.dav("PROPFIND", "/dav/"+p, "rt_read", "", "Depth", "1"); rec.Code != code {
			t.Errorf("%s = %d; want %d", p, rec.Code, code)
		}
	}
}

func TestDavChangesFiles(t *testing.T) {
	h, recorded := davHarness(t)
	const at = "/dav/homes/alice/"
	for _, tt := range []struct {
		method, p, body string
		more            []string
		code            int
	}{
		{"PUT", "new.txt", "one", nil, 201},
		{"PUT", "new.txt", "two", nil, 204},
		{"PUT", "none/x.txt", "x", nil, 409},
		{"PUT", "a.txt/x.txt", "x", nil, 409},
		{"PUT", "sub", "x", nil, 405},
		{"PUT", "sub/", "x", nil, 405},
		{"PUT", "part.txt", "x", []string{"Content-Range", "bytes 0-0/9"}, 400},
		{"PUT", "shut/x.txt", "x", nil, 403},

		{"MKCOL", "made", "", nil, 201},
		{"MKCOL", "made/", "", nil, 405},
		{"MKCOL", "a.txt", "", nil, 405},
		{"MKCOL", "none/made", "", nil, 409},
		{"MKCOL", "other", "<body/>", nil, 415},

		{"MOVE", "new.txt", "", []string{"Destination", "http://example.com" + at + "made/" + url.PathEscape("옮긴 것.txt")}, 201},
		{"MOVE", "new.txt", "", []string{"Destination", at + "x"}, 404},
		{"MOVE", "a.txt", "", []string{"Destination", at + "made/" + url.PathEscape("옮긴 것.txt"), "Overwrite", "T"}, 412},
		{"MOVE", "a.txt", "", []string{"Destination", at + "none/x"}, 409},
		{"MOVE", "a.txt", "", []string{"Destination", "http://elsewhere.example" + at + "x"}, 502},
		{"MOVE", "a.txt", "", []string{"Destination", "/api/files/homes/alice/x"}, 403},
		{"MOVE", "a.txt", "", []string{"Destination", "/dav/teams/design/a.txt"}, 403},
		{"MOVE", "a.txt", "", []string{"Destination", at + ".upload-hidden"}, 403},
		{"MOVE", "a.txt", "", nil, 400},
		{"MOVE", "made", "", []string{"Destination", at + "made/inside"}, 403},
		{"MOVE", "a.txt", "", []string{"Destination", at + "a.txt"}, 403},

		{"DELETE", "made/", "", nil, 204},
		{"DELETE", "none", "", nil, 404},

		{"LOCK", "a.txt", "", nil, 405},
		{"COPY", "a.txt", "", []string{"Destination", at + "b.txt"}, 405},
		{"PROPPATCH", "a.txt", "", nil, 405},
		{"POST", "a.txt", "", nil, 405},
	} {
		if strings.HasPrefix(tt.p, "shut/") && os.Geteuid() == 0 {
			continue // as above: there is nobody here it is shut to
		}
		rec := h.dav(tt.method, at+tt.p, "rt_all", tt.body, tt.more...)
		if rec.Code != tt.code {
			t.Errorf("%s %s %v = %d %s; want %d", tt.method, tt.p, tt.more, rec.Code, rec.Body, tt.code)
		}
	}
	// What was there is there, and what was removed is where a removed file goes.
	if b, err := os.ReadFile(filepath.Join(h.root, "homes/alice/a.txt")); err != nil || string(b) != "hello" {
		t.Errorf("a.txt = %q, %v", b, err)
	}
	trashed, _ := filepath.Glob(filepath.Join(h.root, "homes/alice/.trash/*made*/옮긴 것.txt"))
	if len(trashed) != 1 {
		t.Errorf("a folder removed is not in the trash: %v", trashed)
	}
	if b, _ := os.ReadFile(trashed[0]); string(b) != "two" {
		t.Errorf("it holds %q", b)
	}
	if want := "alice rename homes/alice/new.txt key=k-all"; !slices.Contains(*recorded, want) {
		t.Errorf("recorded %q; want %q among them", *recorded, want)
	}
	for _, v := range []struct{ method, p string }{{"DELETE", "/dav/"}, {"PUT", "/dav/"}, {"MKCOL", "/dav/"}, {"MKCOL", "/dav/other"}, {"PUT", "/dav/x"}, {"DELETE", "/dav/homes"}, {"DELETE", "/dav/homes/alice/"}, {"MOVE", "/dav/"}, {"MOVE", "/dav/homes/alice"}} {
		if rec := h.dav(v.method, v.p, "rt_all", "", "Destination", "/dav/homes/alice/x"); rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("%s %s = %d %s", v.method, v.p, rec.Code, rec.Body)
		}
	}
}

// A library makes a path from its top, and stops at what it is not told is there.
func TestDavMakesAPathFromItsTop(t *testing.T) {
	h, _ := davHarness(t)
	for _, v := range []struct {
		p    string
		code int
	}{{"homes/", 405}, {"homes/alice/", 405}, {"homes/alice/x/", 201}, {"homes/alice/x/y/", 201}, {"other/", 403}, {"other/x/", 403}} {
		if rec := h.dav("MKCOL", "/dav/"+v.p, "rt_all", ""); rec.Code != v.code {
			t.Errorf("MKCOL %s = %d %s; want %d", v.p, rec.Code, rec.Body, v.code)
		}
	}
}

// Nobody has said who they are when they ask what there is, and it says nothing
// that is not so.
func TestDavOptions(t *testing.T) {
	h, _ := davHarness(t)
	rec := h.dav("OPTIONS", "/dav/", "", "")
	if rec.Code != http.StatusOK || rec.Header().Get("Allow") != davMethods {
		t.Errorf("= %d, %s", rec.Code, rec.Header().Get("Allow"))
	}
	if v := rec.Header().Get("DAV"); v != "" {
		t.Errorf("claims class %q, which it does not have", v)
	}
	// And that a folder is there is an answer, to the tools that ask by HEAD.
	for p, code := range map[string]int{"/dav/": 200, "/dav/homes/alice/": 200, "/dav/homes/alice/none/": 404} {
		if rec := h.dav("HEAD", p, "rt_read", ""); rec.Code != code {
			t.Errorf("HEAD %s = %d", p, rec.Code)
		}
	}
}

func TestAnAppsTokenIsItsPerson(t *testing.T) {
	h, k, _, recorded := keyHarness(t)
	k.known["ey.app.read"] = token.Caller{Person: "p-alice", App: "reports", Read: true}
	k.known["ey.app.all"] = token.Caller{Person: "p-alice", App: "reports", Read: true, Write: true}
	if rec := h.with("PUT", "/api/files/homes/alice/a.txt", "Bearer ey.app.all", "x", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	if want := []string{"alice write homes/alice/a.txt key=app:reports"}; !slices.Equal(*recorded, want) {
		t.Errorf("recorded %q; want %q", *recorded, want)
	}
	rec := h.with("PUT", "/api/files/homes/alice/a.txt", "Bearer ey.app.read", "x", nil)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), token.ScopeWrite) {
		t.Errorf("one for reading writes = %d %s", rec.Code, rec.Body)
	}
	if rec := h.with("GET", "/api/whoami", "Bearer ey.app.read", "", nil); !strings.Contains(rec.Body.String(), `"app":"reports"`) {
		t.Errorf("whoami = %s", rec.Body)
	}
	if rec := h.with("GET", "/api/admin/live", "Bearer ey.app.all", "", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("an admin page = %d", rec.Code)
	}
}

// A command line signs out by ending what it was given, and only that.
func TestAKeyEndsItself(t *testing.T) {
	h, r, k, _ := ringHarness(t)
	// Not what it may do to files: one for nothing ends itself too.
	r.keys["p-alice"] = append(r.keys["p-alice"], token.Key{ID: "k-none"})
	if rec := h.with("DELETE", "/api/keys/this", "Bearer rt_none", "", nil); rec.Code != http.StatusNoContent {
		t.Errorf("= %d %s", rec.Code, rec.Body)
	}
	if got := r.endings(); !slices.Equal(got, []string{"p-alice k-none"}) {
		t.Errorf("ended %v", got)
	}
	k.known["ey.app.all"] = token.Caller{Person: "p-alice", App: "reports", Read: true, Write: true}
	for name, v := range map[string]struct {
		authorization string
		cookie        *http.Cookie
		code          int
	}{
		"an app's token is not its person's to end": {"Bearer ey.app.all", nil, 400},
		"a session came with none":                  {"", h.login("alice"), 400},
		"a key that is none":                        {"Bearer rt_made-up", nil, 401},
	} {
		req := httptest.NewRequest("DELETE", "/api/keys/this", nil)
		if v.authorization != "" {
			req.Header.Set("Authorization", v.authorization)
		}
		if v.cookie != nil {
			req.AddCookie(v.cookie)
		}
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		if rec.Code != v.code {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	// Another key, by its name, is the person's to end and not a key's.
	if rec := h.with("DELETE", "/api/keys/k-all", "Bearer rt_all", "", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("by name, with a key = %d", rec.Code)
	}
	if len(r.endings()) != 1 {
		t.Errorf("ended %v", r.endings())
	}
}

func TestWhereACommandLineSignsIn(t *testing.T) {
	h, _, _, s := ringHarness(t)
	if rec := h.do("GET", "/api/branding", nil, nil); strings.Contains(rec.Body.String(), "terminal") {
		t.Errorf("= %s", rec.Body)
	}
	s.cfg.Terminal = Terminal{App: "nas", Account: "https://account.example"}
	if rec := h.do("GET", "/api/branding", nil, nil); !strings.Contains(rec.Body.String(), `"terminal":{"app":"nas","account":"https://account.example"}`) {
		t.Errorf("= %s", rec.Body)
	}
}
