// Package sso signs a person in through an OpenID Connect provider and reports
// which identity the provider asserted.
//
// It answers exactly one question — who is this — and nothing about what they
// may do. Which account that is, the roster decides (internal/server), and
// whether that account may open a session at all is decided by the gate in
// internal/auth, which asks the same tdbsam the password path asks. That split
// is what keeps ADR-2's single credential store true while adding a second way
// in: offboarding is still one line in roster.yaml, because the provider is
// never asked whether somebody still works here.
//
// # What is verified, and why each part matters
//
// The library checks the signature, the issuer, the audience and the expiry.
// This package adds the ones that are specific to an address naming an account:
//
//   - The nonce, tied to the browser that started the flow, so a token obtained
//     elsewhere cannot be replayed into somebody else's session.
//   - One directory. An issuer URL that serves every Microsoft tenant
//     (/common, /organizations, /consumers) is refused outright: a token from
//     any directory in the world would verify there, asserting whatever address
//     its holder put in it.
//   - The domain allow-list, which is required. An address's local part is the
//     name of the account it signs in to, so an address from a domain this
//     organisation does not control must never be read at all.
//   - `email_verified`: where the provider says nobody proved it, no address in
//     the token is read, whichever claim it is in.
package sso

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/lesomnus/darak/internal/identity"
)

var (
	// ErrUnavailable means the provider could not be reached or its metadata
	// could not be read. Distinct from a rejected token for the same reason
	// auth.ErrUnavailable is: a broken IdP reported as "you are not allowed"
	// sends everyone to the wrong conclusion at once.
	ErrUnavailable = errors.New("sso: identity provider unavailable")
	// ErrRejected means the provider's answer did not verify.
	ErrRejected = errors.New("sso: the sign-in could not be verified")
	// ErrNoAddress means the token carried no address this deployment accepts.
	ErrNoAddress = errors.New("sso: no usable address in the token")
)

// Config wires a Provider.
type Config struct {
	// Issuer is the OIDC issuer URL, e.g.
	// https://login.microsoftonline.com/<tenant-id>/v2.0
	Issuer string

	ClientID     string
	ClientSecret string

	// RedirectURL must match what is registered with the provider, and must be
	// the address a browser actually reaches this server on.
	RedirectURL string

	// Domains is the list of address domains this deployment accepts, and it is
	// required: an address's local part names an account. Addresses outside it
	// are dropped before anything is looked up.
	Domains []string

	// Scopes are requested in addition to openid, profile and email.
	Scopes []string

	// HTTPClient talks to the provider. Nil means one that gives up on a request
	// after askTimeout. One given here needs a Timeout of its own: nothing else
	// ends a discovery or a key fetch that is never answered.
	HTTPClient *http.Client

	// Retry bounds how often discovery is re-attempted after a failure.
	Retry time.Duration
}

// askTimeout bounds one request to the provider, from dialling to the last byte
// of its answer: discovery, the code exchange, and every fetch of its keys.
//
// It has to be the client that says so. The library deliberately lets a key
// fetch outlive the request that wanted it, and has everybody else who needs a
// key wait for that same fetch, so one that never ended would hold up every
// token until this server was restarted. Discovery is nobody's in particular
// either (see ready).
const askTimeout = 10 * time.Second

// signatures are the algorithms whose signature shows who made a token: made
// with a key only the provider has, and checked with the one it publishes.
//
// What the provider advertises is held against this list and never taken as it
// stands. `none` is a signature by nobody, and an HMAC is checked with the secret
// it was made with, so whoever can check one can make one.
var signatures = []string{
	oidc.RS256, oidc.RS384, oidc.RS512,
	oidc.ES256, oidc.ES384, oidc.ES512,
	oidc.PS256, oidc.PS384, oidc.PS512,
	oidc.EdDSA,
}

// multiTenantPaths are the Microsoft endpoints whose issuer identifies no
// particular directory.
var multiTenantPaths = []string{"/common/", "/organizations/", "/consumers/"}

// Provider performs the flow.
type Provider struct {
	cfg     Config
	domains []string

	mu       sync.Mutex
	oauth    *oauth2.Config
	verifier *oidc.IDTokenVerifier
	keys     oidc.KeySet
	// algs is what the provider says it signs with, of what is taken at all, and
	// is empty where it says nothing usable.
	algs []string
	// finding is closed when the discovery now under way has ended, and is nil
	// when none is.
	finding chan struct{}
	nextTry time.Time
	lastErr error
}

// New validates the configuration. It does NOT contact the provider: discovery
// happens on first use and is retried, so an IdP that is down at boot delays SSO
// rather than stopping the server. The password path has to keep working —
// especially then, because "log in with your password instead" is the entire
// fallback.
func New(cfg Config) (*Provider, error) {
	if cfg.Issuer == "" || cfg.ClientID == "" || cfg.RedirectURL == "" {
		return nil, errors.New("sso: issuer, client id and redirect URL are required")
	}
	if _, err := url.Parse(cfg.Issuer); err != nil {
		return nil, fmt.Errorf("sso: issuer: %w", err)
	}
	if u, err := url.Parse(cfg.RedirectURL); err != nil || !u.IsAbs() {
		return nil, fmt.Errorf("sso: redirect URL must be absolute, got %q", cfg.RedirectURL)
	}
	iss := strings.TrimSuffix(cfg.Issuer, "/") + "/"
	for _, p := range multiTenantPaths {
		if strings.Contains(iss, p) {
			return nil, fmt.Errorf("sso: issuer %q serves every tenant, so a token from any "+
				"directory would verify; use the issuer of the one directory to accept", cfg.Issuer)
		}
	}

	domains := make([]string, 0, len(cfg.Domains))
	for _, d := range cfg.Domains {
		d = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(d, "@")))
		if d != "" {
			domains = append(domains, d)
		}
	}
	if len(domains) == 0 {
		return nil, errors.New("sso: the accepted address domains are required: an address names the account it signs in to, so one from a domain you do not control must not be read")
	}
	if cfg.Retry <= 0 {
		cfg.Retry = 30 * time.Second
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: askTimeout}
	}
	return &Provider{cfg: cfg, domains: domains}, nil
}

// Issuer reports the configured issuer, which is half of an identity's key.
func (p *Provider) Issuer() string { return p.cfg.Issuer }

// ctx returns a context carrying the configured HTTP client, which is how
// go-oidc and oauth2 are told what to dial with.
func (p *Provider) ctx(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, p.cfg.HTTPClient)
}

// ready performs discovery once, and re-attempts it no more often than Retry.
//
// The rate limit matters: without it every sign-in attempt against a down
// provider becomes another outbound request, and a room full of people retrying
// turns this server into the thing making it worse.
//
// The attempt belongs to none of the callers. All of them, the one that set it
// off included, wait for it or for their own context, whichever ends first. Tied
// to a caller it would be ended by a browser that closed, and what that left
// behind would tell everybody else for Retry that the provider is down; anyone
// may ask for a sign-in, so anyone could keep it that way. So a caller that
// leaves changes nothing, and only what the attempt itself came to is recorded.
func (p *Provider) ready(ctx context.Context) (*oauth2.Config, *oidc.IDTokenVerifier, error) {
	p.mu.Lock()
	if p.verifier != nil {
		defer p.mu.Unlock()
		return p.oauth, p.verifier, nil
	}
	if p.finding == nil {
		if now := time.Now(); now.Before(p.nextTry) {
			defer p.mu.Unlock()
			return nil, nil, fmt.Errorf("%w: %v", ErrUnavailable, p.lastErr)
		}
		p.finding = make(chan struct{})
		go p.discover(context.WithoutCancel(ctx), p.finding)
	}
	finding := p.finding
	p.mu.Unlock()

	select {
	case <-finding:
	case <-ctx.Done():
		return nil, nil, fmt.Errorf("%w: gave up waiting for its metadata: %v", ErrUnavailable, ctx.Err())
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.verifier == nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrUnavailable, p.lastErr)
	}
	return p.oauth, p.verifier, nil
}

// discover is one attempt, and records what came of it before it closes finding.
// The lock is not held while the provider is being asked: what waits for the
// lock cannot be told to stop waiting.
func (p *Provider) discover(ctx context.Context, finding chan struct{}) {
	found, err := p.find(ctx)

	p.mu.Lock()
	defer p.mu.Unlock()
	p.finding = nil
	defer close(finding)
	if err != nil {
		p.lastErr = err
		p.nextTry = time.Now().Add(p.cfg.Retry)
		return
	}
	p.oauth, p.verifier, p.keys, p.algs = found.oauth, found.verifier, found.keys, found.algs
	p.lastErr = nil
}

// metadata is what a provider's discovery document comes to: what a sign-in and
// a token are checked with.
type metadata struct {
	oauth    *oauth2.Config
	verifier *oidc.IDTokenVerifier
	keys     oidc.KeySet
	algs     []string
}

// find asks the provider for its metadata.
func (p *Provider) find(ctx context.Context) (*metadata, error) {
	provider, err := oidc.NewProvider(p.ctx(ctx), p.cfg.Issuer)
	if err != nil {
		return nil, err
	}
	var found struct {
		Keys string   `json:"jwks_uri"`
		Algs []string `json:"id_token_signing_alg_values_supported"`
	}
	if err := provider.Claims(&found); err != nil || found.Keys == "" {
		return nil, fmt.Errorf("the provider says nowhere its keys are: %v", err)
	}
	return &metadata{
		oauth: &oauth2.Config{
			ClientID:     p.cfg.ClientID,
			ClientSecret: p.cfg.ClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  p.cfg.RedirectURL,
			Scopes:       append([]string{oidc.ScopeOpenID, "profile", "email"}, p.cfg.Scopes...),
		},
		verifier: provider.Verifier(&oidc.Config{ClientID: p.cfg.ClientID}),
		keys:     oidc.NewRemoteKeySet(p.ctx(context.Background()), found.Keys),
		algs: slices.DeleteFunc(found.Algs, func(alg string) bool {
			return !slices.Contains(signatures, alg)
		}),
	}, nil
}

// Warm attempts discovery once, so a misconfigured issuer is reported at
// startup instead of by the first person who clicks the button.
func (p *Provider) Warm(ctx context.Context) error {
	_, _, err := p.ready(ctx)
	return err
}

// AuthCodeURL is where the browser is sent to sign in.
func (p *Provider) AuthCodeURL(ctx context.Context, f Flow) (string, error) {
	oc, _, err := p.ready(ctx)
	if err != nil {
		return "", err
	}
	return oc.AuthCodeURL(f.State,
		oidc.Nonce(f.Nonce),
		oauth2.S256ChallengeOption(f.PKCE),
	), nil
}

// Identity is what the provider asserted.
type Identity struct {
	Issuer  string
	Subject string
	// Emails are the addresses the token carried, normalised, de-duplicated,
	// filtered to the accepted domains, most authoritative first.
	Emails []string
}

// Exchange turns the code from the callback into a verified identity.
//
// Every failure here is one of two kinds and they are kept apart: ErrUnavailable
// means the question could not be asked, anything else means the answer did not
// hold up. Collapsing them would report an unreachable IdP as a rejected person,
// or tell somebody whose code was refused that the IdP is down. A provider that
// refuses anything but the code never came to the question: that is the first
// kind (see refused).
func (p *Provider) Exchange(ctx context.Context, code string, f Flow) (*Identity, error) {
	oc, verifier, err := p.ready(ctx)
	if err != nil {
		return nil, err
	}
	ctx = p.ctx(ctx)

	tok, err := oc.Exchange(ctx, code, oauth2.VerifierOption(f.PKCE))
	if err != nil {
		kind := ErrUnavailable
		if refused(err) {
			kind = ErrRejected
		}
		return nil, fmt.Errorf("%w: code exchange: %v", kind, err)
	}
	raw, ok := tok.Extra("id_token").(string)
	if !ok || raw == "" {
		return nil, fmt.Errorf("%w: the provider returned no id_token", ErrRejected)
	}

	idToken, ident, err := p.assertToken(ctx, verifier, raw)
	if err != nil {
		return nil, err
	}
	// The nonce ties this token to the browser that started the flow. Without
	// it, a token minted for any other client session could be pasted into this
	// callback.
	if idToken.Nonce != f.Nonce {
		return nil, fmt.Errorf("%w: nonce does not match this browser's sign-in", ErrRejected)
	}
	return ident, nil
}

// refused reports whether a failed code exchange is the provider saying no to the
// code: one that is not valid, has lapsed or was used already (RFC 6749 §5.2), or
// one another browser's verifier came with (RFC 7636 §4.6). All of those are
// invalid_grant, and nothing else is.
//
// The other answers are about this server or about the moment: a wrong secret, a
// client that may not do this, a request it does not understand, too many of
// them. Those fail everybody's sign-in alike, and their password is what works
// meanwhile. An answer that does not say is taken for one of them, since a
// misconfiguration is far more likely than a forged code.
func refused(err error) bool {
	e, ok := errors.AsType[*oauth2.RetrieveError](err)
	return ok && e.ErrorCode == "invalid_grant"
}

// assertToken verifies a raw id_token and turns it into an Identity. The
// verified *oidc.IDToken is returned as well so Exchange can read the nonce off
// it without parsing the token twice.
func (p *Provider) assertToken(ctx context.Context, verifier *oidc.IDTokenVerifier, raw string) (*oidc.IDToken, *Identity, error) {
	// Signature, issuer, audience and expiry.
	idToken, err := verifier.Verify(ctx, raw)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrRejected, err)
	}

	var claims struct {
		UPN   string `json:"upn"`
		Pref  string `json:"preferred_username"`
		Email string `json:"email"`
		// Any, because the claim is a boolean at most providers and a string at
		// some, and one nobody sends (Entra) must not read as a "no".
		EmailVerified any `json:"email_verified"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return nil, nil, fmt.Errorf("%w: unreadable claims: %v", ErrRejected, err)
	}

	// An address the provider itself says nobody proved is what somebody typed,
	// and an address here names an account. The claim is about `email`, but a
	// provider that lets people type that may well let them type the other two,
	// and says nothing about those. So a no is taken for all of them.
	if v := claims.EmailVerified; v == false || v == "false" {
		claims.UPN, claims.Pref, claims.Email = "", "", ""
	}

	// upn and preferred_username name the directory account itself; email is
	// whatever mailbox is attached to it and is the most mutable of the three.
	// They are kept in that order.
	emails := p.accept(claims.UPN, claims.Pref, claims.Email)
	if len(emails) == 0 {
		return nil, nil, ErrNoAddress
	}
	return idToken, &Identity{Issuer: idToken.Issuer, Subject: idToken.Subject, Emails: emails}, nil
}

// accept normalises the candidate claims and keeps the ones this deployment
// will consider, preserving the order they were offered in.
func (p *Provider) accept(candidates ...string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, c := range candidates {
		c = identity.NormalizeEmail(c)
		// preferred_username is not always an address — for some providers it is
		// a bare username. Those are dropped rather than guessed at, because
		// gluing on a domain would invent an identifier the directory never
		// asserted.
		if c == "" || seen[c] || !identity.ValidEmail(c) {
			continue
		}
		if !p.allowed(c) {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

func (p *Provider) allowed(email string) bool {
	_, domain, _ := strings.Cut(email, "@")
	for _, d := range p.domains {
		if domain == d {
			return true
		}
	}
	return false
}

// Flow is the per-sign-in state that must survive the round trip to the
// provider and come back matched.
//
// It is held server-side and named by an opaque cookie, rather than being put
// in the cookie itself. That keeps the PKCE verifier out of the browser, and it
// means a stale or forged cookie resolves to nothing at all instead of to
// something that has to be checked for tampering. Sessions are already kept
// this way, and are dropped by a restart for the same reason.
type Flow struct {
	State string
	Nonce string
	PKCE  string
	// Return is where to send the browser afterwards. Only ever a path on this
	// server; see Flows.Begin.
	Return string
}

// FlowTTL bounds how long a sign-in may take. Long enough for a password, an
// MFA prompt and some hesitation; short enough that an abandoned attempt is not
// still usable an hour later.
const FlowTTL = 15 * time.Minute

const (
	// flowsMost is how many sign-ins may be under way at once. Beginning one asks
	// nothing of whoever does, so there has to be a limit; what happens at it is
	// in Pending. Far more than an organisation signs in within FlowTTL.
	flowsMost = 4096
	// returnMost is the longest return path that is kept, in bytes. Without it
	// the size of a flow would be the caller's to choose. Somebody who really was
	// that deep in a tree signs in all the same, and lands at the top of it.
	returnMost = 2048
)

// Flows holds in-flight sign-ins.
type Flows struct{ p *Pending[Flow] }

func NewFlows() *Flows { return &Flows{p: NewPending[Flow](FlowTTL, flowsMost)} }

// Begin creates a flow and returns the opaque id that names it.
//
// returnTo is sanitised here rather than at the callback: an absolute URL would
// make this server an open redirector that arrives with a freshly minted
// session, which is worth more to an attacker than an ordinary one.
func (f *Flows) Begin(returnTo string) (string, Flow, error) {
	returnTo = LocalPath(returnTo)
	id, err := token()
	if err != nil {
		return "", Flow{}, err
	}
	state, err := token()
	if err != nil {
		return "", Flow{}, err
	}
	nonce, err := token()
	if err != nil {
		return "", Flow{}, err
	}
	fl := Flow{
		State: state,
		Nonce: nonce,
		PKCE:  oauth2.GenerateVerifier(),
		// A copy: what the caller has is likely a piece of the request's whole
		// address, and keeping it would keep all of that, however short this is.
		Return: strings.Clone(returnTo),
	}
	f.p.Put(id, fl)
	return id, fl, nil
}

// LocalPath is v if it names a place on this server, and "/" if it does not or
// is longer than returnMost.
//
// Not only an absolute URL and `//host` leave it. A browser reads a backslash
// in a Location as a slash and drops tabs and newlines from it, so `/\host` and
// `/<tab>/host` are `//host` by the time it goes there.
func LocalPath(v string) string {
	if len(v) > returnMost || !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") ||
		strings.ContainsFunc(v, func(r rune) bool { return r < ' ' || r == 0x7f || r == '\\' }) {
		return "/"
	}
	return v
}

// Take consumes a flow. A flow is usable exactly once: the callback either
// completes it or it is gone, so a replayed callback URL has nothing to match.
func (f *Flows) Take(id string) (Flow, bool) { return f.p.Take(id) }

// Drop forgets a flow whose browser was never sent to the provider, and so has
// no callback to come.
func (f *Flows) Drop(id string) { f.p.Take(id) }

// Sweep drops abandoned sign-ins.
func (f *Flows) Sweep() { f.p.Sweep() }

// Len reports how many sign-ins are in flight.
func (f *Flows) Len() int { return f.p.Len() }

func token() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}
