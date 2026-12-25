package helper

import (
	"time"

	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// One PURGE does at most this much and then answers that there is more.
//
// Nobody waits behind it, since requests run concurrently. But one that is
// running cannot be told that the client has left, and a helper is not replaced
// while a request is in flight: somebody taken out of a team would go on
// removing the team's files with the groups they no longer have for as long as
// the tree lasts. The time is what bounds that; the count is there so that a
// fast disk does not make the answer to "is one piece enough" a matter of luck.
const (
	treeEntries = 10_000
	treeTime    = time.Second
)

// treeDirs bounds the directories one walk holds open, whatever the depth of the
// tree. Those further up are closed, and opened again on the way back.
const treeDirs = 64

// treeResolve is how a directory inside the tree is opened, by a single name in
// a directory already held.
//
// RESOLVE_NO_XDEV is what stops at a mount. Comparing st_dev is not enough for
// that: a folder shared with another team is a bind mount of the same
// filesystem, so the numbers are equal, and going in would empty the folder
// where it is live. RESOLVE_NO_SYMLINKS says what O_NOFOLLOW does.
const treeResolve = resolveFlags | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV

// treeDir is a directory the walk is in.
type treeDir struct {
	name string   // what it is called in the one above
	fd   int      // -1 while it is closed
	dirs []string // what is in it that has to be gone into
}

// treeWalk removes what is in a folder, holding the folder and never a path.
//
// Every name it uses is a single component, in a directory it holds, that it got
// to from the folder without following a link or entering a mount. So whatever
// anybody does to the names meanwhile, what it reaches was in the folder when it
// was reached. The one thing that does not cover is a directory moved out while
// it is held: it goes on being emptied until this piece ends, and the next piece
// no longer finds it.
type treeWalk struct {
	dev     uint64
	at      []treeDir // from the folder down to where the walk is
	low     int       // at[0] and at[low:] are open; those between are not
	buf     []byte
	removed int
	until   time.Time
	failed  error // the first refusal

	// opening is Helper.opening.
	opening func(name string)
}

// purge removes a name for good: a file or a link by itself, and a directory with
// all that is in it, or a piece of that.
//
// It answers HasMore when it stopped early or left something it has yet to try
// again. Asking again is how it goes on: nothing is remembered in between, and a
// tree that is half removed is simply a smaller one. An answer with HasMore has
// always removed something, so asking until there is no more comes to an end.
func (h *Helper) purge(req *wire.Request) (*wire.Response, int) {
	dir, base, err := split(req.Path)
	if err != nil {
		return fail(req.ID, err)
	}
	// Not resolveParent, which lets a link in the path lead elsewhere in the root.
	// The server decided that this may be removed for good by reading the path, and
	// with a link in it the path is not where the folder is: whoever can write to
	// a team's folder could put one where its trash was, and have a colleague who
	// empties the trash remove something live.
	parent, err := unix.Openat2(h.rootFD, dir, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: resolveFlags | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return fail(req.ID, err)
	}
	defer unix.Close(parent)

	w := &treeWalk{low: 1, buf: make([]byte, 32<<10), opening: h.opening}
	defer w.close()

	// Removed first and asked about after, as in list. What is not a directory is
	// done with here, and a link goes without what it points to. EISDIR is said only
	// once the kernel has found that this user may remove the name, so a folder
	// they could not remove is not emptied for nothing.
	if err := unix.Unlinkat(parent, base, 0); err != unix.EISDIR {
		if err != nil {
			return fail(req.ID, err)
		}
		return ok(req.ID)
	}

	// Should it no longer be a directory, or be a link to one, that is refused.
	fd, err := w.open(parent, base)
	if err != nil {
		return fail(req.ID, err)
	}
	w.at = []treeDir{{name: base, fd: fd}}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fail(req.ID, err)
	}
	w.dev = st.Dev

	done, err := w.run()
	if err != nil {
		return fail(req.ID, err)
	}
	if done {
		// This removes an empty directory or nothing. If the folder was swapped for
		// another meanwhile, the worst it does is remove one with nothing in it.
		err := unix.Unlinkat(parent, base, unix.AT_REMOVEDIR)
		if err == nil {
			return ok(req.ID)
		}
		if err == unix.ENOENT {
			return fail(req.ID, err)
		}
		w.refused(err)
	}
	if w.removed > 0 {
		// Something is left and this got somewhere. It may be only what is not the
		// user's to remove, but it may also be a name that was missed because the
		// directory was changing while it was read, or one added since. Only a walk
		// that removes nothing at all shows that the rest is there to stay.
		return &wire.Response{ID: req.ID, Has: wire.HasMore}, -1
	}
	return fail(req.ID, w.failed)
}

// run removes what is in the folder, depth first, and reports whether it went
// through all of it. An error is a reason to stop at once. What the user may not
// remove is not one: that is left, noted in failed, and the rest goes on.
//
// The stack is this one and not Go's, because how deep a tree goes is up to
// whoever made it.
func (w *treeWalk) run() (done bool, err error) {
	if !w.list() {
		return false, nil
	}
	for {
		cur := &w.at[len(w.at)-1]
		if n := len(cur.dirs); n > 0 {
			name := cur.dirs[n-1]
			cur.dirs = cur.dirs[:n-1]
			if done, err := w.enter(cur.fd, name); !done || err != nil {
				return false, err
			}
			continue
		}
		if len(w.at) == 1 {
			return true, nil
		}

		// All that could go from here has gone, so the directory itself is next, by
		// its name in the one above.
		name := cur.name
		w.leave()
		if there, err := w.reopen(); err != nil {
			return false, err
		} else if !there {
			continue // the one above is not where it was, and the name means nothing
		}
		if err := unix.Unlinkat(w.at[len(w.at)-1].fd, name, unix.AT_REMOVEDIR); err == nil {
			w.gone()
		} else if err != unix.ENOENT {
			w.refused(err)
		}
		if w.spent() {
			return false, nil
		}
	}
}

// enter goes into the directory called name in fd. It reports false when this
// piece has done its share.
func (w *treeWalk) enter(fd int, name string) (bool, error) {
	if w.opening != nil {
		w.opening(name)
	}
	sub, err := w.open(fd, name)
	switch err {
	case nil:
	case unix.ENOENT:
		return true, nil
	case unix.ENOTDIR, unix.ELOOP:
		// It was a directory when it was listed and is something else now, a link
		// perhaps. Without AT_REMOVEDIR this removes that thing itself, whatever it
		// points to, and it refuses a directory should it be one again.
		if err := unix.Unlinkat(fd, name, 0); err == nil {
			w.gone()
		} else if err != unix.ENOENT {
			w.refused(err)
		}
		return !w.spent(), nil
	case unix.EBUSY:
		return false, err // a mount; see open
	default:
		w.refused(err)
		return true, nil
	}

	// The folder stays open for good: everything is reached again from it. Of the
	// others the one furthest up is the one needed last.
	if len(w.at)-w.low >= treeDirs-1 {
		unix.Close(w.at[w.low].fd)
		w.at[w.low].fd = -1
		w.low++
	}
	w.at = append(w.at, treeDir{name: name, fd: sub})
	return w.list(), nil
}

// open opens a directory by its name in another, and nothing else by that name.
//
// What is on the other side of a mount is not in the tree, though it appears
// there. The answer for one is EBUSY, which is what the kernel says to an rmdir
// of it.
func (w *treeWalk) open(dirfd int, name string) (int, error) {
	fd, err := unix.Openat2(dirfd, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: treeResolve,
	})
	if err == unix.EXDEV {
		return -1, unix.EBUSY
	}
	if err != nil {
		return -1, err
	}
	if len(w.at) == 0 {
		return fd, nil // the folder itself, which the rest is compared with
	}
	// A btrfs subvolume is another filesystem with no mount to show for it.
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil && st.Dev != w.dev {
		err = unix.EBUSY
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// list reads the directory the walk is in, removes what is not a directory, and
// keeps the names of those that are. It reports false when this piece has done
// its share.
//
// The names are kept rather than the place in the listing, because the
// directory may have to be closed before they are all dealt with, and a place in
// a listing is not good for another descriptor.
func (w *treeWalk) list() bool {
	cur := &w.at[len(w.at)-1]
	var names []string
	for {
		n, err := unix.ReadDirent(cur.fd, w.buf)
		if err != nil && err != unix.ENOENT {
			w.refused(err)
			return true
		}
		if n <= 0 {
			return true // the end, or somebody else has removed the directory
		}
		_, _, names = unix.ParseDirent(w.buf[:n], -1, names[:0]) // leaves out . and ..
		for _, name := range names {
			// Removed first and asked about after. A look beforehand would only say
			// what the name was, and unlinkat never follows a link nor removes a
			// directory, so nothing can go wrong by trying.
			err := unix.Unlinkat(cur.fd, name, 0)
			if err == unix.EACCES || err == unix.EPERM {
				// Which says nothing about what it is. A directory that may not be
				// removed can still have things in it that may.
				var st unix.Stat_t
				if unix.Fstatat(cur.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR {
					err = unix.EISDIR
				}
			}
			if err == unix.EISDIR {
				// An empty one goes without being opened, one its owner cannot read
				// included.
				if err = unix.Unlinkat(cur.fd, name, unix.AT_REMOVEDIR); err != nil && err != unix.ENOENT {
					cur.dirs = append(cur.dirs, name)
					continue
				}
			}
			switch err {
			case nil:
				w.gone()
			case unix.ENOENT:
			default:
				w.refused(err)
			}
			if w.spent() {
				return false
			}
		}
	}
}

// leave closes the directory the walk is in and goes back to the one above.
func (w *treeWalk) leave() {
	last := len(w.at) - 1
	unix.Close(w.at[last].fd)
	w.at = w.at[:last]
}

// reopen makes sure that the directory the walk is in is open, after leaving one
// below it.
//
// It goes down from the folder by the names it came by, and not up by `..`,
// which leads wherever the directory has been moved to. The names may lead
// somewhere else by now as well, but only to somewhere in the folder, and all of
// that is to be removed. Where they lead nowhere, the walk goes on from the last
// one that is there, and this reports false.
func (w *treeWalk) reopen() (bool, error) {
	last := len(w.at) - 1
	if last == 0 || last >= w.low {
		return true, nil
	}

	// As many as may be open, so that this is not done again for each level.
	keep := max(1, last+1-(treeDirs-1))
	for i := 1; i <= last; i++ {
		fd, err := w.open(w.at[i-1].fd, w.at[i].name)
		if err != nil {
			w.at = w.at[:i]
			w.low = max(1, min(keep, i-1))
			switch err {
			case unix.EBUSY:
				return false, err
			case unix.ENOENT, unix.ENOTDIR, unix.ELOOP:
			default:
				w.refused(err)
			}
			return false, nil
		}
		w.at[i].fd = fd
		if i-1 >= 1 && i-1 < keep {
			unix.Close(w.at[i-1].fd)
			w.at[i-1].fd = -1
		}
	}
	w.low = keep
	return true, nil
}

func (w *treeWalk) close() {
	for _, d := range w.at {
		if d.fd >= 0 {
			unix.Close(d.fd)
		}
	}
}

// gone counts something removed. The clock starts at the first, so that every
// piece removes something, however long it takes to get to where there is
// something to remove.
func (w *treeWalk) gone() {
	if w.removed == 0 {
		w.until = time.Now().Add(treeTime)
	}
	w.removed++
}

func (w *treeWalk) spent() bool {
	return w.removed >= treeEntries || w.removed > 0 && !time.Now().Before(w.until)
}

// refused notes why something stays. The first reason is the one that is
// answered: those after it are mostly directories that are not empty because of
// it.
//
// A name that is a directory to one call and not to the next is not a refusal.
// Somebody is putting things there while this runs, and that is the answer: the
// folder is not empty, and asking again may do.
func (w *treeWalk) refused(err error) {
	if err == unix.EISDIR || err == unix.ENOTDIR {
		err = unix.ENOTEMPTY
	}
	if w.failed == nil {
		w.failed = err
	}
}
