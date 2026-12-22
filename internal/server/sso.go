package server

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/identity"
	"github.com/lesomnus/darak/internal/sso"
)

// flowCookie names the in-flight sign-in. It holds an opaque id and nothing
// else: the state, the nonce and the PKCE verifier stay on the server.
const flowCookie = "darak_sso"

// Single sign-on, and what it is allowed to decide.
//
// The provider says who somebody is. It does not say whether they have an
// account here, and it is never asked: the roster is. This handler finds the
// account the roster gives the assertion and then puts it through the same gate
// the password path goes through. `status: disabled` in roster.yaml still closes
// SMB, the password login and this, in one line — which is the property ADR-2
// refused to give up.
//
// Which account, and why (lesomnus/darak#59):
//
//  1. The name. The local part of a verified address, in a domain this
//     deployment accepts, names an account the system knows. Addresses that
//     name two different accounts are refused rather than chosen between.
//  2. The person, where the roster says. An account whose roster entry declares
//     `sso_subject` is signed in to only by that subject — and still only
//     through an address that names it. Both, not either.
//  3. Nothing: there is no account here for this person, and they are told to
//     ask for one. Nothing is queued; accounts are made in the roster.
//
// An account the roster names by address only is open to whoever the provider
// says holds that address. If the company gives a departed person's address to
// somebody new, the newcomer reaches the old account for as long as the roster
// keeps it active. That is accepted and written down rather than prevented:
// offboarding is `status: disabled`, and an address that is handed on gets a new
// account name or an `sso_subject`. A different subject signing in to an account
// is logged and journalled as what it looks like.

func (s *Server) handleSSOLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SSO == nil {
		http.NotFound(w, r)
		return
	}

	id, flow, err := s.flows.Begin(r.URL.Query().Get("return"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not start the sign-in")
		return
	}
	target, err := s.cfg.SSO.AuthCodeURL(r.Context(), flow)
	if err != nil {
		// The provider is unreachable. Saying so plainly is what lets somebody
		// decide to use their password instead of retrying for ten minutes.
		s.ssoFailure(w, r, "지금 SSO 제공자에 연결할 수 없습니다. 비밀번호로 로그인해 주세요.", err)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     flowCookie,
		Value:    id,
		Path:     "/api/sso/",
		MaxAge:   int(sso.FlowTTL.Seconds()),
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		// Lax, not Strict: the provider sends the browser back with a top-level
		// GET, and Strict would withhold the cookie on exactly that navigation —
		// every sign-in would fail with a missing flow.
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleSSOCallback(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SSO == nil {
		http.NotFound(w, r)
		return
	}
	// However this ends, the flow is over.
	http.SetCookie(w, &http.Cookie{
		Name: flowCookie, Value: "", Path: "/api/sso/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
	})

	c, err := r.Cookie(flowCookie)
	if err != nil {
		s.ssoFailure(w, r, "로그인 요청을 확인할 수 없습니다. 처음부터 다시 시도해 주세요.", errors.New("no flow cookie"))
		return
	}
	flow, ok := s.flows.Take(c.Value)
	if !ok {
		s.ssoFailure(w, r, "로그인 요청이 만료되었습니다. 다시 시도해 주세요.", errors.New("unknown or expired flow"))
		return
	}

	q := r.URL.Query()
	if desc := q.Get("error"); desc != "" {
		s.ssoFailure(w, r, "SSO 제공자가 로그인을 거부했습니다.", errors.New(desc))
		return
	}
	// The state must be the one this browser started with. It is compared
	// against server-side state rather than against another cookie, so a
	// planted cookie has nothing to agree with.
	if q.Get("state") != flow.State {
		s.ssoFailure(w, r, "로그인 요청이 일치하지 않습니다. 다시 시도해 주세요.", errors.New("state mismatch"))
		return
	}

	ident, err := s.cfg.SSO.Exchange(r.Context(), q.Get("code"), flow)
	switch {
	case errors.Is(err, sso.ErrUnavailable):
		s.ssoFailure(w, r, "지금 SSO 제공자에 연결할 수 없습니다. 비밀번호로 로그인해 주세요.", err)
		return
	case errors.Is(err, sso.ErrNoAddress):
		s.ssoFailure(w, r, "이 계정에는 이 서버가 인정하는 주소가 없습니다. 관리자에게 문의해 주세요.", err)
		return
	case err != nil:
		s.ssoFailure(w, r, "로그인을 확인하지 못했습니다.", err)
		return
	}

	res, err := s.resolveIdentity(r.Context(), ident)
	if err != nil {
		s.ssoFailure(w, r, "지금 계정을 확인할 수 없습니다. 잠시 후 다시 시도하거나 비밀번호로 로그인해 주세요.", err)
		return
	}
	if res.account == "" {
		if res.nobody {
			slog.Info("sso sign-in by somebody with no account here", "subject", ident.Subject, "addresses", ident.Emails)
			s.notice(w, r, notice{
				Kind:    "unknown",
				Message: "이 회사 계정에 맞는 계정이 이 서버에 없습니다. 관리자에게 요청해 주세요.",
				Address: ident.Emails[0],
			})
			return
		}
		// Which of the reasons applies is a fact about an account, and the
		// browser asking has not shown it owns that account.
		slog.Warn("sso sign-in refused", "reason", res.why, "subject", ident.Subject, "addresses", ident.Emails)
		s.ssoFailure(w, r, "이 계정으로는 지금 로그인할 수 없습니다. 관리자에게 문의해 주세요.", errors.New(res.why))
		return
	}

	// The same gate the password path passes through, asked on every sign-in:
	// twelve hours is a long time to be wrong about somebody's account.
	verdict, err := s.cfg.Gate.MaySignIn(r.Context(), res.account)
	if err != nil {
		s.ssoFailure(w, r, "지금 계정 상태를 확인할 수 없습니다. 잠시 후 다시 시도해 주세요.", err)
		return
	}
	if !verdict.Allowed {
		// The person is told one thing and the log is told another. Which of
		// "no such account" and "suspended" applies is a fact about an account,
		// and the browser asking is not yet known to own it.
		slog.Warn("sso sign-in refused by the account gate",
			"account", res.account, "reason", verdict.Reason, "subject", ident.Subject)
		s.ssoFailure(w, r, "이 계정으로는 지금 로그인할 수 없습니다. 관리자에게 문의해 주세요.", errors.New(verdict.Reason))
		return
	}

	// Recorded before the session starts, and a failure to record fails the
	// sign-in: the record is what a key of this person's is matched by, and a
	// stale one would let the key of whoever signed in before reach this account.
	rec, err := s.cfg.Logins.Record(res.account, ident.Issuer, ident.Subject, time.Now())
	if err != nil {
		s.ssoFailure(w, r, "로그인을 처리하지 못했습니다. 관리자에게 문의해 주세요.", err)
		return
	}
	s.recorded(res, ident, rec)

	token, err := s.sessions.Create(res.account)
	if err != nil {
		s.ssoFailure(w, r, "세션을 시작하지 못했습니다.", err)
		return
	}
	setCookie(w, token, s.cfg.SessionTTL, s.cfg.SecureCookies)
	slog.Info("sso sign-in", "account", res.account, "issuer", ident.Issuer, "declared", res.declared)
	s.enrol(r.Context(), res.account, ident.Subject)
	http.Redirect(w, r, flow.Return, http.StatusSeeOther)
}

// resolution is which account a sign-in is, or why it is none.
type resolution struct {
	account string
	// declared is true when the roster names this person for the account, so
	// the sign-in matched on the subject as well as the name.
	declared bool
	// nobody is true when no address names an account here at all.
	nobody bool
	// why is the reason there is no account, for the log.
	why string
}

// resolveIdentity finds the account a verified assertion signs in to.
//
// An error means the question could not be answered — the roster could not be
// read — which is deliberately not "no account": the person is told to try
// again, not that they have none.
func (s *Server) resolveIdentity(ctx context.Context, ident *sso.Identity) (resolution, error) {
	// 1. The name. Every accepted address is asked, so that two of them naming
	// two accounts is seen rather than settled by which claim came first.
	var named []string
	for _, e := range ident.Emails {
		account, ok := accountFromEmail(e)
		if !ok || slices.Contains(named, account) || !s.cfg.Gate.Exists(ctx, account) {
			continue
		}
		named = append(named, account)
	}
	switch len(named) {
	case 0:
		return resolution{nobody: true, why: "no address names an account here"}, nil
	case 1:
	default:
		return resolution{why: "the addresses name more than one account: " + strings.Join(named, ", ")}, nil
	}
	account := named[0]

	// 2. The person, where the roster says who that is.
	declared, err := s.cfg.Ledger.Subject(ctx, account)
	if err != nil {
		return resolution{}, err
	}
	if declared != "" && declared != ident.Subject {
		return resolution{why: "the roster declares somebody else for " + account}, nil
	}
	return resolution{account: account, declared: declared != ""}, nil
}

// recorded logs and journals a sign-in that changed who an account answers to.
// A repeat sign-in by the same person says nothing.
func (s *Server) recorded(res resolution, ident *sso.Identity, rec identity.Recorded) {
	if !rec.New {
		return
	}
	e := identity.JournalEntry{
		Action: "sign-in", Account: res.account, Issuer: ident.Issuer, Subject: ident.Subject,
		Emails: ident.Emails, Was: rec.Was, Declared: res.declared,
	}
	switch {
	case rec.Was != "":
		// Somebody else signed in to this account before. With the roster naming
		// the person this is a correction made in review; without it, it is also
		// exactly what a reassigned address looks like.
		slog.Warn("a different person signed in to an account with the company account",
			"account", res.account, "subject", ident.Subject, "previous", rec.Was, "declared", res.declared)
	default:
		slog.Info("somebody signed in to an account with the company account for the first time",
			"account", res.account, "subject", ident.Subject, "declared", res.declared)
	}
	if rec.From != "" {
		slog.Warn("a person signed in to another account than before",
			"account", res.account, "before", rec.From, "subject", ident.Subject)
	}
	s.journal(e)
}

// SweepSSO drops abandoned sign-ins and spent notices.
//
// Both are self-limiting already — single-use and checked against their expiry
// when taken — so this is about not holding memory for a system that has gone
// quiet.
func (s *Server) SweepSSO() {
	if s.cfg.SSO == nil {
		return
	}
	s.flows.Sweep()
	s.notices.mu.Lock()
	s.notices.sweep(time.Now())
	s.notices.mu.Unlock()
}

// --- telling the person what happened ---

// notice is a one-off message for the page the browser lands on.
//
// It is fetched by id rather than carried in the URL. A message in a query
// parameter is text an attacker can choose, rendered by this server, on the page
// that asks for a password — which is a phishing surface for the sake of saving
// a map.
type notice struct {
	// Kind is "error", or "unknown" when there is no account here for the
	// person — not an error, and they can still use a password if they have one.
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Address string `json:"address,omitempty"`

	expires time.Time
}

// noticeTTL is short: this is read by the redirect that immediately follows.
const noticeTTL = 5 * time.Minute

type notices struct {
	mu sync.Mutex
	m  map[string]notice
}

func newNotices() *notices { return &notices{m: map[string]notice{}} }

func (n *notices) put(id string, v notice) {
	v.expires = time.Now().Add(noticeTTL)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sweep(time.Now())
	n.m[id] = v
}

// take reads a notice once. Single use, so a shared or bookmarked URL shows
// nothing.
func (n *notices) take(id string) (notice, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	v, ok := n.m[id]
	if !ok {
		return notice{}, false
	}
	delete(n.m, id)
	if time.Now().After(v.expires) {
		return notice{}, false
	}
	return v, true
}

func (n *notices) sweep(now time.Time) {
	for id, v := range n.m {
		if now.After(v.expires) {
			delete(n.m, id)
		}
	}
}

// ssoFailure logs the real reason and shows the person a usable one.
//
// The two are different on purpose. What went wrong is often a fact about
// somebody's account or about the provider, and the browser asking has not
// proved it owns either.
func (s *Server) ssoFailure(w http.ResponseWriter, r *http.Request, message string, cause error) {
	slog.Warn("sso sign-in failed", "err", cause, "remote", r.RemoteAddr)
	s.notice(w, r, notice{Kind: "error", Message: message})
}

func (s *Server) notice(w http.ResponseWriter, r *http.Request, v notice) {
	id, err := newToken()
	if err != nil {
		// Without an id there is nowhere to put the message. The login page is
		// still the right destination; it will simply say nothing.
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.notices.put(id, v)
	http.Redirect(w, r, "/?sso="+url.QueryEscape(id), http.StatusSeeOther)
}

// handleSSONotice serves a message left by the callback. Unauthenticated,
// because the person reading it is by definition not signed in, and single-use,
// so the id in the URL is worth nothing once the page has loaded.
func (s *Server) handleSSONotice(w http.ResponseWriter, r *http.Request) {
	v, ok := s.notices.take(r.URL.Query().Get("id"))
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"kind": ""})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
}

// --- admin surface ---

// ssoOnly answers 404 when no provider is configured, matching what adminOnly
// does for a non-admin: a deployment without the feature is indistinguishable
// from a build without it.
func (s *Server) ssoOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.SSO == nil {
			http.NotFound(w, r)
			return
		}
		next(w, r)
	}
}

// handleIdentityJournal serves the history of who bound what to whom.
func (s *Server) handleIdentityJournal(w http.ResponseWriter, r *http.Request) {
	n := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 && parsed <= 1000 {
			n = parsed
		}
	}
	entries, err := s.cfg.Journal.Tail(n)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "기록을 읽을 수 없습니다: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

// IdentityRow is one account in the operator's view of sign-ins: what the
// roster declares, and who last signed in to it with the company account.
type IdentityRow struct {
	Account string `json:"account"`
	// Status is the roster's, or "" when the roster does not know the account.
	Status string `json:"status"`
	// Declared is the roster's sso_subject for the account, or "".
	Declared string `json:"declared,omitempty"`
	// Login is the last sign-in, or nil when nobody has signed in with the
	// company account (or the record was forgotten).
	Login *identity.Login `json:"login,omitempty"`
}

// handleIdentityList reports, for each account the roster names a person for or
// somebody has signed in to, the two side by side. An account with a declared
// subject and a sign-in by another is shown, not hidden: the sign-in was
// refused, and the record is from before the declaration.
func (s *Server) handleIdentityList(w http.ResponseWriter, r *http.Request) {
	d, err := s.cfg.Admin.Declaration(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "roster를 읽을 수 없습니다: "+err.Error())
		return
	}
	rows := map[string]*IdentityRow{}
	status := map[string]string{}
	for _, u := range d.Users {
		status[u.Name] = u.Status
		if u.SSOSubject != "" {
			rows[u.Name] = &IdentityRow{Account: u.Name, Status: u.Status, Declared: u.SSOSubject}
		}
	}
	for _, l := range s.cfg.Logins.List() {
		row, ok := rows[l.Account]
		if !ok {
			row = &IdentityRow{Account: l.Account, Status: status[l.Account]}
			rows[l.Account] = row
		}
		row.Login = &l
	}
	out := make([]IdentityRow, 0, len(rows))
	for _, account := range slices.Sorted(maps.Keys(rows)) {
		out = append(out, *rows[account])
	}
	writeJSON(w, http.StatusOK, map[string]any{"issuer": s.cfg.SSO.Issuer(), "accounts": out})
}

// handleIdentityForget drops the record of who last signed in to an account,
// so that no key reaches it until somebody signs in to it again.
//
// DELETE /api/admin/identities/<account>
//
// It closes no session and stops no SMB access. Offboarding is `status:
// disabled` in the roster, which closes everything at once.
func (s *Server) handleIdentityForget(w http.ResponseWriter, r *http.Request) {
	account := requestPath(r, "/api/admin/identities/")
	if err := s.cfg.Logins.Forget(account); err != nil {
		writeError(w, http.StatusNotFound, "그 계정에는 로그인 기록이 없습니다")
		return
	}
	s.journal(identity.JournalEntry{By: userOf(r), Action: "forget", Account: account})
	w.WriteHeader(http.StatusNoContent)
}

// journal records a change to who an account answers to. A failure to write it
// is logged and dropped: an audit trail that can refuse a sign-in is an audit
// trail that can take the feature down.
func (s *Server) journal(e identity.JournalEntry) {
	if s.cfg.Journal == nil {
		return
	}
	if err := s.cfg.Journal.Append(e); err != nil {
		slog.Warn("could not record an identity change", "err", err, "account", e.Account)
	}
}

// AccountGate is what the SSO path asks before issuing a session. It is
// satisfied by auth.Gate.
type AccountGate interface {
	MaySignIn(ctx context.Context, user string) (auth.Verdict, error)
	// Exists reports whether the name is an account the system knows at all,
	// even a suspended one. resolveIdentity uses it so that an address names
	// only a real account, never invents one. It already rejects a name that
	// could not be an account, so a derived candidate can be handed to it
	// directly.
	Exists(ctx context.Context, user string) bool
}

// Ledger says whose an account is, where the roster declares it. It is
// satisfied by *admin.Ledger.
type Ledger interface {
	// Subject is the `sub` the roster declares for the account, or "" when it
	// declares none. An error means the roster could not be read, and whatever
	// asked has to refuse.
	Subject(ctx context.Context, account string) (string, error)
}

// accountFromEmail derives the account name an accepted address stands for: the
// local part (before '@'), lowercased, but ONLY when that is already a valid
// account name. A local part that is not one — a plus-tag, a dot-atom no roster
// would use — yields nothing rather than being mangled into a name that might
// answer for somebody else. The shape is the one usersync creates and auth.Gate
// re-checks, so a candidate that passes here is one Exists can look up.
func accountFromEmail(email string) (string, bool) {
	local, _, ok := strings.Cut(email, "@")
	if !ok || local == "" {
		return "", false
	}
	local = strings.ToLower(local)
	if !auth.ValidName(local) {
		return "", false
	}
	return local, true
}
