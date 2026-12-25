package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/token"
)

// Tokens answers about a key a request came with. See internal/token.
type Tokens interface {
	Check(ctx context.Context, key string) (token.Caller, error)
	Enrol(ctx context.Context, person string) error
}

// Serving a request that carries a key instead of a session.
//
// A key is somebody's, so a request with one is served as them and the rest is
// what it always was: their helper, and the kernel. What is different is how
// little of this server it opens. A session is a person at a page; a key is a
// line in a script, kept in more places and watched by nobody. So the routes
// that take one are written out — the files, and who you are — and everything
// that changes an account, a permission or a link wants the person.

// access is what a route does to files, which a key has to have been given.
type access int

const (
	reading access = iota
	writing
	// being is what does nothing to files: a key ending itself.
	being
)

const callerKey ctxKey = 1

// Through is what a request came through where it was not its person at a page:
// a key of theirs, by name, or an app they are signed in to. Both empty is a
// session. For the activity record, which says who did something and, where it
// was not them in person, through what.
func Through(ctx context.Context) (key, app string) {
	c, _ := ctx.Value(callerKey).(token.Caller)
	return c.Key, c.App
}

// presented is the key on a request, and whether there is one.
//
// An empty one counts. `Authorization: Bearer $TOKEN` with nothing in TOKEN is a
// script that meant to say who it is, and serving it as a visitor would answer
// it with the public folders — a wrong listing that looks like a right one.
func (s *Server) presented(r *http.Request) (string, bool) {
	if s.cfg.Tokens == nil {
		return "", false
	}
	scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.TrimSpace(key), strings.EqualFold(scheme, "Bearer")
}

// keyed admits a key on a route, besides everything authedOrAnon admits.
//
// A request that carries one is answered by it alone. A key that does not work
// is a 401 and never the session beside it or the anonymous account: whoever
// sent it would be answered as somebody else and not be told.
func (s *Server) keyed(need access, next http.HandlerFunc) http.HandlerFunc {
	orElse := s.authedOrAnon(next)
	admit := s.admit(need, `Bearer realm="darak", error="invalid_token"`, next)
	return func(w http.ResponseWriter, r *http.Request) {
		if key, ok := s.presented(r); ok {
			admit(w, r, key)
			return
		}
		orElse(w, r)
	}
}

// admit serves a request as whoever its key stands for, or says why not. unknown
// is the challenge for one that does not work, which is what tells a client how
// to ask its person for another.
func (s *Server) admit(need access, unknown string, next http.HandlerFunc) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, key string) {
		who, err := s.cfg.Tokens.Check(r.Context(), key)
		switch {
		case err == nil:
		case errors.Is(err, token.ErrRefused):
			// Whoever sent it is told one thing whatever the reason. Which it was is
			// for an operator, and at a level that has to be asked for: anybody can
			// send what is no key, as often as they like. The error says why and has
			// nothing of the key in it (see sso.whyNot).
			slog.Debug("a key was refused", "err", err)
			w.Header().Set("WWW-Authenticate", unknown)
			writeError(w, http.StatusUnauthorized, "this key does not work: it was never one, has ended, or is for something else")
			return
		default:
			if r.Context().Err() == nil {
				slog.Warn("could not check a key", "err", err)
			}
			writeError(w, http.StatusServiceUnavailable, "keys cannot be checked right now; try again shortly")
			return
		}

		// Their person signs in through the issuer whose `sub` this is, and the
		// account is the one they last signed in to with it. Where the roster
		// declares whose that account is, it has to be them as well: a record
		// from before the declaration does not outlive it.
		account, ok := s.cfg.Logins.BySubject(s.cfg.SSO.Issuer(), who.Person)
		if !ok {
			slog.Info("a key of somebody with no account here", "person", who.Person, "key", who.Key, "app", who.App)
			writeError(w, http.StatusForbidden, "no account here is linked to this key's owner yet; sign in to the web once with the company account")
			return
		}
		declared, err := s.cfg.Ledger.Subject(r.Context(), account)
		if err != nil {
			if r.Context().Err() == nil {
				slog.Warn("could not read whose an account is, for a key", "account", account, "err", err)
			}
			writeError(w, http.StatusServiceUnavailable, "the account cannot be checked right now; try again shortly")
			return
		}
		if declared != "" && declared != who.Person {
			slog.Warn("a key of somebody the roster does not name for the account", "account", account, "person", who.Person, "key", who.Key, "app", who.App)
			writeError(w, http.StatusForbidden, "this key's owner is not who this account belongs to")
			return
		}
		verdict, err := s.gates.ask(r.Context(), account)
		if err != nil {
			if r.Context().Err() == nil {
				slog.Warn("could not ask the account gate for a key", "account", account, "err", err)
			}
			writeError(w, http.StatusServiceUnavailable, "the account cannot be checked right now; try again shortly")
			return
		}
		if !verdict.Allowed {
			// As on sign-in, why is for the log: whoever holds the key is not
			// known to be the account's owner.
			slog.Warn("a key was refused by the account gate", "account", account, "reason", verdict.Reason, "key", who.Key, "app", who.App)
			writeError(w, http.StatusForbidden, "this account cannot be used right now")
			return
		}
		if need == reading && !who.Read || need == writing && !who.Write {
			w.Header().Set("WWW-Authenticate", `Bearer realm="darak", error="insufficient_scope"`)
			msg := "this key may not read"
			if need == writing {
				msg = "this key may only read"
			}
			if who.App != "" {
				msg = "this token was not given " + map[access]string{reading: token.ScopeRead, writing: token.ScopeWrite}[need] +
					", or its person may not make one that is"
			}
			writeError(w, http.StatusForbidden, msg)
			return
		}

		ctx := context.WithValue(contextWithUser(r.Context(), account), callerKey, who)
		next(w, r.WithContext(ctx))
	}
}

// refuseKey answers a request that carries a key on a route that takes none,
// and reports whether it did.
func (s *Server) refuseKey(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := s.presented(r); !ok {
		return false
	}
	writeError(w, http.StatusUnauthorized, "this needs somebody signed in; a key only reaches files")
	return true
}

// enrol lets somebody who just signed in make keys for this server. Nobody
// waits for it and nothing about the sign-in depends on it: if it fails they
// cannot make one yet, and signing in again tries again.
func (s *Server) enrol(ctx context.Context, account, person string) {
	if s.cfg.Tokens == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		if err := s.cfg.Tokens.Enrol(ctx, person); err != nil {
			slog.Warn("somebody who signed in cannot make keys for this server yet", "account", account, "err", err)
		}
	}()
}

const (
	// gateTTL is how long an allowed account is believed to be one. The gate is
	// asked of every sign-in, but a sign-in happens once and a request with a key
	// happens every time, and each asking starts a pdbedit.
	gateTTL = 30 * time.Second
	// gateRetry is how long a refusal is, so that lifting one is noticed.
	gateRetry = 5 * time.Second
)

// gates remembers what the account gate said, for requests that carry a key.
type gates struct {
	gate AccountGate
	now  func() time.Time

	// asking lets one asking through at a time: a client that opens eight
	// connections at once is one question.
	asking chan struct{}

	mu      sync.Mutex
	known   map[string]gateAnswer
	changed uint64
}

type gateAnswer struct {
	verdict auth.Verdict
	until   time.Time
}

func newGates(g AccountGate) *gates {
	return &gates{gate: g, now: time.Now, asking: make(chan struct{}, 1), known: map[string]gateAnswer{}}
}

func (g *gates) ask(ctx context.Context, account string) (auth.Verdict, error) {
	if v, ok := g.remembered(account); ok {
		return v, nil
	}
	select {
	case g.asking <- struct{}{}:
		defer func() { <-g.asking }()
	case <-ctx.Done():
		return auth.Verdict{}, ctx.Err()
	}
	if v, ok := g.remembered(account); ok {
		return v, nil // somebody asked while we waited
	}

	g.mu.Lock()
	changed := g.changed
	g.mu.Unlock()
	v, err := g.gate.MaySignIn(ctx, account)
	if err != nil {
		return auth.Verdict{}, err
	}
	ttl := gateTTL
	if !v.Allowed {
		ttl = gateRetry
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.changed == changed {
		g.known[account] = gateAnswer{verdict: v, until: g.now().Add(ttl)}
		return v, nil
	}
	// An account was suspended while this was being asked, and the answer may be
	// from before it.
	if k, ok := g.known[account]; ok && g.now().Before(k.until) {
		return k.verdict, nil
	}
	return v, nil
}

func (g *gates) remembered(account string) (auth.Verdict, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	k, ok := g.known[account]
	return k.verdict, ok && g.now().Before(k.until)
}

// suspended refuses an account from now, and not from when the suspension has
// reached the store the gate asks.
//
// Those are not the same moment: the web writes it down and usersync applies it
// seconds later. Merely forgetting the account would have the next request ask
// in between, be told it is fine, and believe that for half a minute.
func (g *gates) suspended(account string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.changed++
	g.known[account] = gateAnswer{verdict: auth.Verdict{Reason: "suspended from the web"}, until: g.now().Add(gateTTL)}
}

// resumed forgets what was said of an account.
func (g *gates) resumed(account string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.changed++
	delete(g.known, account)
}
