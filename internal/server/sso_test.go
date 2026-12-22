package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/identity"
	"github.com/lesomnus/darak/internal/sso"
)

// ledgerOf is a roster that declares whose some accounts are, and can fail.
type ledgerOf struct {
	mu       sync.Mutex
	subjects map[string]string
	err      error
}

func (l *ledgerOf) Subject(_ context.Context, account string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return "", l.err
	}
	return l.subjects[account], nil
}

// ssoServer builds just enough Server to exercise which account a sign-in is.
// The file paths, the pool and the authenticator play no part in it: what an
// SSO sign-in decides is a NAME, and everything downstream of that is the same
// code a password sign-in reaches. accounts are the ones the system knows, and
// declared what the roster says of whose some are.
func ssoServer(t *testing.T, accounts map[string]bool, declared map[string]string) *Server {
	t.Helper()
	return &Server{
		cfg: Config{
			Gate:    gate(accounts),
			Ledger:  &ledgerOf{subjects: declared},
			Logins:  identity.NewLogins(),
			Journal: nil,
		},
		sessions: NewSessions(time.Hour, nil, nil),
		flows:    sso.NewFlows(),
		notices:  newNotices(),
	}
}

func ident(subject string, emails ...string) *sso.Identity {
	return &sso.Identity{Issuer: "https://idp", Subject: subject, Emails: emails}
}

func resolve(t *testing.T, s *Server, id *sso.Identity) resolution {
	t.Helper()
	res, err := s.resolveIdentity(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// The name in the address is the account, when the system knows one by it.
func TestResolveIdentityByName(t *testing.T) {
	s := ssoServer(t, map[string]bool{"alice": true, "first.last": true}, nil)
	if res := resolve(t, s, ident("s-a", "alice@example.com")); res != (resolution{account: "alice"}) {
		t.Errorf("alice: %+v", res)
	}
	if res := resolve(t, s, ident("s-f", "first.last@example.com")); res.account != "first.last" {
		t.Errorf("first.last: %+v", res)
	}
	// Anybody with the address: the roster says nothing of whose alice is.
	if res := resolve(t, s, ident("s-somebody-else", "alice@example.com")); res.account != "alice" {
		t.Errorf("another subject with alice's address: %+v", res)
	}
}

// Nobody is made an account, and nobody is queued.
func TestResolveIdentityWithNoAccountIsNobody(t *testing.T) {
	s := ssoServer(t, map[string]bool{"alice": true}, nil)
	for _, id := range []*sso.Identity{
		ident("s", "stranger@example.com"),
		ident("s", "a+tag@example.com"),
	} {
		if res := resolve(t, s, id); res.account != "" || !res.nobody {
			t.Errorf("%v: %+v", id.Emails, res)
		}
	}
}

// Where the roster declares whose an account is, both have to be right: the
// subject, and an address naming the account.
func TestResolveIdentityNeedsTheNameAndTheDeclaredSubject(t *testing.T) {
	s := ssoServer(t, map[string]bool{"alice": true, "bob": true}, map[string]string{"alice": "s-alice"})
	if res := resolve(t, s, ident("s-alice", "alice@example.com")); res != (resolution{account: "alice", declared: true}) {
		t.Errorf("the declared person, by her address: %+v", res)
	}
	if res := resolve(t, s, ident("s-new-hire", "alice@example.com")); res.account != "" || res.nobody {
		t.Errorf("somebody else with alice's address: %+v", res)
	}
	// The subject alone opens nothing: no address names alice.
	if res := resolve(t, s, ident("s-alice", "alice.old@example.com")); res.account != "" || !res.nobody {
		t.Errorf("the declared person with an address that names no account: %+v", res)
	}
	// A declaration ties an account to a person, not a person to an account.
	if res := resolve(t, s, ident("s-alice", "bob@example.com")); res != (resolution{account: "bob"}) {
		t.Errorf("alice's subject with bob's address: %+v", res)
	}
}

// Two addresses naming two accounts are not chosen between.
func TestResolveIdentityRefusesTwoAccounts(t *testing.T) {
	s := ssoServer(t, map[string]bool{"alice": true, "bob": true}, nil)
	if res := resolve(t, s, ident("s", "alice@example.com", "bob@example.com")); res.account != "" || res.nobody {
		t.Errorf("%+v", res)
	}
	// One account named twice is one account.
	if res := resolve(t, s, ident("s", "alice@example.com", "Alice@example.com", "nobody@example.com")); res.account != "alice" {
		t.Errorf("%+v", res)
	}
}

// A roster that cannot be read is not a roster that declares nothing.
func TestResolveIdentityFailsWhenTheRosterCannotBeRead(t *testing.T) {
	s := ssoServer(t, map[string]bool{"alice": true}, nil)
	s.cfg.Ledger = &ledgerOf{err: errors.New("roster does not load")}
	if res, err := s.resolveIdentity(t.Context(), ident("s", "alice@example.com")); err == nil {
		t.Errorf("resolved %+v with no roster", res)
	}
}

// A different subject signing in to an account is journalled as such: it is
// also what a reassigned address looks like.
func TestATakeoverIsJournalled(t *testing.T) {
	s := ssoServer(t, map[string]bool{"alice": true}, nil)
	j, err := identity.NewJournal(t.TempDir() + "/journal.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.Journal = j
	sign := func(subject string) {
		t.Helper()
		id := ident(subject, "alice@example.com")
		res := resolve(t, s, id)
		rec, err := s.cfg.Logins.Record(res.account, id.Issuer, id.Subject, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		s.recorded(res, id, rec)
	}
	sign("s-old")
	sign("s-old")
	sign("s-new")
	got, err := j.Tail(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Subject != "s-new" || got[0].Was != "s-old" || got[1].Subject != "s-old" || got[1].Was != "" {
		t.Errorf("journal = %+v", got)
	}
}

// The message is fetched by id rather than carried in the URL, so it is not
// text an attacker can choose and have this server render on the page that asks
// for a password.
func TestNoticeIsSingleUse(t *testing.T) {
	s := ssoServer(t, nil, nil)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/sso/callback", nil)
	s.notice(w, r, notice{Kind: "unknown", Message: "계정이 없습니다", Address: "a@example.com"})

	loc, err := w.Result().Location()
	if err != nil {
		t.Fatal(err)
	}
	id := loc.Query().Get("sso")
	if id == "" {
		t.Fatal("no notice id in the redirect")
	}

	read := func() map[string]any {
		rw := httptest.NewRecorder()
		s.handleSSONotice(rw, httptest.NewRequest(http.MethodGet, "/api/sso/notice?id="+id, nil))
		var body map[string]any
		if err := json.NewDecoder(rw.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	if got := read(); got["kind"] != "unknown" || got["address"] != "a@example.com" {
		t.Fatalf("first read = %v", got)
	}
	if got := read(); got["kind"] != "" {
		t.Errorf("second read = %v; want nothing", got)
	}
}

// A deployment without a provider must look like a build without one.
func TestSSORoutesAre404WithoutAProvider(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	for _, path := range []string{"/api/sso/login", "/api/sso/callback", "/api/sso/forward", "/api/admin/identities"} {
		w := httptest.NewRecorder()
		h.srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusNotFound && w.Code != http.StatusUnauthorized {
			t.Errorf("GET %s = %d; want 404 (or 401 before the route is reached)", path, w.Code)
		}
	}
}

// accountFromEmail takes the local part only when it is already a valid account
// name, lowercased; anything else derives nothing.
func TestAccountFromEmail(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"alice@example.com", "alice", true},
		{"First.Last@example.com", "first.last", true},
		{"a+tag@example.com", "", false}, // plus-tag is not a valid name
		{"has space@example.com", "", false},
		{"@example.com", "", false},
		{"no-at-sign", "", false},
	} {
		got, ok := accountFromEmail(tt.in)
		if got != tt.want || ok != tt.ok {
			t.Errorf("accountFromEmail(%q) = %q,%v; want %q,%v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

// gateOf answers about a set of accounts, and satisfies both the sign-in gate
// and what provisioning needs.
//
// Locked, because the real one is asked from the waiting loop while the system
// underneath it is changing — that is the whole situation being modelled here.
type gateOf struct {
	mu       sync.Mutex
	accounts map[string]bool
}

func gate(accounts map[string]bool) *gateOf {
	if accounts == nil {
		accounts = map[string]bool{}
	}
	return &gateOf{accounts: accounts}
}

func (g *gateOf) add(name string, enabled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.accounts[name] = enabled
}

func (g *gateOf) Exists(_ context.Context, user string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.accounts[user]
	return ok
}

func (g *gateOf) MaySignIn(_ context.Context, user string) (auth.Verdict, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	enabled, ok := g.accounts[user]
	if !ok {
		return auth.Verdict{Reason: "no such account on this server"}, nil
	}
	if !enabled {
		return auth.Verdict{Reason: "account is suspended"}, nil
	}
	return auth.Verdict{Allowed: true}, nil
}

// A callback with no flow cookie, a stale one, or a forged state must not be
// distinguishable from each other, and none of them may produce a session.
func TestCallbackWithoutAFlowIssuesNoSession(t *testing.T) {
	s := ssoServer(t, nil, nil)
	s.cfg.SSO = &sso.Provider{}

	for name, cookie := range map[string]string{
		"no cookie":    "",
		"unknown flow": "not-a-flow",
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/sso/callback?code=x&state=y", nil)
			if cookie != "" {
				r.AddCookie(&http.Cookie{Name: flowCookie, Value: cookie})
			}
			w := httptest.NewRecorder()
			s.handleSSOCallback(w, r)

			for _, c := range w.Result().Cookies() {
				if c.Name == CookieName && c.Value != "" {
					t.Fatal("a session was issued for a callback with no matching flow")
				}
			}
		})
	}
}
