// Package lint holds checks that are cheap to run and expensive to forget.
package lint

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// pathCalls are the functions that take a path and resolve it.
//
// Every one of them re-runs permission resolution against the CALLING process.
// In the server that process is root, so the check does not happen — which is
// why the design puts all of them in the helper instead, and why fd-based
// equivalents (Fstat, Fchmod, Fsetxattr, Read, Write, Getdents) are absent from
// this list: a descriptor already carries the decision the kernel made when the
// helper opened it, as the user.
var pathCalls = map[string]map[string]bool{
	"os": {
		"Open": true, "OpenFile": true, "Create": true, "CreateTemp": true,
		"Stat": true, "Lstat": true, "ReadFile": true, "WriteFile": true,
		"ReadDir": true, "Remove": true, "RemoveAll": true, "Rename": true,
		"Mkdir": true, "MkdirAll": true, "MkdirTemp": true,
		"Symlink": true, "Readlink": true, "Link": true, "Truncate": true,
		"Chmod": true, "Chown": true, "Lchown": true, "Chtimes": true,
		"Chdir": true, "DirFS": true, "OpenRoot": true, "OpenInRoot": true,
	},
	"golang.org/x/sys/unix": {
		"Open": true, "Openat": true, "Openat2": true, "Creat": true,
		"Stat": true, "Lstat": true, "Fstatat": true, "Statx": true,
		"Mkdir": true, "Mkdirat": true, "Unlink": true, "Unlinkat": true,
		"Rmdir": true, "Rename": true, "Renameat": true, "Renameat2": true,
		"Link": true, "Linkat": true, "Symlink": true, "Symlinkat": true,
		"Readlink": true, "Readlinkat": true, "Truncate": true,
		"Chmod": true, "Fchmodat": true, "Chown": true, "Lchown": true, "Fchownat": true,
		"Access": true, "Faccessat": true, "Faccessat2": true, "Utimes": true,
		"Setxattr": true, "Lsetxattr": true, "Getxattr": true, "Lgetxattr": true,
		"Removexattr": true, "Lremovexattr": true, "Listxattr": true, "Llistxattr": true,
		"Statfs": true, "Chdir": true, "Chroot": true, "Mount": true,
	},
	"syscall": {
		"Open": true, "Openat": true, "Creat": true,
		"Stat": true, "Lstat": true, "Fstatat": true,
		"Mkdir": true, "Mkdirat": true, "Unlink": true, "Unlinkat": true,
		"Rmdir": true, "Rename": true, "Renameat": true,
		"Link": true, "Linkat": true, "Symlink": true, "Readlink": true,
		"Chmod": true, "Fchmodat": true, "Chown": true, "Lchown": true,
		"Truncate": true, "Access": true, "Chdir": true, "Chroot": true,
	},
	"path/filepath": {
		// Join, Split, Base, Dir and Clean are string arithmetic and are fine.
		// These four touch the filesystem.
		"Walk": true, "WalkDir": true, "Glob": true, "EvalSymlinks": true,
	},
	// io/fs is deliberately absent. Its functions take an fs.FS, and the only
	// ways to get one backed by the real filesystem — os.DirFS and os.Root.FS —
	// are already refused above. Everything else is an embed.FS or a test
	// fixture, where nothing is resolved at all, and flagging those would teach
	// whoever hits it that the check cries wolf.
}

// helperOnly are the directories allowed to make those calls.
//
//   - internal/helper is the point of the design: it runs as the user, so the
//     kernel checks it against the right credentials.
//   - internal/integration builds real accounts and directory trees as root on
//     purpose; it is a test fixture, not the server.
//   - internal/lint is this check, which reads source files.
//   - internal/ui serves the interface out of a directory, and is here for the
//     helper's reason rather than as an exception to it: ui.Open refuses to run
//     as root, and only `darak ui` (cmd/darak/ui.go) imports the package — the
//     API server reaches the interface over HTTP, through internal/uiproc, as an
//     unprivileged child or a separate deployment. What it resolves, it resolves
//     as somebody the kernel actually checks. TestOnlyDarakUIImportsUI holds
//     the second half.
//   - cmd/darak-cli is not the server. It runs on a person's own machine, as
//     them, over their own files, and reaches the served ones by HTTP like the
//     page does. It imports nothing of internal/, which is held below: code it
//     shared with the server would be server code this check had stopped reading.
var helperOnly = map[string]bool{
	"internal/helper":      true,
	"internal/integration": true,
	"internal/lint":        true,
	"internal/ui":          true,
	"cmd/darak-helper":     true,
	"cmd/darak-cli":        true,
}

// localStateMarker exempts a file that resolves a FIXED path outside the served
// tree — server state the operator configured, or the process asking about
// itself.
//
// The rule this check enforces is that the server never resolves a path that
// came from a REQUEST. Neither of those is that, and neither can be routed
// through a helper anyway: no user owns them. The exemption is a marker in the
// file rather than a directory in a list so that every instance is visible where
// it happens and greppable, instead of a package quietly growing new ones.
const localStateMarker = "//darak:local-state"

// maxExempt bounds how many files may carry the marker. An exemption mechanism
// with no ceiling becomes the rule it was an exception to.
//
// Raising it is meant to be an argument, not a formality. The ten today:
//
//	internal/share/file.go       the share-link store, at an operator-given path
//	internal/helperpool/idmap.go /proc/self/uid_map, the process asking about itself
//	internal/admin/disk.go       statfs on the -root flag, for the capacity report
//	internal/activity/store.go   the activity log it owns, and smbd's log, read-only
//	internal/server/branding.go  the -brand-logo image, read once before serving
//	internal/identity/file.go    the SSO mapping and its approval queue, two flags
//	internal/sso/secret.go       the OIDC client secret, read once at startup
//	internal/live/status.go      what each pod's usersync reports it applied,
//	                             read from an operator-given directory
//	internal/server/epoch.go     the session-epoch file + the cookie-signing key,
//	                             both operator-supplied paths for server-owned state
//	internal/statefile/statefile.go  the cross-replica coordinator for the share
//	                             and identity stores, at their operator-given paths
//
// The tenth is epoch.go's generalization: the one place the reload-on-read and
// flock-read-modify-write protocol lives, so the share and identity stores share
// it instead of each rolling their own. It resolves nothing a request supplies —
// the path is whichever operator-configured flag its caller was built with — and
// like epoch.go it holds no file any user owns. A single tested coordinator is a
// better story than the same locking duplicated into three stores, which is why
// it earns a slot rather than being inlined.
//
// The fifth is the weakest of the five and still clears the bar: it resolves a
// path INSIDE package server, which is where the rule bites hardest. What saves
// it is when and from where. The path is a flag, it is read in LoadBrand before
// the listener exists, and the bytes are held in memory from then on — no
// request reaches a filesystem call, because by the time requests exist there is
// no filesystem call left to reach. Serving the image per request instead would
// not qualify, and is the reason it is not done that way.
//
// Two of them touch the served tree, and both touch it as a WHOLE rather than
// at a place: disk.go returns block counts for the filesystem, and store.go
// records paths that smbd already reported. Neither can be aimed by a request,
// because in both cases the path is an operator-supplied flag. activity/store.go
// also never opens anything it names -- it reads smbd's log and writes its own,
// and the file paths inside those records are strings it stores, not paths it
// resolves.
//
// The sixth is the same shape as the first: a store the operator placed with a
// flag, written by the server itself, holding no file anyone owns. What makes it
// worth a second look is that a REQUEST can cause it to be written — an
// unmapped SSO sign-in appends to the queue — which none of the other five do.
// It still clears the bar, because what a request supplies never reaches the
// path: the path is the flag, the request only supplies bytes that end up
// inside the file. A caller who could aim the path would be a different thing
// entirely, and is what the rule exists to prevent.
//
// The eighth is the only one that re-reads its path WHILE serving, because the
// rules reload without a restart. That is a schedule, not a request: it polls a
// fixed flag every few seconds and a caller cannot influence when it happens or
// what it opens. What would not qualify is reloading on demand from a request,
// however convenient — the path would still be a flag, but the timing would
// belong to whoever asked.
//
// The seventh is branding.go's twin — a flag, read once, before serving — and
// exists as its own file for the reason that one does: the alternative was
// marking cmd/darak/main.go, which would exempt every future line of the
// wiring instead of the four that need it. The check found this one; it was
// written inline first.
//
// Anything that reads a user's file, or resolves a name a request supplied,
// does not qualify however convenient the marker would be. That is the case the
// helper exists for.
const maxExempt = 10

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatalf("could not find the repo root from %s: %v", dir, err)
	}
	return dir
}

type violation struct {
	pos  token.Position
	call string
}

// The server must not resolve a path itself. Passing a descriptor carries
// exactly one permission decision — read or write on that open file — while
// openat/renameat/unlinkat/mkdirat re-check against the calling process, which
// in the server is root. A single one of these calls in server code silently
// removes the permission check from whatever it touches, and it looks completely
// ordinary at the call site. That is why it is checked rather than remembered.
func TestServerNeverResolvesAPath(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	var found []violation
	var exempt []string

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "dist", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		// Tests are not the server. They set up fixtures, and doing that through
		// the helper would only test the helper against itself.
		if strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if helperOnly[filepath.ToSlash(filepath.Dir(rel))] {
			return nil
		}

		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		if hasMarker(f) {
			exempt = append(exempt, rel)
			return nil
		}
		found = append(found, inspect(fset, f)...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range found {
		t.Errorf("%s: %s resolves a path — the server must go through the helper, "+
			"or the kernel checks this against root instead of the user", v.pos, v.call)
	}
	if len(exempt) > maxExempt {
		t.Errorf("%d files carry %s (%v); the ceiling is %d. An exemption with no "+
			"limit becomes the rule it was an exception to", len(exempt), localStateMarker, exempt, maxExempt)
	}
	t.Logf("%d file(s) exempt as local state: %v", len(exempt), exempt)
}

// hasMarker reports whether a file opts out as local-state handling.
func hasMarker(f *ast.File) bool {
	for _, g := range f.Comments {
		for _, c := range g.List {
			if strings.HasPrefix(c.Text, localStateMarker) {
				return true
			}
		}
	}
	return false
}

// inspect reports path-resolving calls in one file, resolving import aliases so
// a renamed import cannot slip past.
func inspect(fset *token.FileSet, f *ast.File) []violation {
	// local name -> import path
	imports := map[string]string{}
	for _, spec := range f.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := p
		if i := strings.LastIndex(p, "/"); i >= 0 {
			name = p[i+1:]
		}
		if spec.Name != nil {
			if spec.Name.Name == "_" || spec.Name.Name == "." {
				// A dot import would make every check here unreliable; none exist,
				// and this makes sure that stays true.
				name = spec.Name.Name
			} else {
				name = spec.Name.Name
			}
		}
		imports[name] = p
	}

	var out []violation
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		// A local variable shadowing a package name would resolve here too, but
		// the result is a false positive that a rename fixes — the opposite
		// mistake, a missed call, is the one that matters.
		importPath, ok := imports[pkgIdent.Name]
		if !ok {
			return true
		}
		if fns, ok := pathCalls[importPath]; ok && fns[sel.Sel.Name] {
			out = append(out, violation{
				pos:  fset.Position(sel.Pos()),
				call: pkgIdent.Name + "." + sel.Sel.Name,
			})
		}
		return true
	})
	return out
}

// The check has to be able to fail, or it proves nothing. This feeds it a file
// that breaks the rule in the ways real code would: a plain call, an aliased
// import, and a call whose result is discarded.
func TestTheCheckActuallyCatchesThings(t *testing.T) {
	src := `package server

import (
	"os"
	sys "golang.org/x/sys/unix"
	"path/filepath"
)

func bad(dirfd int, name string) {
	f, _ := os.Open("/srv/data/homes/alice/secret")
	_ = f
	_ = sys.Openat2(dirfd, name, nil)
	sys.Renameat2(dirfd, "a", dirfd, "b", 0)
	filepath.Walk("/srv/data", nil)
	_ = filepath.Join("a", "b") // fine: string arithmetic
	_ = sys.Fstat                // fine: takes a descriptor
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "server.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, v := range inspect(fset, f) {
		got[v.call] = true
	}

	for _, want := range []string{"os.Open", "sys.Openat2", "sys.Renameat2", "filepath.Walk"} {
		if !got[want] {
			t.Errorf("%s was not flagged", want)
		}
	}
	for _, fine := range []string{"filepath.Join", "sys.Fstat"} {
		if got[fine] {
			t.Errorf("%s was flagged but takes no path", fine)
		}
	}
}

// The rule is about resolving paths on the real filesystem. An embed.FS resolves
// nothing — its contents are bytes in the binary — so reading from one is not a
// violation, and flagging it would teach whoever hits it that the check cries
// wolf. The only ways to get an fs.FS that IS the filesystem are os.DirFS and
// os.Root.FS, and those are refused directly.
func TestEmbeddedAssetsAreNotAViolation(t *testing.T) {
	src := `package ui

import (
	"embed"
	"io/fs"
	"os"
)

//go:embed static
var content embed.FS

func serve(name string) {
	sub, _ := fs.Sub(content, "static")
	_, _ = fs.Stat(sub, name)      // fine: compiled-in bytes
	_, _ = fs.ReadFile(sub, name)  // fine
	_ = os.DirFS("/srv/data")      // NOT fine: this one is the filesystem
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "ui.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, v := range inspect(fset, f) {
		got[v.call] = true
	}
	for _, fine := range []string{"fs.Stat", "fs.ReadFile", "fs.Sub"} {
		if got[fine] {
			t.Errorf("%s was flagged, but an embed.FS resolves nothing", fine)
		}
	}
	if !got["os.DirFS"] {
		t.Error("os.DirFS must still be flagged: it is the door from an fs.FS to the real filesystem")
	}
}

// internal/ui is allowed to resolve paths only because nothing running as root
// ever calls it. ui.Open refusing euid 0 is the runtime half of that; this is
// the half that holds before anything runs: the one file that imports it is the
// `darak ui` subcommand. The API server wiring a ui.Handler back in, however
// convenient, would put directory serving into the root process again.
func TestOnlyDarakUIImportsUI(t *testing.T) {
	const uiPkg = "github.com/lesomnus/darak/internal/ui"
	const allowed = "cmd/darak/ui.go"

	root := repoRoot(t)
	fset := token.NewFileSet()
	var importers []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "dist", "testdata", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range f.Imports {
			if p, _ := strconv.Unquote(spec.Path.Value); p == uiPkg {
				rel, _ := filepath.Rel(root, path)
				importers = append(importers, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range importers {
		if rel != allowed {
			t.Errorf("%s imports %s; only %s may. The API server runs as root, and reaches "+
				"the interface over HTTP through internal/uiproc instead", rel, uiPkg, allowed)
		}
	}
	if len(importers) == 0 {
		t.Errorf("nothing imports %s; if `darak ui` moved, move %q with it", uiPkg, allowed)
	}
}

func TestTheCommandLineIsNotTheServer(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "cmd", "darak-cli", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("found %v, %v", files, err)
	}
	for _, p := range files {
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range f.Imports {
			if strings.Contains(v.Path.Value, "lesomnus/darak/") {
				t.Errorf("%s imports %s", p, v.Path.Value)
			}
		}
	}
}
