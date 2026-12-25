package vfs

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

func putFile(t *testing.T, root, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, path.Dir(p)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, p), []byte("x"), 0o660); err != nil {
		t.Fatal(err)
	}
}

// watchTrees notes every path a tree removal was asked for.
func watchTrees(fs *FS) *[]string {
	var asked []string
	under := fs.Pool
	fs.Pool = doerFunc(func(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error) {
		if req.Op == wire.OpPurge {
			asked = append(asked, req.Path)
		}
		return under.Do(ctx, user, req)
	})
	return &asked
}

// A folder that was deleted with things in it could never be removed again, so
// the trash only grew. What the person did is delete one folder, and that is
// what the record says.
func TestAFolderInTheTrashIsRemovedWithAllThatIsInIt(t *testing.T) {
	for _, tt := range []struct{ name, p, domain string }{
		{"a home", "homes/alice/old", "homes/alice"},
		{"a team", "teams/design/old", "teams/design"},
		{"a share", "teams/ops/collab/proj/old", "teams/ops/collab/proj"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs, root := shareFS(t)
			ctx := context.Background()
			var recorded []string
			fs.Record = func(_ context.Context, user, action, p, _ string) {
				recorded = append(recorded, user+" "+action+" "+p)
			}
			for _, f := range []string{"/a.txt", "/sub/b.txt", "/sub/deeper/c.txt"} {
				putFile(t, root, tt.p+f)
			}
			if err := fs.Remove(ctx, "alice", tt.p); err != nil {
				t.Fatal(err)
			}
			names := trashOf(t, root, tt.domain)
			if len(names) != 1 {
				t.Fatalf("trash = %v, want the folder", names)
			}
			in := path.Join(tt.domain, TrashDir, names[0])
			if err := fs.Remove(ctx, "alice", in); err != nil {
				t.Fatal(err)
			}
			if got := trashOf(t, root, tt.domain); len(got) != 0 {
				t.Errorf("trash = %v, want it empty", got)
			}
			if want := []string{"alice delete " + tt.p, "alice delete " + in}; !slices.Equal(recorded, want) {
				t.Errorf("recorded %q, want %q", recorded, want)
			}
		})
	}
}

// The helper removes whatever folder it is told to, so asking for anything but a
// folder directly in a domain's own trash is somebody's files gone.
func TestNothingButAFolderInTheTrashIsRemovedAsATree(t *testing.T) {
	for _, tt := range []struct {
		name, p string
		file    string // something that is in p
		kept    string // where that is afterwards, as a pattern
	}{
		{"a folder in a home", "homes/alice/docs", "a.txt", "homes/alice/.trash/*_docs/a.txt"},
		{"a folder in a team's", "teams/design/docs", "a.txt", "teams/design/.trash/*_docs/a.txt"},
		{"a folder called .trash further down", "homes/alice/sub/.trash", "a.txt", "homes/alice/.trash/*_.trash/a.txt"},
		{"a folder in one of those", "homes/alice/sub/.trash/docs", "a.txt", "homes/alice/.trash/*_docs/a.txt"},
		{"a folder further down in the trash", "homes/alice/.trash/old/docs", "a.txt", "homes/alice/.trash/*_docs/a.txt"},
		{"a .trash in the trash", "homes/alice/.trash/.trash/docs", "a.txt", "homes/alice/.trash/*_docs/a.txt"},
		{"a team's trash inside a share", "teams/design/proj/sub/.trash/docs", "a.txt", "teams/design/proj/.trash/*_docs/a.txt"},
		{"the trash itself", "homes/alice/.trash", "old/a.txt", "homes/alice/.trash/old/a.txt"},
		{"the trash itself, spelled otherwise", "homes/alice/.trash/", "old/a.txt", "homes/alice/.trash/old/a.txt"},
		{"the trash itself, from inside it", "homes/alice/.trash/old/..", "a.txt", "homes/alice/.trash/a.txt"},
		{"a home", "homes/alice", "docs/a.txt", "homes/alice/docs/a.txt"},
		{"a home, from its trash", "homes/alice/.trash/..", "docs/a.txt", "homes/alice/docs/a.txt"},
		{"a share", "teams/design/proj", "a.txt", "teams/design/proj/a.txt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs, root := shareFS(t)
			asked := watchTrees(fs)
			putFile(t, root, tt.p+"/"+tt.file)
			err := fs.Remove(context.Background(), "alice", tt.p)
			if len(*asked) != 0 {
				t.Errorf("a tree was removed: %q", *asked)
			}
			kept, _ := filepath.Glob(filepath.Join(root, tt.kept))
			if len(kept) != 1 {
				t.Errorf("%s is not there (%v)", tt.kept, err)
			}
		})
	}
}

// What was decided about is a path without `..`. With one after a link, the path
// that came leads somewhere else, and that is not what may be removed.
func TestTheTreeRemovedIsTheOneThatWasDecidedAbout(t *testing.T) {
	fs, root := newFS(t)
	putFile(t, root, "homes/alice/docs/live/a.txt")
	putFile(t, root, "homes/alice/docs/sub/b.txt")
	putFile(t, root, "homes/alice/.trash/live/c.txt")
	if err := os.Symlink("../docs/sub", filepath.Join(root, "homes/alice/.trash/link")); err != nil {
		t.Fatal(err)
	}
	if err := fs.Remove(context.Background(), "alice", "homes/alice/.trash/link/../live"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, root, "homes/alice/docs/live/a.txt"); got != "x" {
		t.Errorf("the live file is %q", got)
	}
	if got := trashOf(t, root, "homes/alice"); !slices.Equal(got, []string{"link"}) {
		t.Errorf("trash = %v; want the folder in it gone", got)
	}
}

// `.trash` is a name in a folder that others can write to, and one of them can put
// a link there. What is in the folder it leads to is not in the trash, whether it
// is a file or a folder that is asked for.
func TestNothingIsRemovedForGoodThroughATrashThatIsALink(t *testing.T) {
	fs, root := newFS(t)
	fs.Record = func(_ context.Context, _, action, p, _ string) { t.Errorf("recorded %s %s", action, p) }
	putFile(t, root, "teams/design/live/a.txt")
	putFile(t, root, "teams/design/live/docs/b.txt")
	if err := os.Symlink("live", filepath.Join(root, "teams/design", TrashDir)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.txt", "docs"} {
		if err := fs.Remove(context.Background(), "alice", "teams/design/.trash/"+name); !isErrno(err, unix.ELOOP) {
			t.Errorf("%s: err = %v, want ELOOP", name, err)
		}
	}
	for _, p := range []string{"a.txt", "docs/b.txt"} {
		if got := read(t, root, "teams/design/live/"+p); got != "x" {
			t.Errorf("%s = %q", p, got)
		}
	}
}

// The condition above is in one place, and holds for as long as that is the only
// one there is. So the server's source is read for others.
func TestOnlyRemoveAsksForATreeToBeRemoved(t *testing.T) {
	var uses []string
	fset := token.NewFileSet()
	for _, top := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(top, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				// What the operation is, and what performs it.
				if p == "../../internal/wire" || p == "../../internal/helper" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return err
			}
			for _, decl := range f.Decls {
				in := "outside a function"
				if fn, ok := decl.(*ast.FuncDecl); ok {
					in = fn.Name.Name
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "OpPurge" || sel.Sel.Name == "purge") {
						uses = append(uses, filepath.Base(p)+": "+in+" uses "+sel.Sel.Name)
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(uses)
	want := []string{"vfs.go: Remove uses purge", "vfs.go: purge uses OpPurge"}
	if !slices.Equal(uses, want) {
		t.Errorf("uses = %q, want %q", uses, want)
	}
}

// pieces is a helper whose tree takes n requests to remove.
func pieces(n int, asked *int, each func()) Doer {
	return doerFunc(func(context.Context, string, *wire.Request) (*wire.Response, *os.File, error) {
		*asked++
		each()
		if *asked < n {
			return &wire.Response{Has: wire.HasMore}, nil, nil
		}
		return &wire.Response{}, nil, nil
	})
}

// A client that goes away stops the removal at the end of the piece, and it was
// not a removal then: nothing is recorded. Deleting again takes up what is left.
func TestARemovalInPiecesStopsWithItsClientAndGoesOnWhenAskedAgain(t *testing.T) {
	const p = "homes/alice/.trash/old"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	asked, recorded := 0, 0
	fs := &FS{
		Record: func(context.Context, string, string, string, string) { recorded++ },
	}
	fs.Pool = pieces(5, &asked, func() {
		if asked == 2 {
			cancel()
		}
	})
	if err := fs.Remove(ctx, "alice", p); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the context's", err)
	}
	if asked != 2 || recorded != 0 {
		t.Errorf("asked %d times and recorded %d; want 2 and none", asked, recorded)
	}
	if err := fs.Remove(context.Background(), "alice", p); err != nil {
		t.Fatal(err)
	}
	if asked != 5 || recorded != 1 {
		t.Errorf("asked %d times and recorded %d; want 5 and one", asked, recorded)
	}
}

// Part of a folder staying is not success, whatever went before it.
func TestAFolderThatCouldNotBeRemovedWholeIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may remove anything")
	}
	fs, root := newFS(t)
	fs.Record = func(_ context.Context, _, action, p, _ string) { t.Errorf("recorded %s %s", action, p) }
	const old = "homes/alice/.trash/old"
	putFile(t, root, old+"/a.txt")
	putFile(t, root, old+"/locked/b.txt")
	locked := filepath.Join(root, old, "locked")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	err := fs.Remove(context.Background(), "alice", old)
	if !isErrno(err, unix.EACCES) {
		t.Errorf("err = %v, want EACCES", err)
	}
	ents, _ := os.ReadDir(filepath.Join(root, old))
	if got := fmt.Sprint(ents); len(ents) != 1 || ents[0].Name() != "locked" {
		t.Errorf("left %s; want only what could not be removed", got)
	}
}
