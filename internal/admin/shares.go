package admin

import (
	"context"
	"path"
	"slices"
	"strings"
	"time"
)

// Shares: one team's subdirectory, worked on by another team.
//
// A share is declared on the team that OWNS the folder (usersync roster
// groups[].shares) and made by usersync as a read-write, id-mapped bind mount of
// that subdirectory placed inside the receiving team's folder:
//
//	teams/<team>/<path>       the folder. Never changes, on disk or in name.
//	teams/<to>/<at>           the mount. The owner's gid shows as <to>'s gid, so
//	                          the receiving team reads and writes it with ordinary
//	                          group bits, and what they create lands on disk as
//	                          the owner's.
//
// It is the reader view (views.go) without `ro` and narrowed to a subdirectory,
// and the same thing is true of it: nothing here decides an access. The kernel
// does, on the mount. What this file does is tell the rest of darak where the
// mounts are, so that it can route a request to the one that lets the person in
// and keep the trash on the right side of a mount boundary.
//
// Nothing about a share is ever written to the files. Declaring, ending and
// expiring one changes the mount table and nothing else — the cost is one mount
// per share whatever the folder holds. See nas-design.md, ADR-1.

// DeclaredShare is one entry of a group's `shares`, as `usersync roster` prints
// it.
type DeclaredShare struct {
	// Path is the shared folder, relative to the owning team's folder.
	Path string `json:"path"`
	// To is the team it is shared with.
	To string `json:"to"`
	// At is where it is mounted, relative to the receiving team's folder.
	At string `json:"at"`
	// Until is the instant the share ends, already resolved by usersync from the
	// date the roster gives (inclusive, local time). Nil means it does not
	// expire.
	Until *time.Time `json:"until,omitempty"`
}

// Share is a declared share, resolved to the paths it joins.
type Share struct {
	// Team owns the folder.
	Team string `json:"team"`
	// Path is the folder, relative to the owning team's.
	Path string `json:"path"`
	// To is the team it is shared with.
	To string `json:"to"`
	// At is the mount point, relative to the receiving team's folder.
	At string `json:"at"`
	// Until is when the share ends; nil for never.
	Until *time.Time `json:"until,omitempty"`
	// Expired is set when Until has passed. An expired share is routed nowhere
	// and is no permission domain; it is reported only so the panel can say the
	// declaration is left over.
	Expired bool `json:"expired,omitempty"`
}

// Source is the shared folder as the owning team sees it.
func (s Share) Source() string { return path.Join(teamsDir, s.Team, s.Path) }

// Mount is the same folder as the receiving team sees it.
func (s Share) Mount() string { return path.Join(teamsDir, s.To, s.At) }

func (a *Admin) now() time.Time {
	if a.cfg.Now != nil {
		return a.cfg.Now()
	}
	return time.Now()
}

// declaredShares lists every well-formed share in a declaration, expired ones
// included and marked.
//
// usersync validates the roster before it applies it, so a malformed entry
// should not get this far; one that does is dropped rather than half-honoured.
// Dropping is the safe direction for the same reason as everywhere in this
// package: an unrouted request is refused by the kernel, and a missing domain
// root makes a delete fail at the mount boundary rather than land somewhere it
// should not.
func declaredShares(d *Declaration, now time.Time) []Share {
	teams := map[string]bool{}
	for _, g := range d.Groups {
		teams[g.Name] = true
	}
	var out []Share
	for _, g := range d.Groups {
		for _, s := range g.Shares {
			if !teams[s.To] || s.To == g.Name || !validRel(s.Path) || !validRel(s.At) {
				continue
			}
			out = append(out, Share{
				Team: g.Name, Path: s.Path, To: s.To, At: s.At, Until: s.Until,
				Expired: s.Until != nil && !now.Before(*s.Until),
			})
		}
	}
	return out
}

// activeShares is declaredShares without the expired ones.
func activeShares(d *Declaration, now time.Time) []Share {
	all := declaredShares(d, now)
	return slices.DeleteFunc(all, func(s Share) bool { return s.Expired })
}

// validRel reports whether p is a relative path that stays where it is put: not
// empty, not absolute, already clean, and with no component that climbs out or
// that names the trash.
func validRel(p string) bool {
	if p == "" || path.IsAbs(p) || path.Clean(p) != p || strings.ContainsRune(p, 0) {
		return false
	}
	for _, c := range strings.Split(p, "/") {
		if c == "." || c == ".." || c == ".trash" {
			return false
		}
	}
	return true
}

// Shares lists the shares in force now, from the cached roster.
func (a *Admin) Shares(ctx context.Context) ([]Share, error) {
	d, err := a.cachedDeclaration(ctx)
	if err != nil {
		return nil, err
	}
	return activeShares(d, a.now()), nil
}

// ShareRoots lists both ends of every share in force — each folder that is
// shared and each place one is mounted. They are what vfs treats as permission
// domains of their own: a share keeps its trash inside itself, because the
// trash of the team folder around a mount is on the other side of a mount
// boundary, and a rename across one is EXDEV.
//
// An unreadable roster yields none. The consequence is a delete inside a mount
// failing at that boundary, which is loud and loses nothing.
func (a *Admin) ShareRoots(ctx context.Context) []string {
	shares, err := a.Shares(ctx)
	if err != nil {
		return nil
	}
	out := make([]string, 0, 2*len(shares))
	for _, s := range shares {
		out = append(out, s.Source(), s.Mount())
	}
	return out
}

// ShareMark is what a listing shows on a folder that is one end of a share.
type ShareMark struct {
	// Owner is the team whose folder it is.
	Owner string `json:"owner"`
	// With is the team or teams on the other end: who it is shared with, at the
	// folder itself, and the owner, at a mount.
	With []string `json:"with"`
	// Until is the earliest end among them; absent when none of them ends.
	Until *time.Time `json:"until,omitempty"`
}

// ShareMarks maps each end of every share in force to what a listing should say
// about it. A display hint, like TeamAccess: it labels a folder and grants
// nothing.
func (a *Admin) ShareMarks(ctx context.Context) (map[string]ShareMark, error) {
	shares, err := a.Shares(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]ShareMark{}
	add := func(at, owner, with string, until *time.Time) {
		m := out[at]
		m.Owner = owner
		if !slices.Contains(m.With, with) {
			m.With = append(m.With, with)
			slices.Sort(m.With)
		}
		if until != nil && (m.Until == nil || until.Before(*m.Until)) {
			m.Until = until
		}
		out[at] = m
	}
	for _, s := range shares {
		add(s.Source(), s.Team, s.To, s.Until)
		add(s.Mount(), s.Team, s.Team, s.Until)
	}
	return out, nil
}

// shareRoute returns where a request for p should go when the user reaches it
// through a share, or "" when no share applies.
//
// A share applies when p is at or under its folder, the user is on the
// receiving team, and the user is NOT on the owning team — an owner always
// keeps their own path, exactly as a member is never sent to a reader view.
// Of several that apply, the deepest folder wins, then the receiving team's
// name: a stable choice, so identical requests go to the same place.
func shareRoute(shares []Share, mine map[string]bool, p string) string {
	var best *Share
	for i := range shares {
		s := &shares[i]
		if !mine[s.To] || mine[s.Team] {
			continue
		}
		src := s.Source()
		if p != src && !strings.HasPrefix(p, src+"/") {
			continue
		}
		if best == nil || len(src) > len(best.Source()) ||
			(len(src) == len(best.Source()) && s.To < best.To) {
			best = s
		}
	}
	if best == nil {
		return ""
	}
	return path.Join(best.Mount(), strings.TrimPrefix(p, best.Source()))
}
