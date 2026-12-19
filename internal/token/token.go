// Package token answers whose a key is that a request came with, and what it
// may do here.
//
// The keys are not ours. A person makes one at the identity service
// (lesomnus/roster — not roster.yaml, which is the ledger of accounts), says
// there what it may do and when it ends, and ends it there. This asks about one
// that arrived and keeps nothing: there is no token table here to leak, to back
// up, or to forget when somebody leaves.
//
// It is the only package that knows that service. The server sees Caller, Key
// and a few errors, so what answers could be something else, and a deployment without
// it is one where this is simply not configured.
//
// What it does NOT answer is which account a person is, or whether that account
// may be used. The first is internal/identity's, by the same pin their sign-in
// made, and the second is internal/auth's gate. And none of the three answers
// which file may be opened: that is the kernel, as for everybody.
package token

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lesomnus/roster/bearer"
	"github.com/lesomnus/roster/terminal"
)

// What a key may be given here. They are written as methods because that is how
// a key is narrowed at the service; nothing serves them.
const (
	Read  = "/darak.FileService/Read"
	Write = "/darak.FileService/Write"
)

var (
	// ErrRefused is a key that is none, has ended, is for something else, or
	// whose person may no longer use one.
	ErrRefused = errors.New("token: refused")
	// ErrUnavailable means the question could not be asked. It is not a no, and
	// must not be reported as one: somebody told their key is bad goes and makes
	// another, which will not work either.
	ErrUnavailable = errors.New("token: cannot be checked right now")
)

// Caller is who a key stands for.
type Caller struct {
	// Person is their identifier at the service, which is the `sub` they sign in
	// with — and so what internal/identity has pinned.
	Person string
	// Key names the key and is nothing of its secret: what a log may hold, and
	// what its owner sees in their list. App is the app instead, where it was not
	// a key but what an app was let do for somebody signed in to it. One of the
	// two.
	Key, App string
	// What the key may do, which is never more than its person may.
	Read, Write bool
}

// Config says where the service is and who we are there.
type Config struct {
	// Roster is its data plane over HTTP.
	Roster string
	// Key is this deployment's own there.
	Key string
	// Tenant is whose people these are, by alias.
	Tenant string
	// App is what we are called there, by alias, and Account is the address of
	// its account app, where a person says yes to a key being made. Both or
	// neither: with them a person makes, sees and ends their keys from here (see
	// Ask), and without them they do at the service itself.
	App, Account string
	// Issuer and Audience let in what an app was given for somebody signed in to
	// it: an access token of the issuer's, for Audience, which is what the issuer
	// calls this server's API and is no app's name. Without them only keys are.
	Issuer   Issuer
	Audience string
	// Group is the group of ours there that holds Read and Write, by alias.
	// Somebody can only give a key what they hold, so a person is put in it when
	// they sign in (see Enrol). Empty leaves that to whoever runs the service.
	Group string

	// HTTP is what asks. Nil is a client of this package's own.
	HTTP *http.Client
}

// Checker asks the service.
type Checker struct {
	cfg     Config
	callers *bearer.Callers
	http    *http.Client
	account terminal.Account
}

// New validates the configuration. It asks nothing, so the server starts while
// the service is down: passwords, sessions and SMB do not need it.
func New(cfg Config) (*Checker, error) {
	callers, err := bearer.New(bearer.Config{At: cfg.Roster, Key: cfg.Key, Tenant: cfg.Tenant, Http: cfg.HTTP})
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	h := &http.Client{}
	if cfg.HTTP != nil {
		*h = *cfg.HTTP
	}
	// A redirect would be followed with our key on it.
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cfg.Roster = strings.TrimSuffix(cfg.Roster, "/")
	if (cfg.Issuer == nil) != (cfg.Audience == "") {
		return nil, errors.New("token: an audience needs the issuer that makes tokens for it, and the other way round")
	}
	// An app is let ask for an audience by its registration at the issuer, and
	// Hydra compares the two as URLs: scheme, host and path. `urn:a:nas` and
	// `urn:a:mail` have neither a host nor a path, so to Hydra an app allowed one
	// is allowed either. The service's login app compares them as they are written
	// and refuses the other, for everything a person signs in to; a URL is told
	// apart by Hydra itself, and so wherever a token comes from.
	if cfg.Audience != "" && !isWeb(cfg.Audience) {
		return nil, fmt.Errorf("token: the audience %q has to be a URL, such as https://nas.example.com/api: Hydra does not tell one urn: from another by itself, and which app may ask for this one would rest on the login app alone", cfg.Audience)
	}
	if (cfg.App == "") != (cfg.Account == "") {
		return nil, errors.New("token: the app's name at the service and the address of its account app go together")
	}
	if cfg.Account != "" && !isWeb(cfg.Account) {
		return nil, fmt.Errorf("token: %q is not the address of an account app, such as https://account.example.com", cfg.Account)
	}
	// What its poll carries away is a key, so it follows no redirect either.
	asking := *h
	if asking.Timeout == 0 {
		asking.Timeout = askTimeout
	}
	return &Checker{
		cfg: cfg, callers: callers, http: h,
		account: terminal.Account{At: strings.TrimSuffix(cfg.Account, "/"), Http: &asking},
	}, nil
}

// Check answers about a key, or about an app's token. What it says is up to half
// a minute old: that is how late a key ended over there stops working here.
//
// Anything that is neither is refused and goes no further. It is as likely as not
// somebody's password, typed where a key goes.
func (c *Checker) Check(ctx context.Context, raw string) (Caller, error) {
	if c.cfg.Issuer != nil && strings.HasPrefix(raw, "ey") && strings.Count(raw, ".") == 2 {
		return c.access(ctx, raw)
	}
	who, err := c.callers.Key(ctx, raw)
	if err != nil {
		return Caller{}, asked(err)
	}
	return Caller{
		Person: who.Holder,
		Key:    who.Credential,
		Read:   who.May(Read),
		Write:  who.May(Write),
	}, nil
}

// asked is the service's no, or its not being there, in this package's words.
func asked(err error) error {
	switch {
	case errors.Is(err, bearer.ErrRefused):
		return fmt.Errorf("%w: %v", ErrRefused, err)
	case errors.Is(err, bearer.ErrUnreachable):
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return err // the request ended; nobody is waiting for an answer
}

// askTimeout bounds one asking of the service.
const askTimeout = 10 * time.Second

// Enrol lets a person make keys for this server, by putting them in our group
// at the service. Being in it already is the ordinary case and is not an error.
//
// It grants nothing here: a key does no more than its person may do with a
// password, and the kernel is what says what that is.
func (c *Checker) Enrol(ctx context.Context, person string) error {
	if c.cfg.Group == "" {
		return nil
	}
	id, err := parseID(person)
	if err != nil {
		return fmt.Errorf("token: %q does not name a person", person)
	}
	err = c.call(ctx, "/roster.GroupMembershipService/Add", ref{
		"holder": ref{"id": id},
		"group":  c.named(c.cfg.Group),
	}, nil)
	if no, ok := errors.AsType[*refusal](err); ok && no.code == "already_exists" {
		return nil
	}
	return err
}

// ref is a message of the service's, as protojson writes it.
type ref map[string]any

// named is a row of our tenant's, by its alias there.
func (c *Checker) named(alias string) ref {
	return ref{"slug": ref{"alias": alias, "tenant": ref{"alias": c.cfg.Tenant}}}
}

// refusal is the service saying no to something we asked as ourselves.
type refusal struct{ method, status, code, message string }

func (r *refusal) Error() string {
	return fmt.Sprintf("token: %s was refused: %s %s", r.method, r.status, r.message)
}

// call asks the service for one thing as this server, in our tenant. Not
// reaching it is ErrUnavailable and a no is a *refusal.
func (c *Checker) call(ctx context.Context, method string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Roster+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Authorization", "Bearer "+c.cfg.Key)
	req.Header.Set("roster-at", "@"+c.cfg.Tenant)
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if res.StatusCode == http.StatusOK {
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrUnavailable, method, err)
		}
		return nil
	}

	var no struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &no)
	return &refusal{method: method, status: res.Status, code: no.Code, message: no.Message}
}
