package sso

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const api = "urn:example:api:nas"

// access is a token of the issuer's as an app is given one, changed by what a
// test says of it.
func (i *issuer) access(t *testing.T, change map[string]any) string {
	t.Helper()
	claims := map[string]any{
		"iss": i.URL, "sub": "new-alice", "aud": []string{api}, "client_id": "reports",
		"scp": []string{"openid", "darak:read"}, "iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(),
	}
	for k, v := range change {
		if v == nil {
			delete(claims, k)
			continue
		}
		claims[k] = v
	}
	return i.sign(t, claims)
}

func (i *issuer) provider(t *testing.T) *Provider {
	t.Helper()
	p, err := New(Config{Issuer: i.URL, ClientID: "client", RedirectURL: "https://darak.example.com/api/sso/callback", Domains: []string{"example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAnAccessTokenSaysWhoAndThroughWhat(t *testing.T) {
	i := newIssuer(t)
	p := i.provider(t)
	for name, tt := range map[string]struct {
		change map[string]any
		scopes []string
	}{
		"as a list":                  {nil, []string{"openid", "darak:read"}},
		"as a string":                {map[string]any{"scp": nil, "scope": "openid darak:write"}, []string{"openid", "darak:write"}},
		"as both":                    {map[string]any{"scope": "openid darak:read"}, []string{"openid", "darak:read", "openid", "darak:read"}},
		"a list written as a string": {map[string]any{"scp": "openid darak:read"}, []string{"openid", "darak:read"}},
		"none":                       {map[string]any{"scp": nil}, nil},
	} {
		v, err := p.Access(t.Context(), i.access(t, tt.change), api)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if v.Subject != "new-alice" || v.Client != "reports" || !slices.Equal(v.Scopes, tt.scopes) || time.Since(v.Issued) > time.Minute {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

func TestWhatIsNoAccessTokenForThisServer(t *testing.T) {
	i, other := newIssuer(t), newIssuer(t)
	p := i.provider(t)
	good := i.access(t, nil)
	for name, raw := range map[string]string{
		// Every app somebody uses has one of these for them.
		"an ID token of an app's":           i.access(t, map[string]any{"aud": "reports", "client_id": nil}),
		"an ID token of this server's":      i.access(t, map[string]any{"aud": "client"}),
		"one for another API":               i.access(t, map[string]any{"aud": []string{"urn:example:api:else"}}),
		"one for this and another":          i.access(t, map[string]any{"aud": []string{api, "urn:example:api:else"}}),
		"one for nobody in particular":      i.access(t, map[string]any{"aud": []string{}}),
		"one that has ended":                i.access(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}),
		"one of another issuer's":           other.access(t, nil),
		"another issuer's, said to be ours": other.access(t, map[string]any{"iss": i.URL}),
		"one that names no app":             i.access(t, map[string]any{"client_id": nil}),
		"one that names nobody":             i.access(t, map[string]any{"sub": nil}),
		"one that says not when":            i.access(t, map[string]any{"iat": nil}),
		"one that was changed":              good[:strings.LastIndex(good, ".")-4] + "AAAA" + good[strings.LastIndex(good, "."):],
		"one that is not signed":            good[:strings.LastIndex(good, ".")+1],
		"no token":                          "ey.ey.ey",
	} {
		if v, err := p.Access(t.Context(), raw, api); !errors.Is(err, ErrRejected) || errors.Is(err, ErrUnavailable) {
			t.Errorf("%s = %+v, %v", name, v, err)
		}
	}
	if _, err := p.Access(t.Context(), good, api); err != nil {
		t.Errorf("the one they were made from: %v", err)
	}
}

// A token nobody could look at is not a token that is bad. Told apart by what the
// library says of its keys, so this is also what notices it saying it otherwise.
func TestAnIssuerThatIsDownIsNotABadToken(t *testing.T) {
	i := newIssuer(t)
	raw := i.access(t, nil)
	p := i.provider(t)
	if err := p.Warm(t.Context()); err != nil {
		t.Fatal(err)
	}
	// It was found, and its keys cannot be had.
	for name, keys := range map[string]http.HandlerFunc{
		"it answers an error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"it answers nonsense": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
	} {
		i.keys = keys
		if _, err := p.Access(t.Context(), raw, api); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrRejected) {
			t.Errorf("%s: %v", name, err)
		}
	}
	i.keys = nil
	// Asked until it is past, and not once. The library wakes whoever waited for a
	// fetch of the keys before it puts that fetch away (go-oidc, jwks.go), so
	// somebody asking in the moment between is handed the failure that has just
	// been. That is one "cannot be reached" too many in a gap nobody can aim at,
	// and on a busy machine it is wide enough to fail this for nothing.
	var back error
	for range 200 {
		if _, back = p.Access(t.Context(), raw, api); !errors.Is(back, ErrUnavailable) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if back != nil {
		t.Errorf("once it is back: %v", back)
	}
	i.Close()
	// Keys it has are enough: the issuer is not asked about each token.
	if _, err := p.Access(t.Context(), raw, api); err != nil {
		t.Errorf("with its keys kept: %v", err)
	}
	if _, err := i.provider(t).Access(t.Context(), raw, api); !errors.Is(err, ErrUnavailable) {
		t.Errorf("one never found: %v", err)
	}
}

// signedWith makes an issuer sign with another kind of key than RS256, and
// advertise what a test says it does.
func (i *issuer) signedWith(t *testing.T, alg jose.SignatureAlgorithm, private, public any, advertised ...string) {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: jose.JSONWebKey{Key: private, KeyID: "k"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	i.sign = func(t *testing.T, claims map[string]any) string {
		t.Helper()
		raw, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	i.keys = func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: public, KeyID: "k", Algorithm: string(alg), Use: "sig"}}})
	}
	i.advertises(advertised...)
}

func (i *issuer) advertises(algs ...string) {
	next := i.Config.Handler
	i.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": i.URL, "authorization_endpoint": i.URL + "/auth", "token_endpoint": i.URL + "/token", "jwks_uri": i.URL + "/keys",
			"id_token_signing_alg_values_supported": algs,
		})
	})
}

// An issuer people can sign in through is one whose apps' tokens hold, whatever
// it signs both with.
func TestAnAccessTokenIsSignedAsTheIssuerSaysItSigns(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	i := newIssuer(t)
	i.signedWith(t, jose.ES256, key, key.Public(), "ES256")
	i.claims = map[string]any{"email": "alice@example.com"}
	if _, err := i.signIn(t, Config{}); err != nil {
		t.Errorf("signing in: %v", err)
	}
	if v, err := i.provider(t).Access(t.Context(), i.access(t, nil), api); err != nil || v.Subject != "new-alice" {
		t.Errorf("an app's token = %+v, %v", v, err)
	}
	// What it does not say it signs with is still not taken.
	other := newIssuer(t)
	other.signedWith(t, jose.ES256, key, key.Public(), "RS256")
	if _, err := other.provider(t).Access(t.Context(), other.access(t, nil), api); !errors.Is(err, ErrRejected) {
		t.Errorf("one signed as it never said: %v; want ErrRejected", err)
	}
}

// The document says what the issuer signs with, not what is a signature. `none`
// is nobody's, and an HMAC is checked with a secret, which a published key is not.
func TestWhatIsNoSignatureIsNotTakenAtTheIssuersWord(t *testing.T) {
	part := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	for name, tt := range map[string]struct {
		advertised, taken []string
	}{
		"nothing usable": {[]string{"none", "HS256", "HS384", "HS512"}, nil},
		"among others":   {[]string{"none", "HS256", "ES256", "RS256", "made-up"}, []string{"ES256", "RS256"}},
		"no list":        {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIssuer(t)
			i.advertises(tt.advertised...)
			p := i.provider(t)
			good := i.access(t, nil)
			if _, err := p.Access(t.Context(), good, api); err != nil {
				t.Errorf("an RS256 token: %v", err)
			}
			if !slices.Equal(p.algs, tt.taken) {
				t.Errorf("signatures taken = %v; want %v", p.algs, tt.taken)
			}

			body := strings.Split(good, ".")[1]
			none := part(map[string]string{"alg": "none"}) + "." + body + "."
			head := part(map[string]string{"alg": "HS256", "kid": "k"}) + "." + body
			mac := hmac.New(sha256.New, []byte("k"))
			mac.Write([]byte(head))
			for what, raw := range map[string]string{
				"none": none, "HS256": head + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)),
			} {
				if v, err := p.Access(t.Context(), raw, api); !errors.Is(err, ErrRejected) {
					t.Errorf("one signed with %s = %+v, %v; want ErrRejected", what, v, err)
				}
			}
		})
	}
}

// Why a token was refused is for the log, and a token is somebody's: what it says
// is not. The library's own words quote it, claims and header both.
func TestARefusedAccessTokenIsNotQuoted(t *testing.T) {
	part := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	const said = "alice@example.com"
	i, other := newIssuer(t), newIssuer(t)
	p := i.provider(t)
	good := i.access(t, map[string]any{"sub": said})
	rest := good[strings.Index(good, "."):]
	for why, raws := range map[string][]string{
		"an algorithm the issuer does not announce": {part(map[string]any{"alg": said}) + rest, part(map[string]any{"alg": "HS256"}) + rest},
		"no key of the issuer's":                    {other.access(t, map[string]any{"iss": i.URL, "sub": said})},
		"another issuer":                            {i.access(t, map[string]any{"iss": said})},
		"not for this API":                          {i.access(t, map[string]any{"aud": said})},
		"it has expired":                            {i.access(t, map[string]any{"sub": said, "exp": time.Now().Add(-time.Minute).Unix()})},
		"not valid yet":                             {i.access(t, map[string]any{"sub": said, "nbf": time.Now().Add(time.Hour).Unix()})},
		"cannot be read": {
			part(map[string]any{"alg": "RS256", "kid": []string{said}}) + rest,
			i.access(t, map[string]any{"iat": said}),
			i.access(t, map[string]any{"client_id": []string{said}}),
			"ey." + said + ".ey",
		},
	} {
		for _, raw := range raws {
			_, err := p.Access(t.Context(), raw, api)
			if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), why) {
				t.Errorf("%v; want that %q", err, why)
			}
			if err != nil && strings.Contains(err.Error(), said) {
				t.Errorf("%q: the token is quoted: %v", why, err)
			}
		}
	}
}
