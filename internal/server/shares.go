package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/lesomnus/darak/internal/share"
)

// unlockKey is what authenticates the cookie that says "this browser already gave
// the password", from the key the session cookies are signed with.
//
// It has to be the same on every replica, because the answer to the right
// password is a redirect, and the replica it is followed to would otherwise ask
// again. The session key is already shared for the same reason, so there is
// nothing more to deploy. It is derived and not used as it is, so that a cookie
// of one kind is never the other: the label is not something a session's
// signature is ever made of (a session's message has two '|' in it), and the
// result says nothing about the key it came from.
//
// With no shared key it is this server's own, as the sessions' is, and a restart
// asks for the password again.
func unlockKey(cookieKey []byte) []byte {
	if len(cookieKey) == 0 {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			panic("server: no entropy for the unlock key: " + err.Error())
		}
		return b
	}
	m := hmac.New(sha256.New, cookieKey)
	m.Write([]byte("darak share unlock v1"))
	return m.Sum(nil)
}

func unlockCookieName(token string) string {
	// The token is base64url, which is already a legal cookie name.
	return "darak_unlock_" + token
}

// unlockValue proves the password was given for this token.
//
// It has to be unforgeable, not merely present: whoever holds the link already
// has the token, so a cookie they could set themselves would make the password
// decorative.
func (s *Server) unlockValue(token string) string {
	m := hmac.New(sha256.New, s.unlockKey)
	m.Write([]byte(token))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) hasUnlock(r *http.Request, token string) bool {
	c, err := r.Cookie(unlockCookieName(token))
	if err != nil {
		return false
	}
	return hmac.Equal([]byte(c.Value), []byte(s.unlockValue(token)))
}

// --- owner-facing API ---

type shareView struct {
	Token     string    `json:"token"`
	URL       string    `json:"url"`
	Path      string    `json:"path"`
	Name      string    `json:"name"`
	Created   time.Time `json:"created"`
	Expires   time.Time `json:"expires"`
	Protected bool      `json:"protected"`
}

func (s *Server) viewOf(r *http.Request, l share.Link) shareView {
	return shareView{
		Token:     l.Token,
		URL:       s.shareURL(r, l.Token),
		Path:      l.Path,
		Name:      path.Base(l.Path),
		Created:   l.Created,
		Expires:   l.Expires,
		Protected: l.Protected(),
	}
}

// shareURL builds the absolute link. It is derived from the request rather than
// configured, so a deployment behind a name this process does not know still
// hands out a URL that works.
//
// X-Forwarded-Proto is how a proxy that ends TLS says so, and it is also a header
// any client can send. So it is read for the one thing it can say, which of the
// two schemes this server is reached by, and any other value is as if it were
// not there. Through several proxies it is a list, and the first is the one the
// browser spoke to.
func (s *Server) shareURL(r *http.Request, token string) string {
	scheme := "https"
	if !s.cfg.SecureCookies && r.TLS == nil {
		scheme = "http"
	}
	first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	switch f := strings.ToLower(strings.TrimSpace(first)); f {
	case "http", "https":
		scheme = f
	}
	return scheme + "://" + r.Host + "/s/" + token
}

func (s *Server) handleShareCreate(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Shares == nil {
		writeError(w, http.StatusNotImplemented, "sharing is not enabled")
		return
	}
	var body struct {
		Path     string `json:"path"`
		Password string `json:"password"`
		TTLHours int    `json:"ttl_hours"`
	}
	if err := decodeSmall(w, r, 1<<16, &body); err != nil {
		writeError(w, http.StatusBadRequest, "malformed request")
		return
	}
	user := userOf(r)

	// Only share something you can actually read, and only a file. Checking by
	// opening it as the user means the kernel answers, exactly as it will on
	// every later fetch — nothing here decides who may share what.
	st, err := s.cfg.FS.Stat(r.Context(), user, body.Path)
	if err != nil {
		writeFSError(w, err)
		return
	}
	if st.Mode&0o170000 == 0o040000 {
		writeError(w, http.StatusBadRequest, "a link can only point at a file")
		return
	}
	f, err := s.cfg.FS.Open(r.Context(), user, body.Path)
	if err != nil {
		writeFSError(w, err)
		return
	}
	f.Close()

	l, err := s.cfg.Shares.Create(user, body.Path, body.Password, time.Duration(body.TTLHours)*time.Hour)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create the link")
		return
	}
	writeJSON(w, http.StatusOK, s.viewOf(r, *l))
}

func (s *Server) handleShareList(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Shares == nil {
		writeJSON(w, http.StatusOK, map[string]any{"links": []shareView{}})
		return
	}
	links := s.cfg.Shares.ListByOwner(userOf(r))
	out := make([]shareView, 0, len(links))
	for _, l := range links {
		out = append(out, s.viewOf(r, l))
	}
	writeJSON(w, http.StatusOK, map[string]any{"links": out})
}

func (s *Server) handleShareRevoke(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Shares == nil {
		writeError(w, http.StatusNotImplemented, "sharing is not enabled")
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/api/shares/")
	if err := s.cfg.Shares.Revoke(userOf(r), token); err != nil {
		// Whether someone else's token exists is not a thing to confirm.
		writeError(w, http.StatusNotFound, "no such link")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- the public side ---

var unlockPage = template.Must(template.New("unlock").Parse(`<!doctype html>
<html lang="en"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Protected file</title>
<style>
 body{font:16px/1.5 system-ui,sans-serif;max-width:22rem;margin:20vh auto;padding:0 1rem;color:#222}
 h1{font-size:1.1rem;margin:0 0 .25rem}
 p{color:#666;margin:0 0 1.25rem}
 input,button{font:inherit;width:100%;box-sizing:border-box;padding:.6rem .7rem;border-radius:6px}
 input{border:1px solid #ccc;margin-bottom:.6rem}
 button{border:0;background:#2a63d0;color:#fff;cursor:pointer}
 .err{color:#b00;margin:0 0 .75rem}
</style></head><body>
<h1>This file is password protected</h1>
<p>{{.Name}}</p>
{{if .Wrong}}<p class="err">That password did not work.</p>{{end}}
<form method="post">
 <input type="password" name="password" placeholder="Password" autofocus required>
 <button type="submit">Open</button>
</form>
</body></html>`))

func (s *Server) handleSharePublic(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Shares == nil {
		http.NotFound(w, r)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/s/")
	if token == "" {
		http.NotFound(w, r)
		return
	}

	password := ""
	if r.Method == http.MethodPost {
		// Bounded like the JSON bodies, and read here because ParseForm would take
		// 10 MB: anybody with a link can post to it.
		form, err := smallBody(w, r, 1<<16)
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(form))
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		password = r.PostFormValue("password")
	}

	// A browser that has given the password already is not guessing at it, and
	// learns nothing from another: any answer here is the same to it.
	var l *share.Link
	var err error
	if r.Method == http.MethodPost && !s.hasUnlock(r, token) {
		var wait time.Duration
		l, wait, err = s.guessShare(r, token, password)
		if wait > 0 {
			n := retryAfter(w, wait)
			http.Error(w, fmt.Sprintf("too many wrong passwords; try again in %d s", n), http.StatusTooManyRequests)
			return
		}
	} else {
		l, err = s.cfg.Shares.Resolve(token, password)
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// Whoever it was has gone.
		return
	case errors.Is(err, share.ErrNotFound):
		// Expired, revoked and never-existed all look the same from here.
		http.NotFound(w, r)
		return
	case errors.Is(err, share.ErrPassword):
		// A browser that already answered gets straight through. Get skips the
		// password check, which is safe only because the cookie is an HMAC only a
		// server with the key can make — see unlockValue.
		if s.hasUnlock(r, token) {
			if l2, err2 := s.cfg.Shares.Get(token); err2 == nil {
				l = l2
				break
			}
		}
		s.renderUnlock(w, r, token, r.Method == http.MethodPost)
		return
	case err != nil:
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}

	if l.Protected() && r.Method == http.MethodPost {
		// The password was right: remember it for this browser so a download
		// manager or a Range request does not have to re-post the form.
		http.SetCookie(w, &http.Cookie{
			Name:     unlockCookieName(token),
			Value:    s.unlockValue(token),
			Path:     "/s/" + token,
			HttpOnly: true,
			Secure:   s.cfg.SecureCookies,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   int(time.Until(l.Expires).Seconds()),
		})
		http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
		return
	}

	s.serveShared(w, r, l)
}

// guessShare is Resolve for somebody who has not given the link's password yet,
// or how long they have to wait before it is looked at.
//
// Only a few are looked at at a time, though looking costs next to nothing: it is
// what makes the count hold. The first look at the wait lets through everything
// sent at once, before any of it has failed, so each is looked at again when its
// turn comes, and what its turn finds is counted before the turn is given up.
func (s *Server) guessShare(r *http.Request, token, password string) (*share.Link, time.Duration, error) {
	if _, err := s.cfg.Shares.Get(token); err != nil {
		// Before the wait, so that a link that is gone looks the same to somebody
		// who was waiting for it as to everybody else.
		return nil, 0, err
	}
	key := attemptKey(token, s.clientAddr(r))
	if wait := s.unlocks.wait(key); wait > 0 {
		return nil, wait, nil
	}
	select {
	case s.guesses <- struct{}{}:
		defer func() { <-s.guesses }()
	case <-r.Context().Done():
		return nil, 0, r.Context().Err() // and not a wrong password
	}
	if wait := s.unlocks.wait(key); wait > 0 {
		return nil, wait, nil
	}
	l, err := s.cfg.Shares.Resolve(token, password)
	switch {
	case err == nil:
		s.unlocks.passed(key)
	case errors.Is(err, share.ErrPassword):
		s.unlocks.failed(key)
	}
	return l, 0, err
}

// renderUnlock asks for the link's password.
//
// It deliberately reveals only the file's name: whoever has the URL already
// knows what they were sent, and the path would say which team or whose home it
// came from.
func (s *Server) renderUnlock(w http.ResponseWriter, r *http.Request, token string, wrong bool) {
	name := "Shared file"
	if l, err := s.cfg.Shares.Get(token); err == nil {
		// Only the base name. Whoever has the URL was sent it, so the name tells
		// them nothing new — but the full path would say which team it came from,
		// or whose home.
		name = path.Base(l.Path)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if wrong {
		w.WriteHeader(http.StatusUnauthorized)
	}
	_ = unlockPage.Execute(w, struct {
		Name  string
		Wrong bool
	}{Name: name, Wrong: wrong})
}

// serveShared streams the file AS ITS OWNER.
//
// This is what keeps the link a narrow exception: nothing on disk was changed to
// create it, and the kernel re-checks on every fetch. If the owner loses access
// — dropped from the team, the file deleted — the link stops working on its own,
// with no bookkeeping to remember to do.
func (s *Server) serveShared(w http.ResponseWriter, r *http.Request, l *share.Link) {
	if _, err := s.cfg.FS.Stat(r.Context(), l.Owner, l.Path); err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := s.cfg.FS.Open(r.Context(), l.Owner, l.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	// Of what was opened, and not of the path as it was a moment before.
	st, err := statOpened(f)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("ETag", etagOf(st))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// A shared link is a URL a stranger may open, so nothing about it should be
	// cached by anything in between.
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+urlEscape(path.Base(l.Path)))
	http.ServeContent(w, r, path.Base(l.Path), time.Unix(st.MtimeSec, int64(st.MtimeNsec)).UTC(), f)
}
