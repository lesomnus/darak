package token

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	keyOne = "11111111-1111-1111-1111-111111111111"
	keyTwo = "22222222-2222-2222-2222-222222222222"
	bob    = "0a0a0a0a-0a0a-0a0a-0a0a-0a0a0a0a0a0a"
)

func b64(t *testing.T, id string) string {
	t.Helper()
	b, err := parseID(id)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// ledger is the service's list of keys and its account app, as one server.
type ledger struct {
	*httptest.Server
	list   func(w http.ResponseWriter, ask map[string]any)
	erased []string
	begun  map[string]any
	begin  http.HandlerFunc
	poll   http.HandlerFunc
}

func newLedger(t *testing.T) (*ledger, *Checker) {
	t.Helper()
	l := &ledger{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /roster.ApiKeyService/List", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rk_ours" || r.Header.Get("roster-at") != "@acme" {
			t.Errorf("asked as %q at %q", r.Header.Get("Authorization"), r.Header.Get("roster-at"))
		}
		var ask map[string]any
		_ = json.NewDecoder(r.Body).Decode(&ask)
		l.list(w, ask)
	})
	mux.HandleFunc("POST /roster.ApiKeyService/Erase", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ ID []byte }
		_ = json.NewDecoder(r.Body).Decode(&in)
		l.erased = append(l.erased, formatID(in.ID))
		_, _ = io.WriteString(w, `{"erased":true}`)
	})
	mux.HandleFunc("POST /device/begin", func(w http.ResponseWriter, r *http.Request) {
		// Anybody's to ask, and not for our key to be shown to.
		if r.Header.Get("Authorization") != "" {
			t.Error("our own key went to the account app")
		}
		_ = json.NewDecoder(r.Body).Decode(&l.begun)
		l.begin(w, r)
	})
	mux.HandleFunc("POST /device/poll", func(w http.ResponseWriter, r *http.Request) { l.poll(w, r) })
	l.Server = httptest.NewServer(mux)
	t.Cleanup(l.Close)
	l.begin = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"device_code":"dev","user_code":"ABCD-EFGH","verification_uri":"https://account.example/device","verification_uri_complete":"https://account.example/device?user_code=ABCD-EFGH","expires_in":900,"interval":1}`)
	}
	c, err := New(Config{Roster: l.URL, Key: "rk_ours", Tenant: "acme", App: "nas", Account: l.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	return l, c
}

func row(t *testing.T, id, holder, app, name string, methods ...string) map[string]any {
	return map[string]any{
		"id": b64(t, id), "holder": map[string]any{"id": b64(t, holder), "tenant": nil}, "app": map[string]any{"alias": app},
		"alias": name, "name": "", "methods": methods,
		"dateCreated": "2026-12-19T11:54:39.852639Z", "dateExpired": nil, "dateRevoked": nil, "dateUsed": nil,
	}
}

func TestKeysAreTheirsAndForThisServer(t *testing.T) {
	l, c := newLedger(t)
	pages := 0
	l.list = func(w http.ResponseWriter, ask map[string]any) {
		f := ask["filters"].([]any)[0].(map[string]any)
		if f["holder"].(map[string]any)["id"] != b64(t, alice) || f["app"].(map[string]any)["slug"].(map[string]any)["alias"] != "nas" {
			t.Errorf("asked for %v", f)
		}
		pages++
		if ask["after"] == nil {
			// More than was asked for, as a service that read the filter another way
			// would answer.
			ended := row(t, keyTwo, alice, "nas", "old", "/darak.*/*")
			ended["dateRevoked"], ended["dateExpired"], ended["dateUsed"] = "2026-12-19T12:00:00Z", "2027-01-01T00:00:00Z", "2026-12-19T11:59:00Z"
			named := row(t, keyOne, alice, "nas", "alias", Read)
			named["name"] = "shown"
			_ = json.NewEncoder(w).Encode(map[string]any{"next": "more", "items": []any{
				named, ended, row(t, keyOne, bob, "nas", "bobs", Read), row(t, keyOne, alice, "shale", "elsewhere", Read),
			}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"next": "", "items": []any{row(t, keyOne, alice, "nas", "last", Read, Write)}})
	}
	got, err := c.Keys(t.Context(), alice)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, k := range got {
		names = append(names, k.Name)
	}
	if want := []string{"shown", "old", "last"}; !slices.Equal(names, want) || pages != 2 {
		t.Fatalf("%v in %d pages; want %v in 2", names, pages, want)
	}
	if k := got[0]; !k.Read || k.Write || k.Revoked || !k.Expires.IsZero() || !k.Used.IsZero() || k.Created.IsZero() || k.ID != keyOne {
		t.Errorf("%+v", k)
	}
	if k := got[1]; !k.Read || !k.Write || !k.Revoked || k.Expires.IsZero() || k.Used.IsZero() {
		t.Errorf("a pattern, stopped: %+v", k)
	}
}

// The service lets us erase any key for this server, whoever's it is.
func TestEndingIsOnlyOfTheirOwn(t *testing.T) {
	l, c := newLedger(t)
	holder := alice
	l.list = func(w http.ResponseWriter, ask map[string]any) {
		if ask["filters"].([]any)[0].(map[string]any)["ref"].(map[string]any)["id"] != b64(t, keyOne) {
			t.Errorf("asked for %v", ask)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{row(t, keyOne, holder, "nas", "x", Read)}})
	}
	if err := c.End(t.Context(), alice, keyOne); err != nil || !slices.Equal(l.erased, []string{keyOne}) {
		t.Fatalf("%v, erased %v", err, l.erased)
	}
	holder = bob
	if err := c.End(t.Context(), alice, keyOne); !errors.Is(err, ErrNoKey) {
		t.Errorf("bob's, by alice = %v", err)
	}
	if err := c.End(t.Context(), alice, "../x"); !errors.Is(err, ErrNoKey) {
		t.Errorf("no identifier = %v", err)
	}
	if len(l.erased) != 1 {
		t.Errorf("erased %v", l.erased)
	}
	l.Close()
	if err := c.End(t.Context(), alice, keyOne); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a service that is down = %v", err)
	}
}

func TestAskingSaysWhatTheKeyIsAndWaitingCarriesItBack(t *testing.T) {
	l, c := newLedger(t)
	ends := time.Date(2027, 3, 19, 0, 0, 0, 0, time.UTC)
	a, err := c.Ask(t.Context(), Asking{Name: "backup", Ends: ends})
	if err != nil {
		t.Fatal(err)
	}
	if l.begun["name"] != "backup" || l.begun["app"] != "nas" || l.begun["date_expired"] != "2027-03-19T00:00:00Z" ||
		len(l.begun["allow"].([]any)) != 1 || l.begun["allow"].([]any)[0] != Read {
		t.Errorf("asked for %v", l.begun)
	}
	if a.Code != "ABCD-EFGH" || !strings.HasSuffix(a.Approve, "?user_code=ABCD-EFGH") || time.Until(a.Expires) < 14*time.Minute {
		t.Errorf("%+v", a)
	}
	if _, err := c.Ask(t.Context(), Asking{Name: "backup", Write: true, Ends: ends}); err != nil || len(l.begun["allow"].([]any)) != 2 {
		t.Errorf("writing asks for %v, %v", l.begun["allow"], err)
	}

	answers := []string{`{"error":"authorization_pending"}`, "", `{"token":"rt_made"}`}
	l.poll = func(w http.ResponseWriter, r *http.Request) {
		v := answers[0]
		answers = answers[1:]
		w.Header().Set("Content-Type", "application/json")
		switch {
		case v == "":
			// The account app being replaced, as its proxy says it.
			w.WriteHeader(http.StatusBadGateway)
		case strings.Contains(v, "error"):
			w.WriteHeader(http.StatusBadRequest)
		}
		_, _ = io.WriteString(w, v)
	}
	if key, err := c.Wait(t.Context(), a); err != nil || key != "rt_made" {
		t.Errorf("%q, %v", key, err)
	}

	for answer, want := range map[string]func(error) bool{
		`{"error":"access_denied"}`: func(err error) bool { return errors.Is(err, ErrDenied) },
		`{"error":"expired_token"}`: func(err error) bool { return errors.Is(err, ErrLapsed) },
		`{"error":"refused","error_description":"you already have a key called that"}`: func(err error) bool {
			no, ok := errors.AsType[*NotMade](err)
			return ok && no.Words == "you already have a key called that"
		},
	} {
		answers = []string{answer}
		if key, err := c.Wait(t.Context(), a); key != "" || !want(err) {
			t.Errorf("%s = %q, %v", answer, key, err)
		}
	}
}

func TestAskingIsRefusedOrCannotBeDone(t *testing.T) {
	l, c := newLedger(t)
	for _, tt := range []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusNotImplemented, "this deployment does not sign terminals in", ErrUnavailable},
		{http.StatusServiceUnavailable, "too many terminals", ErrUnavailable},
		{http.StatusTooManyRequests, "", ErrUnavailable},
		{http.StatusOK, `{"device_code":"dev","user_code":"X","verification_uri":"javascript:alert(1)","expires_in":900}`, ErrUnavailable},
		{http.StatusOK, `{}`, ErrUnavailable},
	} {
		l.begin = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tt.status)
			_, _ = io.WriteString(w, tt.body)
		}
		if a, err := c.Ask(t.Context(), Asking{Name: "x"}); !errors.Is(err, tt.want) {
			t.Errorf("%d %s = %+v, %v", tt.status, tt.body, a, err)
		}
	}
	l.begin = func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "date_expired: a key cannot have already expired", http.StatusBadRequest)
	}
	if _, err := c.Ask(t.Context(), Asking{Name: "x"}); err == nil || !strings.Contains(err.Error(), "already expired") || errors.Is(err, ErrUnavailable) {
		t.Errorf("a refusal = %v", err)
	}
}

func TestTheAppAndItsAccountAppGoTogether(t *testing.T) {
	for _, v := range []Config{{App: "nas"}, {Account: "https://account.example"}, {App: "nas", Account: "account.example"}} {
		v.Roster, v.Key, v.Tenant = "http://roster", "rk_x", "acme"
		if _, err := New(v); err == nil {
			t.Errorf("accepted %+v", v)
		}
	}
}
