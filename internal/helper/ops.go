package helper

import (
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// resolve opens a path relative to the root, letting the kernel enforce that it
// stays there. No string inspection happens first: `..`, an absolute path and a
// symlink pointing outside are all rejected by RESOLVE_BENEATH, and any check
// written here would only be a second, weaker copy of that.
//
// Unless it is O_PATH, which opens nothing, the result is a regular file or a
// directory; anything else is EOPNOTSUPP. The protocol cannot make a FIFO, a
// socket or a device, but a shell can, and opening a FIFO waits for its other
// end, possibly forever: the server gives up on the request, while the goroutine
// stays here and keeps the helper from ever exiting. So the open itself must not
// wait, and only what comes back can say what was opened. Looking first and
// opening after would leave a moment to swap the name.
func (h *Helper) resolve(rel string, flags uint64, mode uint64) (int, error) {
	if flags&unix.O_PATH != 0 {
		return h.openBeneath(rel, flags, mode)
	}
	fd, err := h.openBeneath(rel, flags|unix.O_NONBLOCK, mode)
	switch err {
	case nil:
	case unix.EAGAIN:
		return h.openLeased(rel, flags)
	case unix.ENXIO:
		// A socket, a FIFO opened for writing that nobody reads, or a device with
		// nothing behind it: the kernel saying what the check below would have.
		return -1, unix.EOPNOTSUPP
	default:
		return -1, err
	}
	if err := keepPlain(fd); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// keepPlain accepts a descriptor of a regular file or a directory and undoes the
// O_NONBLOCK it was opened with. That flag was only for the open; whoever gets
// the descriptor asked for an ordinary one.
func keepPlain(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if t := st.Mode & unix.S_IFMT; t != unix.S_IFREG && t != unix.S_IFDIR {
		return unix.EOPNOTSUPP
	}
	// F_SETFL replaces the whole set, so the others (O_APPEND) are read first.
	fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return err
	}
	_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFL, fl&^unix.O_NONBLOCK)
	return err
}

// openLeased opens a file whose non-blocking open answered EAGAIN.
//
// That is a regular file another process holds a lease on: Samba and the
// kernel's NFS server take them, and both may serve this tree. An ordinary open
// waits while the holder gives the lease up, for no longer than the kernel
// allows it (fs.lease-break-time), and that wait is wanted here. It is safe only
// on an inode already known to be a regular file, so the inode is pinned first
// and opened through its descriptor, not by a name that may be a FIFO by now.
func (h *Helper) openLeased(rel string, flags uint64) (int, error) {
	// EAGAIN is also openat2 losing a race with a rename while resolving "..".
	// Wherever this turns out not to be about a lease, that stays the answer.
	if flags&unix.O_EXCL != 0 {
		return -1, unix.EAGAIN
	}
	pin, err := h.openBeneath(rel, unix.O_PATH|flags&unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, unix.EAGAIN
	}
	defer unix.Close(pin)
	var st unix.Stat_t
	if err := unix.Fstat(pin, &st); err != nil {
		return -1, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return -1, unix.EAGAIN
	}
	// The entry in /proc is itself a link, so O_NOFOLLOW has done its part above.
	how := int(flags&^(unix.O_CREAT|unix.O_NOFOLLOW)) | unix.O_CLOEXEC
	return unix.Open(procFD(pin), how, 0)
}

// openBeneath resolves a file relative to the served root.
func (h *Helper) openBeneath(rel string, flags uint64, mode uint64) (int, error) {
	if rel == "" {
		rel = "."
	}
	return unix.Openat2(h.rootFD, rel, &unix.OpenHow{
		Flags:   flags | unix.O_CLOEXEC,
		Mode:    mode,
		Resolve: resolveFlags,
	})
}

// split cuts a path into its parent directory and final component, refusing one
// whose last component does not name an entry.
func split(rel string) (dir, base string, err error) {
	dir, base = path.Split(rel)
	// path.Split guarantees base holds no separator; the rest are the components
	// that would still mean "somewhere other than here".
	if base == "" || base == "." || base == ".." || strings.ContainsRune(base, 0) {
		return "", "", unix.EINVAL
	}
	if dir == "" {
		dir = "."
	}
	return dir, base, nil
}

// resolveParent splits a path into its parent directory and final component,
// opens the parent under the same guarantee, and returns both.
//
// The *at() calls that create and remove names — mkdirat, unlinkat, renameat2,
// linkat — do NOT accept openat2's resolve flags, so handing them a path with
// `..` in it would walk straight out of the root. Resolving the parent through
// openat2 and passing a single, validated component leaves them nothing to
// resolve: the directory is already known to be inside, and the name cannot
// refer anywhere else.
//
// That last part holds only for calls that act on the name itself. fchmodat is
// not one of them: it follows a link in the final component, to wherever the
// link points. Changing a mode therefore goes through chmodFD instead.
func (h *Helper) resolveParent(rel string) (dirfd int, base string, err error) {
	return h.parentWith(rel, 0)
}

// A restore or a permanent deletion depends on where the name sits. A link
// in place of the trash, for example, would make a live file look deleted.
func (h *Helper) directParent(rel string) (int, string, error) {
	return h.parentWith(rel, unix.RESOLVE_NO_SYMLINKS)
}

func (h *Helper) parentWith(rel string, extra uint64) (dirfd int, base string, err error) {
	dir, base, err := split(rel)
	if err != nil {
		return -1, "", err
	}
	fd, err := unix.Openat2(h.rootFD, dir, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: resolveFlags | extra,
	})
	if err != nil {
		return -1, "", err
	}
	return fd, base, nil
}

// chmodFD changes the mode of the inode an O_PATH descriptor refers to.
//
// The descriptor is what was resolved and checked, so nothing swapped in under
// the name afterwards can receive the mode. It is O_PATH because opening for
// reading would make a file its owner cannot read (0200, 0000) impossible to
// chmod, and fchmod refuses an O_PATH descriptor with EBADF. Its entry in
// /proc/self/fd leads to that same inode, and chmod follows it there.
//
// This depends on /proc being mounted. The alternative is fchmodat2 with
// AT_SYMLINK_NOFOLLOW, which needs Linux 6.6 and a seccomp profile that knows
// the call: it would work on one host and not on the next, whereas every place
// this runs has /proc.
func chmodFD(fd int, mode uint32) error {
	return unix.Fchmodat(unix.AT_FDCWD, procFD(fd), mode, 0)
}

// procFD is the path that leads back to the inode behind a descriptor.
func procFD(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

// chmodNewDir sets the mode of a directory just made as base in dirfd.
//
// Anyone else who can write to the parent may have replaced the name since. A
// link put there is refused rather than followed.
func chmodNewDir(dirfd int, base string, mode uint32) error {
	fd, err := unix.Openat(dirfd, base, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return chmodFD(fd, mode)
}

func statOf(st *unix.Stat_t) *wire.Stat {
	return &wire.Stat{
		Mode:      st.Mode,
		UID:       st.Uid,
		GID:       st.Gid,
		Size:      st.Size,
		MtimeSec:  st.Mtim.Sec,
		MtimeNsec: uint32(st.Mtim.Nsec),
		Ino:       st.Ino,
		Nlink:     uint64(st.Nlink),
	}
}

// dispatch performs one operation. The returned descriptor is -1 unless the
// operation produced one; the caller sends it as SCM_RIGHTS and closes it.
func (h *Helper) dispatch(req *wire.Request) (*wire.Response, int) {
	switch req.Op {
	case wire.OpOpen:
		fd, err := h.resolve(req.Path, uint64(req.Flags), uint64(req.Mode))
		if err != nil {
			return fail(req.ID, err)
		}
		return &wire.Response{ID: req.ID, Has: wire.HasFD}, fd

	case wire.OpMkdir:
		dirfd, base, err := h.resolveParent(req.Path)
		if err != nil {
			return fail(req.ID, err)
		}
		defer unix.Close(dirfd)
		// mkdir(2) masks the mode down to 0777 — setgid, setuid and the sticky bit
		// are silently dropped, and normally arrive only by inheritance from the
		// parent. A team directory IS its setgid bit: without it, files created
		// inside take the creator's own group instead of the team's, so everyone
		// else gets read-only on them and nothing in the failure points at the
		// cause. It therefore has to be set explicitly, after the directory exists.
		if err := unix.Mkdirat(dirfd, base, req.Mode&0o777); err != nil {
			return fail(req.ID, err)
		}
		if req.Mode&^uint32(0o777) != 0 {
			if err := chmodNewDir(dirfd, base, req.Mode&0o7777); err != nil {
				// Leaving a half-made directory would be worse than failing: a team
				// folder missing its setgid bit looks fine and behaves wrongly.
				_ = unix.Unlinkat(dirfd, base, unix.AT_REMOVEDIR)
				return fail(req.ID, err)
			}
		}
		return ok(req.ID)

	case wire.OpUnlink, wire.OpRmdir:
		dirfd, base, err := h.resolveParent(req.Path)
		if err != nil {
			return fail(req.ID, err)
		}
		defer unix.Close(dirfd)
		flags := 0
		if req.Op == wire.OpRmdir {
			flags = unix.AT_REMOVEDIR
		}
		if err := unix.Unlinkat(dirfd, base, flags); err != nil {
			return fail(req.ID, err)
		}
		return ok(req.ID)

	case wire.OpPublish:
		return h.publish(req)

	case wire.OpPurge:
		return h.purge(req)

	case wire.OpRename, wire.OpLink:
		parent, flags := h.resolveParent, req.Flags
		if req.Op == wire.OpRename && flags&wire.FlagNoSymlinkParents != 0 {
			parent = h.directParent
			flags &^= wire.FlagNoSymlinkParents
		}
		oldfd, oldbase, err := parent(req.Path)
		if err != nil {
			return fail(req.ID, err)
		}
		defer unix.Close(oldfd)
		newfd, newbase, err := parent(req.Path2)
		if err != nil {
			return fail(req.ID, err)
		}
		defer unix.Close(newfd)

		if req.Op == wire.OpLink {
			// The write protocol pins the old inode in the trash with a link and
			// then replaces the name with a single rename, so a reader never sees a
			// moment where the target is missing.
			if err := unix.Linkat(oldfd, oldbase, newfd, newbase, 0); err != nil {
				return fail(req.ID, err)
			}
			return ok(req.ID)
		}
		if err := unix.Renameat2(oldfd, oldbase, newfd, newbase, uint(flags)); err != nil {
			return fail(req.ID, err)
		}
		return ok(req.ID)

	case wire.OpStat:
		flags := uint64(unix.O_PATH)
		if req.Flags&wire.FlagNoFollow != 0 {
			flags |= unix.O_NOFOLLOW
		}
		fd, err := h.resolve(req.Path, flags, 0)
		if err != nil {
			return fail(req.ID, err)
		}
		defer unix.Close(fd)
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return fail(req.ID, err)
		}
		return &wire.Response{ID: req.ID, Stat: statOf(&st)}, -1

	case wire.OpChmod:
		if req.Flags&wire.FlagNoFollow != 0 {
			// A symlink has no mode of its own to change. Saying so beats
			// pretending.
			return fail(req.ID, unix.EOPNOTSUPP)
		}
		// The root itself is not a name in the tree, and a trailing slash would
		// have the kernel follow a link despite O_NOFOLLOW.
		if _, _, err := split(req.Path); err != nil {
			return fail(req.ID, err)
		}
		fd, err := h.resolve(req.Path, unix.O_PATH|unix.O_NOFOLLOW, 0)
		if err != nil {
			return fail(req.ID, err)
		}
		defer unix.Close(fd)
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return fail(req.ID, err)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			// The same answer as above, for a caller that did not know it had
			// named a link. Its target is a different file, and may be one
			// outside the root.
			return fail(req.ID, unix.EOPNOTSUPP)
		}
		if err := chmodFD(fd, req.Mode); err != nil {
			return fail(req.ID, err)
		}
		return ok(req.ID)

	case wire.OpSetXattr:
		fd, err := h.resolve(req.Path, unix.O_RDONLY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return fail(req.ID, err)
		}
		defer unix.Close(fd)
		if err := unix.Fsetxattr(fd, req.Name, req.Value, 0); err != nil {
			return fail(req.ID, err)
		}
		return ok(req.ID)

	case wire.OpGetXattr:
		fd, err := h.resolve(req.Path, unix.O_RDONLY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return fail(req.ID, err)
		}
		defer unix.Close(fd)
		// Two-call sizing: ask for the length, then read exactly that. A file
		// with no such attribute answers ENODATA, which the server reads as
		// "no ACL" rather than an error — the whole point of the call.
		size, err := unix.Fgetxattr(fd, req.Name, nil)
		if err != nil {
			return fail(req.ID, err)
		}
		buf := make([]byte, size)
		n, err := unix.Fgetxattr(fd, req.Name, buf)
		if err != nil {
			return fail(req.ID, err)
		}
		return &wire.Response{ID: req.ID, Has: wire.HasValue, Value: buf[:n]}, -1

	case wire.OpReadDir:
		return h.readDir(req)
	}
	return fail(req.ID, unix.EINVAL)
}

// entryCost is what one directory entry adds to the frame: a u16-prefixed name,
// the type byte, the stat-present byte, and the fixed stat when included.
const (
	entryFixed = 2 + 1 + 1
	statSize   = 4 + 4 + 4 + 8 + 8 + 4 + 8 + 8
	// headroom covers the response header plus the entry count.
	headroom = 8 + 4 + 1 + 4
)

// readDir lists a directory, optionally stat'ing each entry.
//
// The stat happens here rather than server-side because fstatat is a path-based
// call: issued by the root server it would be checked against root, not the
// user. Doing it in the same pass also turns N+1 round trips into one, which
// matters because a listing screen needs size and mtime for every row.
//
// Entries are sorted by name so a truncated listing can be resumed from the last
// name returned — readdir order is not stable enough to resume from otherwise.
func (h *Helper) readDir(req *wire.Request) (*wire.Response, int) {
	fd, err := h.resolve(req.Path, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return fail(req.ID, err)
	}
	f := os.NewFile(uintptr(fd), req.Path)
	defer f.Close()

	ents, err := f.ReadDir(-1)
	if err != nil {
		return fail(req.ID, err)
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Name() < ents[j].Name() })

	withStat := req.Flags&wire.FlagWithStat != 0
	resp := &wire.Response{ID: req.ID, Has: wire.HasEntries}
	budget := wire.MaxFrame - headroom

	for _, e := range ents {
		name := e.Name()
		if req.Name != "" && name <= req.Name {
			continue // resuming: everything up to the cursor was already sent
		}
		cost := entryFixed + len(name)
		if withStat {
			cost += statSize
		}
		if cost > budget {
			resp.Has |= wire.HasMore
			break
		}
		budget -= cost

		de := wire.DirEntry{Name: name, Type: direntType(e)}
		if withStat {
			var st unix.Stat_t
			// AT_SYMLINK_NOFOLLOW: a listing describes the entries themselves, and
			// following a link here would report the target's size and mtime — or
			// fail outright on a dangling one, losing the whole row.
			if err := unix.Fstatat(int(f.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
				de.Stat = statOf(&st)
			}
		}
		resp.Entries = append(resp.Entries, de)
	}
	return resp, -1
}

// direntType maps Go's file mode back to the DT_* value getdents reported.
func direntType(e os.DirEntry) uint8 {
	switch t := e.Type(); {
	case t.IsRegular():
		return unix.DT_REG
	case t.IsDir():
		return unix.DT_DIR
	case t&os.ModeSymlink != 0:
		return unix.DT_LNK
	case t&os.ModeDevice != 0 && t&os.ModeCharDevice != 0:
		return unix.DT_CHR
	case t&os.ModeDevice != 0:
		return unix.DT_BLK
	case t&os.ModeNamedPipe != 0:
		return unix.DT_FIFO
	case t&os.ModeSocket != 0:
		return unix.DT_SOCK
	default:
		return unix.DT_UNKNOWN
	}
}
