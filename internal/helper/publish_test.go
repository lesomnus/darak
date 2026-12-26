package helper

import (
	"path/filepath"
	"testing"

	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// Schedule the second writer at the exact point where two separate LINK
// and RENAME requests could both save O, then publish A and B, losing A.
func TestPublishKeepsBothWritersVersions(t *testing.T) {
	for _, existing := range []bool{true, false} {
		name := "first upload"
		if existing {
			name = "overwrite"
		}
		t.Run(name, func(t *testing.T) {
			h, root := treeHelper(t)
			other := &Helper{rootFD: h.rootFD}
			target := filepath.Join(root, "docs/f")
			if existing {
				treeFile(t, target, "O")
			}
			treeFile(t, filepath.Join(root, "docs/a"), "A")
			treeFile(t, filepath.Join(root, "docs/b"), "B")
			trash := treeMkdir(t, filepath.Join(root, "trash"))
			a := &wire.Request{Op: wire.OpPublish, Path: "docs/f", Name: "a", Path2: "trash/first"}
			b := &wire.Request{Op: wire.OpPublish, Path: "docs/./f", Name: "b", Path2: "trash/second"}

			overlap := false
			h.publishing = func() {
				overlap = true
				if existing {
					treeHolds(t, target, "O")
					treeHolds(t, filepath.Join(trash, "first"), "O")
				} else {
					treeGone(t, target)
				}
				if r, _ := other.dispatch(b); r.Errno != uint32(unix.EWOULDBLOCK) || r.Has&wire.HasMore == 0 {
					t.Fatalf("overlapping publish = %+v, want a retry", r)
				}
				treeGone(t, filepath.Join(trash, "second"))
			}
			if r, _ := h.dispatch(a); !r.OK() || !overlap {
				t.Fatalf("first publish = %+v, overlap = %v", r, overlap)
			}
			treeHolds(t, target, "A")
			if r, _ := other.dispatch(b); !r.OK() {
				t.Fatalf("retry = %+v", r)
			}
			treeHolds(t, target, "B")
			treeHolds(t, filepath.Join(trash, "second"), "A")
			if existing {
				treeHolds(t, filepath.Join(trash, "first"), "O")
			} else {
				treeGone(t, filepath.Join(trash, "first"))
			}
		})
	}
}

func TestPublishRefusesBadNamesAndMissingBackupParent(t *testing.T) {
	h, root := treeHelper(t)
	live := treeFile(t, filepath.Join(root, "docs/f"), "old")
	tmp := treeFile(t, filepath.Join(root, "docs/tmp"), "new")
	treeMkdir(t, filepath.Join(root, "trash"))
	for _, tt := range []struct {
		temp, backup string
		want         unix.Errno
	}{
		{"../docs/tmp", "trash/old", unix.EINVAL},
		{"./tmp", "trash/old", unix.EINVAL},
		{"..", "trash/old", unix.EINVAL},
		{"tmp", "missing/old", unix.ENOENT},
	} {
		req := &wire.Request{Op: wire.OpPublish, Path: "docs/f", Name: tt.temp, Path2: tt.backup}
		if r, _ := h.dispatch(req); r.Errno != uint32(tt.want) || r.Has&wire.HasMore != 0 {
			t.Errorf("publish %+v = %+v, want %v", req, r, tt.want)
		}
	}
	treeHolds(t, live, "old")
	treeHolds(t, tmp, "new")
	treeGone(t, filepath.Join(root, "trash/old"))
}

func TestPublishDoesNotReplaceAnUnpinnedArrival(t *testing.T) {
	h, root := treeHelper(t)
	treeFile(t, filepath.Join(root, "docs/tmp"), "upload")
	treeMkdir(t, filepath.Join(root, "trash"))
	live := filepath.Join(root, "docs/f")
	h.publishing = func() { treeFile(t, live, "arrived") }
	req := &wire.Request{Op: wire.OpPublish, Path: "docs/f", Name: "tmp", Path2: "trash/old"}
	if r, _ := h.dispatch(req); r.Errno != uint32(unix.EEXIST) || r.Has&wire.HasMore != 0 {
		t.Fatalf("publish = %+v, want EEXIST without a trash name retry", r)
	}
	treeHolds(t, live, "arrived")
}
