package token

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lesomnus/darak/internal/sso"
)

// What an app may ask its person to let it do here, as scopes. Which app may ask
// for which is the issuer's, in the app's registration there; there is no list of
// apps here to keep in step with it.
const (
	ScopeRead  = "darak:read"
	ScopeWrite = "darak:write"
)

// Issuer verifies the access tokens of the issuer people sign in through.
type Issuer interface {
	Access(ctx context.Context, raw, audience string) (*sso.Access, error)
}

// access answers about a token an app was given for somebody who is signed in to
// it.
//
// The signature says who, and that the app was let; it was made before now, and
// says nothing of what has happened since. So the service is asked too: whether
// they are still somebody who may sign in, whether they have signed out
// everywhere since it was made, and what they hold here.
func (c *Checker) access(ctx context.Context, raw string) (Caller, error) {
	v, err := c.cfg.Issuer.Access(ctx, raw, c.cfg.Audience)
	switch {
	case err == nil:
	case errors.Is(err, sso.ErrUnavailable):
		return Caller{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	case ctx.Err() != nil:
		return Caller{}, ctx.Err()
	default:
		return Caller{}, fmt.Errorf("%w: %v", ErrRefused, err)
	}

	// An app calling as itself has no person, and its `sub` is its own name. That
	// is no identifier of the service's, so it is refused as one. The service's
	// client would refuse it too, quoting it, and at an issuer that is not the
	// service's a `sub` may be somebody's address: this error is logged.
	if id, err := parseID(v.Subject); err != nil || !strings.EqualFold(formatID(id), v.Subject) {
		return Caller{}, fmt.Errorf("%w: its `sub` is no identifier of the service's, as an app's own name is not", ErrRefused)
	}
	who, err := c.callers.Subject(ctx, v.Subject, v.Issued)
	if err != nil {
		return Caller{}, asked(err)
	}
	return Caller{
		Person: who.Holder,
		App:    v.Client,
		Read:   who.May(Read) && slices.Contains(v.Scopes, ScopeRead),
		Write:  who.May(Write) && slices.Contains(v.Scopes, ScopeWrite),
	}, nil
}
