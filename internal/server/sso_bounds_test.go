package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lesomnus/darak/internal/sso"
)

// ssoNotice is what the page is told about a notice, by the redirect to it.
func ssoNotice(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	loc, err := w.Result().Location()
	if err != nil {
		t.Fatal(err)
	}
	return loc.Query().Get("sso")
}

func ssoReads(s *Server, id string) bool {
	w := httptest.NewRecorder()
	s.handleSSONotice(w, httptest.NewRequest(http.MethodGet, "/api/sso/notice?id="+id, nil))
	return w.Body.String() != "{\"kind\":\"\"}\n"
}

// A callback with no cookie is enough to leave a notice, and anybody can send
// one. The ones let go are the oldest: the newest is about to be read.
func TestNoticesAreBoundedAndTheNewestAreKept(t *testing.T) {
	const most, over = 4096, 10
	s := ssoServer(t, nil, nil)
	s.cfg.SSO = &sso.Provider{}
	var ids []string
	for range most + over {
		w := httptest.NewRecorder()
		s.handleSSOCallback(w, httptest.NewRequest(http.MethodGet, "/api/sso/callback", nil))
		ids = append(ids, ssoNotice(t, w))
	}
	kept := 0
	for i, id := range ids {
		ok := ssoReads(s, id)
		if ok {
			kept++
		}
		if ok != (i >= over) {
			t.Errorf("number %d of %d: kept = %v", i, len(ids), ok)
		}
	}
	if kept != most {
		t.Errorf("%d were kept; want %d", kept, most)
	}
}

// A notice is for the page the browser is on its way to, not for whoever finds
// the address later.
func TestAnExpiredNoticeIsNotShown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := ssoServer(t, nil, nil)
		s.cfg.SSO = &sso.Provider{}
		leave := func() string {
			w := httptest.NewRecorder()
			s.notice(w, httptest.NewRequest(http.MethodGet, "/api/sso/callback", nil), notice{Kind: "error", Message: "x"})
			return ssoNotice(t, w)
		}
		old := leave()
		time.Sleep(noticeTTL / 2)
		young := leave()
		time.Sleep(noticeTTL/2 + time.Second)
		if ssoReads(s, old) {
			t.Error("a notice was shown after its time")
		}
		s.SweepSSO()
		if !ssoReads(s, young) {
			t.Error("one that still had time was swept away")
		}
	})
}

// A sign-in nobody could be sent off to has no callback to come: the browser was
// never given its id.
func TestASignInThatCouldNotBeginLeavesNothing(t *testing.T) {
	idp := httptest.NewServer(http.NotFoundHandler())
	defer idp.Close()
	provider, err := sso.New(sso.Config{
		Issuer: idp.URL, ClientID: "darak", RedirectURL: "https://darak.example/api/sso/callback", Domains: []string{"example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := ssoServer(t, nil, nil)
	s.cfg.SSO = provider

	w := httptest.NewRecorder()
	s.handleSSOLogin(w, httptest.NewRequest(http.MethodGet, "/api/sso/login", nil))
	if !ssoReads(s, ssoNotice(t, w)) {
		t.Error("the person was not told why")
	}
	if n := s.flows.Len(); n != 0 {
		t.Errorf("%d sign-ins are kept; want none", n)
	}
}
