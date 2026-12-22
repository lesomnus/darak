package sso

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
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
	if _, err := p.Access(t.Context(), raw, api); err != nil {
		t.Errorf("once it is back: %v", err)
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
