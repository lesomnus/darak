package token

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/lesomnus/roster/terminal"
)

// Somebody's keys, made and seen and ended from here.
//
// Listing and ending are ours to ask: the service answers an app the keys that
// are for it and no others. Making one is not. A key acts as its person, so only
// they can have it made, at the account app and signed in there; what this does
// is ask, wait for their yes, and carry the key back (RFC 8628, which is how a
// television signs in).

var (
	// ErrNoKey is a key that is not this person's, not for this server, or
	// already gone. One answer for the three.
	ErrNoKey = errors.New("token: no such key")
	// ErrDenied is the person's no, where they were asked to say yes.
	ErrDenied = errors.New("token: it was not approved")
	// ErrLapsed is nobody having answered in time.
	ErrLapsed = errors.New("token: nobody approved it in time")
)

// NotMade is a yes the service would not make a key of, in its own words.
type NotMade struct{ Words string }

func (e *NotMade) Error() string { return "token: the key was not made: " + e.Words }

// Name is what a key may be called. The service names it by this and refuses any
// other, after the person has already said yes; so it is asked first.
var Name = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// MaxName bounds one.
const MaxName = 48

// Key is one of somebody's keys for this server. It has nothing of the secret,
// which nobody has but whoever was shown it.
type Key struct {
	ID   string
	Name string
	// What it was given, which is not what it can do: that is this and what its
	// person holds, and is asked at every use.
	Read, Write bool
	// Expires and Used are zero for a key that does not end and one never used.
	Created, Expires, Used time.Time
	// Revoked is one stopped at the service and left in the list there.
	Revoked bool
}

type keyRow struct {
	ID     []byte `json:"id"`
	Holder struct {
		ID []byte `json:"id"`
	} `json:"holder"`
	App struct {
		Alias string `json:"alias"`
	} `json:"app"`
	Alias       string    `json:"alias"`
	Name        string    `json:"name"`
	Methods     []string  `json:"methods"`
	DateCreated time.Time `json:"dateCreated"`
	DateExpired time.Time `json:"dateExpired"`
	DateRevoked time.Time `json:"dateRevoked"`
	DateUsed    time.Time `json:"dateUsed"`
}

// keysMost is how many pages of somebody's keys are read. A hundred a page, and
// nobody who has a thousand is reading the list.
const keysMost = 10

// Keys is somebody's keys for this server, oldest first.
func (c *Checker) Keys(ctx context.Context, person string) ([]Key, error) {
	return c.keys(ctx, person, nil)
}

func (c *Checker) keys(ctx context.Context, person string, only []byte) ([]Key, error) {
	id, err := parseID(person)
	if err != nil {
		return nil, fmt.Errorf("token: %q does not name a person", person)
	}
	filter := ref{"holder": ref{"id": id}, "app": c.named(c.cfg.App)}
	if only != nil {
		filter["ref"] = ref{"id": only}
	}
	ask := ref{
		"filters": []ref{filter},
		"size":    100,
		"select": ref{
			"holder": ref{"id": true}, "app": ref{"alias": true}, "alias": true, "name": true, "methods": true,
			"dateCreated": true, "dateExpired": true, "dateRevoked": true, "dateUsed": true,
		},
	}

	out := []Key{}
	for range keysMost {
		var page struct {
			Items []keyRow `json:"items"`
			Next  string   `json:"next"`
		}
		if err := c.call(ctx, "/roster.ApiKeyService/List", ask, &page); err != nil {
			return nil, err
		}
		for _, v := range page.Items {
			// Asked again of what came back. The filter is what the service was
			// asked, and showing somebody another's keys is not to rest on that.
			if formatID(v.Holder.ID) != formatID(id) || v.App.Alias != c.cfg.App {
				continue
			}
			k := Key{
				ID: formatID(v.ID), Name: v.Name,
				Read: gives(v.Methods, Read), Write: gives(v.Methods, Write),
				Created: v.DateCreated, Expires: v.DateExpired, Used: v.DateUsed,
				Revoked: !v.DateRevoked.IsZero(),
			}
			if k.Name == "" {
				k.Name = v.Alias
			}
			out = append(out, k)
		}
		if page.Next == "" {
			break
		}
		ask["after"] = page.Next
	}
	return out, nil
}

// End ends one of somebody's keys. It is refused here from now, and not from
// when what this server remembers of it runs out.
func (c *Checker) End(ctx context.Context, person, key string) error {
	id, err := parseID(key)
	if err != nil {
		return ErrNoKey
	}
	// Ours to erase is any key for this server, whoever's; so whose it is is
	// asked before and not assumed of whoever names it.
	mine, err := c.keys(ctx, person, id)
	if err != nil {
		return err
	}
	if len(mine) != 1 || mine[0].ID != formatID(id) {
		return ErrNoKey
	}
	if err := c.call(ctx, "/roster.ApiKeyService/Erase", ref{"id": id}, nil); err != nil {
		return err
	}
	c.callers.Recheck(person)
	return nil
}

// Asking is a key somebody wants.
type Asking struct {
	Name  string
	Write bool // and reading; a key that only writes is nobody's
	Ends  time.Time
}

// Asked is one the service is waiting for somebody's yes to.
type Asked struct {
	// Approve is where they say it, and Code is what that page shows them, so
	// that they can see it is this one.
	Approve, Code string
	Expires       time.Time

	begun terminal.Begun
}

// Ask asks for a key. Nothing is made until somebody says yes at Approve, and
// the key is then whoever's that was: who that is has to be checked.
func (c *Checker) Ask(ctx context.Context, a Asking) (Asked, error) {
	allow := []string{Read}
	if a.Write {
		allow = append(allow, Write)
	}
	b, err := c.account.Begin(ctx, terminal.Asking{Name: a.Name, App: c.cfg.App, Allow: allow, DateExpired: a.Ends})
	if err != nil {
		if no, ok := errors.AsType[*terminal.Refused](err); ok {
			if no.Status == http.StatusNotImplemented {
				return Asked{}, fmt.Errorf("%w: the account app does not make keys this way (`account.terminal` is off there)", ErrUnavailable)
			}
			if no.Status < 500 && no.Status != http.StatusTooManyRequests {
				return Asked{}, &NotMade{Words: no.Words}
			}
		}
		return Asked{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	at := b.VerificationUriComplete
	if at == "" {
		at = b.VerificationUri
	}
	// It becomes a link on our page.
	if b.DeviceCode == "" || !isWeb(at) {
		return Asked{}, fmt.Errorf("%w: the account app answered no address to approve it at", ErrUnavailable)
	}
	return Asked{Approve: at, Code: b.UserCode, Expires: b.Expires, begun: b}, nil
}

// Wait waits for the yes and answers the key, once: this is the only time anybody
// is told it. It is ErrDenied, ErrLapsed or a *NotMade where there is none.
func (c *Checker) Wait(ctx context.Context, a Asked) (string, error) {
	for {
		key, err := c.account.Wait(ctx, a.begun)
		switch {
		case err == nil:
			return key, nil
		case errors.Is(err, terminal.ErrDenied):
			return "", ErrDenied
		case errors.Is(err, terminal.ErrExpired):
			return "", ErrLapsed
		case ctx.Err() != nil:
			return "", ctx.Err()
		}
		no, ok := errors.AsType[*terminal.Refused](err)
		if !ok {
			return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		if no.Status < 500 && no.Status != http.StatusTooManyRequests {
			return "", &NotMade{Words: no.Words}
		}
		// Not an answer about this key: too many of us asking at once, or a proxy
		// saying the account app is being replaced. The code is good until it
		// lapses, and Wait keeps to the interval before it asks again.
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(min(no.RetryAfter, time.Until(a.Expires))):
		}
	}
}

// gives is whether a key was given a method. One made at the service by hand may
// say it with a pattern, `/darak.*/*`.
func gives(methods []string, want string) bool {
	for _, m := range methods {
		if ok, err := path.Match(m, want); ok && err == nil {
			return true
		}
	}
	return false
}

func isWeb(at string) bool {
	u, err := url.Parse(at)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// The service writes an identifier as sixteen bytes in a message and as a UUID in
// a `sub`.
func parseID(v string) ([]byte, error) {
	b, err := hex.DecodeString(strings.ReplaceAll(v, "-", ""))
	if err == nil && len(b) != 16 {
		err = errors.New("not an identifier")
	}
	return b, err
}

func formatID(b []byte) string {
	if len(b) != 16 {
		return ""
	}
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
