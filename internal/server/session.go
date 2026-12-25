package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// CookieName is the session cookie.
const CookieName = "darak_session"

// Sessions issues and verifies session cookies.
//
// A cookie is a SIGNED, self-contained token — `base64(user|iat|exp).base64(mac)`,
// where mac is HMAC-SHA256 over `user|iat|exp` with a key shared by every replica.
// There is no server-side session table, so any pod verifies any pod's cookie and
// a restart no longer logs everyone out — which is what lets the web tier run more
// than one pod and roll without dropping people.
//
// What the old in-memory table bought was revocability, and all three uses of it
// are kept without the table. A sign-in is still refused for a disabled account
// (the login gate). "Log everyone else out when I change my password" is an epoch:
// a per-user not-before time bumped on a password change. Signing out is the one
// cookie it was done with written down as ended, for as long as it would
// otherwise have worked. The last two are in one shared record, checked on every
// request (see epochStore), which holds only what was closed: a session nobody
// closed is nowhere but in its cookie.
type Sessions struct {
	ttl    time.Duration
	key    []byte
	epochs *epochStore
}

// NewSessions builds the issuer. An empty key means no shared signing secret was
// configured: a random per-process key is generated, which still works — but only
// for a single replica, and a restart invalidates every cookie (the old
// behaviour). A shared key across replicas is what enables active-active.
//
// epochs is where closing somebody's sessions is recorded; nil keeps that in
// memory, for this process alone (see epochStore).
func NewSessions(ttl time.Duration, key []byte, epochs *epochStore) *Sessions {
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	if len(key) == 0 {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	}
	if epochs == nil {
		epochs = newEpochStore("")
	}
	return &Sessions{ttl: ttl, key: key, epochs: epochs}
}

// newToken returns an unguessable opaque identifier — 256 bits from crypto/rand.
// Used for SSO flow ids and one-off notices (not for sessions, which are signed).
func newToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func (s *Sessions) sign(msg string) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Checkable reports whether a session issued now could be told open from closed.
// It is asked before one is: while it is an error, every session is answered 503
// (see Verify), and so would the new one be, on the first click after a page that
// said the person was in.
func (s *Sessions) Checkable() error { return s.epochs.readable() }

// Create issues a signed token for user.
//
// The account name has no '|' (it matches firstname.lastname), so it is safe as a
// field separator; the whole message is base64'd in the token regardless.
func (s *Sessions) Create(user string) (string, error) {
	now := time.Now()
	// Milliseconds, not seconds: sub-second precision keeps the epoch comparison
	// meaningful and does not round a short TTL to zero. exp is what bounds a
	// leaked token, iat is what a password change invalidates against.
	msg := user + "|" + strconv.FormatInt(now.UnixMilli(), 10) + "|" + strconv.FormatInt(now.Add(s.ttl).UnixMilli(), 10)
	return base64.RawURLEncoding.EncodeToString([]byte(msg)) + "." + s.sign(msg), nil
}

var (
	// errNoSession is a token that is not anybody's session: it was never one,
	// has expired, was signed out of, or was closed.
	errNoSession = errors.New("not a session")
	// errCannotTell is a token that was issued here and has not expired, while
	// the record that would say whether it was closed cannot be read.
	errCannotTell = errors.New("cannot tell whether the session was closed")
)

// session is what a token says, once its signature and expiry have been checked.
type session struct {
	user     string
	iat, exp int64 // unix milliseconds
	// id names this one cookie in the record of ended ones. It is a hash of the
	// MAC: the record is no place for any part of a token, and the MAC is the part
	// that has one spelling. Base64 can be written in several ways that decode to
	// the same message, and a copy of an ended token must not work for having been
	// respelled.
	id string
}

// Verify verifies a token and returns the user it belongs to. It rejects a bad
// signature, an expired token, one that was signed out of, and one issued before
// the user's session epoch (a password change), so a caller can trust the
// returned name as the session's.
//
// It has two ways to say no. errNoSession is final, and the cookie may as well
// be deleted. errCannotTell is not: "it was not closed" would be a guess that
// re-opens closed sessions, so the token must not be served, but it may be a
// perfectly good one, so it must not be taken away either. The record is asked
// last, which is why a forged or expired token is never the second.
func (s *Sessions) Verify(token string) (string, error) {
	c, err := s.verify(token)
	return c.user, err
}

func (s *Sessions) verify(token string) (session, error) {
	c, ok := s.read(token)
	if !ok {
		return session{}, errNoSession
	}
	closed, err := s.epochs.closed(c)
	if err != nil {
		return session{}, errCannotTell // why is in the log, once, from the store
	}
	if closed {
		return session{}, errNoSession
	}
	return c, nil
}

// read is as much of verifying a token as the token itself can answer: that it
// was issued here and has not expired. Whether it was closed is not asked.
func (s *Sessions) read(token string) (session, bool) {
	enc, gotMAC, ok := strings.Cut(token, ".")
	if !ok {
		return session{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return session{}, false
	}
	msg := string(raw)
	// Constant-time compare: a timing side channel on a MAC check is how a forged
	// token gets brute-forced one byte at a time.
	if subtle.ConstantTimeCompare([]byte(gotMAC), []byte(s.sign(msg))) != 1 {
		return session{}, false
	}
	user, rest, ok := strings.Cut(msg, "|")
	if !ok {
		return session{}, false
	}
	iatStr, expStr, ok := strings.Cut(rest, "|")
	if !ok {
		return session{}, false
	}
	iat, err1 := strconv.ParseInt(iatStr, 10, 64)
	exp, err2 := strconv.ParseInt(expStr, 10, 64)
	if err1 != nil || err2 != nil {
		return session{}, false
	}
	if time.Now().UnixMilli() >= exp {
		return session{}, false
	}
	id := sha256.Sum256([]byte(gotMAC))
	return session{user: user, iat: iat, exp: exp, id: base64.RawURLEncoding.EncodeToString(id[:])}, true
}

// Lookup is Verify for a caller to whom why not is all the same.
func (s *Sessions) Lookup(token string) (string, bool) {
	user, err := s.Verify(token)
	return user, err == nil
}

// Delete ends the session token is the cookie of, on every replica: a copy of it
// is refused from here on. The account's other sessions go on, except where the
// record of ended ones is full (see epochStore.end).
//
// A token that is nobody's session, or no longer one, has nothing to end. That is
// not an error, and leaves nothing in the record: anybody can send one, and only
// somebody who signed in may add to it.
//
// An error means the session was not ended, or that nobody can say whether it
// was. The caller has to pass that on, because a person who signs out of a shared
// machine walks away from it.
func (s *Sessions) Delete(token string) error {
	c, err := s.verify(token)
	if errors.Is(err, errNoSession) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.epochs.end(c, time.Now())
}

// DeleteOthers closes every OTHER session of user by bumping their session epoch
// to now, so every cookie issued earlier stops verifying. The caller keeps their
// own session because the handler re-issues their cookie with a fresh iat after
// this returns. The count the old table could give is not knowable without one,
// so it reports whether they were closed, not how many there were.
//
// An error means none were: every one of them goes on working until it expires.
// Whoever asked has to be told, because they asked in order to shut somebody out.
func (s *Sessions) DeleteOthers(user, keep string) error {
	return s.epochs.bump(user, time.Now())
}

// sessionUnknown answers a request whose session cannot be judged right now
// (errCannotTell), and a sign-in that would only lead to such requests. It leaves
// the cookie alone: deleting it would sign out for
// good everybody who asked for something while the record could not be read. No
// code, because the page's own words for a 503 are about exactly this. Nothing
// is logged either; the store has said it once, and this is every request.
func sessionUnknown(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "cannot check the session right now; try again shortly")
}

// sessionsStillOpen answers an operation that was carried out, did says which,
// but could not close the account's sessions afterwards.
//
// A 5xx although something was done: an administrator who is told it worked stops
// there, and the account goes on being used through the cookies it has. Every
// operation that answers this can be repeated, and repeating it is the retry. The
// code is for the page, which without one puts its own words to a 503.
func sessionsStillOpen(w http.ResponseWriter, did string) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": did + " 그러나 이 계정으로 이미 열려 있던 웹 세션은 닫지 못했습니다. 다시 시도해 주세요.",
		"code":  "sessions-open",
	})
}

// signOutNotDone answers a sign-out that took the cookie out of the browser and
// could not end the session it was the cookie of.
//
// There is no trying again: the browser no longer has the cookie to send. So it
// says what is left, which only matters if somebody has a copy. With a code for
// the same reason as sessionsStillOpen.
func signOutNotDone(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "이 브라우저에서는 로그아웃했지만 서버에서 세션을 닫지 못했습니다. 쿠키가 복사된 적이 있다면 만료될 때까지 통합니다. 관리자에게 알려주세요.",
		"code":  "sign-out-not-recorded",
	})
}

// Sweep and Len exist for the old table's callers. No session is held here to
// sweep or count, and the record of ended ones sweeps itself, so both are no-ops
// now.
func (s *Sessions) Sweep()   {}
func (s *Sessions) Len() int { return 0 }

// setCookie writes the session cookie.
//
// HttpOnly keeps the token away from any script on the page, which matters
// because file names and content are rendered from user-supplied data. SameSite
// keeps the cookie off a form another site posts. A page on a host beside this
// one is the same site and its requests do carry it, so changes are also checked
// for the origin that asked (sameOrigin). Secure is left to the caller: forcing
// it would make the thing unusable over plain HTTP on a developer's machine, and
// quietly not setting it in production is worse than requiring the decision.
func setCookie(w http.ResponseWriter, token string, ttl time.Duration, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// contextWithUser attaches the authenticated user to a request context.
func contextWithUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, userKey, user)
}
