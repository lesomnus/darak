package server

import (
	"fmt"
	"net/http"
	"strings"
)

// newOrigins is the check sameOrigin makes, with what a deployment trusts besides
// this server's own pages. One that is not an origin is an error, since it would
// match nothing and be found out by somebody whose every change is refused.
func newOrigins(trusted []string) (*http.CrossOriginProtection, error) {
	c := http.NewCrossOriginProtection()
	for _, v := range trusted {
		if err := c.AddTrustedOrigin(v); err != nil {
			return nil, fmt.Errorf("server: a trusted origin: %w", err)
		}
	}
	c.SetDenyHandler(http.HandlerFunc(refuseOrigin))
	return c, nil
}

// sameOrigin refuses a change that a page of another origin had a browser ask for.
//
// A browser puts the session's cookie on a request whoever's page made it.
// SameSite=Lax holds it back from other sites, and a site is a whole domain: a
// page on any host beside this one, such as a wiki anybody may write in, could
// have made a share or changed a team as whoever was reading it. What a browser
// says of where a request came from (Sec-Fetch-Site, or Origin against Host in
// one too old for that) tells those apart. A request that says neither is not
// from a browser that would, and passes. Reading always passes: it changes
// nothing, and links here are followed from anywhere.
//
// It is around every route rather than in authed, because signing in, signing
// out and a share's form are changes too and none of them is behind that. A
// visitor's changes are covered for the network they come from: the browser of
// somebody inside it reaches this server where the page it is showing does not.
//
// A request that its key answers is let through (see keyAnswers).
func (s *Server) sameOrigin(next http.Handler) http.Handler {
	checked := s.origins.Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.keyAnswers(r) {
			next.ServeHTTP(w, r)
			return
		}
		checked.ServeHTTP(w, r)
	})
}

// keyAnswers reports whether a request is answered by the key it carries, or for
// the lack of one, and by no cookie.
//
// No page can have a browser add a key, so such a request was made by whoever
// holds it. It is not enough that there is an Authorization header: whatever a
// route does not take for a key it passes over for the cookie, and a header with
// anything in it would then be the way round the check. So this asks what the
// routes ask. `presented` is what keyed, authed and authedOrAnon go by, and
// where it finds a key none of them looks at the cookie, whether the key works
// or not. The routes named here do not ask about a key at all.
//
// /dav/ never looks at the cookie either. A browser that was once given a key
// there may send it again by itself, but every change there is by a method that a
// browser has to be allowed to send from another origin, and nothing here does.
func (s *Server) keyAnswers(r *http.Request) bool {
	p := r.URL.Path
	switch {
	case p == "/dav" || strings.HasPrefix(p, "/dav/"):
		return true
	case p == "/api/login", p == "/api/logout", strings.HasPrefix(p, "/s/"):
		return false
	}
	_, ok := s.presented(r)
	return ok
}

// refuseOrigin says so as the route would have said anything else: a share's
// address is opened by people and answers in plain text.
func refuseOrigin(w http.ResponseWriter, r *http.Request) {
	const msg = "a page on another site asked for this, so it was not done"
	if strings.HasPrefix(r.URL.Path, "/s/") {
		http.Error(w, msg, http.StatusForbidden)
		return
	}
	// With a code, because what the page says of a 403 is about somebody's folder.
	keyError(w, http.StatusForbidden, "cross-origin", msg)
}
