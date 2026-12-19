package token

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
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
}

func newService(t *testing.T) *service {
	t.Helper()
	s := &service{key: []string{Read, Write}, holds: []string{Read, Write}}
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
