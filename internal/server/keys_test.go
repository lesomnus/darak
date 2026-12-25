package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/token"
	"github.com/lesomnus/darak/internal/vfs"
)

// ring is the service as the page about keys needs it.
type ring struct {
	mu    sync.Mutex
	keys  map[string][]token.Key
	err   error
	asked []token.Asking
	ended []string
	// yes answers what is being waited for.
	yes chan answer
}

type answer struct {
	key string
	err error
}

func (r *ring) Keys(_ context.Context, person string) ([]token.Key, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.keys[person]), r.err
}

func (r *ring) End(_ context.Context, person, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, k := range r.keys[person] {
		if k.ID == key {
			r.ended = append(r.ended, person+" "+key)
			return nil
		}
	}
	return token.ErrNoKey
}

func (r *ring) endings() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ended)
}

func (r *ring) Ask(_ context.Context, a token.Asking) (token.Asked, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return token.Asked{}, r.err
	}
	r.asked = append(r.asked, a)
	return token.Asked{Approve: "https://account.example/device?user_code=ABCD", Code: "ABCD", Expires: time.Now().Add(15 * time.Minute)}, nil
}

func (r *ring) Wait(ctx context.Context, _ token.Asked) (string, error) {
	select {
	case v := <-r.yes:
		return v.key, v.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// ringHarness is withKeys with a page about them, served over the live layer's
// harness, whose alice is an administrator. Waiting is short.
func ringHarness(t *testing.T) (*harness, *ring, *keys, *Server) {
	t.Helper()
	keyed, k, _ := withKeys(t)
	k.enrolled = make(chan string, 64)
	r := &ring{yes: make(chan answer), keys: map[string][]token.Key{
		"p-alice": {{ID: "k-all", Name: "laptop", Read: true, Write: true, Created: time.Now()}},
		"p-carol": {{ID: "k-carol", Name: "carols", Read: true, Created: time.Now()}},
	}}
	var cfg Config
	h, _, _, _ := liveHarness(t, keyed, func(c *Config) { c.Keyring = r; c.AnonymousUser = "nobody"; cfg = *c })
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.asks.hold, s.asks.collect = 50*time.Millisecond, 100*time.Millisecond
	h.srv = s.Handler()
	return h, r, k, s
}

// said is an answer's status and the code in it.
func (h *harness) said(method, target, body string, c *http.Cookie) (int, string, map[string]any) {
	h.t.Helper()
	rec := h.do(method, target, strings.NewReader(body), c)
	var v map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &v)
	code, _ := v["code"].(string)
	return rec.Code, code, v
}

const aKey = `{"name":"backup","write":false,"days":90}`

func TestMakingAKey(t *testing.T) {
	h, r, k, _ := ringHarness(t)
	alice := h.login("alice")
	status, _, v := h.said("POST", "/api/keys", aKey, alice)
	if status != http.StatusCreated || v["approve"] != "https://account.example/device?user_code=ABCD" || v["code"] != "ABCD" {
		t.Fatalf("asked = %d %v", status, v)
	}
	if a := r.asked[0]; a.Name != "backup" || a.Write || time.Until(a.Ends) < 89*24*time.Hour || time.Until(a.Ends) > 91*24*time.Hour {
		t.Errorf("asked for %+v", a)
	}
	// Somebody who signed in before there was a group could make none.
	select {
	case got := <-k.enrolled:
		if got != "p-alice" {
			t.Errorf("enrolled %q", got)
		}
	default:
		t.Error("nobody was enrolled before the key was asked for")
	}
	at := "/api/keys/asked/" + v["id"].(string)
	if status, _, v := h.said("POST", at, "", alice); status != http.StatusAccepted || v["waiting"] != true {
		t.Errorf("before the yes = %d %v", status, v)
	}
	// Whoever else knows its id is told there is no such thing.
	if status, code, _ := h.said("POST", at, "", h.login("carol")); status != http.StatusGone || code != "lapsed" {
		t.Errorf("another's = %d %s", status, code)
	}
	r.yes <- answer{key: "rt_all"}
	rec := h.do("POST", at, nil, alice)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rt_all"`) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("after it = %d %s", rec.Code, rec.Body)
	}
	if status, code, v := h.said("POST", at, "", alice); status != http.StatusGone || code != "lapsed" || v["key"] != nil {
		t.Errorf("a second time = %d %v", status, v)
	}
	time.Sleep(200 * time.Millisecond) // past collect, when one that was not shown would be ended
	if got := r.endings(); len(got) != 0 {
		t.Errorf("a key that was shown was ended: %v", got)
	}
}

// Whoever says yes is whose key it is. A link to approve can be sent to
// somebody, and what came back would be their key in the sender's hands.
func TestAKeyApprovedBySomebodyElseIsEnded(t *testing.T) {
	h, r, _, _ := ringHarness(t)
	alice := h.login("alice")
	_, _, v := h.said("POST", "/api/keys", aKey, alice)
	r.yes <- answer{key: "rt_carol"}
	rec := h.do("POST", "/api/keys/asked/"+v["id"].(string), nil, alice)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "somebody-else") || strings.Contains(rec.Body.String(), "rt_") {
		t.Errorf("= %d %s", rec.Code, rec.Body)
	}
	endsWith(t, r, "p-carol k-carol")
}

// keysFailing is a service that does not end a key the first time it is asked.
type keysFailing struct {
	*ring
	left atomic.Int32
}

func (r *keysFailing) End(ctx context.Context, person, key string) error {
	if r.left.Add(-1) >= 0 {
		return token.ErrUnavailable
	}
	return r.ring.End(ctx, person, key)
}

// keysAnswered asks for a key that carol says yes to, and waits until there is
// an answer for the page, which has not asked for it yet. Nothing but that
// answer moves the ask on: the time it is kept for is made long.
func keysAnswered(t *testing.T, h *harness, r *ring, s *Server) (at string, alice *http.Cookie) {
	t.Helper()
	s.asks.collect = time.Minute
	alice = h.login("alice")
	_, _, v := h.said("POST", "/api/keys", aKey, alice)
	id := v["id"].(string)
	a, ok := s.asks.get(id, "alice")
	if !ok {
		t.Fatal("there is no such ask")
	}
	r.yes <- answer{key: "rt_carol"}
	select {
	case <-a.done:
	case <-time.After(5 * time.Second):
		t.Fatal("there is no answer")
	}
	return "/api/keys/asked/" + id, alice
}

// keysSettled waits until nothing is waited for on alice's behalf any more.
func keysSettled(t *testing.T, s *Server) {
	t.Helper()
	for range 500 {
		s.asks.mu.Lock()
		n := s.asks.waiting["alice"]
		s.asks.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("an ask was never over")
}

// The page is told that such a key was ended, so by then it has been. It works
// for whoever has it until it is, and the page may be a minute in asking.
func TestAKeyOfSomebodyElsesIsEndedBeforeThePageIsTold(t *testing.T) {
	h, r, _, s := ringHarness(t)
	at, alice := keysAnswered(t, h, r, s)
	want := []string{"p-carol k-carol"}
	if got := r.endings(); !slices.Equal(got, want) {
		t.Errorf("when there was an answer, ended = %v; want %v", got, want)
	}
	if status, code, _ := h.said("POST", at, "", alice); status != http.StatusForbidden || code != "somebody-else" {
		t.Errorf("the page was told %d %s", status, code)
	}
	keysSettled(t, s)
	if got := r.endings(); !slices.Equal(got, want) {
		t.Errorf("when it was over, ended = %v; want it once", got)
	}
}

// A service that could not be asked just then is asked once more, when the page
// has its answer.
func TestAKeyThatCouldNotBeEndedAtOnceIsEndedLater(t *testing.T) {
	h, r, _, s := ringHarness(t)
	failing := &keysFailing{ring: r}
	failing.left.Store(1)
	s.cfg.Keyring = failing
	at, alice := keysAnswered(t, h, r, s)
	if left := failing.left.Load(); left != 0 {
		t.Errorf("nothing was tried before the page was answered")
	}
	if status, code, _ := h.said("POST", at, "", alice); status != http.StatusForbidden || code != "somebody-else-not-ended" {
		t.Errorf("the page was told %d %s", status, code)
	}
	keysSettled(t, s)
	if got := r.endings(); !slices.Equal(got, []string{"p-carol k-carol"}) {
		t.Errorf("ended = %v; want carol's", got)
	}
}

// Such a key still works and is in the list of whoever approved it, so the page is
// not told that it is over, and nor is whoever reads the log.
func TestAKeyThatCouldNotBeEndedIsNotSaidToBe(t *testing.T) {
	var log bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })

	h, r, _, s := ringHarness(t)
	failing := &keysFailing{ring: r}
	failing.left.Store(2) // and not when it is tried again
	s.cfg.Keyring = failing
	at, alice := keysAnswered(t, h, r, s)
	status, code, v := h.said("POST", at, "", alice)
	if status != http.StatusForbidden || code != "somebody-else-not-ended" {
		t.Errorf("the page was told %d %s", status, code)
	}
	if said, _ := v["error"].(string); !strings.Contains(said, "could not be ended") {
		t.Errorf("in words: %q", said)
	}
	keysSettled(t, s)
	if got := r.endings(); len(got) != 0 {
		t.Fatalf("ended = %v; want nothing, or this says nothing", got)
	}
	if got := log.String(); strings.Contains(got, "and ended") || strings.Contains(got, "was ended") || !strings.Contains(got, "could not be ended") {
		t.Errorf("the log says it was ended: %s", got)
	}
}

// The service can be told yes after the page is gone, and then there is a key
// that nobody has seen.
func TestAKeyNobodyWasShownIsEnded(t *testing.T) {
	t.Run("the page is gone", func(t *testing.T) {
		h, r, _, _ := ringHarness(t)
		h.said("POST", "/api/keys", aKey, h.login("alice"))
		r.yes <- answer{key: "rt_all"}
		endsWith(t, r, "p-alice k-all")
	})
	t.Run("it was given up on", func(t *testing.T) {
		h, r, _, _ := ringHarness(t)
		alice := h.login("alice")
		_, _, v := h.said("POST", "/api/keys", aKey, alice)
		at := "/api/keys/asked/" + v["id"].(string)
		if status, _, _ := h.said("DELETE", at, "", h.login("carol")); status != http.StatusNoContent {
			t.Errorf("another's = %d", status)
		}
		if status, _, _ := h.said("POST", at, "", alice); status != http.StatusAccepted {
			t.Errorf("somebody else gave up on it: %d", status)
		}
		h.said("DELETE", at, "", alice)
		if status, _, _ := h.said("POST", at, "", alice); status != http.StatusGone {
			t.Errorf("after giving up = %d", status)
		}
		r.yes <- answer{key: "rt_all"}
		endsWith(t, r, "p-alice k-all")
	})
}

func endsWith(t *testing.T, r *ring, want string) {
	t.Helper()
	for range 500 {
		if got := r.endings(); len(got) > 0 {
			if !slices.Equal(got, []string{want}) {
				t.Errorf("ended %v; want %s", got, want)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("nothing was ended; want %s", want)
}

func TestWhyThereIsNoKey(t *testing.T) {
	for _, tt := range []struct {
		err    error
		status int
		code   string
	}{
		{token.ErrDenied, http.StatusForbidden, "denied"},
		{token.ErrLapsed, http.StatusGone, "lapsed"},
		{&token.NotMade{Words: "you already have a key called that"}, http.StatusBadGateway, "refused"},
		{token.ErrUnavailable, http.StatusServiceUnavailable, "unavailable"},
		{errors.New("something else"), http.StatusServiceUnavailable, "unavailable"},
	} {
		h, r, _, _ := ringHarness(t)
		alice := h.login("alice")
		_, _, v := h.said("POST", "/api/keys", aKey, alice)
		r.yes <- answer{err: tt.err}
		status, code, said := h.said("POST", "/api/keys/asked/"+v["id"].(string), "", alice)
		if status != tt.status || code != tt.code {
			t.Errorf("%v = %d %v", tt.err, status, said)
		}
		if tt.code == "refused" && said["error"] != "you already have a key called that" {
			t.Errorf("not in its words: %v", said)
		}
	}
}

func TestWhoMayAskForWhat(t *testing.T) {
	h, r, k, _ := ringHarness(t)
	alice := h.login("alice")
	for body, want := range map[string]string{
		`{"name":"백업","days":90}`:  "name",
		`{"name":"a/b","days":90}`: "name",
		`{"name":"","days":90}`:    "name",
		`{"name":"` + strings.Repeat("a", token.MaxName+1) + `","days":90}`: "name",
		`{"name":"ok"}`:               "days",
		`{"name":"ok","days":-1}`:     "days",
		`{"name":"ok","days":3650}`:   "days",
		`{"name":"laptop","days":90}`: "taken",
	} {
		if status, code, _ := h.said("POST", "/api/keys", body, alice); status < 400 || code != want {
			t.Errorf("%s = %d %s; want %s", body, status, code, want)
		}
	}
	if status, code, _ := h.said("POST", "/api/keys", aKey, h.login("bob")); status != http.StatusConflict || code != "unlinked" {
		t.Errorf("an account never linked = %d %s", status, code)
	}
	// A visitor has no keys, and is not shown an empty list of them either.
	for _, v := range []string{"GET /api/keys", "POST /api/keys", "DELETE /api/keys/k-all", "POST /api/keys/asked/x"} {
		method, target, _ := strings.Cut(v, " ")
		if status, _, _ := h.said(method, target, aKey, nil); status != http.StatusUnauthorized {
			t.Errorf("%s as a visitor = %d", v, status)
		}
	}
	if len(r.asked) != 0 {
		t.Errorf("asked for %v", r.asked)
	}

	k.enrolErr = token.ErrUnavailable
	if status, code, _ := h.said("POST", "/api/keys", aKey, alice); status != http.StatusServiceUnavailable || code != "unavailable" || len(r.asked) != 0 {
		t.Errorf("who could be given nothing = %d %s, asked %v", status, code, r.asked)
	}
}

// Giving up frees no place: the service may still be told yes, and somebody has
// to be waiting to end what that makes.
func TestOneAccountWaitsForSoMany(t *testing.T) {
	h, _, _, s := ringHarness(t)
	alice := h.login("alice")
	for i := range askMost {
		status, _, v := h.said("POST", "/api/keys", aKey, alice)
		if status != http.StatusCreated {
			t.Fatalf("%d = %d %v", i, status, v)
		}
		h.said("DELETE", "/api/keys/asked/"+v["id"].(string), "", alice)
	}
	if status, code, _ := h.said("POST", "/api/keys", aKey, alice); status != http.StatusTooManyRequests || code != "waiting" {
		t.Errorf("one more = %d %s", status, code)
	}
	if status, _, _ := h.said("POST", "/api/keys", aKey, h.login("carol")); status != http.StatusCreated {
		t.Errorf("another's first = %d", status)
	}
	// A place that came to nothing is given back.
	s.asks.leave("alice")
	for range 3 {
		if status, code, _ := h.said("POST", "/api/keys", `{"name":"laptop","days":1}`, alice); code != "taken" {
			t.Fatalf("= %d %s", status, code)
		}
	}
	if status, _, _ := h.said("POST", "/api/keys", aKey, alice); status != http.StatusCreated {
		t.Errorf("after three that were refused = %d", status)
	}
}

func TestSeeingAndEndingKeys(t *testing.T) {
	h, r, _, _ := ringHarness(t)
	past, later := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	r.keys["p-alice"] = append(r.keys["p-alice"],
		token.Key{ID: "k-old", Name: "old", Read: true, Expires: past, Used: past},
		token.Key{ID: "k-off", Name: "off", Read: true, Revoked: true},
		token.Key{ID: "k-new", Name: "new", Read: true, Expires: later})
	alice, bob, carol := h.login("alice"), h.login("bob"), h.login("carol")

	var v struct {
		Linked bool
		Keys   []struct {
			ID            string
			Ended, Write  bool
			Expires, Used *time.Time
		}
	}
	rec := h.do("GET", "/api/keys", nil, alice)
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || !v.Linked || len(v.Keys) != 4 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s", rec.Body)
	}
	var ended []bool
	for _, k := range v.Keys {
		ended = append(ended, k.Ended)
	}
	if !slices.Equal(ended, []bool{false, true, true, false}) || v.Keys[0].Expires != nil || v.Keys[0].Used != nil || v.Keys[1].Used == nil || v.Keys[3].Expires == nil {
		t.Errorf("%s", rec.Body)
	}
	if rec := h.do("GET", "/api/keys", nil, bob); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"linked":false`) || !strings.Contains(rec.Body.String(), `"keys":[]`) {
		t.Errorf("an account never linked = %d %s", rec.Code, rec.Body)
	}

	if status, code, _ := h.said("DELETE", "/api/keys/k-carol", "", alice); status != http.StatusNotFound || code != "none" {
		t.Errorf("another's key = %d %s", status, code)
	}
	if status, _, _ := h.said("DELETE", "/api/keys/k-all", "", bob); status != http.StatusNotFound {
		t.Errorf("by somebody never linked = %d", status)
	}
	if status, _, _ := h.said("DELETE", "/api/keys/k-all", "", alice); status != http.StatusNoContent {
		t.Errorf("one's own = %d", status)
	}

	// An administrator's, over anybody; and nobody else's.
	if rec := h.do("GET", "/api/admin/users/carol/keys", nil, alice); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "k-carol") {
		t.Errorf("carol's, by an administrator = %d %s", rec.Code, rec.Body)
	}
	if status, _, _ := h.said("DELETE", "/api/admin/users/carol/keys/k-all", "", alice); status != http.StatusNotFound {
		t.Errorf("alice's, under carol's name = %d", status)
	}
	if status, _, _ := h.said("DELETE", "/api/admin/users/carol/keys/k-carol", "", alice); status != http.StatusNoContent {
		t.Errorf("carol's, by an administrator = %d", status)
	}
	for _, v := range []string{"GET /api/admin/users/alice/keys", "DELETE /api/admin/users/alice/keys/k-all"} {
		method, target, _ := strings.Cut(v, " ")
		if status, _, _ := h.said(method, target, "", carol); status != http.StatusNotFound {
			t.Errorf("%s by somebody who is none = %d", v, status)
		}
	}
	if want := []string{"p-alice k-all", "p-carol k-carol"}; !slices.Equal(r.endings(), want) {
		t.Errorf("ended %v; want %v", r.endings(), want)
	}

	r.mu.Lock()
	r.err = token.ErrUnavailable
	r.mu.Unlock()
	if status, code, _ := h.said("GET", "/api/keys", "", alice); status != http.StatusServiceUnavailable || code != "unavailable" {
		t.Errorf("a service that is down = %d %s", status, code)
	}
}

func TestThereIsNoPageAboutKeysWithoutAKeyring(t *testing.T) {
	keyed, _, _ := withKeys(t)
	h, _, _, _ := liveHarness(t, keyed)
	alice := h.login("alice")
	for _, v := range []string{"GET /api/keys", "POST /api/keys", "DELETE /api/keys/x", "POST /api/keys/asked/x", "DELETE /api/keys/asked/x", "GET /api/admin/users/carol/keys", "DELETE /api/admin/users/carol/keys/x"} {
		method, target, _ := strings.Cut(v, " ")
		if status, _, _ := h.said(method, target, aKey, alice); status != http.StatusNotFound {
			t.Errorf("%s = %d", v, status)
		}
	}
	if rec := h.do("GET", "/api/branding", nil, nil); !strings.Contains(rec.Body.String(), `"keys":false`) {
		t.Errorf("branding = %s", rec.Body)
	}
	if _, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{}, Keyring: &ring{}}); err == nil {
		t.Error("a keyring was accepted with nothing that says whose a key is")
	}
	h, _, _, _ = ringHarness(t)
	if rec := h.do("GET", "/api/branding", nil, nil); !strings.Contains(rec.Body.String(), `"keys":true`) {
		t.Errorf("branding = %s", rec.Body)
	}
}

// An account's keys are its person's, and where the roster names somebody else
// than whoever last signed in, there is nobody's to show or end.
func TestKeysOfAnAccountTheRosterGivesToSomebodyElse(t *testing.T) {
	h, _, _, s := ringHarness(t)
	alice := h.login("alice")
	if code, _, body := h.said("GET", "/api/keys", "", alice); code != http.StatusOK || body["linked"] != true {
		t.Fatalf("before = %d %v", code, body)
	}
	s.cfg.Ledger = &ledgerOf{subjects: map[string]string{"alice": "p-somebody-else"}}
	if code, _, body := h.said("GET", "/api/keys", "", alice); code != http.StatusOK || body["linked"] != false {
		t.Errorf("after = %d %v", code, body)
	}
	if code, c, _ := h.said("DELETE", "/api/keys/k-all", "", alice); code != http.StatusNotFound || c != "none" {
		t.Errorf("ending her old key = %d %s", code, c)
	}
}
