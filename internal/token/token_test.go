package token

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/sso"
)

const alice = "01020304-0506-0708-090a-0b0c0d0e0f10"

// service is the identity service as far as this package asks it: one key, and
// a group.
type service struct {
	*httptest.Server
	key   []string // what the key was narrowed to
	holds []string // what its person holds
	add   http.HandlerFunc
	asked atomic.Int32
	// holder is what the service says of a person, as it writes it.
	holder string
}

func newService(t *testing.T) *service {
	t.Helper()
	s := &service{key: []string{Read, Write}, holds: []string{Read, Write}, holder: `{"tenant":{}}`}
	say := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux := http.NewServeMux()
	mux.HandleFunc("POST /payday.TokenService/Introspect", func(w http.ResponseWriter, r *http.Request) {
		s.asked.Add(1)
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"rt_good"`) {
			w.WriteHeader(http.StatusNotFound)
			say(w, map[string]string{"code": "not_found", "message": "no such token"})
			return
		}
		say(w, map[string]any{
			"id": "AQIDBAUGBwgJCgsMDQ4PEA==", "credentialId": "EA8ODQwLCgkIBwYFBAMCAQ==",
			"grant": map[string]any{"anyTenant": true, "anySet": true, "actions": s.key},
		})
	})
	mux.HandleFunc("POST /roster.HolderService/Reaches", func(w http.ResponseWriter, r *http.Request) {
		say(w, map[string]any{"everywhere": s.holds})
	})
	mux.HandleFunc("POST /roster.HolderService/Get", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, s.holder) })
	mux.HandleFunc("POST /roster.GroupMembershipService/Add", func(w http.ResponseWriter, r *http.Request) { s.add(w, r) })
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *service) checker(t *testing.T, group string) *Checker {
	t.Helper()
	c, err := New(Config{Roster: s.URL + "/", Key: "rk_ours", Tenant: "acme", Group: group})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// apps is a checker that takes apps' tokens too.
func (s *service) apps(t *testing.T, i Issuer) *Checker {
	t.Helper()
	c, err := New(Config{Roster: s.URL, Key: "rk_ours", Tenant: "acme", Issuer: i, Audience: "https://nas.example/api"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAKeyDoesWhatItAndItsPersonBothMay(t *testing.T) {
	for name, tc := range map[string]struct {
		key, holds  []string
		read, write bool
	}{
		"both":                             {[]string{Read, Write}, []string{Read, Write}, true, true},
		"a key for reading":                {[]string{Read}, []string{Read, Write}, true, false},
		"their right to write taken away":  {[]string{Read, Write}, []string{Read}, true, false},
		"somebody who holds nothing here":  {[]string{Read, Write}, nil, false, false},
		"a key for something else of ours": {[]string{"/darak.Other/Read"}, []string{"/darak.*/*"}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(t)
			s.key, s.holds = tc.key, tc.holds
			got, err := s.checker(t, "").Check(t.Context(), "rt_good")
			if err != nil {
				t.Fatal(err)
			}
			if got.Read != tc.read || got.Write != tc.write {
				t.Errorf("read=%v write=%v; want %v %v", got.Read, got.Write, tc.read, tc.write)
			}
			if got.Person != alice || got.Key != "100f0e0d-0c0b-0a09-0807-060504030201" {
				t.Errorf("caller = %+v", got)
			}
		})
	}
}

// A bad key and a service that cannot be asked are told apart here, because
// above this they are a 401 and a 503 and only one of them is the caller's
// doing.
func TestABadKeyIsNotAServiceThatIsDown(t *testing.T) {
	s := newService(t)
	c := s.checker(t, "")
	for _, key := range []string{"rt_other", "", "a password", "rk_ours"} {
		if _, err := c.Check(t.Context(), key); !errors.Is(err, ErrRefused) || errors.Is(err, ErrUnavailable) {
			t.Errorf("Check(%q) = %v; want ErrRefused", key, err)
		}
	}
	s.Close()
	if _, err := s.checker(t, "").Check(t.Context(), "rt_good"); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrRefused) {
		t.Errorf("a service that is down = %v; want ErrUnavailable", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.checker(t, "").Check(ctx, "rt_good"); !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		t.Errorf("a request that ended = %v; want its own end", err)
	}
}

func TestNewRefusesHalfAConfiguration(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no key":     {Roster: "http://roster", Tenant: "acme"},
		"no tenant":  {Roster: "http://roster", Key: "rk_x"},
		"no service": {Key: "rk_x", Tenant: "acme"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEnrolPutsSomebodyInOurGroup(t *testing.T) {
	s := newService(t)
	var got struct {
		Holder struct{ Id []byte }
		Group  struct {
			Slug struct {
				Alias  string
				Tenant struct{ Alias string }
			}
		}
	}
	status := http.StatusOK
	s.add = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rk_ours" || r.Header.Get("roster-at") != "@acme" {
			t.Errorf("asked as %q at %q", r.Header.Get("Authorization"), r.Header.Get("roster-at"))
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, map[int]string{
			http.StatusOK:        `{}`,
			http.StatusConflict:  `{"code":"already_exists","message":"GroupMembership already exists"}`,
			http.StatusForbidden: `{"code":"permission_denied","message":"no role of yours allows that"}`,
		}[status])
	}
	c := s.checker(t, "nas-people")
	if err := c.Enrol(t.Context(), alice); err != nil {
		t.Fatal(err)
	}
	if len(got.Holder.Id) != 16 || got.Holder.Id[0] != 1 || got.Holder.Id[15] != 16 ||
		got.Group.Slug.Alias != "nas-people" || got.Group.Slug.Tenant.Alias != "acme" {
		t.Errorf("asked for %+v", got)
	}

	status = http.StatusConflict
	if err := c.Enrol(t.Context(), alice); err != nil {
		t.Errorf("somebody already in it: %v", err)
	}
	status = http.StatusForbidden
	if err := c.Enrol(t.Context(), alice); err == nil || !strings.Contains(err.Error(), "no role of yours") {
		t.Errorf("refused = %v; want it said", err)
	}
	if err := c.Enrol(t.Context(), "not a person"); err == nil {
		t.Error("enrolled nobody")
	}
}

func TestEnrolIsNothingWithoutAGroup(t *testing.T) {
	s := newService(t)
	s.add = func(http.ResponseWriter, *http.Request) { t.Error("asked anyway") }
	if err := s.checker(t, "").Enrol(t.Context(), alice); err != nil {
		t.Error(err)
	}
}

// Our own key is on the request, and a redirect names where it goes next.
func TestEnrolFollowsNoRedirect(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("our key was sent on") }))
	defer elsewhere.Close()
	s := newService(t)
	s.add = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	}
	if err := s.checker(t, "nas-people").Enrol(t.Context(), alice); err == nil {
		t.Error("a redirect was an answer")
	}
}

// issued is the issuer, which has already looked at the token.
type issued struct {
	v     sso.Access
	err   error
	asked []string
}

func (i *issued) Access(_ context.Context, raw, audience string) (*sso.Access, error) {
	i.asked = append(i.asked, audience+" "+raw)
	if i.err != nil {
		return nil, i.err
	}
	return &i.v, nil
}

const jwtLike = "eyJhbGciOiJSUzI1NiJ9.e30.c2ln"

func TestAnAppDoesWhatItsTokenAndItsPersonBothMay(t *testing.T) {
	now := time.Now()
	for name, tt := range map[string]struct {
		scopes, holds []string
		read, write   bool
	}{
		"both":                            {[]string{"openid", ScopeRead, ScopeWrite}, []string{Read, Write}, true, true},
		"an app let only read":            {[]string{ScopeRead}, []string{Read, Write}, true, false},
		"a person who may only read":      {[]string{ScopeRead, ScopeWrite}, []string{Read}, true, false},
		"an app that asked for neither":   {[]string{"openid"}, []string{Read, Write}, false, false},
		"a person who holds nothing here": {[]string{ScopeRead, ScopeWrite}, nil, false, false},
	} {
		s := newService(t)
		s.holds = tt.holds
		i := &issued{v: sso.Access{Subject: alice, Client: "reports", Scopes: tt.scopes, Issued: now}}
		got, err := s.apps(t, i).Check(t.Context(), jwtLike)
		if err != nil || got != (Caller{Person: alice, App: "reports", Read: tt.read, Write: tt.write}) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
		if !slices.Equal(i.asked, []string{"https://nas.example/api " + jwtLike}) {
			t.Errorf("%s: asked %q", name, i.asked)
		}
	}
}

// The signature is of a moment ago. What has happened since is asked.
func TestAnAppsTokenIsNotBelievedPastItsPerson(t *testing.T) {
	now := time.Now()
	good := sso.Access{Subject: alice, Client: "reports", Scopes: []string{ScopeRead}, Issued: now}
	for name, tt := range map[string]struct {
		holder string
		v      sso.Access
		err    error
		want   error
	}{
		"suspended":                   {`{"tenant":{},"dateDisabled":"2026-12-19T00:00:00Z"}`, good, nil, ErrRefused},
		"signed out everywhere since": {`{"tenant":{},"dateInvalidated":"` + now.Add(time.Minute).UTC().Format(time.RFC3339) + `"}`, good, nil, ErrRefused},
		"an app as itself":            {`{"tenant":{}}`, sso.Access{Subject: "reports", Client: "reports", Issued: now}, nil, ErrRefused},
		"the issuer says no":          {`{"tenant":{}}`, good, sso.ErrRejected, ErrRefused},
		"the issuer is down":          {`{"tenant":{}}`, good, sso.ErrUnavailable, ErrUnavailable},
	} {
		s := newService(t)
		s.holder = tt.holder
		if got, err := s.apps(t, &issued{v: tt.v, err: tt.err}).Check(t.Context(), jwtLike); !errors.Is(err, tt.want) || errors.Is(err, ErrRefused) == errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// Why something was refused is for the log, and what a token says is not. An issuer
// may well write an address as its `sub`, and the service is not asked about one.
func TestASubjectThatIsNoIdentifierIsNotQuoted(t *testing.T) {
	for _, sub := range []string{"alice@example.com", "reports", strings.ReplaceAll(alice, "-", "")} {
		s := newService(t)
		s.holder = `{"tenant":{}}`
		v := sso.Access{Subject: sub, Client: "reports", Scopes: []string{ScopeRead}, Issued: time.Now()}
		_, err := s.apps(t, &issued{v: v}).Check(t.Context(), jwtLike)
		if !errors.Is(err, ErrRefused) || strings.Contains(err.Error(), sub) {
			t.Errorf("%q: %v", sub, err)
		}
	}
}

// What is neither goes to nobody: it is as likely as not a password.
func TestWhatIsNeitherIsHandedToNobody(t *testing.T) {
	s := newService(t)
	i := &issued{}
	c := s.apps(t, i)
	for _, v := range []string{"", "correct horse", "rk_ours", "eyes.wide", "a.b.c", "Bearer rt_good"} {
		if _, err := c.Check(t.Context(), v); !errors.Is(err, ErrRefused) {
			t.Errorf("%q = %v", v, err)
		}
	}
	if s.asked.Load() != 0 || len(i.asked) != 0 {
		t.Errorf("the service was asked %d times, the issuer about %q", s.asked.Load(), i.asked)
	}
	// And where no app's are taken, one is no different.
	if _, err := s.checker(t, "").Check(t.Context(), jwtLike); !errors.Is(err, ErrRefused) || s.asked.Load() != 0 {
		t.Errorf("an app's token, where none are taken = %v", err)
	}
	for _, v := range []Config{{Audience: "https://nas.example/api"}, {Issuer: i}, {Issuer: i, Audience: "urn:example:api:nas"}} {
		v.Roster, v.Key, v.Tenant = "http://roster", "rk_x", "acme"
		if _, err := New(v); err == nil {
			t.Errorf("accepted %+v", v)
		}
	}
}
