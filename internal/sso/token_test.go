package sso

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/lesomnus/darak/internal/identity"
)

// issuer is an OpenID provider that signs whatever a test tells it to, so what
// is checked here is checked of a token and not of a struct.
type issuer struct {
	*httptest.Server
	claims map[string]any
	asked  url.Values // the last authorization request
	sign   func(t *testing.T, claims map[string]any) string
	keys   http.HandlerFunc // answers for the keys, where a test says
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k"}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	i := &issuer{sign: func(t *testing.T, claims map[string]any) string {
		t.Helper()
		raw, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}}
	answer := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		answer(w, map[string]any{
			"issuer": i.URL, "authorization_endpoint": i.URL + "/auth", "token_endpoint": i.URL + "/token", "jwks_uri": i.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		if i.keys != nil {
			i.keys(w, r)
			return
		}
		answer(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		claims := map[string]any{
			"iss": i.URL, "aud": "client", "sub": "new-alice", "nonce": i.asked.Get("nonce"),
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		}
		for k, v := range i.claims {
			claims[k] = v
		}
		answer(w, map[string]any{"access_token": "x", "token_type": "Bearer", "id_token": i.sign(t, claims)})
	})
	i.Server = httptest.NewServer(mux)
	t.Cleanup(i.Close)
	return i
}

// signIn runs the flow a browser would, and answers what the token said.
func (i *issuer) signIn(t *testing.T, cfg Config) (*Identity, error) {
	t.Helper()
	cfg.Issuer, cfg.ClientID, cfg.RedirectURL = i.URL, "client", "https://darak.example.com/api/sso/callback"
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, flow, err := NewFlows().Begin("/")
	if err != nil {
		t.Fatal(err)
	}
	to, err := p.AuthCodeURL(t.Context(), flow)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	i.asked = u.Query()
	return p.Exchange(t.Context(), "code", flow)
}

// What a token says of who somebody was at the issuer before, and only when
// this deployment says there was one.
func TestATokenSaysWhoSomebodyWasAtTheIssuerBefore(t *testing.T) {
	const entra = "https://login.example/tenant/v2.0"
	previous := &Previous{Provider: "entra", Issuer: entra}
	for name, tc := range map[string]struct {
		previous *Previous
		claim    any
		want     []identity.Pin
	}{
		"the one before":                  {previous, []string{"entra:old-alice"}, []identity.Pin{{Issuer: entra, Subject: "old-alice"}}},
		"among others":                    {previous, []string{"entra:old-alice", "github:1066"}, []identity.Pin{{Issuer: entra, Subject: "old-alice"}}},
		"a subject with a colon in it":    {previous, []string{"entra:a:b"}, []identity.Pin{{Issuer: entra, Subject: "a:b"}}},
		"two there":                       {previous, []string{"entra:a", "entra:b"}, []identity.Pin{{Issuer: entra, Subject: "a"}, {Issuer: entra, Subject: "b"}}},
		"none":                            {previous, []string{}, nil},
		"nothing said":                    {previous, nil, nil},
		"a provider whose name begins so": {previous, []string{"entra-guests:old-alice", "entra:", "entra", ":x"}, nil},
		"a claim that is something else":  {previous, []map[string]any{{"provider": "entra"}}, nil},
		"no issuer before":                {nil, []string{"entra:old-alice"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIssuer(t)
			i.claims = map[string]any{"email": "alice@example.com", "email_verified": true}
			if tc.claim != nil {
				i.claims["identities"] = tc.claim
			}
			got, err := i.signIn(t, Config{Previous: tc.previous})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Was, tc.want) {
				t.Errorf("Was = %v; want %v", got.Was, tc.want)
			}
			if got.Subject != "new-alice" || got.Issuer != i.URL {
				t.Errorf("identity = %q at %q", got.Subject, got.Issuer)
			}
			// An issuer refuses a whole sign-in for a scope the client is not
			// registered for, so it is asked for only where it is needed.
			if asked := slices.Contains(strings.Fields(i.asked.Get("scope")), "identities"); asked != (tc.previous != nil) {
				t.Errorf("scope = %q", i.asked.Get("scope"))
			}
		})
	}
}

// An address nobody proved is what somebody typed. Entra never says either way,
// which is not a no.
func TestAnAddressTheProviderSaysIsUnprovedIsNotRead(t *testing.T) {
	for name, tc := range map[string]struct {
		verified any
		ok       bool
	}{
		"proved": {true, true}, "proved, in a string": {"true", true}, "not said": {nil, true},
		"unproved": {false, false}, "unproved, in a string": {"false", false},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIssuer(t)
			i.claims = map[string]any{"email": "alice@example.com"}
			if tc.verified != nil {
				i.claims["email_verified"] = tc.verified
			}
			got, err := i.signIn(t, Config{})
			if tc.ok && (err != nil || !slices.Equal(got.Emails, []string{"alice@example.com"})) {
				t.Errorf("signIn = %+v, %v", got, err)
			}
			if !tc.ok && !errors.Is(err, ErrNoAddress) {
				t.Errorf("err = %v; want ErrNoAddress", err)
			}
		})
	}
}

func TestParsePrevious(t *testing.T) {
	p, err := ParsePrevious("entra=https://login.example/tenant/v2.0?a=b")
	if err != nil || p.Provider != "entra" || p.Issuer != "https://login.example/tenant/v2.0?a=b" {
		t.Errorf("ParsePrevious = %+v, %v", p, err)
	}
	for _, v := range []string{"", "entra", "entra=", "=https://login.example", "entra=login.example", "a:b=https://login.example"} {
		if _, err := ParsePrevious(v); err == nil {
			t.Errorf("ParsePrevious(%q) succeeded", v)
		}
	}
	cfg := config()
	cfg.Previous = &Previous{Provider: "entra", Issuer: cfg.Issuer}
	if _, err := New(cfg); err == nil {
		t.Error("an issuer was taken for the one before itself")
	}
}

// A browser reads a backslash as a slash and drops a tab or a newline, so each
// of these is another host by the time it goes there.
func TestLocalPathKeepsToThisServer(t *testing.T) {
	for _, v := range []string{"", "x", "https://evil.example", "//evil.example", `/\evil.example`, "/\t/evil.example", "/\n/evil.example", "/a\x7f"} {
		if got := LocalPath(v); got != "/" {
			t.Errorf("LocalPath(%q) = %q; want /", v, got)
		}
	}
	for _, v := range []string{"/", "/teams/design", "/teams/%EB%94%94%EC%9E%90%EC%9D%B8", "/a//b", "/a?b=https://c"} {
		if got := LocalPath(v); got != v {
			t.Errorf("LocalPath(%q) = %q; want it kept", v, got)
		}
	}
}
