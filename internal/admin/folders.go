package admin

import (
	"context"
	"path"
)

// DeclaredFolder is one subfolder of a group's folder that another group owns
// and writes, where it is, as `usersync roster` prints it (usersync#54):
// teams/<this group>/<path> is root:<group>, with this group's folder mode.
//
// It is declared on an `anonymous: read` group — a folder everybody may read —
// so that one team writes one subfolder of it without being listed among the
// people who write the whole.
type DeclaredFolder struct {
	// Path is the folder, relative to the declaring team's folder.
	Path string `json:"path"`
	// Group is the team that owns and writes it.
	Group string `json:"group"`
}

// FolderRoots lists every declared folder, as a person asks for it.
//
// Each is a permission domain of its own, for a reason of the same kind as a
// share's. Nothing is mounted — a rename would cross — but the trash of the
// folder around it belongs to the team around it: a member of the folder's
// group who is not in that team cannot put anything there, so every delete and
// every overwrite inside the folder would be refused. With the folder as its
// own domain its trash is inside it, made by the first of its own group to
// delete something, setgid to that group.
//
// A malformed entry, or one naming a team the roster does not have, is dropped
// as a malformed share is. So is an unreadable roster: the consequence is that
// refusal, which is loud and loses nothing.
func (a *Admin) FolderRoots(ctx context.Context) []string {
	d, err := a.cachedDeclaration(ctx)
	if err != nil {
		return nil
	}
	teams := map[string]bool{}
	for _, g := range d.Groups {
		teams[g.Name] = true
	}
	var out []string
	for _, g := range d.Groups {
		for _, f := range g.Folders {
			if !teams[f.Group] || !validRel(f.Path) {
				continue
			}
			out = append(out, path.Join(teamsDir, g.Name, f.Path))
		}
	}
	return out
}

// DomainRoots is every path inside a team's folder that is a permission domain
// of its own: both ends of each share in force, and each declared folder. It is
// what vfs.FS.Shares is given.
func (a *Admin) DomainRoots(ctx context.Context) []string {
	return append(a.ShareRoots(ctx), a.FolderRoots(ctx)...)
}
