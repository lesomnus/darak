package admin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lesomnus/darak/internal/live"
)

// Permissions, changed live.
//
// darak decides who may make a change; the live layer records it; usersync, in
// every pod that serves data, merges it over git and applies it within seconds.
// The live layer wins over git for permissions — that is what makes a
// revocation immediate — but it can only narrow an account, never re-enable one
// git has stopped, and it can create nothing. See internal/live.

// ErrNoLive is returned when a change needs the live layer and this server was
// started without one.
var ErrNoLive = errors.New("admin: no live layer configured (-live-overlay)")

// ErrGitSuspended is returned for resuming an account git itself has stopped:
// there is nothing in the live layer to lift, and the live layer may not widen.
var ErrGitSuspended = errors.New("admin: the account is suspended in the roster (git); only a roster change can resume it")

// ErrInvalidGrant is a change that names something it cannot apply to.
var ErrInvalidGrant = errors.New("admin: invalid change")

// ErrRosterMoved is returned when the live layer kept changing between reading
// the roster and writing the change decided from it. Nothing was written. If it
// happens on every change, usersync's `overlay:` and -live-overlay are probably
// not the same file.
var ErrRosterMoved = errors.New("admin: the roster changed while the change was being made; try again")

// errStaleRoster is one attempt finding that the roster it decided from merged
// a different overlay than the one it has now locked.
var errStaleRoster = errors.New("admin: the roster was read from another overlay generation")

// grantAttempts bounds how often SetGrants reads the roster again. Each miss
// means the overlay changed during one `usersync roster`, so a third is not bad
// luck but something the caller should hear about.
const grantAttempts = 3

// Grant is one change to one of a group's lists: give Name the role (On) or
// take it away (!On).
type Grant struct {
	Team  string     `json:"team"`
	Field live.Field `json:"field"`
	// Name is an account for members and owners, a group for readers.
	Name string `json:"name"`
	On   bool   `json:"on"`
}

// SetGrants applies grants as one write of the live layer, on behalf of actor,
// and returns the generation to wait for.
//
// Who may: an administrator, anything; a team's owner, that team's members and
// nothing else. Authorization is total — one change the actor may not make
// refuses the whole batch, so a batch cannot carry a change past the check by
// sitting among permitted ones.
//
// What each change becomes is decided against the effective roster, so the
// live layer holds the least that produces the result:
//
//	grant  a name git revoked live   → drop the revocation (back to git)
//	grant  a name nobody has given   → an add
//	revoke a name the live layer added → drop the add (back to git)
//	revoke a name git gave           → a remove: the revocation
//
// and a change that is already true writes nothing.
//
// Reading the roster takes a subprocess, which is too long to hold the live
// layer's lock for. So it is read first, and the write goes ahead only if the
// overlay it merged is still the one there; otherwise all of it, the
// authorization included, is done again from a fresh read.
func (a *Admin) SetGrants(ctx context.Context, actor string, grants []Grant, reason string) (uint64, error) {
	if len(grants) == 0 {
		return 0, nil
	}
	if a.cfg.Live == nil {
		return 0, ErrNoLive
	}
	var stale error
	for range grantAttempts {
		gen, err := a.trySetGrants(ctx, actor, grants, reason)
		if !errors.Is(err, errStaleRoster) {
			return gen, err
		}
		stale = err
	}
	return 0, fmt.Errorf("%w: %w", ErrRosterMoved, stale)
}

// trySetGrants is one attempt of SetGrants. It returns errStaleRoster, having
// written nothing, if the overlay moved after the roster was read.
func (a *Admin) trySetGrants(ctx context.Context, actor string, grants []Grant, reason string) (uint64, error) {
	d, err := a.Declaration(ctx)
	if err != nil {
		return 0, err
	}
	admin, err := a.IsAdmin(ctx, actor)
	if err != nil {
		return 0, err
	}
	groups := map[string]DeclaredGroup{}
	for _, g := range d.Groups {
		groups[g.Name] = g
	}
	users := map[string]bool{}
	for _, u := range d.Users {
		users[u.Name] = u.Status != "reserved"
	}

	for _, g := range grants {
		grp, ok := groups[g.Team]
		if !ok {
			// An unknown team reads as one the actor does not own — a stranger
			// learns nothing about which teams exist.
			return 0, fmt.Errorf("%w: %q", ErrNotOwner, g.Team)
		}
		if !admin && (g.Field != live.Members || !slices.Contains(grp.Owners, actor)) {
			return 0, fmt.Errorf("%w: %q", ErrNotOwner, g.Team)
		}
		switch g.Field {
		case live.Members, live.Owners:
			if !users[g.Name] {
				return 0, fmt.Errorf("%w: %q", ErrUnknownUser, g.Name)
			}
			if g.Field == live.Members && grp.All {
				return 0, fmt.Errorf("%w: %q is every user of a cohort; its members are not edited", ErrInvalidGrant, g.Team)
			}
		case live.Readers:
			if _, ok := groups[g.Name]; !ok || g.Name == g.Team {
				return 0, fmt.Errorf("%w: %q cannot read %q", ErrInvalidGrant, g.Name, g.Team)
			}
		default:
			return 0, fmt.Errorf("%w: field %q", ErrInvalidGrant, g.Field)
		}
	}

	now := a.now()
	gen, err := a.cfg.Live.Update(func(o *live.Overlay) (bool, error) {
		if d.Source != nil && d.Source.OverlayGeneration != o.Generation {
			return false, fmt.Errorf("%w: the roster merged generation %d, the overlay is at %d",
				errStaleRoster, d.Source.OverlayGeneration, o.Generation)
		}
		// Every operation is decided first, then what git already agrees with
		// is pruned, then the operations are written. The issues describe the
		// overlay as it was before this write and name an entry without saying
		// what it did, so pruning last would take a decision made here for the
		// stale entry it replaces — and a revocation would vanish as it was
		// made.
		var ops []func()
		for _, g := range grants {
			grp := groups[g.Team]
			effective := listOf(grp, g.Field)
			diff := grp.Live.diff(g.Field)
			has := slices.Contains(effective, g.Name)
			entry := live.Entry{Name: g.Name, By: actor, At: now, Reason: reason}
			switch {
			case g.On && slices.Contains(diff.Removed, g.Name),
				!g.On && slices.Contains(diff.Added, g.Name):
				ops = append(ops, func() { o.Clear(g.Team, g.Field, g.Name) })
			case g.On && !has:
				entry.Op = live.Add
				ops = append(ops, func() { o.Set(g.Team, g.Field, entry) })
			case !g.On && has:
				entry.Op = live.Remove
				ops = append(ops, func() { o.Set(g.Team, g.Field, entry) })
			}
		}
		if len(ops) == 0 {
			return false, nil
		}
		if d.Source != nil {
			o.Prune(d.Source.Issues)
		}
		for _, op := range ops {
			op()
		}
		return true, nil
	})
	a.forgetDeclaration()
	return gen, err
}

func listOf(g DeclaredGroup, f live.Field) []string {
	switch f {
	case live.Members:
		return g.Members
	case live.Owners:
		return g.Owners
	default:
		return g.Readers
	}
}

// Suspend stops an account now, from the live layer: usersync disables it in
// every pod and closes its SMB sessions. The caller closes its web sessions and
// helper — this records the decision, and the rest of darak acts on it too.
// Administrators only.
//
// An account may be suspended already: asking again is how the caller tries once
// more to close its sessions. When it was stopped, and by whom, stays as it was,
// and so does why unless another reason is given. If none of it changes nothing
// is written, and the generation is the one there is.
func (a *Admin) Suspend(ctx context.Context, actor, user, reason string) (uint64, error) {
	if err := a.mayEditLive(ctx, actor); err != nil {
		return 0, err
	}
	d, err := a.Declaration(ctx)
	if err != nil {
		return 0, err
	}
	u, ok := findUser(d, user)
	if !ok || u.Status == "reserved" {
		return 0, fmt.Errorf("%w: %q", ErrUnknownUser, user)
	}
	if u.Status == live.Suspended && u.StatusOrigin == "" {
		// git has it stopped already; nothing to add.
		return d.liveGeneration(), nil
	}
	gen, err := a.cfg.Live.Update(func(o *live.Overlay) (bool, error) {
		u := live.User{Name: user, By: actor, At: a.now(), Reason: strings.TrimSpace(reason)}
		if i := slices.IndexFunc(o.Users, func(x live.User) bool { return x.Name == user }); i >= 0 {
			was := o.Users[i]
			if u.Reason == "" || u.Reason == was.Reason {
				return false, nil
			}
			u.By, u.At = was.By, was.At
		}
		o.Suspend(u)
		return true, nil
	})
	a.forgetDeclaration()
	return gen, err
}

// Resume lifts a suspension the live layer made. One git made is refused:
// the live layer may narrow an account, never widen it.
func (a *Admin) Resume(ctx context.Context, actor, user string) (uint64, error) {
	if err := a.mayEditLive(ctx, actor); err != nil {
		return 0, err
	}
	d, err := a.Declaration(ctx)
	if err != nil {
		return 0, err
	}
	u, ok := findUser(d, user)
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnknownUser, user)
	}
	if u.Status != "active" && u.StatusOrigin != "live" {
		return 0, ErrGitSuspended
	}
	gen, err := a.cfg.Live.Update(func(o *live.Overlay) (bool, error) {
		before := len(o.Users)
		o.Resume(user)
		return len(o.Users) != before, nil
	})
	a.forgetDeclaration()
	return gen, err
}

func (a *Admin) mayEditLive(ctx context.Context, actor string) error {
	if a.cfg.Live == nil {
		return ErrNoLive
	}
	ok, err := a.IsAdmin(ctx, actor)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotAdmin
	}
	return nil
}

func findUser(d *Declaration, name string) (DeclaredUser, bool) {
	for _, u := range d.Users {
		if u.Name == name {
			return u, true
		}
	}
	return DeclaredUser{}, false
}

func (d *Declaration) liveGeneration() uint64 {
	if d.Source == nil {
		return 0
	}
	return d.Source.OverlayGeneration
}

// forgetDeclaration drops the cached roster so path routing reflects a change
// as soon as usersync does, rather than up to declTTL later.
func (a *Admin) forgetDeclaration() {
	a.decls.mu.Lock()
	a.decls.decl = nil
	a.decls.mu.Unlock()
}

// LiveState is the live layer as the operator page shows it.
type LiveState struct {
	// Enabled is false when this server has no live layer; the page then says
	// changes are made in the roster only.
	Enabled bool `json:"enabled"`
	// Generation is the live layer's, on disk now.
	Generation uint64 `json:"generation"`
	// Source is what usersync merged: the git roster's hash, the generation it
	// read, and the entries it did not apply.
	Source *Source `json:"source,omitempty"`
	// Pods is what each pod reports having applied.
	Pods []live.PodStatus `json:"pods"`
	// Overlay is the live layer itself, for the "copy into the roster" view.
	Overlay *live.Overlay `json:"overlay,omitempty"`
	// Effective is the merged roster, annotated with where each line came from,
	// exactly as usersync renders it — the merge has one implementation, and
	// this is it.
	Effective string `json:"effective"`
	// EffectiveError is set when usersync could not render it.
	EffectiveError string `json:"effective_error,omitempty"`
}

// Live reports the live layer, what each pod has applied, and the effective
// roster.
func (a *Admin) Live(ctx context.Context) (*LiveState, error) {
	st := &LiveState{Enabled: a.cfg.Live != nil, Pods: []live.PodStatus{}}
	if a.cfg.Live != nil {
		o, err := a.cfg.Live.Read()
		if err != nil {
			return nil, err
		}
		st.Generation = o.Generation
		st.Overlay = &o
	}
	pods, err := live.ReadStatuses(a.cfg.LiveStatus)
	if err != nil {
		return nil, err
	}
	if pods != nil {
		st.Pods = pods
	}
	if d, err := a.Declaration(ctx); err == nil {
		st.Source = d.Source
	}
	out, err := a.cfg.Runner.Run(ctx, "", a.cfg.UsersyncBin, "roster", "--annotated")
	if err != nil {
		st.EffectiveError = err.Error()
	} else {
		st.Effective = out
	}
	return st, nil
}

// Applied reports whether every pod has applied generation gen, whether one
// failed, and what each said.
func (a *Admin) Applied(gen uint64) (all, failed bool, pods []live.PodStatus, err error) {
	pods, err = live.ReadStatuses(a.cfg.LiveStatus)
	if err != nil {
		return false, false, nil, err
	}
	all, failed = live.Applied(pods, gen)
	return all, failed, pods, nil
}
