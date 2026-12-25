package server

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/lesomnus/darak/internal/sso"
	"github.com/lesomnus/darak/internal/vfs"
)

// signinProvider is an identity provider that says whoever comes is alice, so
// that a callback gets as far as being given a session.
func signinProvider(t *testing.T) *sso.Provider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	answer := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	var at string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		answer(w, map[string]any{
			"issuer": at, "authorization_endpoint": at + "/auth", "token_endpoint": at + "/token", "jwks_uri": at + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		answer(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k", Algorithm: "RS256", Use: "sig"}}})
	})
	// The code is the nonce, which signinSSO puts there: the one thing the token
	// has to repeat that only the authorization request said.
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		raw, err := jwt.Signed(signer).Claims(map[string]any{
			"iss": at, "aud": "client", "sub": "s-alice", "email": "alice@example.com", "nonce": r.FormValue("code"),
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		}).Serialize()
		if err != nil {
			t.Error(err)
		}
		answer(w, map[string]any{"access_token": "x", "token_type": "Bearer", "id_token": raw})
	})
	idp := httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	at = idp.URL
	p, err := sso.New(sso.Config{
		Issuer: at, ClientID: "client", RedirectURL: "https://darak.example.com/api/sso/callback", Domains: []string{"example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// signinSSO goes to the provider and comes back, as a browser would, and returns
// what the callback answered.
func signinSSO(t *testing.T, s *Server) *httptest.ResponseRecorder {
	t.Helper()
	out := httptest.NewRecorder()
	s.handleSSOLogin(out, httptest.NewRequest(http.MethodGet, "/api/sso/login", nil))
	to, err := url.Parse(out.Header().Get("Location"))
	if err != nil || to.Query().Get("state") == "" {
		t.Fatalf("the sign-in went to %q, %v", out.Header().Get("Location"), err)
	}
	back := httptest.NewRequest(http.MethodGet, "/api/sso/callback?"+url.Values{
		"state": {to.Query().Get("state")}, "code": {to.Query().Get("nonce")},
	}.Encode(), nil)
	for _, c := range out.Result().Cookies() {
		back.AddCookie(c)
	}
	in := httptest.NewRecorder()
	s.handleSSOCallback(in, back)
	return in
}

// signinSession is the session cookie an answer sets, or nil.
func signinSession(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == CookieName && c.Value != "" {
			return c
		}
	}
	return nil
}

// While nobody can say which sessions were closed, a new one would be refused on
// its first use: the page would say somebody is in, and the next click that they
// are not. So none is issued, and the password is not even asked about — each
// time it is starts a process, for a sign-in that cannot be honoured.
func TestNoSignInWhileSessionsCannotBeChecked(t *testing.T) {
	epochs := filepath.Join(t.TempDir(), "epochs.json")
	var asked atomic.Int32
	h := newHarness(t, fakeAuth{ok: true})
	s, err := New(Config{
		FS: &vfs.FS{Pool: h.doer}, CookieKey: []byte(epochTestKey), SessionEpochPath: epochs,
		Auth: authFunc(func(string, string) (bool, error) {
			asked.Add(1)
			return true, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()

	epochWrite(t, epochs, `{"bob":`)
	rec := h.do("POST", "/api/login", strings.NewReader(`{"user":"alice","password":"pw"}`), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("login = %d %s, want 503", rec.Code, rec.Body)
	}
	if c := rec.Result().Cookies(); len(c) != 0 {
		t.Errorf("login set %v", c)
	}
	// No code, so that the page says what it says of every other such 503.
	if strings.Contains(rec.Body.String(), `"code"`) {
		t.Errorf("login answered %s; want no code", rec.Body)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the password was checked %d times", n)
	}

	epochWrite(t, epochs, `{}`)
	sessionIs(t, h, h.login("alice"), http.StatusOK, "a sign-in once it can be read")
}

// The company account is the same: the callback ends in a message and not in a
// session, and nothing is recorded of a sign-in that did not happen.
func TestNoSSOSignInWhileSessionsCannotBeChecked(t *testing.T) {
	epochs := filepath.Join(t.TempDir(), "epochs.json")
	s := ssoServer(t, map[string]bool{"alice": true}, nil)
	s.cfg.SSO = signinProvider(t)
	s.sessions = epochSessions(epochs)

	epochWrite(t, epochs, `{"bob":`)
	rec := signinSSO(t, s)
	if c := signinSession(rec); c != nil {
		t.Errorf("the callback issued a session: %v", c)
	}
	if to := rec.Header().Get("Location"); !strings.HasPrefix(to, "/?sso=") {
		t.Fatalf("the callback went to %q, want a notice", to)
	}
	if v, ok := s.notices.Take(ssoNotice(t, rec)); !ok || v.Kind != "error" || !strings.Contains(v.Message, "잠시 후 다시") {
		t.Errorf("the notice is %+v, %v; want one that says to try again shortly", v, ok)
	}
	if got := s.cfg.Logins.List(); len(got) != 0 {
		t.Errorf("a sign-in was recorded: %+v", got)
	}

	epochWrite(t, epochs, `{}`)
	rec = signinSSO(t, s)
	c := signinSession(rec)
	if c == nil {
		t.Fatalf("no session once it can be read: %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	epochWants(t, s.sessions, c.Value, true, "the session")
}
