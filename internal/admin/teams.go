package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lesomnus/darak/internal/live"
	"github.com/lesomnus/darak/internal/run"
)

// Team membership, delegated.
//
// Two authorities meet here and they are deliberately not the same one.
// Membership in the `admin` POSIX group opens the operator page and everything
// on it. Being listed in a group's `owners` opens exactly one thing: adding and
// removing members of THAT group. An owner is not a small administrator, and an
// administrator does not become an owner by being one — an admin who is also
// meant to run a team is listed in its owners like anybody else.
//
// The declaration is read from `usersync roster`, not from the system, and not
// from /etc/gshadow where usersync mirrors it. gshadow normally agrees, but
// "normally" is not what an authorization check should rest on, and anyone able
// to write gshadow could otherwise grant themselves the delegation.

// ErrNotOwner is returned when the caller does not own the group.
var ErrNotOwner = errors.New("admin: not an owner of this team")

// Declaration is the EFFECTIVE roster, as `usersync roster` prints it: git
// with the live layer applied (lesomnus/usersync#36), each change marked with
// where it came from. Without a live layer configured it is git as written.
// The shape is usersync's documented interface (usersync docs/interface.md).
type Declaration struct {
	// Schema is usersync's version of this shape. One outside
	// [minRosterSchema, rosterSchema] is refused: a newer one changed something
	// by definition this reader would misread, and an older one predates
	// `views`, without which a reader cannot be routed.
	Schema int             `json:"schema,omitempty"`
	Paths  *DeclaredPaths  `json:"paths,omitempty"`
	Groups []DeclaredGroup `json:"groups"`
	Users  []DeclaredUser  `json:"users"`
	// Source says which git roster and which live generation this is, and which
	// live entries usersync did not apply. Nil from a usersync that predates
	// the live layer.
	Source *Source `json:"source,omitempty"`
}

// Source is where an effective roster came from.
type Source struct {
	RosterSHA256      string       `json:"roster_sha256"`
	OverlayGeneration uint64       `json:"overlay_generation"`
	Issues            []live.Issue `json:"issues,omitempty"`
}

// LiveDiff is what the live layer did to one of a group's lists.
type LiveDiff struct {
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

// GroupLive is the live layer's changes to one group, as applied.
type GroupLive struct {
	Members LiveDiff `json:"members"`
	Owners  LiveDiff `json:"owners"`
	Readers LiveDiff `json:"readers"`
}

func (g *GroupLive) diff(f live.Field) LiveDiff {
	if g == nil {
		return LiveDiff{}
	}
	switch f {
	case live.Members:
		return g.Members
	case live.Owners:
		return g.Owners
	default:
		return g.Readers
	}
}

// rosterSchema is the newest `usersync roster` shape this code understands, and
// minRosterSchema the oldest. 1 added `views`; 2 moved every view into the view
// namespace without changing the shape (usersync docs/interface.md).
const (
	rosterSchema    = 2
	minRosterSchema = 1
)

// DeclaredPaths are the installation's bases as usersync is configured.
type DeclaredPaths struct {
	Home   string `json:"home"`
	Groups string `json:"groups"`
}

// DeclaredView is one read-only view a group holds: the team it shows and the
// absolute path usersync mounts it at. darak opens that path as given — where a
// view lives is usersync's to decide.
type DeclaredView struct {
	Team string `json:"team"`
	Path string `json:"path"`
}

type DeclaredGroup struct {
	Name        string   `json:"name"`
	GID         uint32   `json:"gid"`
	Description string   `json:"description,omitempty"`
	Owners      []string `json:"owners"`
	// Members are the accounts on the team — membership is declared on the group.
	Members []string `json:"members,omitempty"`
	// Readers are other groups whose members may READ this group's folder but not
	// write it. Used to compute who may enter a team folder without probing the
	// filesystem — a reader is not a member but can still open it.
	Readers []string `json:"readers,omitempty"`
	// Views is the other side of Readers: the teams this group may read, each
	// with the path of its view, as usersync mounts it.
	Views []DeclaredView `json:"views,omitempty"`
	// Live is what the live layer changed on this group, as applied. The lists
	// above already include it; this says which entries it was.
	Live *GroupLive `json:"live,omitempty"`
	// Shares are this group's subdirectories mounted, read-write, inside other
	// groups' folders. See shares.go.
	Shares []DeclaredShare `json:"shares,omitempty"`
	// Folders are this group's subfolders that another group owns and writes.
	// See folders.go.
	Folders []DeclaredFolder `json:"folders,omitempty"`
	// All is a hint that this is an `all` group (every active user, or a profile
	// cohort). Its concrete membership is already resolved into Members by
	// `usersync roster`, so this is informational only — the access and panel logic
	// read Members, not this flag.
	All bool `json:"all,omitempty"`
	// Anonymous is the folder's unauthenticated-access level: "none", "read", or
	// "write". It is what tells the interface a folder is public, so an anonymous
	// visitor can be shown where to look; the kernel still enforces the access.
	Anonymous string `json:"anonymous,omitempty"`
}

type DeclaredUser struct {
	Name     string `json:"name"`
	UID      uint32 `json:"uid"`
	FullName string `json:"full_name,omitempty"`
	Status   string `json:"status"`
	// StatusOrigin is "live" when the live layer suspended this account, and
	// empty when the status is git's.
	StatusOrigin string `json:"status_origin,omitempty"`
	// SSOSubject is whose this account is at the identity provider — that
	// person's `sub` — where git declares it, and empty where it does not.
	SSOSubject string `json:"sso_subject,omitempty"`
}

// Declaration reads the roster.
func (a *Admin) Declaration(ctx context.Context) (*Declaration, error) {
	return ReadDeclaration(ctx, a.cfg.Runner, a.cfg.UsersyncBin)
}

// ReadDeclaration runs `usersync roster` and reads what it prints. It is
// Declaration for a caller that has no Admin.
func ReadDeclaration(ctx context.Context, runner run.Runner, usersyncBin string) (*Declaration, error) {
	out, err := runner.Run(ctx, "", usersyncBin, "roster")
	if err != nil {
		return nil, fmt.Errorf("admin: read the roster: %w", err)
	}
	// usersync logs to stderr but a warning can still reach stdout ahead of the
	// report, so start at the object.
	start := strings.IndexByte(out, '{')
	if start < 0 {
		return nil, fmt.Errorf("admin: the roster output had no JSON in it")
	}
	var d Declaration
	if err := json.Unmarshal([]byte(out[start:]), &d); err != nil {
		return nil, fmt.Errorf("admin: parse the roster: %w", err)
	}
	if d.Schema > rosterSchema {
		return nil, fmt.Errorf("admin: usersync roster schema %d is newer than this darak understands (%d)", d.Schema, rosterSchema)
	}
	if d.Schema < minRosterSchema {
		return nil, fmt.Errorf("admin: usersync roster schema %d is older than this darak understands (%d–%d); it has no views to route readers by", d.Schema, minRosterSchema, rosterSchema)
	}
	return &d, nil
}

// OwnedTeams lists the groups the user may manage the membership of.
//
// Admins are NOT folded in. A page that showed an admin as the owner of every
// team would make "who is responsible for this team" unanswerable, and the two
// permissions have different shapes: an admin may do everything to accounts
// except this, and an owner may do only this.
func (a *Admin) OwnedTeams(ctx context.Context, user string) ([]string, error) {
	d, err := a.Declaration(ctx)
	if err != nil {
		return nil, err
	}
	owned := []string{}
	for _, g := range d.Groups {
		if slices.Contains(g.Owners, user) {
			owned = append(owned, g.Name)
		}
	}
	slices.Sort(owned)
	return owned, nil
}

// PublicFolder is one folder open to anonymous visitors.
type PublicFolder struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Write is true when the folder is anonymous:write (anyone may write, not
	// only read), so the interface can say which it is.
	Write bool `json:"write"`
}

// PublicFolders lists the folders the roster opens to anonymous visitors, sorted
// by name. It reads the declaration, not the system: a folder is public because
// the roster says so, which is also what usersync used to set the mode bits the
// kernel enforces.
func (a *Admin) PublicFolders(ctx context.Context) ([]PublicFolder, error) {
	d, err := a.Declaration(ctx)
	if err != nil {
		return nil, err
	}
	out := []PublicFolder{}
	for _, g := range d.Groups {
		switch g.Anonymous {
		case "read", "write":
			out = append(out, PublicFolder{Name: g.Name, Description: g.Description, Write: g.Anonymous == "write"})
		}
	}
	slices.SortFunc(out, func(x, y PublicFolder) int { return strings.Compare(x.Name, y.Name) })
	return out, nil
}

// TeamAccess reports, per declared team, whether user may ENTER its folder.
//
// It is derived from the roster, not by opening (or stat-ing) each team folder:
// the answer is a set intersection over data already parsed, so a listing of the
// `teams` root costs one roster read instead of a probe per team. A folder is
// enterable when it is world-open (anonymous read or write), when the user is in
// the team group, or when the user is in one of the team's reader groups.
//
// This is a DISPLAY hint only — a lock in the listing instead of a permission
// error on the click. The kernel still decides on every open, so a stale or
// wrong answer here mislabels an icon and grants nothing. That is also why it is
// uniform: an admin is not special for reading a team's files (there is no
// superuser), so an admin sees the same locks anyone else would.
func (a *Admin) TeamAccess(ctx context.Context, user string) (map[string]bool, error) {
	d, err := a.Declaration(ctx)
	if err != nil {
		return nil, err
	}
	// The groups this user is in — membership is declared on the group, so read it
	// there. An `all` group holds every signed-in user without listing them, so
	// the caller is in each; folding those in is what lets a folder that reads an
	// `all` group show as open rather than locked.
	mine := map[string]bool{}
	for _, g := range d.Groups {
		// `usersync roster` resolves an `all` group to its concrete cohort in
		// Members, so membership is one contains check — no need to special-case
		// `all` here (and doing so would wrongly treat `all: <profile>` as everyone).
		if slices.Contains(g.Members, user) {
			mine[g.Name] = true
		}
	}
	out := make(map[string]bool, len(d.Groups))
	for _, g := range d.Groups {
		access := g.Anonymous == "read" || g.Anonymous == "write" || mine[g.Name]
		for _, r := range g.Readers {
			if access {
				break
			}
			access = mine[r]
		}
		out[g.Name] = access
	}
	return out, nil
}

// MayManageTeam reports whether the actor can change the team's membership.
//
// An admin may, because the operator page is already the place accounts are
// managed from and withholding this one operation from the person who can reset
// everyone's password would be a distinction without a difference.
func (a *Admin) MayManageTeam(ctx context.Context, actor, team string) (bool, error) {
	admin, err := a.IsAdmin(ctx, actor)
	if err != nil {
		return false, err
	}
	if admin {
		return true, nil
	}
	owned, err := a.OwnedTeams(ctx, actor)
	if err != nil {
		return false, err
	}
	return slices.Contains(owned, team), nil
}

// SetTeamMembership adds or removes a member, on behalf of actor, in the live
// layer. It returns the overlay generation the change is in — the one to wait
// for every pod to report applied.
func (a *Admin) SetTeamMembership(ctx context.Context, actor, team, user string, member bool) (uint64, error) {
	return a.BatchSetTeamMembership(ctx, actor, []MembershipChange{{Team: team, User: user, Member: member}})
}

// MembershipChange is one staged edit to a team's membership: add User to Team,
// or remove them. It is what the page accumulates so several can be confirmed
// together.
type MembershipChange struct {
	Team   string `json:"team"`
	User   string `json:"user"`
	Member bool   `json:"member"` // true to add, false to remove
}

// BatchSetTeamMembership applies several membership changes as one write of
// the live layer, on behalf of actor.
//
// Authorization is per-team and total: if the actor may not manage even one of
// the teams named, nothing is done. A team owner is not an administrator, and a
// batch is not a loophole for touching a team they do not own by burying it
// among ones they do.
func (a *Admin) BatchSetTeamMembership(ctx context.Context, actor string, changes []MembershipChange) (uint64, error) {
	grants := make([]Grant, 0, len(changes))
	for _, c := range changes {
		grants = append(grants, Grant{Team: c.Team, Field: live.Members, Name: c.User, On: c.Member})
	}
	return a.SetGrants(ctx, actor, grants, "")
}

// TeamView is one team as its manager sees it.
type TeamView struct {
	Name        string   `json:"name"`
	GID         uint32   `json:"gid"`
	Description string   `json:"description,omitempty"`
	Owners      []string `json:"owners"`
	Members     []string `json:"members"`
	Readers     []string `json:"readers"`
	// Live is what the live layer changed on top of git — who was added and
	// who was revoked — so the panel can mark each name with where it comes
	// from and offer to restore a revoked one. Nil when nothing was.
	Live *GroupLive `json:"live,omitempty"`
	// All marks a group whose membership is every user of a cohort; its members
	// cannot be edited, only its owners and readers.
	All bool `json:"all,omitempty"`
	// Shares are the shares this team is on either end of: folders it gives
	// (Team is this team) and folders it is given (To is this team). Expired ones
	// still declared are included and marked, so the panel can say the line is
	// left over in the roster.
	Shares []Share `json:"shares,omitempty"`
}

// TeamsView is what the team panel renders from.
type TeamsView struct {
	Teams []TeamView `json:"teams"`
	// Users is every account that could be added, so the interface does not need
	// the full inventory — which an owner cannot read, being no administrator.
	Users []string `json:"users"`
}

// ManageableTeams returns the teams the actor may change, with their membership.
//
// Built from the DECLARATION rather than the system for the same reason the
// authorization is: this is the list the caller is about to edit, and showing
// them the system's version would mean the "remove" button next to a name that
// the roster does not have there.
func (a *Admin) ManageableTeams(ctx context.Context, actor string) (*TeamsView, error) {
	d, err := a.Declaration(ctx)
	if err != nil {
		return nil, err
	}
	admin, err := a.IsAdmin(ctx, actor)
	if err != nil {
		return nil, err
	}

	view := &TeamsView{Teams: []TeamView{}, Users: []string{}}
	for _, u := range d.Users {
		// A reserved entry has no account, so it cannot be put on a team.
		if u.Status != "reserved" {
			view.Users = append(view.Users, u.Name)
		}
	}
	slices.Sort(view.Users)

	shares := declaredShares(d, a.now())
	for _, g := range d.Groups {
		if !admin && !slices.Contains(g.Owners, actor) {
			continue
		}
		var mine []Share
		for _, s := range shares {
			if s.Team == g.Name || s.To == g.Name {
				mine = append(mine, s)
			}
		}
		// Membership is declared on the group; `usersync roster` already resolves an
		// `all` group to its concrete cohort (every active user, or a profile's
		// cohort) in Members, so the panel shows that list without re-expanding here.
		members := append([]string{}, g.Members...)
		slices.Sort(members)
		view.Teams = append(view.Teams, TeamView{
			Name:        g.Name,
			GID:         g.GID,
			Description: g.Description,
			Owners:      g.Owners,
			Members:     members,
			Readers:     append([]string{}, g.Readers...),
			Live:        g.Live,
			All:         g.All,
			Shares:      mine,
		})
	}
	return view, nil
}
