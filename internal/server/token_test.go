package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/identity"
	"github.com/lesomnus/darak/internal/sso"
	"github.com/lesomnus/darak/internal/token"
	"github.com/lesomnus/darak/internal/vfs"
)

const keyIssuer = "https://issuer.example"

// keys answers about the keys a test says there are.
type keys struct {
	mu       sync.Mutex
	known    map[string]token.Caller
	err      error
	enrolled chan string
	enrolErr error
}

func (k *keys) Check(_ context.Context, key string) (token.Caller, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return token.Caller{}, k.err
	}
	c, ok := k.known[key]
	if !ok {
		return token.Caller{}, token.ErrRefused
	}
	return c, nil
}

func (k *keys) Enrol(ctx context.Context, person string) error {
	if err := ctx.Err(); err != nil {
		person = err.Error()
	}
	k.enrolled <- person
	return k.enrolErr
}

// countingGate is gateOf, counted, and able to be down.
type countingGate struct {
	*gateOf
	mu    sync.Mutex
	asked int
	err   error
}

func (g *countingGate) MaySignIn(ctx context.Context, user string) (auth.Verdict, error) {
	g.mu.Lock()
	g.asked++
	err := g.err
	g.mu.Unlock()
	if err != nil {
		return auth.Verdict{}, err
	}
	return g.gateOf.MaySignIn(ctx, user)
}

// withKeys is alice and carol, who have signed in with the company account, and
// their keys; and bob, who holds a key and has not.
func withKeys(t *testing.T) (func(*Config), *keys, *countingGate) {
	t.Helper()
	provider, err := sso.New(sso.Config{Issuer: keyIssuer, ClientID: "darak", RedirectURL: "https://darak.example/api/sso/callback", Domains: []string{"example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	ids := identity.NewLogins()
	for _, v := range []string{"alice", "carol"} {
		if _, err := ids.Record(v, keyIssuer, "p-"+v, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	k := &keys{enrolled: make(chan string, 1), known: map[string]token.Caller{
		"rt_all":   {Person: "p-alice", Key: "k-all", Read: true, Write: true},
		"rt_read":  {Person: "p-alice", Key: "k-read", Read: true},
		"rt_none":  {Person: "p-alice", Key: "k-none"},
		"rt_bob":   {Person: "p-bob", Key: "k-bob", Read: true, Write: true},
		"rt_carol": {Person: "p-carol", Key: "k-carol", Read: true, Write: true},
	}}
	g := &countingGate{gateOf: gate(map[string]bool{"alice": true, "bob": true, "carol": true})}
	return func(cfg *Config) {
		cfg.SSO, cfg.Logins, cfg.Gate, cfg.Tokens = provider, ids, g, k
		cfg.Ledger = &ledgerOf{subjects: map[string]string{"carol": "p-carol"}}
	}, k, g
}

// through is Through on one line: a key, an app said to be one, or nothing.
func through(ctx context.Context) string {
	key, app := Through(ctx)
	if app != "" {
		return key + "app:" + app
	}
	return key
}

// keyHarness serves them over a filesystem, and a visitor's account.
func keyHarness(t *testing.T) (*harness, *keys, *countingGate, *[]string) {
	t.Helper()
	h := newHarness(t, fakeAuth{ok: true})
	keyed, k, g := withKeys(t)
	recorded := &[]string{}
	cfg := Config{
		FS: &vfs.FS{Pool: h.doer, Record: func(ctx context.Context, user, action, p, _ string) {
			*recorded = append(*recorded, fmt.Sprintf("%s %s %s key=%s", user, action, p, through(ctx)))
		}},
		Auth: fakeAuth{ok: true}, AnonymousUser: "nobody",
	}
	keyed(&cfg)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	return h, k, g, recorded
}

// with sends a request with an Authorization header, and a session if c is set.
func (h *harness) with(method, target, authorization, body string, c *http.Cookie) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Authorization", authorization)
	if c != nil {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

func TestAKeyIsItsOwnerOnTheFileRoutes(t *testing.T) {
	h, _, _, recorded := keyHarness(t)
	if rec := h.with("PUT", "/api/files/homes/alice/a.txt", "Bearer rt_all", "hello", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	// The scheme is written as whoever wrote the script likes.
	if rec := h.with("GET", "/api/files/homes/alice/a.txt", "bearer rt_read", "", nil); rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Fatalf("GET = %d %q", rec.Code, rec.Body)
	}
	for _, u := range h.doer.seen() {
		if u != "alice" {
			t.Errorf("ran as %q", u)
		}
	}
	if want := []string{"alice write homes/alice/a.txt key=k-all"}; !slices.Equal(*recorded, want) {
		t.Errorf("recorded %v; want %v", *recorded, want)
	}

	// In person, and the record says so by saying nothing.
	if rec := h.do("DELETE", "/api/files/homes/alice/a.txt", nil, h.login("alice")); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body)
	}
	if got := (*recorded)[len(*recorded)-1]; !strings.HasSuffix(got, "key=") {
		t.Errorf("recorded %q for a session", got)
	}

	var me struct {
		User      string
		Anonymous bool
		Key       map[string]bool
	}
	rec := h.with("GET", "/api/whoami", "Bearer rt_read", "", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || me.User != "alice" || me.Anonymous || !me.Key["read"] || me.Key["write"] {
		t.Errorf("whoami = %s", rec.Body)
	}
}

// A key that may not write is stopped here, since its owner may and the kernel
// would let them.
func TestAKeyDoesNoMoreThanItWasGiven(t *testing.T) {
	h, _, _, _ := keyHarness(t)
	for _, tt := range []struct{ method, target, body string }{
		{"PUT", "/api/files/homes/alice/a.txt", "x"},
		{"DELETE", "/api/files/homes/alice/a.txt", ""},
		{"POST", "/api/dirs/homes/alice/d", ""},
		{"POST", "/api/rename/homes/alice/a.txt", `{"name":"b"}`},
		{"POST", "/api/move/homes/alice/a.txt", `{"dir":"homes/alice/d"}`},
		{"POST", "/api/restore/homes/alice/.trash/a.txt", `{"dir":"homes/alice","name":"a.txt"}`},
	} {
		rec := h.with(tt.method, tt.target, "Bearer rt_read", tt.body, nil)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "insufficient_scope") {
			t.Errorf("%s %s = %d %s", tt.method, tt.target, rec.Code, rec.Body)
		}
	}
	for _, target := range []string{"/api/files/homes/alice", "/api/search/homes/alice?q=a", "/api/whoami"} {
		if rec := h.with("GET", target, "Bearer rt_none", "", nil); rec.Code != http.StatusForbidden {
			t.Errorf("GET %s with a key for nothing = %d", target, rec.Code)
		}
	}
	if got := h.doer.seen(); len(got) != 0 {
		t.Errorf("the filesystem was touched: %v", got)
	}
}

// Never the session beside it, and never the visitor: whoever sent a key that
// does not work is told so, rather than being shown the public folders as if
// those were everything.
func TestAKeyThatDoesNotWorkIsNobodyElse(t *testing.T) {
	h, k, g, _ := keyHarness(t)
	session := h.login("alice")
	if rec := h.do("GET", "/api/files/homes/alice", nil, nil); rec.Code == http.StatusUnauthorized {
		t.Fatal("a visitor is admitted in this test, or it shows nothing")
	}
	before := len(h.doer.seen())

	for name, tt := range map[string]struct {
		authorization string
		code          int
	}{
		"made up":                   {"Bearer rt_made-up", http.StatusUnauthorized},
		"empty":                     {"Bearer ", http.StatusUnauthorized},
		"the word alone":            {"Bearer", http.StatusUnauthorized},
		"an owner with no account":  {"Bearer rt_bob", http.StatusForbidden},
		"another kind of token":     {"Bearer eyJhbGciOiJSUzI1NiJ9.e30.x", http.StatusUnauthorized},
		"two spaces and a good key": {"Bearer  rt_made-up", http.StatusUnauthorized},
	} {
		for _, c := range []*http.Cookie{nil, session} {
			for _, target := range []string{"/api/files/homes/alice", "/api/whoami"} {
				rec := h.with("GET", target, tt.authorization, "", c)
				if rec.Code != tt.code {
					t.Errorf("%s, with a session %v: GET %s = %d %s; want %d", name, c != nil, target, rec.Code, rec.Body, tt.code)
				}
				// Of the key, and not of a route that takes none.
				if said := strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token"); said != (tt.code == http.StatusUnauthorized) {
					t.Errorf("%s: GET %s said of the key %q", name, target, rec.Header().Get("WWW-Authenticate"))
				}
			}
		}
	}

	g.add("alice", false)
	if rec := h.with("GET", "/api/files/homes/alice", "Bearer rt_all", "", session); rec.Code != http.StatusForbidden {
		t.Errorf("a suspended owner = %d", rec.Code)
	} else if strings.Contains(rec.Body.String(), "suspended") {
		t.Errorf("told why: %s", rec.Body)
	}

	// Not their doing, and they are not told to make another key.
	k.err = token.ErrUnavailable
	if rec := h.with("GET", "/api/files/homes/alice", "Bearer rt_all", "", session); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a service that is down = %d", rec.Code)
	}
	if got := h.doer.seen(); len(got) != before {
		t.Errorf("the filesystem was touched: %v", got[before:])
	}

	// Other schemes were never read, and a session is still a session.
	if rec := h.with("GET", "/api/files/homes/alice", "Basic YTpi", "", session); rec.Code != http.StatusOK {
		t.Errorf("a session beside another scheme = %d", rec.Code)
	}
}

// The routes a key opens are these and no others. Read from the source, so that
// opening one more is a change to this list, made by somebody who meant it.
func TestTheRoutesAKeyOpens(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	var keyed, rest []string
	for _, m := range regexp.MustCompile(`mux\.HandleFunc\("([^"]+)", s\.(\w+)(?:\((\w+))?`).FindAllStringSubmatch(string(src), -1) {
		if m[2] == "keyed" {
			keyed = append(keyed, m[1]+" "+m[3])
		} else if m[2] == "authed" || m[2] == "authedOrAnon" {
			rest = append(rest, m[1])
		}
	}
	want := []string{
		"GET /api/whoami reading", "GET /api/files/ reading", "GET /api/search/ reading",
		"PUT /api/files/ writing", "DELETE /api/files/ writing",
		"POST /api/dirs/ writing", "POST /api/rename/ writing", "POST /api/move/ writing",
		"POST /api/restore/ writing",
		"DELETE /api/keys/this being",
	}
	slices.Sort(keyed)
	slices.Sort(want)
	if !slices.Equal(keyed, want) {
		t.Errorf("a key opens\n %s\nwant\n %s", strings.Join(keyed, "\n "), strings.Join(want, "\n "))
	}

	// And every other is refused to one, beside the session that could.
	if len(rest) < 20 {
		t.Fatalf("read %d other routes; the pattern no longer fits", len(rest))
	}
	h, _, _, _ := keyHarness(t)
	session := h.login("alice")
	for _, v := range rest {
		method, target, _ := strings.Cut(v, " ")
		if rec := h.with(method, target, "Bearer rt_all", "{}", session); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "a key only reaches files") {
			t.Errorf("%s with a key = %d %s", v, rec.Code, rec.Body)
		}
	}
}

// Without the service configured the header is what it was before: not read.
// Some deployments have a proxy that puts one on everything.
func TestAnAuthorizationHeaderIsNotReadWithoutTokens(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	if rec := h.with("GET", "/api/files/homes/alice", "Bearer anything", "", h.login("alice")); rec.Code != http.StatusOK {
		t.Errorf("a session = %d %s", rec.Code, rec.Body)
	}
	if rec := h.with("GET", "/api/files/homes/alice", "Bearer anything", "", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("no session = %d", rec.Code)
	}
	if _, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{}, Tokens: &keys{}}); err == nil {
		t.Error("tokens without the sign-on that links them to accounts were accepted")
	}
}

func TestTheGateIsAskedOnceForManyRequests(t *testing.T) {
	g := &countingGate{gateOf: gate(map[string]bool{"alice": true, "bob": false})}
	now := time.Now()
	var mu sync.Mutex
	gs := newGates(g)
	gs.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	turn := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	ask := func(account string, want bool, why string) {
		t.Helper()
		if v, err := gs.ask(t.Context(), account); err != nil || v.Allowed != want {
			t.Errorf("%s: %+v, %v", why, v, err)
		}
	}

	ask("alice", true, "asked")
	g.add("alice", false)
	turn(gateTTL - 1)
	ask("alice", true, "believed for gateTTL")
	turn(1)
	ask("alice", false, "and no longer")
	g.add("alice", true)
	turn(gateRetry)
	ask("alice", true, "lifting one is noticed sooner")

	// A gate that could not be asked is not an answer, and the next one asks.
	g.err = errors.New("pdbedit: no such file")
	if _, err := gs.ask(t.Context(), "bob"); err == nil {
		t.Error("an account was decided by a gate that is down")
	}
	g.err = nil
	ask("bob", false, "up again")
}

// Eight connections at once are one question, and not eight pdbedits.
func TestTheGateIsAskedOnceByManyAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var asked atomic.Int32
		answer := make(chan struct{})
		gs := newGates(gateFunc(func(context.Context, string) (auth.Verdict, error) {
			asked.Add(1)
			<-answer
			return auth.Verdict{Allowed: true}, nil
		}))
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if v, err := gs.ask(t.Context(), "alice"); err != nil || !v.Allowed {
					t.Errorf("%+v, %v", v, err)
				}
			})
		}
		synctest.Wait() // one is asking, and the rest wait for it
		close(answer)
		wg.Wait()
		if n := asked.Load(); n != 1 {
			t.Errorf("asked %d times", n)
		}
	})
}

// The web writes a suspension down and usersync applies it seconds later. In
// between the store the gate asks still says the account is fine.
func TestASuspensionFromTheWebIsNotOutwaited(t *testing.T) {
	g := &countingGate{gateOf: gate(map[string]bool{"alice": true})}
	gs := newGates(g)
	for range 3 {
		gs.suspended("alice")
		if v, err := gs.ask(t.Context(), "alice"); err != nil || v.Allowed {
			t.Fatalf("%+v, %v", v, err)
		}
	}

	// Asked before it, answered after it.
	asked, slow := make(chan struct{}, 8), make(chan struct{})
	gs = newGates(gateFunc(func(context.Context, string) (auth.Verdict, error) {
		asked <- struct{}{}
		<-slow
		return auth.Verdict{Allowed: true}, nil
	}))
	got := make(chan auth.Verdict)
	go func() { v, _ := gs.ask(context.Background(), "alice"); got <- v }()
	<-asked
	gs.suspended("alice")
	close(slow)
	if v := <-got; v.Allowed {
		t.Error("an answer from before the suspension was used after it")
	}
	if v, _ := gs.ask(t.Context(), "alice"); v.Allowed {
		t.Error("and remembered")
	}

	gs.resumed("alice")
	if v, _ := gs.ask(t.Context(), "alice"); !v.Allowed {
		t.Error("still refused once it was lifted")
	}
}

// The same, as an administrator does it. The gate here never hears of it, as the
// real one has not yet.
func TestSuspendingAnAccountStopsItsKeysAtOnce(t *testing.T) {
	keyed, _, _ := withKeys(t)
	h, _, _, _ := liveHarness(t, keyed)
	alice := h.login("alice")
	carol := func(want int, when string) {
		t.Helper()
		if rec := h.with("GET", "/api/whoami", "Bearer rt_carol", "", nil); rec.Code != want {
			t.Errorf("%s = %d %s; want %d", when, rec.Code, rec.Body, want)
		}
	}
	set := func(body string) {
		t.Helper()
		if rec := h.do("POST", "/api/admin/users/carol/suspend", strings.NewReader(body), alice); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", body, rec.Code, rec.Body)
		}
	}
	carol(http.StatusOK, "before")
	set(`{"suspended":true,"reason":"left"}`)
	carol(http.StatusForbidden, "suspended")
	set(`{"suspended":false}`)
	carol(http.StatusOK, "lifted")
}

type gateFunc func(context.Context, string) (auth.Verdict, error)

func (f gateFunc) MaySignIn(ctx context.Context, u string) (auth.Verdict, error) { return f(ctx, u) }
func (f gateFunc) Exists(context.Context, string) bool                           { return true }

// Signing in is when somebody is let make keys, by the name the issuer gave.
func TestSigningInEnrols(t *testing.T) {
	k := &keys{enrolled: make(chan string, 1)}
	s := ssoServer(t, nil, nil)
	s.cfg.Tokens = k
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // the response went out; the asking does not end with it
	s.enrol(ctx, "alice", "p-alice")
	select {
	case got := <-k.enrolled:
		if got != "p-alice" {
			t.Errorf("enrolled %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("nobody was enrolled")
	}

	s.cfg.Tokens = nil
	s.enrol(t.Context(), "alice", "p-alice")

	// The way in calls it.
	src, err := os.ReadFile(filepath.Join(".", "sso.go"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), "s.enrol(r.Context(), res.account, ident.Subject)"); n != 1 {
		t.Errorf("enrolled at %d places", n)
	}
}

// Where the roster declares whose an account is, a key reaches it only if it is
// that person's — whoever last signed in to it. A record from before the
// declaration does not outlive it, and a roster that cannot be read lets
// nothing through.
func TestAKeyNeedsTheRostersPersonToo(t *testing.T) {
	keyed, _, _ := withKeys(t)
	ledger := &ledgerOf{subjects: map[string]string{"carol": "p-carol"}}
	h := newHarness(t, fakeAuth{ok: true})
	cfg := Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}}
	keyed(&cfg)
	cfg.Ledger = ledger
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	who := func(key string, want int) {
		t.Helper()
		if rec := h.with("GET", "/api/whoami", "Bearer "+key, "", nil); rec.Code != want {
			t.Errorf("%s = %d %s; want %d", key, rec.Code, rec.Body, want)
		}
	}
	who("rt_carol", http.StatusOK) // declared, and it is her
	who("rt_all", http.StatusOK)   // alice: declared nothing

	ledger.mu.Lock()
	ledger.subjects["alice"] = "p-the-new-alice"
	ledger.mu.Unlock()
	who("rt_all", http.StatusForbidden)
	who("rt_carol", http.StatusOK)

	ledger.mu.Lock()
	ledger.err = errors.New("roster does not load")
	ledger.mu.Unlock()
	who("rt_carol", http.StatusServiceUnavailable)
}

// Which no it was is all an operator has to go on when an app's every token is
// refused. Anybody can send a key that is none, so it is not in the log of a
// server that was not asked to say it.
func TestWhyAKeyWasRefusedIsInTheDebugLog(t *testing.T) {
	keyed, k, _ := withKeys(t)
	h, _, _, _ := liveHarness(t, keyed)
	k.err = fmt.Errorf("%w: it has expired", token.ErrRefused)

	var log bytes.Buffer
	was := slog.Default()
	t.Cleanup(func() { slog.SetDefault(was) })
	for level, want := range map[slog.Level]bool{slog.LevelDebug: true, slog.LevelInfo: false} {
		log.Reset()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: level})))
		req := httptest.NewRequest("GET", "/api/whoami", nil)
		req.Header.Set("Authorization", "Bearer rt_a-secret")
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("= %d %s, want 401", rec.Code, rec.Body)
		}
		if got := strings.Contains(log.String(), "it has expired"); got != want {
			t.Errorf("at %v, said in the log = %v, want %v: %s", level, got, want, log.String())
		}
		if strings.Contains(log.String(), "rt_a-secret") {
			t.Errorf("the key is in the log: %s", log.String())
		}
	}
}
