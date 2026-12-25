package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
