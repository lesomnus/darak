package uiproc

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// The interface is static files; the session is the one thing in a request it
// has no use for and must never see. Nor may it set a cookie on the server's
// origin, which is the API's.
func TestProxyForwardsNoCredentials(t *testing.T) {
	var got *http.Request
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		http.SetCookie(w, &http.Cookie{Name: "darak_session", Value: "forged"})
		_, _ = w.Write([]byte(`<div id="root"></div>`))
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)

	req := httptest.NewRequest(http.MethodGet, "http://darak.example.com/teams/design", nil)
	req.Header.Set("Cookie", "darak_session=secret")
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	Proxy(target, nil).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got == nil {
		t.Fatal("the request never reached the interface")
	}
	if got.URL.Path != "/teams/design" {
		t.Errorf("path = %q, want /teams/design", got.URL.Path)
	}
	if got.Host != "darak.example.com" {
		t.Errorf("Host = %q, want the browser's", got.Host)
	}
	for _, h := range []string{"Cookie", "Authorization"} {
		if v := got.Header.Get(h); v != "" {
			t.Errorf("%s reached the interface: %q", h, v)
		}
	}
	if v := rec.Header().Get("Set-Cookie"); v != "" {
		t.Errorf("the interface set a cookie on the server's origin: %q", v)
	}
}

// The server puts its security headers on every response, the interface's
// included, and the interface sets the same ones for when it is reached by
// itself. The proxy drops the second copy, and what a policy says besides is the
// interface's own and goes through.
func TestProxyDropsTheHeadersTheServerSets(t *testing.T) {
	var policy string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Strict-Transport-Security", "max-age=1")
		w.Header().Set("Content-Security-Policy", policy)
		w.Header().Set("Cache-Control", "no-cache")
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)

	for _, tc := range []struct{ policy, want string }{
		{"frame-ancestors 'none'", ""},
		{"script-src 'self'", "script-src 'self'"},
		// What `darak ui` sends: the server's directive and one of its own.
		{"frame-ancestors 'none'; frame-src blob:", "frame-src blob:"},
		{"frame-src blob:;frame-ancestors 'none' ;", "frame-src blob:"},
		// Not the server's, whatever it is called.
		{"frame-ancestors 'self'; frame-src blob:", "frame-ancestors 'self'; frame-src blob:"},
	} {
		policy = tc.policy
		rec := httptest.NewRecorder()
		Proxy(target, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		for _, h := range []string{"X-Content-Type-Options", "Referrer-Policy", "X-Frame-Options", "Strict-Transport-Security"} {
			if v := rec.Header().Values(h); len(v) != 0 {
				t.Errorf("%s came through as %q, beside the server's own", h, v)
			}
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != tc.want {
			t.Errorf("policy %q came through as %q, want %q", tc.policy, got, tc.want)
		}
		if rec.Header().Get("Cache-Control") != "no-cache" {
			t.Error("a header that is the interface's to set was dropped with them")
		}
	}
}

// A child that is not running is answered at once, not with a request that
// waits in a backlog nobody is accepting from.
func TestProxyNotReady(t *testing.T) {
	target, _ := url.Parse("http://127.0.0.1:1")
	rec := httptest.NewRecorder()
	Proxy(target, func() bool { return false }).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After on a 503 that will clear by itself")
	}
}

func TestProxyUpstreamDown(t *testing.T) {
	// Listening on nothing: the port is closed, so the dial fails.
	srv := httptest.NewServer(http.NotFoundHandler())
	target, _ := url.Parse(srv.URL)
	srv.Close()

	rec := httptest.NewRecorder()
	Proxy(target, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}

func TestParseUser(t *testing.T) {
	c, err := ParseUser("65534:65534")
	if err != nil {
		t.Fatal(err)
	}
	if c != (Creds{UID: 65534, GID: 65534}) {
		t.Errorf("got %+v", c)
	}

	for _, bad := range []string{"0:0", "0:65534", "65534:0", "root", "x:1", "1:x", "no-such-user-here"} {
		if _, err := ParseUser(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestSameUIDAs(t *testing.T) {
	// root is in every passwd; uid 0 itself is refused elsewhere, so this is only
	// about the comparison.
	if same, err := (Creds{UID: 0, GID: 1}).SameUIDAs("root"); err != nil || !same {
		t.Errorf("uid 0 vs root = %v, %v; want true", same, err)
	}
	if same, err := (Creds{UID: 65533, GID: 65533}).SameUIDAs("root"); err != nil || same {
		t.Errorf("uid 65533 vs root = %v, %v; want false", same, err)
	}
	if _, err := (Creds{UID: 1, GID: 1}).SameUIDAs("no-such-user-here"); err == nil {
		t.Error("an unknown account was compared without an error")
	}
}

func TestStartRefusesRoot(t *testing.T) {
	for _, c := range []Creds{{0, 0}, {0, 1000}, {1000, 0}} {
		if s, err := Start(Config{Bin: "/bin/true", Dir: "/", Creds: c}); err == nil {
			s.Close()
			t.Errorf("started as %+v", c)
		}
	}
}
