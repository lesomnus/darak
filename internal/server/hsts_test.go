package server

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/uiproc"
	"github.com/lesomnus/darak/internal/vfs"
)

// It is sent only by a deployment that asked for it, and only by one that is
// reached over HTTPS. Then it is on everything, whoever wrote the answer, once,
// and speaks for no other host.
func TestStrictTransportSecurityIsSentWhereItWasAskedFor(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	gone, _ := url.Parse("http://127.0.0.1:1")
	for _, tc := range []struct {
		what   string
		hsts   time.Duration
		secure bool
		tls    bool
		want   []string
	}{
		{"by default", 0, true, true, nil},
		{"behind a proxy that ends TLS", 24 * time.Hour, true, false, []string{"max-age=86400"}},
		{"ending TLS itself", 90 * time.Second, false, true, []string{"max-age=90"}},
		{"over plain HTTP", 24 * time.Hour, false, false, nil},
	} {
		for _, at := range []struct {
			what, method, target string
			ui                   http.Handler
			status               int
		}{
			{"an API answer", "GET", "/api/branding", nil, http.StatusOK},
			{"a refusal", "GET", "/api/whoami", nil, http.StatusUnauthorized},
			{"no such share", "GET", "/s/nothing", nil, http.StatusNotFound},
			{"the interface", "GET", "/teams/design", hardenUI(t, hardenHeaders), http.StatusOK},
			{"an interface that is not there", "GET", "/", uiproc.Proxy(gone, nil), http.StatusBadGateway},
		} {
			s, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, UI: at.ui, HSTS: tc.hsts, SecureCookies: tc.secure})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(at.method, at.target, nil)
			if tc.tls {
				r.TLS = &tls.ConnectionState{}
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != at.status {
				t.Errorf("%s: %s = %d, want %d", tc.what, at.what, w.Code, at.status)
			}
			if got := w.Header().Values("Strict-Transport-Security"); !slices.Equal(got, tc.want) {
				t.Errorf("%s: %s says %q, want %q", tc.what, at.what, got, tc.want)
			}
		}
	}
}

// It is counted in whole seconds, and zero of them tells a browser to forget
// what it was told. Less than one is a mistyped duration, not a wish for that.
func TestAnHSTSOfLessThanASecondIsRefused(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	for _, v := range []time.Duration{-time.Hour, time.Millisecond} {
		if _, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, HSTS: v}); err == nil {
			t.Errorf("%v was accepted", v)
		}
	}
}
