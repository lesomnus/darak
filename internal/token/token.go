// Package token answers whose a key is that a request came with, and what it
// may do here.
//
// The keys are not ours. A person makes one at the identity service
// (lesomnus/roster — not roster.yaml, which is the ledger of accounts), says
// there what it may do and when it ends, and ends it there. This asks about one
// that arrived and keeps nothing: there is no token table here to leak, to back
// up, or to forget when somebody leaves.
//
// It is the only package that knows that service. The server sees Caller and
// two errors, so what answers could be something else, and a deployment without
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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lesomnus/roster/bearer"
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
	// what its owner sees in their list.
	Key string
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
	return &Checker{cfg: cfg, callers: callers, http: h}, nil
}

// Check answers about a key. What it says is up to half a minute old: that is
// how late a key ended over there stops working here.
func (c *Checker) Check(ctx context.Context, key string) (Caller, error) {
	who, err := c.callers.Key(ctx, key)
	switch {
	case err == nil:
	case errors.Is(err, bearer.ErrRefused):
		return Caller{}, fmt.Errorf("%w: %v", ErrRefused, err)
	case errors.Is(err, bearer.ErrUnreachable):
		return Caller{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	default:
		return Caller{}, err // the request ended; nobody is waiting for an answer
	}
	return Caller{
		Person: who.Holder,
		Key:    who.Credential,
		Read:   who.May(Read),
		Write:  who.May(Write),
	}, nil
}

// enrolTimeout bounds one asking. Nobody waits for it; see Enrol.
const enrolTimeout = 10 * time.Second

// Enrol lets a person make keys for this server, by putting them in our group
// at the service. Being in it already is the ordinary case and is not an error.
//
// It grants nothing here: a key does no more than its person may do with a
// password, and the kernel is what says what that is.
func (c *Checker) Enrol(ctx context.Context, person string) error {
	if c.cfg.Group == "" {
		return nil
	}
	id, err := hex.DecodeString(strings.ReplaceAll(person, "-", ""))
	if err != nil || len(id) != 16 {
		return fmt.Errorf("token: %q does not name a person", person)
	}

	type ref map[string]any
	body, err := json.Marshal(ref{
		"holder": ref{"id": id},
		"group":  ref{"slug": ref{"alias": c.cfg.Group, "tenant": ref{"alias": c.cfg.Tenant}}},
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, enrolTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Roster+"/roster.GroupMembershipService/Add", bytes.NewReader(body))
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
	if res.StatusCode == http.StatusOK {
		return nil
	}

	var no struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	_ = json.Unmarshal(raw, &no)
	if no.Code == "already_exists" {
		return nil
	}
	return fmt.Errorf("token: %s refused to put somebody in %q: %s %s", c.cfg.Roster, c.cfg.Group, res.Status, no.Message)
}
