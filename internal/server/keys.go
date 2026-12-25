package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lesomnus/darak/internal/token"
)

// Keyring is somebody's keys, as the page about them needs: seen, ended, and
// asked for. See internal/token.
type Keyring interface {
	Keys(ctx context.Context, person string) ([]token.Key, error)
	End(ctx context.Context, person, key string) error
	Ask(ctx context.Context, a token.Asking) (token.Asked, error)
	Wait(ctx context.Context, a token.Asked) (string, error)
}

// The page where somebody makes the keys `keyed` admits.
//
// Nothing here is ours to give. A key is made at the identity service by its
// person saying yes there, and what this server does is ask, and wait. What it
// must not do is hand the key to anybody else, and there are two ways that could
// happen: somebody sends the approval link on and another person says yes to it,
// or says yes to it when nobody is left looking. In both the key exists and is
// nobody's to have, so it is ended (see await).

const (
	// askHold is how long one request waits for the yes. Shorter than any proxy's
	// patience with a silent response; the page asks again.
	askHold = 25 * time.Second
	// askCollect is how long a key that was made waits to be shown. The page is
	// already waiting for it, so this is only how long a page that is gone is
	// given to come back.
	askCollect = time.Minute
	// askMost is how many one account may have waiting at once, with the ones it
	// gave up on: those are waited for too, until they lapse (see await).
	askMost = 10
	// keyDays bounds how long a key made here lasts. A key that never ends is one
	// somebody has to remember, and can be made at the service itself.
	keyDays = 366
)

// errSomebodyElse is a yes said by another person than the one who asked.
var errSomebodyElse = errors.New("server: approved by somebody else")

// ask is one key somebody here asked for and the service is waiting to be told
// yes about.
type ask struct {
	account, person string
	asked           token.Asked

	// done is closed when there is an answer, which is then in secret or err.
	done        chan struct{}
	secret, key string
	err         error
	// ended is whether a key approved by somebody else had been ended by then. It is
	// what the page is told and not whether it was ended since.
	ended bool

	// over is closed when it was shown, or was given up on.
	over  chan struct{}
	shown bool
}

type asks struct {
	mu sync.Mutex
	m  map[string]*ask
	// waiting counts what await is running for, for each account.
	waiting map[string]int

	// What a test makes short.
	hold, collect time.Duration
}

func newAsks() *asks {
	return &asks{m: map[string]*ask{}, waiting: map[string]int{}, hold: askHold, collect: askCollect}
}

// begin takes one of an account's places, if it has one left. Whoever takes one
// gives it back with leave.
func (a *asks) begin(account string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting[account] >= askMost {
		return false
	}
	a.waiting[account]++
	return true
}

func (a *asks) leave(account string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting[account]--; a.waiting[account] <= 0 {
		delete(a.waiting, account)
	}
}

func (a *asks) put(v *ask) (string, error) {
	id, err := newToken()
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.m[id] = v
	return id, nil
}

// get is one of this account's. Another's is no such thing, whoever knows its id.
func (a *asks) get(id, account string) (*ask, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.m[id]
	if !ok || v.account != account {
		return nil, false
	}
	return v, true
}

// end takes one away, once, and says whether this call did. Whoever it answers
// true is the one who has the key, if there is one.
func (a *asks) end(id string, shown bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.m[id]
	if !ok {
		return false
	}
	delete(a.m, id)
	v.shown = shown
	close(v.over)
	return true
}

// keyringOnly is for the routes there are only with a Keyring.
func (s *Server) keyringOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Keyring == nil {
			http.NotFound(w, r)
			return
		}
		next(w, r)
	}
}

// personOf is who an account is at the service: whoever last signed in to it
// through it. One nobody did has no keys and can have none. Where the roster
// declares somebody else for the account, the record is from before that, and
// that person's keys are not this account's to see or end; nor are anybody's
// while the roster cannot be read.
func (s *Server) personOf(ctx context.Context, account string) (string, bool) {
	person, ok := s.cfg.Logins.SubjectOf(account, s.cfg.SSO.Issuer())
	if !ok {
		return "", false
	}
	declared, err := s.cfg.Ledger.Subject(ctx, account)
	if err != nil {
		slog.Warn("could not read whose an account is, for its keys", "account", account, "err", err)
		return "", false
	}
	if declared != "" && declared != person {
		return "", false
	}
	return person, true
}

// keyError is an answer the page has words for. The code is for it, and the
// message for whoever reads the API.
func keyError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

func keysUnavailable(w http.ResponseWriter, r *http.Request, doing string, err error) {
	if r.Context().Err() == nil {
		slog.Warn("could not "+doing, "err", err)
	}
	keyError(w, http.StatusServiceUnavailable, "unavailable", "the identity service cannot be asked right now; try again shortly")
}

type keyView struct {
	ID      string     `json:"id"`
	Name    string     `json:"name"`
	Read    bool       `json:"read"`
	Write   bool       `json:"write"`
	Created time.Time  `json:"created"`
	Expires *time.Time `json:"expires,omitempty"`
	Used    *time.Time `json:"used,omitempty"`
	// Ended is one that no longer works and is still in the list there.
	Ended bool `json:"ended"`
}

// listKeys answers an account's keys.
func (s *Server) listKeys(w http.ResponseWriter, r *http.Request, account string) {
	w.Header().Set("Cache-Control", "no-store")
	person, ok := s.personOf(r.Context(), account)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"linked": false, "keys": []keyView{}})
		return
	}
	keys, err := s.cfg.Keyring.Keys(r.Context(), person)
	if err != nil {
		keysUnavailable(w, r, "list somebody's keys", err)
		return
	}
	now := time.Now()
	at := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	out := make([]keyView, 0, len(keys))
	for _, k := range keys {
		out = append(out, keyView{
			ID: k.ID, Name: k.Name, Read: k.Read, Write: k.Write,
			Created: k.Created, Expires: at(k.Expires), Used: at(k.Used),
			Ended: k.Revoked || !k.Expires.IsZero() && !now.Before(k.Expires),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"linked": true, "keys": out})
}

// endKey ends one of an account's keys, for them or for an administrator.
func (s *Server) endKey(w http.ResponseWriter, r *http.Request, account, key string) {
	person, ok := s.personOf(r.Context(), account)
	if !ok {
		keyError(w, http.StatusNotFound, "none", "no such key")
		return
	}
	switch err := s.cfg.Keyring.End(r.Context(), person, key); {
	case err == nil:
		slog.Info("a key was ended", "by", userOf(r), "account", account, "key", key)
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, token.ErrNoKey):
		keyError(w, http.StatusNotFound, "none", "no such key")
	default:
		keysUnavailable(w, r, "end a key", err)
	}
}

// Terminal is where a command line signs somebody in, for a key of its own: the
// account app to ask, and what this server is called there.
type Terminal struct {
	App     string `json:"app"`
	Account string `json:"account"`
}

// handleKeyEndItself ends the key the request came with. Which key is not asked:
// one that could name another would be a key that ends its person's others.
//
// DELETE /api/keys/this
func (s *Server) handleKeyEndItself(w http.ResponseWriter, r *http.Request) {
	who, _ := r.Context().Value(callerKey).(token.Caller)
	if s.cfg.Keyring == nil {
		http.NotFound(w, r)
		return
	}
	if who.Key == "" {
		keyError(w, http.StatusBadRequest, "none", "this ends the key it is asked with, and there is none")
		return
	}
	s.endKey(w, r, userOf(r), who.Key)
}

// handleKeys lists one's own.
//
// GET /api/keys
func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) { s.listKeys(w, r, userOf(r)) }

// handleKeyEnd ends one of one's own.
//
// DELETE /api/keys/<id>
func (s *Server) handleKeyEnd(w http.ResponseWriter, r *http.Request) {
	s.endKey(w, r, userOf(r), strings.TrimPrefix(r.URL.Path, "/api/keys/"))
}

// handleKeyAsk asks for a key, and answers where its person says yes.
//
// POST /api/keys {"name": "backup", "write": false, "days": 90}
func (s *Server) handleKeyAsk(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name  string `json:"name"`
		Write bool   `json:"write"`
		Days  int    `json:"days"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	account := userOf(r)
	person, ok := s.personOf(r.Context(), account)
	if !ok {
		keyError(w, http.StatusConflict, "unlinked", "this account is not linked to a company account yet; sign in with it once")
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if len(in.Name) > token.MaxName || !token.Name.MatchString(in.Name) {
		keyError(w, http.StatusBadRequest, "name", "a name is small letters, digits and single hyphens, and begins with a letter")
		return
	}
	if in.Days < 1 || in.Days > keyDays {
		keyError(w, http.StatusBadRequest, "days", "a key lasts from one day to a year")
		return
	}
	if !s.asks.begin(account) {
		keyError(w, http.StatusTooManyRequests, "waiting", "too many keys are waiting for your approval already; try again in a quarter of an hour")
		return
	}
	waiting := false
	defer func() {
		if !waiting {
			s.asks.leave(account)
		}
	}()

	// The service refuses a name that is taken after its person has said yes,
	// which is late to be told.
	keys, err := s.cfg.Keyring.Keys(r.Context(), person)
	if err != nil {
		keysUnavailable(w, r, "list somebody's keys", err)
		return
	}
	for _, k := range keys {
		if k.Name == in.Name {
			keyError(w, http.StatusConflict, "taken", "there is a key of that name already")
			return
		}
	}
	// And it gives nobody more than they hold. Signing in put them in the group
	// that holds it, unless they signed in before there was one, or it failed.
	if err := s.cfg.Tokens.Enrol(r.Context(), person); err != nil {
		keysUnavailable(w, r, "let somebody make a key", err)
		return
	}

	asked, err := s.cfg.Keyring.Ask(r.Context(), token.Asking{
		Name: in.Name, Write: in.Write, Ends: time.Now().AddDate(0, 0, in.Days),
	})
	if no, ok := errors.AsType[*token.NotMade](err); ok {
		keyError(w, http.StatusBadGateway, "refused", no.Words)
		return
	}
	if err != nil {
		keysUnavailable(w, r, "ask for a key", err)
		return
	}
	v := &ask{account: account, person: person, asked: asked, done: make(chan struct{}), over: make(chan struct{})}
	id, err := s.asks.put(v)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not begin")
		return
	}
	waiting = true
	go func() {
		defer s.asks.leave(account)
		s.await(id, v)
	}()

	slog.Info("a key was asked for", "account", account, "name", in.Name, "write", in.Write, "days", in.Days)
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": id, "approve": asked.Approve, "code": asked.Code, "expires": asked.Expires,
	})
}

// await waits for the yes to one ask, and for the key to be shown.
//
// It goes on when the page is gone, because the service does: the code can be
// approved until it lapses, and a key made then is one nobody has seen and
// everybody would take for a leftover. So one that is not shown is ended.
func (s *Server) await(id string, v *ask) {
	// A little past it, so that it is the service that says it has lapsed.
	ctx, cancel := context.WithDeadline(context.Background(), v.asked.Expires.Add(s.asks.collect))
	defer cancel()

	owner := ""
	v.secret, v.err = s.cfg.Keyring.Wait(ctx, v.asked)
	if v.err == nil {
		// Whoever said yes is whose key it is, and only now is there anybody to
		// ask about. A link to approve is a link: it can be sent to somebody.
		var who token.Caller
		for {
			if who, v.err = s.cfg.Tokens.Check(ctx, v.secret); !errors.Is(v.err, token.ErrUnavailable) {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(min(s.asks.collect, time.Second)):
				continue
			}
			break
		}
		owner, v.key = who.Person, who.Key
		if v.err == nil && owner != v.person {
			v.err = errSomebodyElse
		}
		if v.err != nil {
			v.secret = ""
		}
	}
	// Whatever the page does, this one is nobody's to have, and it works until it
	// is ended. So it is ended now and not when the page has asked, which may be
	// never; and before there is an answer, because the answer says whether it was.
	if errors.Is(v.err, errSomebodyElse) && owner != "" {
		v.ended = s.endUnseen(v, owner)
	}
	close(v.done)

	if v.err == nil {
		select {
		case <-v.over:
		case <-time.After(s.asks.collect):
			s.asks.end(id, false)
			<-v.over
		}
		if v.shown {
			return
		}
	} else {
		// The page is told why by asking, and has as long to.
		select {
		case <-v.over:
		case <-time.After(s.asks.collect):
			s.asks.end(id, false)
		}
	}
	if v.ended {
		return
	}
	if owner == "" {
		if !errors.Is(v.err, token.ErrUnavailable) {
			return // there is no key
		}
		// There may be one, and nobody could be asked whose. It is in its
		// person's list, under the name they gave it.
		slog.Warn("could not learn whose key was made, so it was shown to nobody", "account", v.account, "err", v.err)
		return
	}
	s.endUnseen(v, owner)
}

// endUnseen ends a key that was made and shown to nobody, and says whether it
// did. It has time of its own: the ask's may have run out in waiting.
func (s *Server) endUnseen(v *ask, owner string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.cfg.Keyring.End(ctx, owner, v.key); err != nil {
		slog.Warn("a key that was made and shown to nobody could not be ended", "account", v.account, "key", v.key, "err", err)
		return false
	}
	slog.Info("a key that was made and shown to nobody was ended", "account", v.account, "key", v.key)
	return true
}

// handleKeyAsked waits for the yes to one ask and answers the key, once.
//
// A POST, and not a GET: it takes the key away with it.
//
// POST /api/keys/asked/<id>
func (s *Server) handleKeyAsked(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := strings.TrimPrefix(r.URL.Path, "/api/keys/asked/")
	v, ok := s.asks.get(id, userOf(r))
	if !ok {
		keyError(w, http.StatusGone, "lapsed", "this is over; ask for a key again")
		return
	}
	select {
	case <-v.done:
	case <-time.After(s.asks.hold):
		writeJSON(w, http.StatusAccepted, map[string]bool{"waiting": true})
		return
	case <-r.Context().Done():
		return
	}
	// Nobody is there to be shown it. The page may yet come back.
	if r.Context().Err() != nil {
		return
	}
	if !s.asks.end(id, v.err == nil) {
		keyError(w, http.StatusGone, "lapsed", "this is over; ask for a key again")
		return
	}

	no, refused := errors.AsType[*token.NotMade](v.err)
	switch {
	case v.err == nil:
		slog.Info("a key was made", "account", v.account, "key", v.key)
		writeJSON(w, http.StatusOK, map[string]string{"key": v.secret, "id": v.key})
	case errors.Is(v.err, errSomebodyElse) && !v.ended:
		// It still works, and is in the list of whoever approved it. They are who can
		// end it if the second try fails too.
		slog.Warn("a key asked for here was approved by somebody else, and could not be ended yet", "account", v.account, "key", v.key)
		keyError(w, http.StatusForbidden, "somebody-else-not-ended", "it was approved with another company account than this one, and the key could not be ended just now; it will be tried once more, and whoever approved it can end it from their own list of keys if it is still there")
	case errors.Is(v.err, errSomebodyElse):
		slog.Warn("a key asked for here was approved by somebody else, and ended", "account", v.account)
		keyError(w, http.StatusForbidden, "somebody-else", "it was approved with another company account than this one, so the key was ended")
	case errors.Is(v.err, token.ErrDenied):
		keyError(w, http.StatusForbidden, "denied", "it was not approved")
	case errors.Is(v.err, token.ErrLapsed), errors.Is(v.err, context.DeadlineExceeded):
		keyError(w, http.StatusGone, "lapsed", "nobody approved it in time")
	case refused:
		keyError(w, http.StatusBadGateway, "refused", no.Words)
	default:
		keysUnavailable(w, r, "carry a key back", v.err)
	}
}

// handleKeyDrop gives up on one ask. Its approval still works at the service, so
// a key made by it is ended as soon as there is one.
//
// DELETE /api/keys/asked/<id>
func (s *Server) handleKeyDrop(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/keys/asked/")
	if _, ok := s.asks.get(id, userOf(r)); ok {
		s.asks.end(id, false)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminKeyEnd ends one of somebody's keys.
//
// DELETE /api/admin/users/<name>/keys/<id>
func (s *Server) handleAdminKeyEnd(w http.ResponseWriter, r *http.Request) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/admin/users/"), "/")
	key, ok := strings.CutPrefix(rest, "keys/")
	if !ok || name == "" || key == "" {
		writeError(w, http.StatusBadRequest, "expected /api/admin/users/<user>/keys/<key>")
		return
	}
	s.endKey(w, r, name, key)
}
