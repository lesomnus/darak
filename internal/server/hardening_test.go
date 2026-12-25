package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/activity"
	"github.com/lesomnus/darak/internal/share"
	"github.com/lesomnus/darak/internal/uiproc"
	"github.com/lesomnus/darak/internal/vfs"
)

// hardenShareURL makes a link with the given X-Forwarded-Proto lines on the
// request and returns the address it was answered with.
func hardenShareURL(t *testing.T, h *harness, c *http.Cookie, proto ...string) string {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/shares", strings.NewReader(`{"path":"homes/alice/f.txt"}`))
	req.AddCookie(c)
	for _, v := range proto {
		req.Header.Add("X-Forwarded-Proto", v)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create with %q = %d %s", proto, rec.Code, rec.Body)
	}
	var v shareView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v.URL
}

// hardenUpload puts a file in alice's home, for the tests that need one there.
func hardenUpload(t *testing.T, h *harness, c *http.Cookie, content string) {
	t.Helper()
	if rec := h.do("PUT", "/api/files/homes/alice/f.txt", strings.NewReader(content), c); rec.Code != http.StatusNoContent {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body)
	}
}

// The scheme of a share address is http or https. Anything else the header says
// is ignored, and the scheme is what it would have been without the header.
func TestAShareAddressTakesItsSchemeFromHTTPOrHTTPSAndNothingElse(t *testing.T) {
	h, _ := newShareHarness(t)
	c := h.login("alice")
	hardenUpload(t, h, c, "x")

	for _, tc := range []struct {
		what   string
		header []string
		want   string
	}{
		// The harness is plain HTTP without secure cookies, so http is also what
		// an ignored header leaves.
		{"absent", nil, "http"},
		{"https", []string{"https"}, "https"},
		{"http", []string{"http"}, "http"},
		{"another case", []string{"HTTPS"}, "https"},
		{"a chain of proxies", []string{"https, http"}, "https"},
		{"a chain, one line each", []string{"https", "http"}, "https"},
		{"a script", []string{"javascript"}, "http"},
		{"empty", []string{""}, "http"},
		{"garbage", []string{"https://evil.example/?"}, "http"},
		{"garbage before a good one", []string{"javascript, https"}, "http"},
	} {
		if got := hardenShareURL(t, h, c, tc.header...); !strings.HasPrefix(got, tc.want+"://example.com/s/") {
			t.Errorf("%s: %q, want it to start with %s://example.com/s/", tc.what, got, tc.want)
		}
	}
}

// Ignoring the header is not the same as falling back to http: a server that
// marks its cookies Secure is one that is reached over https.
func TestAnIgnoredForwardedSchemeLeavesTheConfiguredOne(t *testing.T) {
	s := &Server{cfg: Config{SecureCookies: true}}
	for header, want := range map[string]string{"javascript": "https", "http": "http"} {
		r := httptest.NewRequest("GET", "/api/shares", nil)
		r.Header.Set("X-Forwarded-Proto", header)
		if got := s.shareURL(r, "tok"); got != want+"://example.com/s/tok" {
			t.Errorf("%q: %q, want the scheme %s", header, got, want)
		}
	}
}

// The password form is bounded like the JSON bodies, and refused like them.
func TestAnOverlongShareFormIsRefused(t *testing.T) {
	h, _ := newShareHarness(t)
	alice := h.login("alice")
	hardenUpload(t, h, alice, "x")
	link := createShare(t, h, alice, "homes/alice/f.txt", "pw")

	post := func(form string) int {
		req := httptest.NewRequest("POST", "/s/"+link.Token, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		return rec.Code
	}
	// The right password, so that nothing but the length can refuse it.
	if got := post("password=pw&x=" + strings.Repeat("a", 64<<10)); got != http.StatusBadRequest {
		t.Errorf("a form over 64 KiB = %d, want 400", got)
	}
	if got := post("password=pw&x=" + strings.Repeat("a", 60<<10)); got != http.StatusSeeOther {
		t.Errorf("a form under 64 KiB = %d, want 303", got)
	}
}

// hardenHeaders is what every response carries.
var hardenHeaders = map[string]string{
	"X-Content-Type-Options":  "nosniff",
	"Referrer-Policy":         "same-origin",
	"X-Frame-Options":         "DENY",
	"Content-Security-Policy": "frame-ancestors 'none'",
}

// hardenUI is an interface deployed on its own, answering with the given headers.
func hardenUI(t *testing.T, headers map[string]string) http.Handler {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<div id="root"></div>`)
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	return uiproc.Proxy(target, nil)
}

// The headers are on whatever this server answers, whoever wrote the answer, and
// once each: two of one are read by a browser as a value neither of them is.
func TestEveryResponseCarriesTheSecurityHeadersOnce(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	serve := func(ui http.Handler) {
		s, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, Shares: share.NewStore(), UI: ui})
		if err != nil {
			t.Fatal(err)
		}
		h.srv = s.Handler()
	}
	check := func(what, method, target string, c *http.Cookie, status int) {
		t.Helper()
		rec := h.do(method, target, nil, c)
		if rec.Code != status {
			t.Errorf("%s = %d %s, want %d", what, rec.Code, rec.Body, status)
		}
		for k, want := range hardenHeaders {
			if got := rec.Header().Values(k); !slices.Equal(got, []string{want}) {
				t.Errorf("%s: %s = %q, want %q once", what, k, got, want)
			}
		}
	}

	serve(hardenUI(t, hardenHeaders))
	alice := h.login("alice")
	hardenUpload(t, h, alice, "x")
	open := createShare(t, h, alice, "homes/alice/f.txt", "")
	shut := createShare(t, h, alice, "homes/alice/f.txt", "pw")

	check("JSON", "GET", "/api/whoami", alice, http.StatusOK)
	check("a listing", "GET", "/api/files/homes/alice", alice, http.StatusOK)
	check("a download", "GET", "/api/files/homes/alice/f.txt", alice, http.StatusOK)
	check("a shared file", "GET", "/s/"+open.Token, nil, http.StatusOK)
	check("a share's password page", "GET", "/s/"+shut.Token, nil, http.StatusOK)
	check("no such share", "GET", "/s/nothing", nil, http.StatusNotFound)
	check("a refusal", "GET", "/api/whoami", nil, http.StatusUnauthorized)
	check("no such file", "GET", "/api/files/homes/alice/none", alice, http.StatusNotFound)
	check("an empty answer", "DELETE", "/api/files/homes/alice/f.txt", alice, http.StatusNoContent)
	check("a redirect of the router's", "GET", "/api/files/a/../b", alice, http.StatusTemporaryRedirect)
	check("the interface, which sets them too", "GET", "/teams/design", nil, http.StatusOK)

	serve(hardenUI(t, nil))
	check("an older interface, which sets none", "GET", "/teams/design", nil, http.StatusOK)

	gone, _ := url.Parse("http://127.0.0.1:1")
	serve(uiproc.Proxy(gone, nil))
	check("an interface that is not there", "GET", "/", nil, http.StatusBadGateway)
}

// The logo has a policy of its own, which takes the place of the general one. It
// has to say what that said as well.
func TestTheLogosOwnPolicyStillForbidsFraming(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mark.svg")
	if err := os.WriteFile(path, []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := LoadBrand("연구소", path)
	if err != nil {
		t.Fatal(err)
	}
	rec := get(t, brandServer(t, b), "/api/branding/logo")
	policy := strings.Join(rec.Header().Values("Content-Security-Policy"), ", ")
	for _, want := range []string{"frame-ancestors 'none'", "default-src 'none'", "sandbox"} {
		if !strings.Contains(policy, want) {
			t.Errorf("Content-Security-Policy = %q, want %q in it", policy, want)
		}
	}
	if got := rec.Header().Values("X-Frame-Options"); !slices.Equal(got, []string{"DENY"}) {
		t.Errorf("X-Frame-Options = %q, want DENY once", got)
	}
}

// hardenRecord fills an activity directory: recent events today, and one more
// for each of the given numbers of days ago.
func hardenRecord(t *testing.T, recent int, ago ...int) *activity.Store {
	t.Helper()
	dir := t.TempDir()
	put := func(at time.Time, n int) {
		var b strings.Builder
		for range n {
			line, err := activity.Event{At: at, User: "alice", Action: activity.Wrote, Path: "homes/alice/f.txt"}.MarshalLine()
			if err != nil {
				t.Fatal(err)
			}
			b.Write(line)
		}
		if err := os.WriteFile(filepath.Join(dir, at.UTC().Format("2006-01-02")+".jsonl"), []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	put(now, recent)
	for _, d := range ago {
		put(now.AddDate(0, 0, -d), 1)
	}
	st, err := activity.NewStore(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// hardenActivity asks for the record as an administrator and counts the answer.
func hardenActivity(t *testing.T, st *activity.Store) func(query string) int {
	t.Helper()
	h, _, _, _ := liveHarness(t, func(cfg *Config) { cfg.Activity = st })
	alice := h.login("alice")
	return func(query string) int {
		t.Helper()
		rec := h.do("GET", "/api/admin/activity?"+query, nil, alice)
		if rec.Code != http.StatusOK {
			t.Fatalf("%q = %d %s", query, rec.Code, rec.Body)
		}
		var got struct {
			Events []activity.Event `json:"events"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return len(got.Events)
	}
}

// How many events are held at once is the server's to say. More than that is
// answered with that many, and what is not a number of events is as if nothing
// had been asked.
func TestTheActivityLimitHasACeiling(t *testing.T) {
	count := hardenActivity(t, hardenRecord(t, 5100))
	for query, want := range map[string]int{
		"":                              activity.DefaultLimit,
		"limit=3":                       3,
		"limit=5000":                    5000,
		"limit=5001":                    5000,
		"limit=1000000":                 5000,
		"limit=99999999999999999999999": 5000, // more than an int holds
		"limit=0":                       activity.DefaultLimit,
		"limit=-1":                      activity.DefaultLimit,
		"limit=-9999999999999999999999": activity.DefaultLimit,
		"limit=many":                    activity.DefaultLimit,
	} {
		if got := count(query); got != want {
			t.Errorf("%q gave %d events, want %d", query, got, want)
		}
	}
}

// A window longer than anything kept is all of what is kept. Counted back far
// enough a date comes round to the future, and then it would be none of it.
func TestTheActivityWindowHasACeiling(t *testing.T) {
	count := hardenActivity(t, hardenRecord(t, 1, 3, 20))
	for query, want := range map[string]int{
		"":                             3,
		"days=1":                       1,
		"days=10":                      2,
		"days=3650":                    3,
		"days=9223372036854775807":     3,
		"days=99999999999999999999999": 3,
		"days=0":                       3,
		"days=-1":                      3,
		"days=week":                    3,
	} {
		if got := count(query); got != want {
			t.Errorf("%q gave %d events, want %d", query, got, want)
		}
	}
}
