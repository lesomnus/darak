package helper

import (
	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// publish keeps the link and the rename under one lock. The directory is
// shared even by writers using different helpers, mount paths or servers,
// and exists even when both are creating the file for the first time.
// This helper must hold the lock itself: the caller can stop waiting for a
// reply while the rename is still to come.
func (h *Helper) publish(req *wire.Request) (*wire.Response, int) {
	// Only a single name may reach renameat2 relative to a directory fd.
	if _, tmp, err := split(req.Name); err != nil || tmp != req.Name {
		return fail(req.ID, unix.EINVAL)
	}
	dir, base, err := split(req.Path)
	if err != nil {
		return fail(req.ID, err)
	}
	dirfd, err := h.resolve(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return fail(req.ID, err)
	}
	defer unix.Close(dirfd)
	backupfd, backup, err := h.resolveParent(req.Path2)
	if err != nil {
		return fail(req.ID, err)
	}
	defer unix.Close(backupfd)

	// A third party may hold this lock indefinitely. Give the caller a
	// chance to cancel between attempts. Closing dirfd releases the lock.
	if err := unix.Flock(dirfd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if err == unix.EWOULDBLOCK {
			return &wire.Response{ID: req.ID, Errno: uint32(unix.EWOULDBLOCK), Has: wire.HasMore}, -1
		}
		return fail(req.ID, err)
	}
	var flags uint
	switch err := unix.Linkat(dirfd, base, backupfd, backup, 0); err {
	case nil:
	case unix.ENOENT:
		// There was nothing to pin. A name that arrives from outside
		// this protocol in the meantime must not be overwritten.
		flags = unix.RENAME_NOREPLACE
	case unix.EEXIST:
		return &wire.Response{ID: req.ID, Errno: uint32(unix.EEXIST), Has: wire.HasMore}, -1
	default:
		return fail(req.ID, err)
	}
	if h.publishing != nil {
		h.publishing()
	}
	if err := unix.Renameat2(dirfd, req.Name, dirfd, base, flags); err != nil {
		return fail(req.ID, err)
	}
	return ok(req.ID)
}
