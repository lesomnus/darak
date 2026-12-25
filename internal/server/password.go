package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/lesomnus/darak/internal/auth"
)

// Changing your own password.
//
// There is one password per person and it lives in Samba's tdbsam, so this
// changes the SMB password at the same time — they are not two things
// (nas-design.md ADR-2). Nothing here stores or hashes anything: the old one is
// checked by asking ntlm_auth, and the new one is handed to smbpasswd. This
// server keeps no copy of either.
//
// Why the current password is required even though the caller already holds a
// session: a session is a bearer token that lasts twelve hours, and one that
// leaks would otherwise be enough to take the account away from the person who
// owns it. Proving knowledge of the current password is what makes the change
// an act of the account holder rather than of whoever has the cookie.
//
// Which makes this a second place to guess at it, for exactly that somebody. So a
// guess here is a guess on signing in: the same count, for the account and the
// address it comes from, and the same few looked at at once (guessPassword).
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Passwords == nil {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	user := userOf(r)

	// Checked before the current password is verified, so somebody who mistypes
	// a too-short new password is told that immediately rather than after a
	// round trip to the credential store.
	if err := auth.CheckPassword(body.New); err != nil {
		writeError(w, http.StatusBadRequest, passwordRuleText(err))
		return
	}
	if body.New == body.Current {
		writeError(w, http.StatusBadRequest, "지금 쓰는 비밀번호와 같습니다.")
		return
	}

	key := attemptKey(user, s.clientAddr(r))
	if wait := s.signins.wait(key); wait > 0 {
		passwordMustWait(w, wait)
		return
	}
	ok, wait, err := s.guessPassword(r.Context(), key, user, body.Current)
	switch {
	case err != nil:
		// The store could not be asked. Reporting that as a wrong password would
		// send somebody hunting for a password they have not forgotten.
		passwordError(w, http.StatusServiceUnavailable, "password-unchecked", "지금 비밀번호를 확인할 수 없습니다. 잠시 후 다시 시도해 주세요.")
		return
	case wait > 0:
		passwordMustWait(w, wait)
		return
	case !ok:
		// Deliberately the same shape as a failed login. A disabled account also
		// lands here, because ntlm_auth refuses it — which is correct: somebody
		// who may not sign in may not set a new password either.
		slog.Warn("password change refused: current password did not verify", "user", user)
		passwordError(w, http.StatusUnauthorized, "wrong-password", "지금 쓰는 비밀번호가 맞지 않습니다.")
		return
	}

	if err := s.cfg.Passwords.Set(r.Context(), user, body.New); err != nil {
		if errors.Is(err, auth.ErrWeakPassword) {
			writeError(w, http.StatusBadRequest, passwordRuleText(err))
			return
		}
		slog.Error("could not change a password", "user", user, "err", err)
		passwordError(w, http.StatusServiceUnavailable, "password-not-changed", "비밀번호를 바꾸지 못했습니다. 관리자에게 알려주세요.")
		return
	}

	// Every other session of this person is closed. Somebody changing their
	// password because they think it was learned expects exactly that, and it is
	// the only lever they have: SMB holds no session to close, so a client that
	// wants back in has to present the new password anyway.
	//
	// The bump also invalidates the caller's OWN cookie (issued before now), so
	// re-issue it here to keep them signed in on the page they changed it from.
	// A signed cookie holds no server-side count, so the answer is whether other
	// sessions were closed, not how many.
	//
	// Not closing them does not undo the change, so it is not a failure of this
	// request — but it is said, because the sessions somebody changed their
	// password to be rid of are still there.
	closeErr := s.sessions.DeleteOthers(user, "")
	if closeErr != nil {
		slog.Error("a password was changed but the account's other sessions could not be closed", "user", user, "err", closeErr)
	}
	if tok, err := s.sessions.Create(user); err == nil {
		setCookie(w, tok, s.cfg.SessionTTL, s.cfg.SecureCookies)
	}

	slog.Info("password changed", "user", user)
	writeJSON(w, http.StatusOK, map[string]any{"sessions_closed": closeErr == nil})
}

// passwordError answers about a password where the status would be taken for
// something else. Without a code the page puts its own words to a status, and to
// a 401 or a 503 they are about the session: that nobody is signed in, or that
// nobody can tell. With one it shows this sentence.
func passwordError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// passwordMustWait answers a change that came too early. Not in the words of a
// sign-in, which is not what somebody at this form was doing, and they may have
// got none wrong here: a failure to sign in counts too.
func passwordMustWait(w http.ResponseWriter, wait time.Duration) {
	mustWait(w, wait, "비밀번호를 여러 번 틀렸습니다.")
}

// handleMyInitialPassword shows the CALLER their own seed-derived initial
// password — but only while it is still the initial one.
//
// It is the self-service twin of the admin reveal (handleAdminInitialPassword):
// an SSO user who signed in on the web but never had their SMB password can get
// it without an operator. The value is verified against the credential store
// first for the same reason the admin path verifies it — usersync recomputes the
// initial value forever with no idea whether the person has changed theirs, so a
// still-initial check is what keeps the answer either true or absent. Someone who
// HAS changed theirs is told there is nothing to show: tdbsam holds an NT hash it
// never gives back, and a chosen password is never disclosed. The exposure is
// bounded to a credential the user was already handed once and left unchanged —
// changing it is the button right next to this one.
func (s *Server) handleMyInitialPassword(w http.ResponseWriter, r *http.Request) {
	// InitialPassword lives on the Admin surface (seed + usersync); without it
	// there is nothing to derive from, so the route is absent rather than empty.
	if s.cfg.Admin == nil {
		http.NotFound(w, r)
		return
	}
	// Before it is worked out, which starts processes as checking it does.
	done, ok := turn(r.Context(), s.reveals)
	if !ok {
		return
	}
	defer done()

	user := userOf(r)
	password, err := s.cfg.Admin.InitialPassword(r.Context(), user)
	if err != nil {
		initialUnknown(r.Context(), user, err)
		passwordError(w, http.StatusServiceUnavailable, "initial-password-unknown", "초기 비밀번호를 계산할 수 없습니다. 관리자에게 알려주세요.")
		return
	}
	ok, err = s.cfg.Auth.Authenticate(r.Context(), user, password)
	if err != nil {
		passwordUnchecked(r.Context(), user, err)
		passwordError(w, http.StatusServiceUnavailable, "password-unchecked", "지금 확인할 수 없습니다. 잠시 후 다시 시도해 주세요.")
		return
	}
	// Disclosure of a credential — logged, like the admin reveal, since it hands
	// over a way in rather than changing one.
	slog.Info("initial password self-revealed", "user", user, "still_initial", ok)
	// A credential must not sit in a proxy or a browser cache.
	w.Header().Set("Cache-Control", "no-store")
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"still_initial": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"still_initial": true, "password": password})
}

// initialUnknown says in the log why an initial password could not be worked out.
// The answer does not: what a failed usersync wrote names files on this machine,
// and whoever asked can do nothing about any of them. The error has the command
// and what it wrote to stderr, and not its output, which is where the password
// would be (run.Exec).
func initialUnknown(ctx context.Context, user string, err error) {
	if !left(ctx, err) {
		slog.Error("an initial password could not be worked out", "user", user, "err", err)
	}
}

// passwordRuleText turns a rule into something worth reading.
//
// The rules are few enough to state in full, which is better than a rejection
// that leaves somebody guessing which of several unstated policies they hit.
func passwordRuleText(err error) string {
	switch {
	case errors.Is(err, auth.ErrWeakPassword):
		return "비밀번호는 " + strconv.Itoa(auth.MinPasswordLength) + "자 이상이어야 하고, 줄바꿈을 넣을 수 없습니다."
	default:
		return "이 비밀번호는 쓸 수 없습니다."
	}
}
