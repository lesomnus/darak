package sso

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Access is what an access token of the issuer's says: that somebody signed in
// at one of its apps, and let that app call this server as them.
type Access struct {
	Subject string
	// Client is the app it was issued to.
	Client string
	Scopes []string
	Issued time.Time
}

// Access verifies an access token made for this server's API.
//
// It is not an ID token and must not be one. An ID token says to one app who
// signed in there, and every app has one for everybody who uses it: taking them
// here would let any of those apps be any of those people. What keeps them out is
// the audience. An ID token's is an app, and this one's is the API's own name,
// which is no app's (New refuses a configuration where it is).
//
// And it is for this API alone. A token for two of them is one the other can
// spend here as easily as the app could.
func (p *Provider) Access(ctx context.Context, raw, audience string) (*Access, error) {
	if _, _, err := p.ready(ctx); err != nil {
		return nil, err
	}
	ctx = p.ctx(ctx)

	keys := &heard{KeySet: p.keys}
	// Said, because the library knows it only of the verifier it makes for ID
	// tokens and takes nothing but RS256 here: people would sign in, and every
	// token of an issuer that signs otherwise would be refused.
	want := &oidc.Config{ClientID: audience, SupportedSigningAlgs: p.algs}
	tok, err := oidc.NewVerifier(p.cfg.Issuer, keys, want).Verify(ctx, raw)
	if err != nil {
		if keys.unreachable() {
			return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	if len(tok.Audience) != 1 {
		return nil, fmt.Errorf("%w: it is for %d audiences, and any of them could spend it here; ask for one token for each API", ErrRejected, len(tok.Audience))
	}

	var claims struct {
		Client string `json:"client_id"`
		// The array is what issuers of JWTs commonly write and the string is the
		// standard's (RFC 9068). Either, or both.
		List  json.RawMessage `json:"scp"`
		Scope string          `json:"scope"`
	}
	if err := tok.Claims(&claims); err != nil {
		return nil, fmt.Errorf("%w: unreadable claims: %v", ErrRejected, err)
	}
	if claims.Client == "" || tok.Subject == "" || tok.IssuedAt.IsZero() {
		return nil, fmt.Errorf("%w: not an access token: it must say its `client_id`, `sub` and `iat`", ErrRejected)
	}
	scopes := strings.Fields(claims.Scope)
	var list []string
	var one string
	if json.Unmarshal(claims.List, &list) == nil {
		scopes = append(scopes, list...)
	} else if json.Unmarshal(claims.List, &one) == nil {
		scopes = append(scopes, strings.Fields(one)...)
	}
	return &Access{Subject: tok.Subject, Client: claims.Client, Scopes: scopes, Issued: tok.IssuedAt}, nil
}

// heard is a key set that remembers why it said no. The verifier answers a
// signature that does not hold and keys that could not be fetched as one string,
// and only the first is about the token.
type heard struct {
	oidc.KeySet
	err error
}

func (h *heard) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	payload, err := h.KeySet.VerifySignature(ctx, jwt)
	h.err = err
	return payload, err
}

func (h *heard) unreachable() bool {
	return h.err != nil && strings.HasPrefix(h.err.Error(), "fetching keys")
}
