package sso

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// slow is an issuer whose discovery document is not handed over until a test
// says so, and which counts how often it was asked for.
type slow struct {
	*issuer
	asks    atomic.Int32
	arrived chan struct{} // one for each request that reached it
	let     chan struct{} // closed when it may answer
}

func newSlowIssuer(t *testing.T) *slow {
	t.Helper()
	s := &slow{issuer: newIssuer(t), arrived: make(chan struct{}, 64), let: make(chan struct{})}
	next := s.Config.Handler
	s.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/.well-known/") {
			s.asks.Add(1)
			s.arrived <- struct{}{}
			<-s.let
		}
		next.ServeHTTP(w, r)
	})
	// Before the server is closed, which waits for what it is still answering.
	t.Cleanup(s.answer)
	return s
}

func (s *slow) answer() {
	select {
	case <-s.let:
	default:
		close(s.let)
	}
}

// soon is what a call answered, for one that must not be kept waiting. The wait
// is long only where the test has already failed.
func soon(t *testing.T, what string, c <-chan error) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: still waiting", what)
		return nil
	}
}

func warm(ctx context.Context, p *Provider) <-chan error {
	c := make(chan error, 1)
	go func() { c <- p.Warm(ctx) }()
	return c
}

// Whoever happened to ask first and left says nothing about the provider. Their
// leaving must neither end what others are waiting for nor be told to them as
// the provider being down.
func TestACallerThatLeavesIsNotAProviderThatIsDown(t *testing.T) {
	i := newSlowIssuer(t)
	p := i.provider(t)

	ctx, leave := context.WithCancel(t.Context())
	first := warm(ctx, p)
	<-i.arrived
	leave()
	if err := soon(t, "the one who left", first); !errors.Is(err, ErrUnavailable) {
		t.Errorf("the one who left: %v; want ErrUnavailable", err)
	}

	var rest []<-chan error
	for range 8 {
		rest = append(rest, warm(t.Context(), p))
	}
	i.answer()
	for _, c := range rest {
		if err := soon(t, "one who stayed", c); err != nil {
			t.Errorf("one who stayed: %v", err)
		}
	}
	if n := i.asks.Load(); n != 1 {
		t.Errorf("the issuer was asked %d times; want once", n)
	}
}

// Each caller waits as long as it said it would, whoever else is waiting for the
// same answer and however long they have.
func TestAStalledIssuerHoldsNobodyPastTheirOwnDeadline(t *testing.T) {
	i := newSlowIssuer(t)
	p := i.provider(t)
	first := warm(t.Context(), p)
	<-i.arrived

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := soon(t, "the second caller", warm(ctx, p)); !errors.Is(err, ErrUnavailable) {
		t.Errorf("the second caller: %v; want ErrUnavailable", err)
	}

	i.answer()
	if err := soon(t, "the first caller", first); err != nil {
		t.Errorf("the first caller: %v", err)
	}
}

// Nobody's leaving ends the attempt, so something else has to: the client's own
// limit, and that one is the provider's failure.
func TestADiscoveryThatNeverAnswersIsGivenUpOn(t *testing.T) {
	i := newSlowIssuer(t)
	p, err := New(Config{Issuer: i.URL, ClientID: "client", RedirectURL: "https://darak.example.com/api/sso/callback",
		Domains: []string{"example.com"}, HTTPClient: &http.Client{Timeout: 50 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := soon(t, "a caller with time to spare", warm(t.Context(), p)); !errors.Is(err, ErrUnavailable) {
			t.Errorf("err = %v; want ErrUnavailable", err)
		}
	}
	if n := i.asks.Load(); n != 1 {
		t.Errorf("the issuer was asked %d times; want once, and then the wait", n)
	}
}

// A provider that did fail is left alone for Retry, and asked again after it.
func TestAFailedDiscoveryIsNotRepeatedBeforeRetry(t *testing.T) {
	i := newIssuer(t)
	next := i.Config.Handler
	var asks atomic.Int32
	var up atomic.Bool
	i.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asks.Add(1)
		if !up.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		next.ServeHTTP(w, r)
	})
	p := i.provider(t)
	for range 3 {
		if err := p.Warm(t.Context()); !errors.Is(err, ErrUnavailable) {
			t.Errorf("err = %v; want ErrUnavailable", err)
		}
	}
	if n := asks.Load(); n != 1 {
		t.Errorf("asked %d times within Retry; want once", n)
	}

	up.Store(true)
	p.mu.Lock()
	if wait := time.Until(p.nextTry); wait <= 0 || wait > p.cfg.Retry {
		t.Errorf("the next try is in %v; want within %v", wait, p.cfg.Retry)
	}
	p.nextTry = time.Now() // as if Retry had passed
	p.mu.Unlock()
	if err := p.Warm(t.Context()); err != nil {
		t.Errorf("after Retry: %v", err)
	}
	if n := asks.Load(); n != 2 {
		t.Errorf("asked %d times in all; want twice", n)
	}
}

// http.DefaultClient waits forever, and a key fetch is not ended by the request
// that wanted it. So a deployment that says nothing still gets a limit.
func TestTheProviderIsAskedWithATimeLimit(t *testing.T) {
	p, err := New(config())
	if err != nil {
		t.Fatal(err)
	}
	c, _ := p.ctx(t.Context()).Value(oauth2.HTTPClient).(*http.Client)
	if c == nil || c.Timeout <= 0 {
		t.Errorf("the provider is asked with %+v; want a client with a timeout", c)
	}

	own := &http.Client{Timeout: time.Second}
	cfg := config()
	cfg.HTTPClient = own
	if p, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	if c, _ := p.ctx(t.Context()).Value(oauth2.HTTPClient).(*http.Client); c != own {
		t.Error("the client that was given is not the one used")
	}
}
