// Package statefile serializes read-modify-write on a JSON state file that more
// than one process shares.
//
// darak runs as several replicas mounting the same state volume — nas-design.md
// §7 keeps this state OFF the data volume precisely so it can be shared this way.
// Each replica keeps a file's contents in memory for speed, which on its own
// would introduce two bugs the moment a second replica exists:
//
//   - a reader would not see the other replica's writes, and
//   - a writer would rewrite the whole file from a stale snapshot and erase them.
//
// A Guard closes both. Fresh reloads the in-memory copy when the file changed on
// disk (one stat when nothing did), so a read reflects another replica's write.
// Write takes an advisory lock across the whole read-modify-write and reloads
// inside it, so the version a replica rewrites is the version another replica
// just committed, never an older one it happened to hold.
//
// The Guard adds only the cross-process half of the coordination: the caller
// still serializes its own in-process access (its store mutex) and passes load
// and marshal callbacks that assume that lock is held. load rebuilds the caller's
// state from the file WHOLESALE, which is what lets a reload replace a stale
// snapshot without leaving indexes half-updated — the same property internal/
// server/epoch.go relies on, generalized here for the richer share and identity
// stores.
//
//darak:local-state
package statefile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Guard coordinates access to one state file across replicas.
//
// It holds no lock of its own: the caller serializes calls with the store mutex
// it already has, and the Guard only tracks what it last saw on disk so Fresh
// can skip a reload when nothing changed. A nil *Guard is valid and means "no
// shared file configured" — Fresh and Write become in-memory no-ops around the
// caller's own mutate — which is what tests and any single-replica-without-a-
// -file setup use.
type Guard struct {
	path string

	// What the last load saw, so a stat is enough for a read to decide a reload
	// is needed. The mtime alone is not: two writes within one tick of the
	// filesystem's clock share it. Nor does the size settle it, since a write that
	// only moves a timestamp, or swaps one value for another as long, leaves it as
	// it was. So the inode is compared too: every write here renames a new file
	// into place, and a new file beside the old one has another inode.
	//
	// That narrows the window rather than closing it. Once the old file is gone
	// its inode number is free, and a second write in the same tick may be given
	// it. A read can then be behind until the file next changes; a Write cannot,
	// because it does not go by any of this and always reads the file.
	mtime  time.Time
	size   int64
	ino    uint64
	loaded bool
}

// New returns a Guard for the file at path. A nil Guard (New is never asked to
// produce one; callers pass nil directly) disables coordination.
func New(path string) *Guard { return &Guard{path: path} }

// Fresh reloads the caller's state via load if the file changed since the last
// load or write. The caller must hold its own lock. load is called with the
// file's bytes, or nil when the file does not exist yet.
//
// A nil Guard loads once (so an empty store is initialized) and never again.
func (g *Guard) Fresh(load func([]byte) error) error {
	if g == nil || g.path == "" {
		return nil
	}
	return g.reload(load, false)
}

// reload is Fresh, and with always set it loads the file even when a stat says
// it is the one already loaded.
//
// A file that is not there is not a change either way: what was loaded stays,
// so that the next write puts back a file somebody removed rather than starting
// it over from nothing.
func (g *Guard) reload(load func([]byte) error, always bool) error {
	fi, err := os.Stat(g.path)
	switch {
	case os.IsNotExist(err):
		if g.loaded {
			return nil
		}
		if err := load(nil); err != nil {
			return err
		}
		g.loaded = true
		return nil
	case err != nil:
		return fmt.Errorf("statefile: stat %s: %w", g.path, err)
	}
	if !always && g.loaded && fi.ModTime().Equal(g.mtime) && fi.Size() == g.size && inode(fi) == g.ino {
		return nil
	}
	data, err := os.ReadFile(g.path)
	if err != nil {
		return fmt.Errorf("statefile: read %s: %w", g.path, err)
	}
	if err := load(data); err != nil {
		return err
	}
	g.saw(fi)
	return nil
}

// saw records fi as the file that is in memory.
func (g *Guard) saw(fi os.FileInfo) {
	g.mtime, g.size, g.ino, g.loaded = fi.ModTime(), fi.Size(), inode(fi), true
}

// inode is the number of the inode fi describes, or 0 where there is none to
// tell, which leaves the comparison to the mtime and size.
func inode(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

// Seen records the file as it is now, by its stat, as already loaded, so the next
// Fresh does not reload it. It is for a caller that loaded the file itself — or
// deliberately tolerated a failure to load it, as the request queue does with a
// corrupt file — and wants the Guard's reload cache to reflect that rather than
// re-reading the same bytes (or re-hitting the same parse error) on every read.
func (g *Guard) Seen() {
	if g == nil || g.path == "" {
		return
	}
	if fi, err := os.Stat(g.path); err == nil {
		g.saw(fi)
	}
	g.loaded = true
}

// Write runs a read-modify-write under an exclusive cross-process lock: it
// reloads the newest committed state (via load) so mutate builds on it rather
// than on whatever snapshot this replica happened to hold, runs mutate, then —
// only if mutate reports it changed something — atomically replaces the file
// with marshal()'s bytes. The caller must hold its own lock.
//
// mutate returns whether a write is needed: a Revoke of an unknown token or a
// Sweep with nothing expired reports false, and the file (and its mtime, which
// every other replica watches) is left untouched.
//
// If anything fails once mutate has run, mutate's own error included, the change
// is not kept in memory: the next Fresh or Write loads the file again.
//
// A nil Guard just runs mutate: there is no file to lock or rewrite.
func (g *Guard) Write(load func([]byte) error, mutate func() (bool, error), marshal func() ([]byte, error)) error {
	if g == nil || g.path == "" {
		_, err := mutate()
		return err
	}

	unlock, err := lock(g.path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()

	// Reload before mutating: another replica may have committed since this one
	// last read, and rewriting the file from an older snapshot is exactly the
	// data loss this exists to prevent. The file is read whatever a stat says of
	// it: a read that misses a change is behind for a while, but a write that
	// misses one erases it, and writes are rare enough to read the file each time.
	if err := g.reload(load, true); err != nil {
		return err
	}
	// From here the caller's memory may be ahead of the file, and it stays that
	// way if anything below fails. The caller is told the change failed, so it
	// must not go on being served here, or be committed by the next write that
	// succeeds: until this one is stored, the Guard counts as not loaded, and the
	// next Fresh or Write reads back what the file really holds.
	g.loaded = false
	write, err := mutate()
	if err != nil {
		return err
	}
	if !write {
		g.loaded = true
		return nil
	}
	data, err := marshal()
	if err != nil {
		return err
	}
	if err := replace(g.path, data); err != nil {
		return err
	}
	// Our own write moved the file on; record what it now looks like so the next
	// Fresh does not reload bytes we already hold.
	if fi, err := os.Stat(g.path); err == nil {
		g.saw(fi)
	}
	return nil
}

// lock takes an exclusive advisory (flock) lock on lockPath, creating it if
// needed, and returns a function that releases it. The lock file is separate
// from the state file so the state file can be replaced by rename underneath a
// held lock — the descriptor keeps the lock, not the path.
func lock(lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("statefile: %s: %w", filepath.Dir(lockPath), err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("statefile: open lock %s: %w", lockPath, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("statefile: lock %s: %w", lockPath, err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}

// The steps replace depends on the order of, as variables so that a test can see
// them. That a sync was left out shows only after a power loss.
var (
	syncFile   = (*os.File).Sync
	renameFile = os.Rename
)

// replace writes data to path atomically and durably: temp file, fsync, rename,
// fsync of the directory. A partial write would leave a truncated JSON document
// that the next start refuses to load, so the file is only ever swapped whole.
// 0600 because these files hold credentials (link tokens) or decide who may sign
// in as whom.
func replace(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("statefile: %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("statefile: %s: %w", dir, err)
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op once the rename has happened

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	// Durability before visibility: the rename must not publish a name whose
	// contents are still only in the page cache.
	if err := syncFile(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameFile(name, path); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir makes a rename in dir last. The rename is a change to the directory,
// which syncing the file does not cover: a power loss just after it could bring
// the previous version back, and with it a share link that was revoked.
//
// By the time it fails the new file is already in place and other replicas may
// have read it, so an error here says that the change may not last, not that it
// was not made.
//
// EINVAL and ENOTSUP are not such errors. They are how a filesystem says it has
// no such operation for a directory, as some network and FUSE ones do not. The
// rename is done and there is nothing more to ask of it, and taking the answer
// for a failure would have every write there reported as one.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("statefile: %w", err)
	}
	err = syncFile(d)
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
		err = nil
	}
	if err != nil {
		d.Close()
		return fmt.Errorf("statefile: %w", err)
	}
	return d.Close()
}
