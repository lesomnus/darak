package server

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/lesomnus/darak/internal/sso"
)

// callbackIssuer is a provider that answers a code as a test says, and otherwise
// with a token of the test's claims.
type callbackIssuer struct {
	*httptest.Server
	claims map[string]any
	nonce  string
	token  http.HandlerFunc
}

func newCallbackIssuer(t *testing.T) *callbackIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	i := &callbackIssuer{}
	answer := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{
			"issuer": i.URL, "authorization_endpoint": i.URL + "/auth", "token_endpoint": i.URL + "/token", "jwks_uri": i.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if i.token != nil {
			i.token(w, r)
			return
		}
		claims := map[string]any{
			"iss": i.URL, "aud": "darak", "sub": "s-alice", "nonce": i.nonce,
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		}
		for k, v := range i.claims {
			claims[k] = v
		}
		raw, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Error(err)
		}
		answer(w, map[string]any{"access_token": "x", "token_type": "Bearer", "id_token": raw})
	})
	i.Server = httptest.NewServer(mux)
	t.Cleanup(i.Close)
	return i
}

// signIn goes to the provider and back as a browser would. It answers the account
// it was signed in to, or what the page is told instead.
func (i *callbackIssuer) signIn(t *testing.T, declared map[string]string) (string, notice) {
	t.Helper()
	s := ssoServer(t, map[string]bool{"alice": true}, declared)
	provider, err := sso.New(sso.Config{
		Issuer: i.URL, ClientID: "darak", RedirectURL: "https://darak.example.com/api/sso/callback", Domains: []string{"example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.SSO = provider

	w := httptest.NewRecorder()
	s.handleSSOLogin(w, httptest.NewRequest(http.MethodGet, "/api/sso/login", nil))
	to, err := w.Result().Location()
	if err != nil {
		t.Fatal(err)
	}
	i.nonce = to.Query().Get("nonce")

	r := httptest.NewRequest(http.MethodGet, "/api/sso/callback?code=c&state="+url.QueryEscape(to.Query().Get("state")), nil)
	for _, c := range w.Result().Cookies() {
		r.AddCookie(c)
	}
	w = httptest.NewRecorder()
	s.handleSSOCallback(w, r)
	for _, c := range w.Result().Cookies() {
		if c.Name == CookieName && c.Value != "" {
			account, err := s.sessions.Verify(c.Value)
			if err != nil {
				t.Fatal(err)
			}
			return account, notice{}
		}
	}
	v, ok := s.notices.Take(ssoNotice(t, w))
	if !ok {
		t.Fatal("neither a session nor a notice")
	}
	return "", v
}

// Somebody whose code was refused is not sent to their password as though the
// provider were down, and whoever reads the log can tell which it was.
func TestARefusedCodeIsSaidToBeRefused(t *testing.T) {
	var log bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })

	for code, tc := range map[string]struct{ told, logged string }{
		"invalid_grant":  {"로그인을 확인하지 못했습니다", "could not be verified"},
		"invalid_client": {"지금 SSO 제공자에 연결할 수 없습니다", "identity provider unavailable"},
	} {
		log.Reset()
		i := newCallbackIssuer(t)
		i.token = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"`+code+`"}`)
		}
		account, v := i.signIn(t, nil)
		if account != "" || v.Kind != "error" || !strings.HasPrefix(v.Message, tc.told) {
			t.Errorf("%s: account %q, told %+v; want %q", code, account, v, tc.told)
		}
		if got := log.String(); !strings.Contains(got, tc.logged) || !strings.Contains(got, code) {
			t.Errorf("%s: logged %s; want %q and the code in it", code, got, tc.logged)
		}
	}
}

// Somebody who may write another's address into their own profile does not become
// them, where the provider says that nobody checked it. Where it says they did,
// or says nothing, the address names the account as it always has, and the
// subject the roster declares is asked of it all the same.
func TestAnUnprovedAddressSignsInToNoAccount(t *testing.T) {
	const (
		noAddress = "이 계정에는 이 서버가 인정하는 주소가 없습니다"
		notYou    = "이 계정으로는 지금 로그인할 수 없습니다"
	)
	hers, anothers := map[string]string{"alice": "s-alice"}, map[string]string{"alice": "s-other"}
	for _, tc := range []struct {
		what     string
		verified any
		declared map[string]string
		told     string
	}{
		{"unproved", false, nil, noAddress},
		{"unproved, of the declared person", false, hers, noAddress},
		{"proved", true, nil, ""},
		{"not said", nil, nil, ""},
		{"proved, of the declared person", true, hers, ""},
		{"not said, of the declared person", nil, hers, ""},
		{"proved, of somebody else", true, anothers, notYou},
		{"not said, of somebody else", nil, anothers, notYou},
	} {
		i := newCallbackIssuer(t)
		i.claims = map[string]any{"preferred_username": "alice@example.com", "email": "mallory@example.com"}
		if tc.verified != nil {
			i.claims["email_verified"] = tc.verified
		}
		account, v := i.signIn(t, tc.declared)
		if want := map[bool]string{true: "alice"}[tc.told == ""]; account != want || !strings.HasPrefix(v.Message, tc.told) {
			t.Errorf("%s: account %q, told %+v; want %q, %q", tc.what, account, v, want, tc.told)
		}
	}
}
