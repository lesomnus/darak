// Package server is the HTTP face of the file server.
//
// Every file operation goes through the pool as the session's user. The handler
// never decides whether an operation is allowed: it turns the kernel's errno
// into a status code and nothing more. That is what keeps the web path and the
// SMB path on one set of rules instead of two that drift.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/lesomnus/darak/internal/activity"
	"github.com/lesomnus/darak/internal/admin"
	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/identity"
	"github.com/lesomnus/darak/internal/share"
	"github.com/lesomnus/darak/internal/sso"
	"github.com/lesomnus/darak/internal/token"
	"github.com/lesomnus/darak/internal/vfs"
	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// Config wires a Server.
type Config struct {
	FS   *vfs.FS
	Auth auth.Authenticator

	// Passwords changes what tdbsam holds, for somebody changing their own.
	// Nil makes /api/password a 404 — a deployment that cannot reach smbpasswd
	// should not offer the button.
	Passwords *auth.PasswordStore

	// Shares issues capability links. Nil disables the feature entirely rather
	// than silently accepting requests it cannot honour.
	Shares *share.Store

	// Admin serves the operator surface. Nil makes every /api/admin route a 404
	// -- the same answer a non-admin gets, so a deployment without it is
	// indistinguishable from one where nobody qualifies.
	Admin *admin.Admin

	// Activity is the who-changed-what record. Nil reports the feature as off
	// rather than 404, because unlike the admin surface there is nothing to
	// conceal: the caller is already an administrator.
	Activity *activity.Store

	// SSO signs people in through an identity provider. Nil makes /api/sso/login
	// and /api/sso/callback a 404 and the login page draw no button — the password
	// path is the one that is always there. /api/sso/notice is 200 all the same,
	// and has nothing to say.
	SSO *sso.Provider
	// Ledger says whose an account is where the roster declares it
	// (`sso_subject`). Required when SSO is set: a sign-in to such an account
	// has to be that person as well as come through an address naming it.
	Ledger Ledger
	// Logins keeps who last signed in to each account with the company account,
	// which is what a key — which says only whose it is — is matched to an
	// account by. Required when SSO is set. It decides nothing.
	Logins *identity.Logins
	// Journal records who started signing in to which account. Optional.
	Journal *identity.Journal
	// Gate answers whether an account may open a session. Required when SSO is
	// set: the provider says who somebody is and knows nothing about whether
	// this server still has an account for them.
	Gate AccountGate

	// Tokens lets a person's key for this server stand in for their session on
	// the file routes. Nil takes none, and an Authorization header is ignored as
	// it always was. It needs SSO: a key says who somebody is by the issuer's name
	// for them, and signing in is what linked that to an account.
	Tokens Tokens

	// Terminal is where a command line signs its person in, so that it has to be
	// told this server's address and nothing else. Empty with no Keyring.
	Terminal Terminal

	// Keyring is where somebody makes, sees and ends those keys from here. Nil
	// leaves that to the service's own page, and these routes are 404. It needs
	// Tokens, which is how the key it carries back is known to be its asker's.
	Keyring Keyring

	// Evict ends a user's helper process now instead of when its credentials
	// next expire. A helper holds the groups it started with for its whole
	// life, so a suspension or a revoked membership is not complete on the web
	// path until it is gone. Nil means helpers are replaced on their own
	// schedule (helperpool.DefaultCredsTTL).
	Evict func(user string)

	// UI, if set, is served at / for anything that is not an API route.
	UI http.Handler

	// Brand is what the interface puts in its corner. The zero value is the
	// built-in mark and DefaultBrandName; see LoadBrand.
	Brand Brand

	// SessionTTL bounds how long a login lasts. A session is the signed cookie
	// itself and nothing is held here, so a restart ends one only where there is
	// no CookieKey to go on verifying it with.
	SessionTTL time.Duration
	// SecureCookies marks the session cookie Secure. It has no default on
	// purpose: silently omitting it in production is worse than making the
	// deployment say which it is.
	SecureCookies bool

	// HSTS is how long a browser is told to reach this host over HTTPS and nothing
	// else. Zero, the default, tells it nothing; see secured for why that is not
	// decided here. It is sent only where the server is reached over HTTPS, which
	// is where it ends TLS itself or SecureCookies says something in front does.
	HSTS time.Duration

	// TrustedOrigins are origins, as a browser writes them (scheme://host[:port]),
	// whose pages may have a signed-in browser change things here besides this
	// server's own. Empty is right unless a proxy rewrites Host; see sameOrigin.
	TrustedOrigins []string

	// CookieKey signs the session cookie (HMAC-SHA256), and the key for a share
	// link's unlock cookie is derived from it (unlockKey). It MUST be the same on
	// every replica, or a cookie one pod issued will not verify on another. Empty
	// means "no shared key": a random per-process key is used, which works for a
	// single replica but drops every session on restart and cannot be shared —
	// so active-active needs this set (from a mounted secret).
	CookieKey []byte

	// SessionEpochPath is a small shared file holding which sessions were closed:
	// each user's not-before time, bumped on a password change to close their
	// other sessions, and the single sessions that were signed out of.
	// Empty keeps them in memory: sessions are still closed, but by this process
	// alone (so for a single replica) and only until it restarts. Put it on the
	// same shared volume as the other state so both replicas read one file. While
	// the file is there and cannot be read, no session is accepted.
	SessionEpochPath string

	// FreeFailures is how many times in a row a password may be wrong, on signing
	// in, on changing it and on a share link's form, before the next attempt has
	// to wait, and MaxWait is as long as the wait gets (attempts). Either at zero
	// is no limit; the command's defaults are DefaultFreeFailures and
	// DefaultMaxWait.
	FreeFailures int
	MaxWait      time.Duration
	// ForwardedFor takes a client's address from the last entry of
	// X-Forwarded-For rather than from the connection. Only for a server that
	// nothing but its reverse proxy can reach: anybody else could write there
	// whatever address they like, and never have to wait.
	ForwardedFor bool

	// AnonymousUser is the OS account file requests without a session are served
	// as. Empty (the default) disables anonymous access entirely: no session,
	// no answer, exactly as before. When set, an unauthenticated file request is
	// run as this account instead of refused — and because that account is a
	// member of no group, the kernel confines it to world-accessible (public)
	// folders and nothing else. darak makes no access decision here; it never
	// does. The account must exist in NSS, have NO SMB (tdbsam) credential — so
	// anonymous access can never reach the SMB path — and belong to no group.
	AnonymousUser string
	// MaxUpload caps a single request body.
	MaxUpload int64
	// UploadIdle is how long an upload that has been taken may go without a byte
	// of it arriving before it is given up with a 408. It is not a limit on how
	// long one takes. Zero is no limit.
	UploadIdle time.Duration
}

const defaultMaxUpload = 64 << 30 // 64 GiB

// Server serves the HTTP API.
type Server struct {
	cfg      Config
	sessions *Sessions
	flows    *sso.Flows
	notices  *notices
	gates    *gates
	asks     *asks
	origins  *http.CrossOriginProtection

	// Failures in a row: of an account's password on signing in or changing it,
	// and of a share link's on its form.
	signins *attempts
	unlocks *attempts
	// unlockKey signs the cookie a share link's password is exchanged for.
	unlockKey []byte
	// checks holds one entry for each password somebody typed that is being
	// checked.
	checks chan struct{}
	// reveals is the same for the initial passwords, which this server works out
	// itself. Apart, so that asking for one in a loop holds up nobody's sign-in.
	reveals chan struct{}
	// guesses is the same for the passwords tried on share links. Apart, so that
	// a flood of those, which only takes a link, holds up nobody's sign-in.
	guesses chan struct{}
}

func New(cfg Config) (*Server, error) {
	if cfg.FS == nil || cfg.Auth == nil {
		return nil, errors.New("server: FS and Auth are required")
	}
	// Half a sign-on configuration is worse than none: with no ledger a roster
	// that names an account's person would go unread, with no record a key
	// could not be matched, and with no gate a sign-in would outlive the account.
	if cfg.SSO != nil && (cfg.Ledger == nil || cfg.Logins == nil || cfg.Gate == nil) {
		return nil, errors.New("server: SSO needs Ledger, Logins and Gate")
	}
	if cfg.Tokens != nil && cfg.SSO == nil {
		return nil, errors.New("server: Tokens needs SSO, which is what links a key's owner to an account")
	}
	if cfg.Keyring != nil && cfg.Tokens == nil {
		return nil, errors.New("server: Keyring needs Tokens, which says whose a key is")
	}
	// Under a second it would be sent as none, which tells a browser to forget.
	if cfg.HSTS != 0 && cfg.HSTS < time.Second {
		return nil, fmt.Errorf("server: HSTS of %v: want at least a second, or 0 for none", cfg.HSTS)
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 12 * time.Hour
	}
	if cfg.MaxUpload <= 0 {
		cfg.MaxUpload = defaultMaxUpload
	}
	if cfg.Brand.Name == "" {
		cfg.Brand.Name = DefaultBrandName
	}
	origins, err := newOrigins(cfg.TrustedOrigins)
	if err != nil {
		return nil, err
	}
	return &Server{
		cfg:      cfg,
		sessions: NewSessions(cfg.SessionTTL, cfg.CookieKey, newEpochStore(cfg.SessionEpochPath)),
		flows:    sso.NewFlows(),
		notices:  newNotices(),
		gates:    newGates(cfg.Gate),
		asks:     newAsks(),
		origins:  origins,
		signins:  newAttempts(cfg.FreeFailures, cfg.MaxWait),
		unlocks:  newAttempts(cfg.FreeFailures, cfg.MaxWait),
		checks:   make(chan struct{}, checksMost),
		reveals:  make(chan struct{}, revealsMost),
		guesses:  make(chan struct{}, guessesMost),

		unlockKey: unlockKey(cfg.CookieKey),
	}, nil
}

// Sessions exposes the store so a caller can sweep it periodically.
func (s *Server) Sessions() *Sessions { return s.sessions }

// Handler returns the routed handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	// whoami answers for the anonymous visitor too, so the UI can tell it is
	// browsing anonymously and offer a sign-in rather than a locked door.
	mux.HandleFunc("GET /api/whoami", s.keyed(reading, s.handleWhoami))
	// The public folders an anonymous visitor may browse without signing in.
	// Reads the roster's `anonymous` levels; 404 without an Admin to read it.
	mux.HandleFunc("GET /api/public", s.authedOrAnon(s.handlePublicFolders))
	// Behind authed, and it still asks for the current password: a session is a
	// bearer token, and one that leaks must not be enough to take an account
	// away from the person who owns it.
	mux.HandleFunc("POST /api/password", s.authed(s.handlePassword))
	// Self-service reveal of the caller's OWN seed-derived initial password, only
	// while still initial — the self-service twin of the admin reveal, for an SSO
	// user who never received their SMB password.
	mux.HandleFunc("GET /api/password/initial", s.authed(s.handleMyInitialPassword))

	// The sign-on routes take no session — they are how one is obtained. login and
	// callback answer 404 when no provider is configured, so a deployment without
	// one starts no sign-in. notice does not ask: it is 200 either way, with an
	// empty kind where there is nothing to say, which without a provider is always.
	mux.HandleFunc("GET /api/sso/login", s.handleSSOLogin)
	mux.HandleFunc("GET /api/sso/callback", s.handleSSOCallback)
	mux.HandleFunc("GET /api/sso/notice", s.handleSSONotice)

	// Not behind authed(): the login page carries the mark too, and it is drawn
	// before anyone has signed in.
	mux.HandleFunc("GET /api/branding", s.handleBranding)
	mux.HandleFunc("GET /api/branding/logo", s.handleBrandingLogo)

	// File operations admit the anonymous visitor; the kernel then decides what
	// that group-less account can actually touch (read anywhere world-readable,
	// write/create/delete only where world-writable — i.e. the public folders).
	// They are also the routes a person's key reaches, and all of them.
	mux.HandleFunc("GET /api/files/", s.keyed(reading, s.handleGet))
	mux.HandleFunc("PUT /api/files/", s.keyed(writing, s.patient(s.handlePut)))
	mux.HandleFunc("DELETE /api/files/", s.keyed(writing, s.handleDelete))
	mux.HandleFunc("POST /api/dirs/", s.keyed(writing, s.handleMkdir))
	mux.HandleFunc("POST /api/rename/", s.keyed(writing, s.handleRename))
	mux.HandleFunc("POST /api/move/", s.keyed(writing, s.handleMove))
	mux.HandleFunc("POST /api/restore/", s.keyed(writing, s.handleRestore))
	mux.HandleFunc("GET /api/mode/", s.authedOrAnon(s.handleModeInfo))
	// Changing a mode is an ownership act, not a file op: kept to signed-in users
	// so an anonymous visitor cannot re-permission a public folder's contents.
	mux.HandleFunc("POST /api/mode/", s.authed(s.handleChmod))
	mux.HandleFunc("GET /api/search/", s.keyed(reading, s.handleSearch))

	// The same files for tools that speak WebDAV (dav.go). Its own way in: a key,
	// and neither a session nor a visitor.
	mux.HandleFunc("/dav", s.handleDav)
	mux.HandleFunc("/dav/", s.patient(s.handleDav))

	mux.HandleFunc("POST /api/shares", s.authed(s.handleShareCreate))
	mux.HandleFunc("GET /api/shares", s.authed(s.handleShareList))
	mux.HandleFunc("DELETE /api/shares/", s.authed(s.handleShareRevoke))

	// Every signed-in user may ask whether they are an admin; only an admin may
	// use anything behind it.
	// Somebody's own keys. Every one of these wants the person: a key that could
	// make another would outlive being ended.
	mux.HandleFunc("GET /api/keys", s.authed(s.keyringOnly(s.handleKeys)))
	mux.HandleFunc("POST /api/keys", s.authed(s.keyringOnly(s.handleKeyAsk)))
	// A key may end itself, and only itself: how a command line signs out.
	mux.HandleFunc("DELETE /api/keys/this", s.keyed(being, s.handleKeyEndItself))
	mux.HandleFunc("DELETE /api/keys/", s.authed(s.keyringOnly(s.handleKeyEnd)))
	mux.HandleFunc("POST /api/keys/asked/", s.authed(s.keyringOnly(s.handleKeyAsked)))
	mux.HandleFunc("DELETE /api/keys/asked/", s.authed(s.keyringOnly(s.handleKeyDrop)))

	mux.HandleFunc("GET /api/admin/whoami", s.authed(s.handleAdminWhoami))
	mux.HandleFunc("GET /api/admin/users", s.authed(s.adminOnly(s.handleAdminUsers)))
	mux.HandleFunc("GET /api/admin/disk", s.authed(s.adminOnly(s.handleAdminDisk)))
	mux.HandleFunc("GET /api/admin/audit", s.authed(s.adminOnly(s.handleAdminAudit)))
	mux.HandleFunc("GET /api/admin/activity", s.authed(s.adminOnly(s.handleActivity)))
	mux.HandleFunc("GET /api/admin/users/", s.authed(s.adminOnly(s.handleAdminUserRead)))
	mux.HandleFunc("POST /api/admin/users/", s.authed(s.adminOnly(s.handleAdminUserOp)))
	mux.HandleFunc("DELETE /api/admin/users/", s.authed(s.adminOnly(s.keyringOnly(s.handleAdminKeyEnd))))
	// The live layer: what it holds, what each pod applied, and the effective
	// roster. Suspension is in handleAdminUserOp, next to the other things done
	// to one account.
	mux.HandleFunc("GET /api/admin/live", s.authed(s.adminOnly(s.handleAdminLive)))

	// The identity mapping is an operator surface for the same reason resetting
	// an SMB password is: it changes who can get in without touching the roster,
	// which is the boundary internal/admin/ops.go draws.
	mux.HandleFunc("GET /api/admin/identities", s.authed(s.adminOnly(s.ssoOnly(s.handleIdentityList))))
	mux.HandleFunc("GET /api/admin/identities/journal", s.authed(s.adminOnly(s.ssoOnly(s.handleIdentityJournal))))
	mux.HandleFunc("DELETE /api/admin/identities/", s.authed(s.adminOnly(s.ssoOnly(s.handleIdentityForget))))

	// Team ownership is a separate axis from the admin group: an owner may
	// change their own team's membership and nothing else, so these are gated
	// per-team inside the handler rather than by adminOnly.
	mux.HandleFunc("GET /api/teams", s.authed(s.handleTeams))
	mux.HandleFunc("GET /api/teams/whoami", s.authed(s.handleTeamWhoami))
	// More specific than the /api/teams/ prefix below, so these win for their
	// paths: apply writes a batch of changes to the live layer, status streams
	// each pod applying it. status is a cookie-authed SSE stream (EventSource
	// carries it).
	mux.HandleFunc("POST /api/teams/apply", s.authed(s.handleTeamsApply))
	mux.HandleFunc("GET /api/teams/status", s.authed(s.handleLiveStatus))
	// Owners and readers, live. Administrators only, checked inside.
	mux.HandleFunc("POST /api/teams/grants", s.authed(s.handleTeamGrants))
	mux.HandleFunc("POST /api/teams/", s.authed(s.handleTeamMembers))

	// The public side takes no session: the URL is the credential.
	mux.HandleFunc("GET /s/", s.handleSharePublic)
	mux.HandleFunc("POST /s/", s.handleSharePublic)

	if s.cfg.UI != nil {
		mux.Handle("/", s.cfg.UI)
	}
	// Compress is outside every handler, so it sees the Content-Type each settled
	// on and can decide from that rather than from the route.
	//
	// sameOrigin is outside every route, so nothing has been done when it refuses.
	// It is inside punctual, because the server reads what a refused request had
	// left to send, and that has to end; and inside secured, whose headers a refusal
	// carries too. What it goes by is as the client sent it: neither changes a
	// request but for its body.
	//
	// punctual is outside them, so that it has the connection's own writer.
	return s.secured(punctual(s.sameOrigin(Compress(mux))))
}

// secured puts the security headers on every response, whoever writes it: a
// handler here, the router's own redirects and errors, or the interface behind
// its proxy.
//
//   - nosniff: a response is what its Content-Type says and nothing a browser
//     works out from its bytes, which here are often somebody's file.
//   - Referrer-Policy: an address here names a team, a person's folder or a
//     share's token, and none of that is for the site a link leads to.
//   - The last two are one rule, the second for browsers that do not know the
//     first: no page may put this one in a frame, where its buttons can be laid
//     under something else to be clicked. The interface frames nothing of the
//     server's either — it fetches a file's bytes and draws them from a blob: or
//     srcdoc document — so no preview depends on being let through.
//
// Strict-Transport-Security is among them only where the deployment asked for it
// (Config.HSTS): on an internal host it turns an expired certificate into a
// server nobody can open, with no way past the warning, until the certificate or
// the browser's memory is replaced. It has no includeSubDomains and no preload.
// Those are about hosts other than this one, and this server cannot say that they
// have certificates. Nor is it sent where nothing says this server is reached
// over HTTPS, which would be promising what it does not have.
//
// They are set before the handler runs, so one that sets the same header takes
// its place. A handler with a Content-Security-Policy of its own therefore has to
// say frame-ancestors again, as handleBrandingLogo does.
func (s *Server) secured(next http.Handler) http.Handler {
	hsts := ""
	if s.cfg.HSTS > 0 {
		hsts = "max-age=" + strconv.FormatInt(int64(s.cfg.HSTS/time.Second), 10)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		if hsts != "" && (s.cfg.SecureCookies || r.TLS != nil) {
			h.Set("Strict-Transport-Security", hsts)
		}
		next.ServeHTTP(w, r)
	})
}

// --- session plumbing ---

type ctxKey int

const userKey ctxKey = 0

// userOf returns the authenticated user for a request.
//
// It reads only from the session, or from a key somebody else vouched for
// (keyed). The user is never NAMED by a header, a query parameter or the path:
// those are supplied by the caller, and every permission decision downstream is
// made by running as whoever this says.
func userOf(r *http.Request) string {
	u, _ := r.Context().Value(userKey).(string)
	return u
}

func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.refuseKey(w, r) {
			return
		}
		c, err := r.Cookie(CookieName)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "not signed in")
			return
		}
		user, err := s.sessions.Verify(c.Value)
		if errors.Is(err, errCannotTell) {
			sessionUnknown(w)
			return
		}
		if err != nil {
			clearCookie(w, s.cfg.SecureCookies)
			writeError(w, http.StatusUnauthorized, "session expired")
			return
		}
		ctx := contextWithUser(r.Context(), user)
		next(w, r.WithContext(ctx))
	}
}

// authedOrAnon is authed with an anonymous fallback. A request carrying a valid
// session is served as that user, exactly as authed. A request WITHOUT one is,
// when AnonymousUser is configured, served as that account instead of refused —
// so an unauthenticated visitor can read (and, where the folder's mode allows,
// write) the public folders, and only those, because the kernel confines the
// group-less anonymous account to world-accessible paths. With no AnonymousUser
// set it behaves exactly like authed's 401. The user still comes only from the
// session or this fixed account — never from a header, query or path.
func (s *Server) authedOrAnon(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.refuseKey(w, r) {
			return
		}
		if c, err := r.Cookie(CookieName); err == nil {
			user, err := s.sessions.Verify(c.Value)
			if err == nil {
				next(w, r.WithContext(contextWithUser(r.Context(), user)))
				return
			}
			// Not the visitor: whoever this is would be shown the public folders
			// as if they were all there is, and not be told.
			if errors.Is(err, errCannotTell) {
				sessionUnknown(w)
				return
			}
		}
		if s.cfg.AnonymousUser == "" {
			writeError(w, http.StatusUnauthorized, "not signed in")
			return
		}
		next(w, r.WithContext(contextWithUser(r.Context(), s.cfg.AnonymousUser)))
	}
}

// isAnon reports whether the request is being served as the anonymous account
// rather than a signed-in user.
func (s *Server) isAnon(r *http.Request) bool {
	return s.cfg.AnonymousUser != "" && userOf(r) == s.cfg.AnonymousUser
}

// handleLogin starts a session for an account and its password.
//
// The order matters. What costs nothing to refuse is refused first, and a process
// is started for a password only when nothing else stands in the way of the
// answer.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := decodeSmall(w, r, 1<<16, &body); err != nil {
		writeError(w, http.StatusBadRequest, "malformed request")
		return
	}

	addr := s.clientAddr(r)
	if !auth.ValidName(body.User) {
		// No account can have this name, so there is nobody to ask. Counted for
		// the address alone, since names made up to be impossible have no end, and
		// apart from the real names tried from there.
		key := attemptKey("", addr)
		if wait := s.signins.wait(key); wait > 0 {
			signInMustWait(w, wait)
			return
		}
		s.signins.failed(key)
		writeError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	key := attemptKey(body.User, addr)
	if wait := s.signins.wait(key); wait > 0 {
		signInMustWait(w, wait)
		return
	}

	// Before the password is asked about: that starts a process, for a sign-in
	// that could not be honoured whatever it said.
	if err := s.sessions.Checkable(); err != nil {
		sessionUnknown(w)
		return
	}

	ok, wait, err := s.guessPassword(r.Context(), key, body.User, body.Password)
	switch {
	case err != nil:
		// The credential store could not be asked. Answering "wrong password"
		// would make every user look like they had forgotten theirs at once and
		// send whoever is on call to the wrong system.
		writeError(w, http.StatusServiceUnavailable, "cannot verify credentials right now")
		return
	case wait > 0:
		signInMustWait(w, wait)
		return
	case !ok:
		writeError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}

	token, err := s.sessions.Create(body.User)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not start a session")
		return
	}
	setCookie(w, token, s.cfg.SessionTTL, s.cfg.SecureCookies)
	writeJSON(w, http.StatusOK, map[string]string{"user": body.User})
}

// handleLogout ends the session a request came with, and no other of the
// account's.
//
// The cookie goes whatever happens: the person asked this browser to forget them,
// and it can. Whether the session has ended as well is a separate matter, and the
// answer is about that. A request with no session has nothing to end and is
// answered as if it had.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	clearCookie(w, s.cfg.SecureCookies)
	if c, err := r.Cookie(CookieName); err == nil {
		if err := s.sessions.Delete(c.Value); err != nil {
			// While the record cannot be read the store has said so already. Its
			// not being writable is only ever found out by somebody closing
			// something.
			if !errors.Is(err, errCannotTell) {
				slog.Error("somebody signed out but the session could not be ended", "err", err)
			}
			signOutNotDone(w)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"user": userOf(r), "anonymous": s.isAnon(r)}
	if c, ok := r.Context().Value(callerKey).(token.Caller); ok {
		// For a script to find out before it starts, rather than at the first file
		// it tries to write.
		out["key"] = map[string]bool{"read": c.Read, "write": c.Write}
		if c.App != "" {
			out["app"] = c.App
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// --- files ---

// Entry is one row of a directory listing.
type Entry struct {
	Name    string    `json:"name"`
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
	Mode    string    `json:"mode"`
	// Accessible, when set, says whether this user may enter the folder — filled
	// only for the `teams` root, from the roster, so the interface can lock the
	// teams a person cannot open instead of letting them find out by clicking.
	// Nil means "not computed" (every listing but the teams root), never "no".
	Accessible *bool `json:"accessible,omitempty"`
	// Share, when set, says this folder is one end of a share: a folder its team
	// shares with another, or where another team's folder is mounted. A label from
	// the roster, like Accessible; the mount is what gives the access.
	Share *admin.ShareMark `json:"share,omitempty"`
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), requestPath(r, "/api/files/")
	if p == "" {
		writeError(w, http.StatusBadRequest, "no path")
		return
	}

	st, err := s.cfg.FS.Stat(r.Context(), user, p)
	if err != nil {
		writeFSError(w, err)
		return
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		s.listDir(w, r, user, p)
		return
	}
	s.serveFile(w, r, user, p)
}

// listPublicTeams answers the anonymous listing of the `teams` root with only
// the folders the roster declares public, presented as ordinary directory
// entries. Without an Admin to read the roster it lists nothing rather than
// falling back to the real directory — the point is precisely not to enumerate
// it. The kernel still gates entry into each one.
func (s *Server) listPublicTeams(w http.ResponseWriter, r *http.Request) {
	out := []Entry{}
	if s.cfg.Admin != nil {
		if folders, err := s.cfg.Admin.PublicFolders(r.Context()); err == nil {
			for _, f := range folders {
				out = append(out, Entry{Name: f.Name, Dir: true})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": "teams", "entries": out})
}

func (s *Server) listDir(w http.ResponseWriter, r *http.Request, user, p string) {
	// An anonymous visitor must not be able to enumerate the top of the tree:
	// listing `teams` or `homes` directly would leak every team and account name,
	// even though the folders themselves stay closed to it. So for the anonymous
	// identity those two roots are answered from the roster's public set (for
	// `teams`) or as empty (`homes`). Deeper paths are untouched, and the kernel
	// still guards what the anonymous account may actually open.
	if s.isAnon(r) {
		switch path.Clean(p) {
		case "teams":
			s.listPublicTeams(w, r)
			return
		case "homes":
			writeJSON(w, http.StatusOK, map[string]any{"path": p, "entries": []Entry{}})
			return
		}
	}

	ents, err := s.cfg.FS.ReadDir(r.Context(), user, p, true)
	if err != nil {
		writeFSError(w, err)
		return
	}
	out := make([]Entry, 0, len(ents))
	for _, e := range ents {
		// A crashed upload should not show up as a mysterious zero-byte file the
		// user has no idea how to get rid of. The trash IS listed: restoring from
		// it is the point of keeping it.
		if vfs.IsTempName(e.Name) {
			continue
		}
		row := Entry{Name: e.Name, Dir: e.Type == unix.DT_DIR}
		if e.Stat != nil {
			row.Size = e.Stat.Size
			row.ModTime = time.Unix(e.Stat.MtimeSec, int64(e.Stat.MtimeNsec)).UTC()
			row.Mode = fmt.Sprintf("%04o", e.Stat.Mode&0o7777)
			row.Dir = e.Stat.Mode&unix.S_IFMT == unix.S_IFDIR
		}
		out = append(out, row)
	}
	// At the teams root, mark which teams this user may actually enter — computed
	// from the roster (one read), not by probing each folder. The kernel still
	// guards entry; this only lets the interface show a lock instead of producing
	// a permission error on the click.
	if !s.isAnon(r) && s.cfg.Admin != nil && path.Clean(p) == "teams" {
		if access, err := s.cfg.Admin.TeamAccess(r.Context(), user); err == nil {
			for i := range out {
				if v, ok := access[out[i].Name]; ok {
					out[i].Accessible = &v
				}
			}
		}
	}
	// Mark the folders that are an end of a share. Cached roster, so a listing
	// does not cost a subprocess; a stale mark mislabels a folder for seconds.
	if !s.isAnon(r) && s.cfg.Admin != nil {
		if marks, err := s.cfg.Admin.ShareMarks(r.Context()); err == nil && len(marks) > 0 {
			dir := path.Clean(p)
			for i := range out {
				if m, ok := marks[path.Join(dir, out[i].Name)]; ok && out[i].Dir {
					out[i].Share = &m
				}
			}
		}
	}
	resp := map[string]any{"path": p, "entries": out}
	// The domain is where this folder's trash is. Usually the first two segments,
	// but inside a share it is the share itself, and only vfs knows where those
	// are.
	if domain, err := s.cfg.FS.Domain(r.Context(), p); err == nil {
		resp["domain"] = domain
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, user, p string) {
	f, err := s.cfg.FS.Open(r.Context(), user, p)
	if err != nil {
		writeFSError(w, err)
		return
	}
	defer f.Close()
	st, err := statOpened(f)
	if err != nil {
		writeFSError(w, err)
		return
	}

	// The descriptor is a ReadSeeker, so ServeContent handles Range, If-Range and
	// If-Modified-Since. Reimplementing byte ranges is a classic source of
	// off-by-one bugs, and video scrubbing and resumed downloads depend on it.
	modTime := time.Unix(st.MtimeSec, int64(st.MtimeNsec)).UTC()
	w.Header().Set("ETag", etagOf(st))
	// Content is user data; a browser must not be talked into running it.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+urlEscape(path.Base(p)))
	http.ServeContent(w, r, path.Base(p), modTime, f)
}

// statOpened is vfs.StatOpened: what a download says of itself and what a write
// says it stored have to be read the same way, or the two tags would differ.
func statOpened(f *os.File) (*wire.Stat, error) { return vfs.StatOpened(f) }

// etagOf identifies a specific version of a file.
//
// inode, size and mtime together change whenever the content does — including
// across the write protocol's rename, which publishes a different inode, so a
// cached copy is never mistaken for the new version.
func etagOf(st *wire.Stat) string {
	return fmt.Sprintf(`"%x-%x-%x.%x"`, st.Ino, st.Size, st.MtimeSec, st.MtimeNsec)
}

// inheritOtherBits widens a new object's mode with the "other" (world) bits of
// its parent directory, so content created under a public folder is as reachable
// to the world as the folder itself: a file becomes world-readable under an
// anonymous:read folder and world-writable under anonymous:write, while under a
// private folder (no other bits) nothing changes. A file never inherits the
// execute bit; a directory inherits all three.
//
// The parent's on-disk mode is the single source of truth — usersync set it
// from the roster — so this needs no roster lookup and can never disagree with
// what the kernel actually enforces. It also keeps the web and SMB paths on one
// rule: smbd's public masks (0664/0666, 2775/2777) reproduce exactly this.
//
// A parent that cannot be stat'd (gone, or unreadable to this user) leaves the
// base mode untouched; the create that follows fails on its own if it must.
func (s *Server) inheritOtherBits(ctx context.Context, user, p string, mode uint32, dir bool) uint32 {
	st, err := s.cfg.FS.Stat(ctx, user, path.Dir(p))
	if err != nil {
		return mode
	}
	return widenOther(mode, st.Mode, dir)
}

// widenOther folds the "other" bits of parentMode into mode. A directory takes
// all three (r, w, x); a plain file takes read and write but never execute — a
// file is not executable just because the folder holding it is traversable.
func widenOther(mode, parentMode uint32, dir bool) uint32 {
	other := parentMode & 0o007
	if !dir {
		other &^= 0o001
	}
	return mode | other
}

// handlePublicFolders lists the folders open to anonymous visitors, from the
// roster's `anonymous` levels. It powers the anonymous landing page (what can I
// look at without signing in) and is harmless to a signed-in user too. Without
// an Admin to read the roster there is nothing to list, so it 404s like every
// other roster-backed surface.
func (s *Server) handlePublicFolders(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Admin == nil {
		writeError(w, http.StatusNotFound, "not available")
		return
	}
	folders, err := s.cfg.Admin.PublicFolders(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "could not read the roster: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": folders})
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), requestPath(r, "/api/files/")
	if p == "" {
		writeError(w, http.StatusBadRequest, "no path")
		return
	}
	mode, err := vfs.CreateMode(p)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.tooLong(w, r) || !s.mayReplace(w, r, user, p) {
		return
	}
	mode = s.inheritOtherBits(r.Context(), user, p, mode, false)

	body := http.MaxBytesReader(w, r.Body, s.cfg.MaxUpload)
	defer body.Close()
	st, err := s.cfg.FS.Write(r.Context(), user, p, body, mode)
	if err != nil {
		writeFSError(w, err)
		return
	}
	// The next save can say what it replaces without asking for it first.
	w.Header().Set("ETag", etagOf(st))
	w.WriteHeader(http.StatusNoContent)
}

// mayReplace answers a write whose If-Match does not name what is at p now, and
// reports whether the caller should carry on. A write without the header always
// may: the last one wins (nas-design.md ADR-6), and one that would rather not
// overwrite what it has not seen has to ask.
//
// The question and the write are two steps, with the whole of the body arriving
// between them. A change that lands there is still overwritten, and is in the
// trash like any other. Closing that would take the helper comparing as it
// renames.
func (s *Server) mayReplace(w http.ResponseWriter, r *http.Request, user, p string) bool {
	match := r.Header.Values("If-Match")
	if len(match) == 0 {
		return true
	}
	// Opened, as GET opens it, and not asked of the path: that is answered about a
	// link itself, where the tag the client holds is of the file it leads to.
	var st *wire.Stat
	f, err := s.cfg.FS.Open(r.Context(), user, p)
	if err == nil {
		st, err = statOpened(f)
		f.Close()
	}
	var gone *vfs.Errno
	switch {
	case errors.As(err, &gone) && (gone.Err == unix.ENOENT || gone.Err == unix.ENOTDIR):
		// Not a version of anything, so "*" does not match it either.
	case err != nil:
		writeFSError(w, err)
		return false
	case st.Mode&unix.S_IFMT == unix.S_IFDIR:
		// GET gives a folder no tag, so there is none that could be its.
	case matchesETag(strings.Join(match, ","), etagOf(st)):
		return true
	}
	writeError(w, http.StatusPreconditionFailed, "the file is not the version this was to replace")
	return false
}

// matchesETag reports whether an If-Match value is "*" or lists tag, as RFC 9110
// §13.1.1 has it: compared strongly, so a weak tag matches nothing, not even
// itself. Our own are strong, and one that comes back weak was made so by a proxy
// on the way.
//
// It reads up to the first thing that is not a tag and no further. What cannot be
// read does not match, which is the answer that overwrites nothing.
func matchesETag(list, tag string) bool {
	if strings.TrimSpace(list) == "*" {
		return true
	}
	for {
		list = strings.TrimLeft(list, " \t,")
		opaque, weak := strings.CutPrefix(list, "W/")
		if !strings.HasPrefix(opaque, `"`) {
			return false
		}
		// Up to the closing quote rather than the next comma, which a tag may hold.
		end := strings.IndexByte(opaque[1:], '"')
		if end < 0 {
			return false
		}
		if !weak && opaque[:end+2] == tag {
			return true
		}
		list = opaque[end+2:]
	}
}

// tooLong refuses an upload that says up front it is over the limit, and reports
// whether it did. The limit holds without this, but only once that much of the
// body has been taken in and written to disk, to be thrown away. A chunked
// upload says nothing of its length and still finds out that way.
func (s *Server) tooLong(w http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength <= s.cfg.MaxUpload {
		return false
	}
	writeFSError(w, &http.MaxBytesError{Limit: s.cfg.MaxUpload})
	return true
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), requestPath(r, "/api/files/")
	if p == "" {
		writeError(w, http.StatusBadRequest, "no path")
		return
	}
	if err := s.cfg.FS.Remove(r.Context(), user, p); err != nil {
		writeFSError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), requestPath(r, "/api/dirs/")
	if p == "" {
		writeError(w, http.StatusBadRequest, "no path")
		return
	}
	mode, err := vfs.DirMode(p)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mode = s.inheritOtherBits(r.Context(), user, p, mode, true)
	if err := s.cfg.FS.Mkdir(r.Context(), user, p, mode); err != nil {
		writeFSError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRename changes a file or directory's last path component — a rename in
// place. The body carries a bare new name, and the destination is always the
// SAME directory, so a rename can never move a file into another folder or a
// different permission domain. The trailing slash keeps the source path in the
// URL, like the other file ops.
//
// POST /api/rename/<path>  {"name": "새-이름.txt"}
func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), requestPath(r, "/api/rename/")
	if p == "" {
		writeError(w, http.StatusBadRequest, "no path")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if !validRenameName(name) {
		writeError(w, http.StatusBadRequest, `이름에 "/"를 넣거나 ".", ".."로 지을 수 없습니다`)
		return
	}
	dst := path.Join(path.Dir(p), name)
	if dst == p {
		// Renaming to the current name is a no-op, not an error.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := s.cfg.FS.Move(r.Context(), user, p, dst); err != nil {
		writeFSError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleMove relocates a file or directory INTO another directory, keeping its
// name. The body carries the destination directory; the server appends the
// source's own basename, so a move only ever relocates — it cannot rename in
// the same gesture, which keeps this the mirror image of handleRename (rename
// stays put and changes the name; move keeps the name and changes where).
//
// The real guards are below it: vfs.Move refuses to cross a permission domain,
// so a drag can never carry a file from one home or team into another, and its
// RENAME_NOREPLACE makes a move onto a name already taken fail with 409 rather
// than destroy what is there. The helper opens both as the user, so the kernel
// decides whether this person may write either side.
//
// POST /api/move/<path>  {"dir": "teams/design/archive"}
func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), requestPath(r, "/api/move/")
	if p == "" {
		writeError(w, http.StatusBadRequest, "no path")
		return
	}
	var body struct {
		Dir string `json:"dir"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	dir := strings.Trim(strings.TrimSpace(body.Dir), "/")
	if dir == "" {
		writeError(w, http.StatusBadRequest, "no destination")
		return
	}
	dst := path.Join(dir, path.Base(p))
	// Cleaned to compare the two ends and for nothing else: `a//b` and `a/b/` are
	// the same place as `a/b`, which dst, being joined, already is. What is sent
	// to the helper is p as it came; see requestPath.
	from := path.Clean(p)
	if dst == from {
		// Already where it is being dropped: a no-op, not an error.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// A directory cannot be moved inside itself: the kernel would refuse it with
	// EINVAL, but saying so as a 400 up front is clearer than a filesystem errno,
	// and stops a drag onto a folder's own descendant from looking like a server
	// fault.
	if strings.HasPrefix(dst, from+"/") {
		writeError(w, http.StatusBadRequest, "폴더를 자기 자신 안으로 옮길 수 없습니다")
		return
	}
	if err := s.cfg.FS.Move(r.Context(), user, p, dst); err != nil {
		writeFSError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRestore leaves the choice of both name and directory to the person
// restoring the item. The name in the trash does not say where it came from.
func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	p := requestPath(r, "/api/restore/")
	var body struct {
		Dir  string `json:"dir"`
		Name string `json:"name"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if !validRenameName(path.Base(p)) || body.Dir == "" || strings.ContainsRune(body.Dir, 0) {
		writeError(w, http.StatusBadRequest, "휴지통 항목과 복원할 폴더를 선택해 주세요.")
		return
	}
	if !validRenameName(body.Name) {
		writeError(w, http.StatusBadRequest, "복원할 이름을 확인해 주세요. 이름은 255바이트까지 쓸 수 있습니다.")
		return
	}
	// Do not clean a path into a different choice. Restore checks both paths
	// against the actual domain, including a share's own trash.
	err := s.cfg.FS.Restore(r.Context(), userOf(r), p, body.Dir+"/"+body.Name)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, unix.EEXIST):
		keyError(w, http.StatusConflict, "restore-name-taken", "같은 이름이 이미 있습니다. 다른 이름을 입력해 주세요.")
	default:
		writeFSError(w, err)
	}
}

// validRenameName reports whether s is a single path component safe to rename
// to: a non-empty basename, not a directory dot-name, with no separator or NUL,
// and not a hidden partial-upload name. A slash (or "..") would let a rename
// move the file elsewhere; the helper would still confine it to the domain, but
// this is meant to be a pure rename, so it is refused before it reaches the
// filesystem. Rejecting the temp prefix stops a rename from hiding a file the
// listing would otherwise show.
func validRenameName(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 255 {
		return false
	}
	if strings.ContainsAny(s, "/\x00") {
		return false
	}
	return !vfs.IsTempName(s)
}

// handleModeInfo answers what the mode dialog needs to warn accurately.
//
// GET /api/mode/<path> -> {"mode":"0640","dir":false,"acl":true}
//
// `acl` is the reason this is a request and not just a field the client already
// has from the listing: whether a file carries a POSIX ACL is not in its mode
// bits, and narrowing the group bits can silently mask a reader's access out.
// The warning can only be concrete — "this file has extra permissions a change
// may hide" — if the server looks.
func (s *Server) handleModeInfo(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), requestPath(r, "/api/mode/")
	if p == "" {
		writeError(w, http.StatusBadRequest, "no path")
		return
	}
	st, err := s.cfg.FS.Stat(r.Context(), user, p)
	if err != nil {
		writeFSError(w, err)
		return
	}
	acl, err := s.cfg.FS.HasACL(r.Context(), user, p)
	if err != nil {
		// The mode is still worth returning; the ACL hint just degrades to
		// unknown-so-warn-generically rather than failing the dialog.
		acl = false
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mode": fmt.Sprintf("%04o", st.Mode&0o7777),
		"dir":  st.Mode&unix.S_IFMT == unix.S_IFDIR,
		"acl":  acl,
	})
}

// handleChmod changes a file's permission bits.
//
// POST /api/mode/<path>  {"mode": "0640"}
//
// Octal as a STRING. A JSON number would arrive as 640 decimal and mean 1200
// octal, which is the kind of bug that silently makes a file setuid — and
// `"0640"` is also how a person writes a mode, so the wire format matches what
// the operator typed.
//
// Nothing here decides whether the change is permitted. chmod succeeds for the
// file's owner and nobody else, and the helper runs as the session's user, so
// the kernel answers exactly as it does for every other operation. What IS here
// is one refusal that is not about permission at all; see below.
func (s *Server) handleChmod(w http.ResponseWriter, r *http.Request) {
	user, p := userOf(r), requestPath(r, "/api/mode/")
	if p == "" {
		writeError(w, http.StatusBadRequest, "no path")
		return
	}
	var body struct {
		Mode string `json:"mode"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	mode, err := strconv.ParseUint(strings.TrimSpace(body.Mode), 8, 32)
	if err != nil || mode > 0o7777 {
		writeError(w, http.StatusBadRequest, `mode는 8진수 문자열이어야 합니다 (예: "0640")`)
		return
	}

	st, err := s.cfg.FS.Stat(r.Context(), user, p)
	if err != nil {
		writeFSError(w, err)
		return
	}
	// A link has no mode of its own, and chmod(2) goes on to what it points at: a
	// different file from the one that was named, perhaps in a folder the person
	// was not thinking of. The helper refuses it as well; here it can be said why.
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		writeError(w, http.StatusBadRequest,
			"심볼릭 링크에는 자기 권한이 없습니다. 링크가 가리키는 파일의 권한을 바꿔 주세요.")
		return
	}
	isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR

	// A team directory that loses setgid keeps working for everything already in
	// it and quietly breaks everything created afterwards: new files get the
	// creator's own group instead of the team's, so their colleagues cannot open
	// them. Nothing fails at the time, and the two events are weeks apart.
	//
	// This is not a permission decision — the kernel would allow it — it is a
	// refusal to let one click break an invariant the rest of the system rests
	// on. Clearing it deliberately is still possible over SMB or a shell.
	if isDir && mode&unix.S_ISGID == 0 {
		if domain, err := vfs.DomainRoot(p); err == nil && strings.HasPrefix(domain, "teams/") {
			writeError(w, http.StatusConflict,
				"팀 폴더에서 setgid(2xxx)를 빼면 이후 만들어지는 파일이 팀 그룹을 갖지 못합니다. "+
					"2770처럼 앞에 2를 붙여 주세요.")
			return
		}
	}

	if err := s.cfg.FS.Chmod(r.Context(), user, p, uint32(mode)); err != nil {
		writeFSError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- helpers ---

// requestPath strips the route prefix. It does not clean or validate the
// remainder: openat2 with RESOLVE_BENEATH decides what a path means, in the
// helper, with the user's credentials. A check here would be a second, weaker
// answer to a question the kernel already answers.
func requestPath(r *http.Request, prefix string) string {
	return strings.TrimPrefix(r.URL.Path, prefix)
}

func urlEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteString("%" + strings.ToUpper(strconv.FormatUint(uint64(c), 16)))
	}
	return b.String()
}

// decodeBody reads a small JSON request body, answering 400 itself when it
// cannot. It reports whether the caller should carry on.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := decodeSmall(w, r, 1<<16, v); err != nil {
		writeError(w, http.StatusBadRequest, "malformed request")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeFSError maps a kernel verdict to a status code.
//
// The mapping is the only place the server interprets a permission result, and
// it interprets it into a number — it never overrides one. EACCES is 403 even
// when the caller might prefer 404: pretending a file the user cannot reach does
// not exist would be a second, invented rule about who may know what.
func writeFSError(w http.ResponseWriter, err error) {
	// Not kernel verdicts: the two refusals vfs makes on its own, about where a
	// file may go rather than who may touch it.
	switch {
	case errors.Is(err, vfs.ErrShareRoot):
		writeError(w, http.StatusConflict,
			"다른 팀과 공유 중인 폴더(또는 그것을 담은 폴더)는 옮기거나 지울 수 없습니다. "+
				"공유를 끝내려면 관리자에게 요청하세요.")
		return
	case errors.Is(err, vfs.ErrNoDomain):
		writeError(w, http.StatusForbidden, "not inside somebody's folder or a team's")
		return
	case errors.Is(err, vfs.ErrCrossDomain):
		writeError(w, http.StatusConflict,
			"접근 권한이 다른 곳으로는 옮길 수 없습니다 — 다른 팀·개인 폴더나 공유 폴더 경계를 넘는 이동입니다. "+
				"복사한 뒤 원본을 지워 주세요.")
		return
	}
	// Nor is this one: it is the limit on a request's body, met while the body was
	// being stored. A 500 would have the client send all of it again.
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("larger than the %d bytes an upload may be", tooBig.Limit))
		return
	}
	// Or how long it may go without arriving. The connection is no use after: what
	// is left of the body could still come on it.
	if errors.Is(err, errStalled) {
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusRequestTimeout, errStalled.Error())
		return
	}
	var e *vfs.Errno
	if !errors.As(err, &e) {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if e.Op == "publish" && e.Err == unix.EWOULDBLOCK {
		keyError(w, http.StatusServiceUnavailable, "publish-busy", "폴더가 사용 중이라 저장하지 못했습니다. 잠시 뒤 다시 올려 주세요.")
		return
	}
	switch e.Err {
	case unix.ENOENT, unix.ENOTDIR:
		writeError(w, http.StatusNotFound, "not found")
	case unix.EACCES, unix.EPERM:
		writeError(w, http.StatusForbidden, "not permitted")
	case unix.EROFS:
		// A read-only mount: a reader's view of another team's folder. The
		// kernel refusing a write there is a permission answer like any other,
		// not a fault of this server — before this it surfaced as a 500.
		writeError(w, http.StatusForbidden, "read-only: this folder can be read but not changed")
	case unix.EEXIST:
		writeError(w, http.StatusConflict, "already exists")
	case unix.EISDIR:
		writeError(w, http.StatusBadRequest, "is a directory")
	case unix.ENOTEMPTY:
		writeError(w, http.StatusConflict, "directory is not empty")
	case unix.EBUSY:
		// Something is mounted there: a folder shared with another team, inside one
		// that is being removed for good. Not to be answered as a fault, since what
		// it takes is to end the share.
		writeError(w, http.StatusConflict, "something in it is mounted from elsewhere")
	case unix.ELOOP:
		// Links that lead round in a circle, or any link at all on the way to
		// something that is to be removed for good or restored.
		keyError(w, http.StatusBadRequest, "through-a-link", "the path goes through a link")
	case unix.EXDEV:
		// RESOLVE_BENEATH answers this way when a path would leave the root.
		writeError(w, http.StatusBadRequest, "path is outside the served tree")
	case unix.ENOSPC, unix.EDQUOT:
		writeError(w, http.StatusInsufficientStorage, "out of space")
	case unix.EINVAL:
		// The request asks for something that means nothing: a path that ends in a
		// slash where a name is needed, a folder moved inside itself.
		//
		// renameat2 says the same of a filesystem that does not know
		// RENAME_NOREPLACE, which is not the request's fault. That is accepted: on
		// one of those every move and every delete fails, whatever the path (see
		// vfs.moveToTrash), so nobody is misled for long about which it is.
		writeError(w, http.StatusBadRequest, "that cannot be done with this path")
	case unix.EOPNOTSUPP:
		// The helper's answer for what is neither a file nor a folder — a pipe, a
		// device, a socket — and for the mode of a link. Not to be confused with
		// what vfs.HasACL reads it as: there it is a filesystem without ACLs, and
		// it never gets this far.
		writeError(w, http.StatusBadRequest, "not supported for this kind of file")
	case unix.ENAMETOOLONG:
		// A name, or a path as a whole: under AppArmor the kernel refuses one of some
		// 8 KB, even where every name in it is short and used by itself.
		keyError(w, http.StatusBadRequest, "name-too-long", "name too long")
	default:
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}
