// Package vfs is the file layer the server actually calls: every operation is
// performed by the requesting user's helper, and the write path is the protocol
// from nas-design.md §6 rather than an open-and-write.
//
// Nothing here consults permissions. The kernel decides, in the helper, with the
// user's own credentials, and an errno comes back untranslated.
package vfs

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// TrashDir is the directory name used at the root of every permission domain.
const TrashDir = ".trash"

// tmpPrefix marks a partial upload. One that fails is removed by the request it
// was for, but a crash leaves it behind, and nothing removes it after that: there
// is no sweep of these yet, nor of the trash (deploy/prod/README.md). The name has
// to be recognisable so that the server can hide them, and so that an operator,
// or a sweep once there is one, can tell what they are.
const tmpPrefix = ".upload-"

// cleanupTimeout bounds removing the temp file of an upload that failed. It is
// done after the request it was for may be over, so nothing else would end it:
// a helper that does not answer would hold the handler for good. An unlink is
// immediate when it works at all, and giving up on one that is not may leave the
// file there for good, since nothing comes for it later.
const cleanupTimeout = 5 * time.Second

// Errno is a kernel verdict, passed through so callers can map it to a status
// code without this layer deciding what it means.
type Errno struct {
	Op   string
	Path string
	Err  unix.Errno
}

func (e *Errno) Error() string { return fmt.Sprintf("%s %s: %v", e.Op, e.Path, e.Err) }
func (e *Errno) Unwrap() error { return e.Err }

// ErrCrossDomain is returned for a move whose two ends are in different
// permission domains. Not a kernel verdict: the kernel might well allow it, and
// it would carry the file somewhere with different access than where it was.
var ErrCrossDomain = errors.New("vfs: cannot move between permission domains")

// ErrNoDomain is a path that is in nobody's home and no team's folder, or is the
// root of either kind. Nothing is made, moved or removed there.
var ErrNoDomain = errors.New("vfs: not inside a permission domain")

// ErrShareRoot is returned for moving or deleting a shared folder, either end of
// it, or a folder that holds one.
//
// The share is declared by path and mounted at boot, so moving its folder
// breaks the next mount — and deleting a folder that holds a mount point moves
// the mount into the trash with it, where the receiving team keeps writing into
// a folder nobody can find. Ending a share is done in the roster.
var ErrShareRoot = errors.New("vfs: a shared folder, or a folder holding one, cannot be moved or deleted")

// contentError puts a failure to store a file's content in the form every other
// kernel verdict has.
//
// Content is written through the descriptor, in this process, so what the kernel
// says about it comes back inside an *os.PathError and not in a reply from the
// helper. A full disk is met here far more often than at the create. Anything
// that carries no errno is the source's own — an upload cut short, one over its
// limit — and is passed on for the caller to recognise.
func contentError(p string, err error) error {
	var code syscall.Errno
	if errors.As(err, &code) {
		return &Errno{Op: "write", Path: p, Err: code}
	}
	return err
}

func errnoOf(op, p string, code uint32) error {
	if code == 0 {
		return nil
	}
	return &Errno{Op: op, Path: p, Err: unix.Errno(code)}
}

// Doer performs one request as a named user. It is satisfied by
// *helperpool.Pool.
//
// vfs needs nothing from the pool but this, and depending on the interface keeps
// the write protocol testable against a single helper, with no process
// lifecycle involved in checking that a rename happened in the right order.
type Doer interface {
	Do(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error)
}

// FS performs operations as a named user.
type FS struct {
	Pool Doer

	// Now is overridable so trash names are deterministic in tests.
	Now func() time.Time

	// Record notes a change for the activity log. Nil disables it.
	//
	// The web path records itself rather than being observed, because it is the
	// only place that KNOWS: every operation here runs as the session's user
	// through the helper, so there is no pid to resolve and no name to infer.
	// (SMB is the other half, and smbd's full_audit reports it — see
	// internal/activity.)
	//
	// Called only after the operation succeeded. A record of something that did
	// not happen is worse than no record.
	//
	// The context is the request's, which knows what this package does not: that
	// it was a key of theirs and not they who asked.
	Record func(ctx context.Context, user, action, p, to string)

	// Reroute maps the path a person asked for to the path this user's helper
	// should actually open. Nil means they are the same, which is the case for
	// everything except a reader group.
	//
	// A reader is granted by a read-only mount of the team's folder placed inside
	// their own group's folder, so the data they were given has two paths and
	// only one of them lets them in. Applying that here, at the single point
	// where a request leaves for the helper, keeps it out of everywhere else: the
	// path a share link holds, the path the activity log records and the path the
	// interface shows all stay the team's own, because that is what the person
	// means by it.
	//
	// It decides nothing. Sending a reader to the view lets the kernel allow a
	// read it was always meant to allow; a wrong answer here — or none — ends in
	// EACCES or EROFS, never in access that should not exist.
	Reroute func(ctx context.Context, user, p string) string

	// Shares lists the paths, as a person asks for them, that are permission
	// domains of their own inside a team's folder: both ends of every share in
	// force — the folder a team shares and the place it is mounted in the other
	// team's folder. Nil means there are none.
	//
	// A share is a mount, and a rename cannot cross one. The trash of the team
	// folder around it is on the far side of that boundary, so a delete inside a
	// share has to keep its trash inside the share. Both teams then see one
	// trash, and what the other team deleted stays with the folder's owner when
	// the share ends.
	//
	// Like Reroute it decides nothing: a root missing here makes a delete fail at
	// the mount boundary (EXDEV), and a stale one puts a trash in a folder the
	// same people could already write.
	Shares func(ctx context.Context) []string
}

// domainRoot is DomainRoot with shares: the deepest share root p is at or
// under, else the home or team folder.
func (f *FS) domainRoot(ctx context.Context, p string) (string, error) {
	base, err := DomainRoot(p)
	if err != nil || f.Shares == nil {
		return base, err
	}
	clean := path.Clean(p)
	best := base
	for _, r := range f.Shares(ctx) {
		if !strings.HasPrefix(r, base+"/") || len(r) <= len(best) {
			continue
		}
		if clean == r || strings.HasPrefix(clean, r+"/") {
			best = r
		}
	}
	return best, nil
}

// Domain is the permission domain p belongs to, shares included — where its
// trash is. The interface needs it to open the right trash, and only this
// package knows where the shares are.
func (f *FS) Domain(ctx context.Context, p string) (string, error) {
	return f.domainRoot(ctx, p)
}

// isTrash reports whether p is the trash of the domain it is in, and not some
// other folder of that name. `.trash` is a name anybody can give a folder, over
// SMB or by copying a tree in, and going by the name alone made a delete inside
// one of those final without saying so and hid what was in it from a search.
//
// Outside every domain the name is all there is to go by. That is a reader's view
// (views/<reader>/<team>, internal/admin/views.go), which is a team's folder at
// another path: where views are is for the roster to say, so nothing here can tell
// which .trash in one is the team's, and a team's deleted files turning up is worse
// than a folder of that name being passed over. Nothing is deleted there, so it is
// only ever a search that this answers.
//
// p is cleaned for the comparison only: the helper is still sent a path as it
// came.
func (f *FS) isTrash(ctx context.Context, p string) bool {
	p = path.Clean(p)
	domain, err := f.domainRoot(ctx, p)
	if err != nil {
		return path.Base(p) == TrashDir
	}
	return p == path.Join(domain, TrashDir)
}

// guardShares refuses to move or delete p when it is a share root or holds one.
func (f *FS) guardShares(ctx context.Context, p string) error {
	if f.Shares == nil {
		return nil
	}
	clean := path.Clean(p)
	for _, r := range f.Shares(ctx) {
		if r == clean || strings.HasPrefix(r, clean+"/") {
			return fmt.Errorf("%w: %q", ErrShareRoot, r)
		}
	}
	return nil
}

// note records a change if recording is enabled.
func (f *FS) note(ctx context.Context, user, action, p, to string) {
	if f.Record != nil {
		f.Record(ctx, user, action, p, to)
	}
}

func (f *FS) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *FS) do(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error) {
	if f.Reroute != nil {
		r := *req
		r.Path = f.Reroute(ctx, user, r.Path)
		if r.Path2 != "" {
			r.Path2 = f.Reroute(ctx, user, r.Path2)
		}
		req = &r
	}
	return f.Pool.Do(ctx, user, req)
}

// StatOpened is the state of a file that has been opened, which is what anything
// said about its content is made from.
//
// Not the state of the path, asked for separately: a write replaces the file by
// a rename, and one that lands between the two requests leaves the old version's
// ETag on the new version's bytes. A client resuming with If-Range would then
// join pieces of both. A descriptor stays with the version it was opened on,
// whatever becomes of the name.
func StatOpened(f *os.File) (*wire.Stat, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("vfs: no stat for %q", f.Name())
	}
	return &wire.Stat{
		Mode:      st.Mode,
		UID:       st.Uid,
		GID:       st.Gid,
		Size:      st.Size,
		MtimeSec:  st.Mtim.Sec,
		MtimeNsec: uint32(st.Mtim.Nsec),
		Ino:       st.Ino,
		Nlink:     uint64(st.Nlink),
	}, nil
}

// Open opens a path for reading.
func (f *FS) Open(ctx context.Context, user, p string) (*os.File, error) {
	resp, file, err := f.do(ctx, user, &wire.Request{Op: wire.OpOpen, Path: p, Flags: unix.O_RDONLY})
	if err != nil {
		return nil, err
	}
	if !resp.OK() {
		return nil, errnoOf("open", p, resp.Errno)
	}
	return file, nil
}

// Stat returns a path's metadata without following a final symlink.
func (f *FS) Stat(ctx context.Context, user, p string) (*wire.Stat, error) {
	resp, _, err := f.do(ctx, user, &wire.Request{Op: wire.OpStat, Path: p, Flags: wire.FlagNoFollow})
	if err != nil {
		return nil, err
	}
	if !resp.OK() {
		return nil, errnoOf("stat", p, resp.Errno)
	}
	return resp.Stat, nil
}

// ReadDir lists a directory, following the protocol's resume rule until the
// whole listing has been collected.
func (f *FS) ReadDir(ctx context.Context, user, p string, withStat bool) ([]wire.DirEntry, error) {
	var flags uint32
	if withStat {
		flags |= wire.FlagWithStat
	}
	var out []wire.DirEntry
	cursor := ""
	for {
		resp, _, err := f.do(ctx, user, &wire.Request{
			Op: wire.OpReadDir, Path: p, Flags: flags, Name: cursor,
		})
		if err != nil {
			return nil, err
		}
		if !resp.OK() {
			return nil, errnoOf("readdir", p, resp.Errno)
		}
		out = append(out, resp.Entries...)
		if resp.Has&wire.HasMore == 0 {
			return out, nil
		}
		if len(resp.Entries) == 0 {
			// The helper said there is more but sent nothing, so the cursor cannot
			// advance. Looping would spin forever.
			return nil, fmt.Errorf("vfs: readdir %q made no progress", p)
		}
		cursor = out[len(out)-1].Name
	}
}

// Mkdir creates a directory with an exact mode.
func (f *FS) Mkdir(ctx context.Context, user, p string, mode uint32) error {
	if err := f.mkdir(ctx, user, p, mode); err != nil {
		return err
	}
	f.note(ctx, user, "mkdir", p, "")
	return nil
}

// aclAccessXattr is the extended attribute Linux stores a POSIX access ACL in.
// Its presence is what distinguishes a file that carries an ACL from one whose
// permissions are only the mode bits.
const aclAccessXattr = "system.posix_acl_access"

// HasACL reports whether a file carries a POSIX access ACL beyond its mode bits.
//
// It exists for one honest reason: narrowing a file's group permissions with
// chmod recomputes the ACL mask and can silently make a reader ACL entry
// ineffective (measured on the deployment's own filesystem). The interface can
// only warn about that concretely if it can tell an ACL is there, and the mode
// bits do not say. A missing attribute is reported as false, not as an error —
// most files have no ACL, and that is the ordinary answer.
func (f *FS) HasACL(ctx context.Context, user, p string) (bool, error) {
	resp, _, err := f.do(ctx, user, &wire.Request{Op: wire.OpGetXattr, Path: p, Name: aclAccessXattr})
	if err != nil {
		return false, err
	}
	switch resp.Errno {
	case 0:
		// A POSIX ACL with only the three base entries (owner/group/other) is
		// just the mode bits in xattr form and is not what the warning is about;
		// a longer one carries at least one named user or group. The kernel packs
		// each entry as 8 bytes after a 4-byte version header, so four entries
		// (the three base plus a mask, which appears once any named entry does)
		// or more means there is something a chmod could hide.
		return len(resp.Value) > 4+3*8, nil
	case uint32(unix.ENODATA), uint32(unix.EOPNOTSUPP):
		// No ACL, or a filesystem that cannot store one. Either way there is
		// nothing for the warning to be about.
		return false, nil
	default:
		return false, errnoOf("getxattr", p, resp.Errno)
	}
}

// Chmod changes a file's permission bits.
//
// The kernel decides whether it is allowed, as everywhere else: chmod succeeds
// only for the file's owner (or root, which the helper is not). So there is no
// ownership check here — adding one would be a second, weaker opinion about a
// question already answered, and it would be the app's opinion rather than the
// filesystem's.
//
// It is recorded, unlike most metadata changes, because a mode is the thing
// that decides who else can read a shared file. "Why can nobody open this any
// more" is a question somebody will ask.
func (f *FS) Chmod(ctx context.Context, user, p string, mode uint32) error {
	resp, _, err := f.do(ctx, user, &wire.Request{Op: wire.OpChmod, Path: p, Mode: mode})
	if err != nil {
		return err
	}
	if err := errnoOf("chmod", p, resp.Errno); err != nil {
		return err
	}
	f.note(ctx, user, "chmod", p, fmt.Sprintf("%04o", mode&0o7777))
	return nil
}

// Move renames from -> to. It never replaces an existing name at the
// destination: RENAME_NOREPLACE is the same guard the trash relies on, so a
// rename onto a name that is already taken fails with EEXIST (409) rather than
// silently destroying what was there. Both paths must sit in the same permission
// domain, so a rename can change a file's NAME but never carry it somewhere with
// different access than where it was; the caller additionally keeps a rename
// within one directory.
//
// A share is a domain of its own, so a file cannot be moved into a shared folder
// (that would open it to another team) or out of one (that would take it from
// them) — and the root of a share cannot be moved at all; see ErrShareRoot.
func (f *FS) Move(ctx context.Context, user, from, to string) error {
	return f.move(ctx, user, from, to, false)
}

// Restore moves a direct child of the domain's trash back into that domain.
// A single rename picks both the new name and directory, so a collision
// leaves the item in the trash under its old name.
func (f *FS) Restore(ctx context.Context, user, from, to string) error {
	return f.move(ctx, user, from, to, true)
}

func (f *FS) move(ctx context.Context, user, from, to string, restore bool) error {
	fromDomain, err := f.domainRoot(ctx, from)
	if err != nil {
		return err
	}
	toDomain, err := f.domainRoot(ctx, to)
	if err != nil {
		return err
	}
	if err := f.guardShares(ctx, from); err != nil {
		return err
	}
	if fromDomain != toDomain {
		return fmt.Errorf("%w: %q is in %q, %q is in %q", ErrCrossDomain, from, fromDomain, to, toDomain)
	}
	flags := uint32(unix.RENAME_NOREPLACE)
	if restore {
		trash := path.Join(fromDomain, TrashDir)
		if path.Clean(from) != from || path.Dir(from) != trash ||
			path.Clean(to) != to || to == trash || strings.HasPrefix(to, trash+"/") {
			return &Errno{Op: "restore", Path: from, Err: unix.EINVAL}
		}
		flags |= wire.FlagNoSymlinkParents
	}
	resp, _, err := f.do(ctx, user, &wire.Request{
		Op: wire.OpRename, Path: from, Path2: to, Flags: flags,
	})
	if err != nil {
		return err
	}
	if err := errnoOf("rename", from, resp.Errno); err != nil {
		return err
	}
	f.note(ctx, user, "rename", from, to)
	return nil
}

// mkdir is Mkdir without the activity record, for the directories this package
// creates on its own account.
func (f *FS) mkdir(ctx context.Context, user, p string, mode uint32) error {
	resp, _, err := f.do(ctx, user, &wire.Request{Op: wire.OpMkdir, Path: p, Mode: mode})
	if err != nil {
		return err
	}
	return errnoOf("mkdir", p, resp.Errno)
}

// DomainRoot returns the permission domain a path belongs to: a user's home or a
// team's folder.
//
// It is what decides where a trashed file goes, and getting it wrong is not
// cosmetic. Sending a team file to the author's home would put it somewhere no
// other member can reach, so the person who needs to restore it cannot; sending
// a home file to a team folder would expose it.
func DomainRoot(p string) (string, error) {
	parts := strings.Split(path.Clean(p), "/")
	if len(parts) < 2 {
		return "", fmt.Errorf("%w: %q", ErrNoDomain, p)
	}
	switch parts[0] {
	case "homes", "teams":
		if parts[1] == "" || parts[1] == "." || parts[1] == ".." {
			return "", fmt.Errorf("%w: %q", ErrNoDomain, p)
		}
		return parts[0] + "/" + parts[1], nil
	default:
		return "", fmt.Errorf("%w: %q", ErrNoDomain, p)
	}
}

// IsTempName reports whether a name is a partial upload rather than a file
// anyone asked for. Listings hide these: a crashed upload should not appear as a
// mysterious zero-byte entry the user has no idea how to get rid of.
func IsTempName(name string) bool { return strings.HasPrefix(name, tmpPrefix) }

// CreateMode and DirMode are the modes a new file and directory get.
//
// They mirror the smb.conf masks exactly, because the requirement is that the
// two access paths behave identically: a file created through the web and one
// created over SMB must come out the same, or "same data, same permission rules"
// is false in the one place users would notice. A home is private (0600/0700); a
// team folder is group-writable and setgid, so that what is created inside it
// belongs to the team rather than to whoever made it.
func CreateMode(p string) (uint32, error) {
	domain, err := DomainRoot(p)
	if err != nil {
		return 0, err
	}
	if strings.HasPrefix(domain, "teams/") {
		return 0o660, nil
	}
	return 0o600, nil
}

// DirMode is CreateMode for directories.
func DirMode(p string) (uint32, error) {
	domain, err := DomainRoot(p)
	if err != nil {
		return 0, err
	}
	if strings.HasPrefix(domain, "teams/") {
		return 0o2770, nil
	}
	return 0o700, nil
}

// trashName builds the name an overwritten or deleted file is kept under.
//
// The timestamp uses '-' rather than ':' because the trash is visible over SMB
// and Windows cannot open a file whose name contains a colon — the entry would
// be there and unreachable from the client that most often needs it.
func (f *FS) trashName(p string, collision bool) (string, error) {
	const limit = 255 // bytes in one filename, including the timestamp
	prefix := f.now().UTC().Format("2006-01-02T15-04-05") + "_"
	base := path.Base(p)
	if !collision && len(prefix)+len(base) <= limit {
		return prefix + base, nil
	}

	// Two different names can have the same first few hundred bytes.
	// Disambiguate a shortened name even on the first attempt.
	suffix, err := randomSuffix()
	if err != nil {
		return "", err
	}
	suffix = "-" + suffix
	room := limit - len(prefix) - len(suffix)
	if len(base) <= room {
		return prefix + base + suffix, nil
	}

	// Keep the extension usable. A dotfile or an extension that is
	// itself too long gets the same treatment as a name without one.
	ext := path.Ext(base)
	if len(ext) >= room || ext == "." {
		ext = ""
	}
	cut := room - len(ext)
	for cut > 0 && !utf8.RuneStart(base[cut]) {
		cut--
	}
	return prefix + base[:cut] + suffix + ext, nil
}

// Write stores src at p, following the write protocol:
//
//	temp file -> fsync -> link the old inode into the trash -> one rename -> fsync the parent
//
// The link is what makes it a single replacement. Renaming the old file out of
// the way first would leave a window where the name does not exist at all, and a
// reader in that window gets ENOENT rather than either version — so "readers see
// the old file or the new one, never an in-between" would simply not be true.
//
// It returns the state of what it stored, taken from the descriptor it was
// written through: by the time the rename is done the name may already be
// somebody else's version, and to report that one as this write's would have its
// author replace it unseen.
func (f *FS) Write(ctx context.Context, user, p string, src io.Reader, mode uint32) (st *wire.Stat, err error) {
	dir := path.Dir(p)
	if dir == "." || dir == "/" {
		return nil, fmt.Errorf("vfs: %q has no parent directory", p)
	}
	domain, err := f.domainRoot(ctx, p)
	if err != nil {
		return nil, err
	}

	suffix, err := randomSuffix()
	if err != nil {
		return nil, err
	}
	tmp := path.Join(dir, tmpPrefix+suffix)

	// 1. Create the temp file beside the target, so the rename that follows stays
	// within one filesystem and is therefore atomic.
	resp, file, err := f.do(ctx, user, &wire.Request{
		Op: wire.OpOpen, Path: tmp,
		Flags: unix.O_CREAT | unix.O_EXCL | unix.O_WRONLY, Mode: mode,
	})
	if err != nil {
		// No reply is not a refusal: the request may have been sent, and the file
		// made, before the wait for it was given up.
		f.discard(ctx, user, tmp)
		return nil, err
	}
	if !resp.OK() {
		return nil, errnoOf("create", tmp, resp.Errno)
	}
	defer func() {
		// Any failure from here on leaves the target untouched; the temp file is
		// the only thing to clean up.
		if err != nil {
			file.Close()
			f.discard(ctx, user, tmp)
		}
	}()

	// 2. Content, then fsync: a rename that publishes a name whose data is not on
	// disk turns a crash into a zero-length file where the old one used to be.
	if _, err = io.Copy(file, src); err != nil {
		return nil, contentError(p, err)
	}
	if err = file.Sync(); err != nil {
		return nil, contentError(p, err)
	}
	if st, err = StatOpened(file); err != nil {
		return nil, contentError(p, err)
	}
	if err = file.Close(); err != nil {
		return nil, contentError(p, err)
	}

	// 3 and 4. Pin the previous version and replace it in one helper
	// request. No writer needs to wait for another's upload or fsync.
	if err = f.publish(ctx, user, p, domain, path.Base(tmp)); err != nil {
		return nil, err
	}

	// 5. Durability of the name itself. Without this a crash can lose the
	// directory entry even though the data was synced.
	if err := f.syncDir(ctx, user, dir); err != nil {
		return nil, err
	}
	f.note(ctx, user, "write", p, "")
	return st, nil
}

// discard removes the temp file of an upload that failed.
//
// The usual reason for failing is that the client went away, which is also what
// ends ctx, so the unlink is sent on a context of its own. Whether it worked is
// not reported: the upload's own error is the one that matters, and there may
// have been no file.
func (f *FS) discard(ctx context.Context, user, tmp string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	_ = f.unlink(ctx, user, tmp)
}

// publish retries only when the helper confirms it made no change. A
// collision needs a fresh trash name. A busy lock needs only a short wait;
// unlike an upload, that wait has a limit even if the client stays.
func (f *FS) publish(ctx context.Context, user, p, domain, tmp string) error {
	trash, err := f.ensureTrash(ctx, user, domain)
	if err != nil {
		return err
	}
	name, err := f.trashName(p, false)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	wait := time.Millisecond
	collisions := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		resp, _, err := f.do(ctx, user, &wire.Request{
			Op: wire.OpPublish, Path: p, Path2: path.Join(trash, name), Name: tmp,
		})
		if err != nil {
			return err
		}
		if resp.Has&wire.HasMore == 0 {
			return errnoOf("publish", p, resp.Errno)
		}
		switch {
		case resp.Errno == uint32(unix.EEXIST) && collisions < 8:
			collisions++
			name, err = f.trashName(p, true)
			if err != nil {
				return err
			}
		case resp.Errno == uint32(unix.EWOULDBLOCK) && time.Now().Before(deadline):
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			wait = min(wait*2, 50*time.Millisecond)
		default:
			return errnoOf("publish", p, resp.Errno)
		}
	}
}

// ensureTrash creates the domain's trash directory if it is missing and returns
// its path.
//
// Its mode follows the domain, exactly like every other directory. A team's
// trash created 0700 would belong to whoever happened to overwrite something
// first, and every other member's next write would fail at the link step with
// EACCES — the file untouched, the error opaque, and the cause a directory
// nobody looks at. It is the same failure the setgid layout exists to prevent,
// reintroduced by the one directory this package creates on its own.
func (f *FS) ensureTrash(ctx context.Context, user, domain string) (string, error) {
	trash := path.Join(domain, TrashDir)
	mode, err := DirMode(trash)
	if err != nil {
		return "", err
	}
	// f.mkdir, not f.Mkdir: creating the trash is this package's bookkeeping on
	// the way to a delete, not something the person did. Recording it would put
	// a `.trash` entry in the activity log above every first deletion in a
	// folder, attributed to whoever happened to delete something first.
	if err := f.mkdir(ctx, user, trash, mode); err != nil {
		var e *Errno
		if !errors.As(err, &e) || e.Err != unix.EEXIST {
			return "", err
		}
	}
	return trash, nil
}

// Remove moves a path into its domain's trash instead of unlinking it.
//
// A delete is as recoverable as an overwrite here, which is the point: the
// design accepts last-write-wins precisely because losing work is always
// undoable, and that argument does not hold if delete is exempt from it.
func (f *FS) Remove(ctx context.Context, user, p string) error {
	domain, err := f.domainRoot(ctx, p)
	if err != nil {
		return err
	}
	if err := f.guardShares(ctx, p); err != nil {
		return err
	}
	// A file in a folder inside the trash is not directly in it, and is moved to
	// the top of the trash like any other delete, which errs on the side of
	// keeping it.
	if f.isTrash(ctx, path.Dir(path.Clean(p))) {
		// Already in the trash: emptying it has to actually remove things.
		// A folder goes with everything in it.
		if err := f.purge(ctx, user, p); err != nil {
			return err
		}
		f.note(ctx, user, "delete", p, "")
		return nil
	}
	trash, err := f.ensureTrash(ctx, user, domain)
	if err != nil {
		return err
	}
	if err := f.moveToTrash(ctx, user, p, trash); err != nil {
		return err
	}
	// Recorded as a delete, not a rename. It IS a move to the trash, but what
	// the person did was delete the file, and the record is read by people
	// asking where their file went.
	f.note(ctx, user, "delete", p, "")
	return nil
}

// moveToTrash renames p into the trash under a name that is not already taken.
//
// RENAME_NOREPLACE is the whole point. A plain rename REPLACES the destination,
// atomically and without complaint, and the trash name has one-second
// resolution -- so deleting two things with the same base name inside the same
// second destroyed the first copy, returned 204, and told nobody. In a design
// whose answer to last-write-wins is "the previous version is in the trash",
// the trash quietly eating a version is the one failure that is not allowed.
//
// As on the overwrite path, a collision gets a fresh name.
func (f *FS) moveToTrash(ctx context.Context, user, p, trash string) error {
	for attempt := 0; ; attempt++ {
		name, err := f.trashName(p, attempt != 0)
		if err != nil {
			return err
		}
		resp, _, err := f.do(ctx, user, &wire.Request{
			Op: wire.OpRename, Path: p, Path2: path.Join(trash, name),
			Flags: unix.RENAME_NOREPLACE,
		})
		if err != nil {
			return err
		}
		switch unix.Errno(resp.Errno) {
		case 0:
			return nil
		case unix.EEXIST:
			if attempt >= 8 {
				return errnoOf("remove", p, resp.Errno)
			}
		case unix.EINVAL:
			// The filesystem does not know the flag. Refusing the delete is the
			// only honest answer left: falling back to a plain rename would be
			// exactly the silent overwrite this exists to prevent, and it would
			// only ever happen on the deployments least likely to notice.
			return errnoOf("remove", p, resp.Errno)
		default:
			return errnoOf("remove", p, resp.Errno)
		}
	}
}

func (f *FS) unlink(ctx context.Context, user, p string) error {
	resp, _, err := f.do(ctx, user, &wire.Request{Op: wire.OpUnlink, Path: p})
	if err != nil {
		return err
	}
	return errnoOf("unlink", p, resp.Errno)
}

// purge removes p for good, and a folder with everything in it.
//
// Remove is its only caller, for what is directly in the trash. The helper does
// not know what a trash is, so that condition is all that stands between this and
// somebody's home.
//
// The helper does it in pieces and says after each whether there is more. Going
// back to the pool for every one is what lets a removal end: when the client has
// gone, and when the user has been taken out of the team since, whose next
// helper no longer has its group. What has been removed by then stays removed,
// and deleting the folder again goes on from there.
func (f *FS) purge(ctx context.Context, user, p string) error {
	// The path isTrash was asked about is the cleaned one, so that is what is sent:
	// with a `..` after a link in it, the one that came may lead somewhere else.
	// Cleaning must not make a name of a path that does not end in one, though,
	// which the helper refuses in any other request.
	_, last := path.Split(p)
	if p = path.Clean(p); last != path.Base(p) {
		return errnoOf("purge", p, uint32(unix.EINVAL))
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		resp, _, err := f.do(ctx, user, &wire.Request{Op: wire.OpPurge, Path: p})
		if err != nil {
			return err
		}
		if !resp.OK() {
			return errnoOf("purge", p, resp.Errno)
		}
		if resp.Has&wire.HasMore == 0 {
			return nil
		}
	}
}

// syncDir flushes a directory so a newly published name survives a crash.
func (f *FS) syncDir(ctx context.Context, user, dir string) error {
	resp, file, err := f.do(ctx, user, &wire.Request{
		Op: wire.OpOpen, Path: dir, Flags: unix.O_RDONLY | unix.O_DIRECTORY,
	})
	if err != nil {
		return err
	}
	if !resp.OK() {
		return errnoOf("open", dir, resp.Errno)
	}
	defer file.Close()
	return file.Sync()
}

// randomSuffix names a temp or colliding trash entry. It is unguessable so two
// concurrent writers to the same target cannot pick the same temp name — with
// O_EXCL that would be an error rather than corruption, but a retry loop is
// worse than not colliding.
func randomSuffix() (string, error) {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:])), nil
}
