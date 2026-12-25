package activity

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// smbLog is smbd's log and a store following it, with the ticks the test's to
// give.
type smbLog struct {
	t    *testing.T
	path string
	dir  string // the store's
	l    *follower
}

// unopenedSMBLog is one nobody has looked at yet, and that is not there yet.
func unopenedSMBLog(t *testing.T) *smbLog {
	t.Helper()
	g := &smbLog{t: t, path: filepath.Join(t.TempDir(), "log.smbd"), dir: t.TempDir()}
	s, err := NewStore(g.dir, DefaultKeep)
	if err != nil {
		t.Fatal(err)
	}
	g.l = s.follow(g.path, root, func(err error) { t.Error(err) })
	t.Cleanup(func() { g.l.close(); s.Close() })
	return g
}

// newSMBLog is one that has been opened once, so what is written from here on is
// new.
func newSMBLog(t *testing.T) *smbLog {
	t.Helper()
	g := unopenedSMBLog(t)
	g.write(deletion("before", "history"))
	g.l.poll()
	g.want()
	return g
}

// deletion is what smbd logs for one, header and all.
func deletion(user, name string) string {
	return "[2026/08/08 12:21:13.698792,  1] ../../source3/modules/vfs_full_audit.c:637(do_log)\n" +
		"  " + user + "|127.0.0.1|team-a|unlinkat|ok|/srv/data/teams/team-a/" + name + "\n"
}

// write appends, as smbd does.
func (g *smbLog) write(v string) {
	g.t.Helper()
	f, err := os.OpenFile(g.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		g.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(v); err != nil {
		g.t.Fatal(err)
	}
}

// want is every event on record, oldest first, as "user path".
func (g *smbLog) want(want ...string) {
	g.t.Helper()
	days, err := filepath.Glob(filepath.Join(g.dir, "*.jsonl"))
	if err != nil {
		g.t.Fatal(err)
	}
	var got []string
	for _, day := range days {
		b, err := os.ReadFile(day)
		if err != nil {
			g.t.Fatal(err)
		}
		for line := range bytes.Lines(b) {
			e, err := ParseLine(line)
			if err != nil {
				g.t.Fatal(err)
			}
			got = append(got, e.User+" "+e.Path)
		}
	}
	if !slices.Equal(got, want) {
		g.t.Errorf("recorded %q, want %q", got, want)
	}
}

// A tick can fall while smbd is writing a line. The two halves are one event, by
// the person who did it: cut inside the name, the second half alone still reads
// as a line, by somebody who does not exist.
func TestALineReadInTwoHalvesIsOneEvent(t *testing.T) {
	g := newSMBLog(t)
	g.write("  al")
	g.l.poll()
	g.want()
	g.write("ice|127.0.0.1|team-a|unlinkat|ok|/srv/data/teams/team-a/a.txt\n")
	g.l.poll()
	g.want("alice teams/team-a/a.txt")

	// And cut inside the path, over more than one tick.
	g.write("  bob|127.0.0.1|team-a|unlinkat|ok|/srv/data/te")
	g.l.poll()
	g.write("ams/team-a/")
	g.l.poll()
	g.write("b.txt\n")
	g.l.poll()
	g.want("alice teams/team-a/a.txt", "bob teams/team-a/b.txt")

	// What was read is counted whole, since it is held against the file's size.
	if fi, err := os.Stat(g.path); err != nil || g.l.size != fi.Size() {
		t.Errorf("counted %d of %v, %v", g.l.size, fi.Size(), err)
	}
}

// rotate is what smbd does at `max log size`: the log is renamed and another
// begun under its name.
func (g *smbLog) rotate() {
	g.t.Helper()
	if err := os.Rename(g.path, g.path+".old"); err != nil {
		g.t.Fatal(err)
	}
}

// What was written between the last tick and the rotation is in the old file
// alone, and what was written since is at the start of the new one. Neither is
// history: nobody has read either.
func TestRotationLosesNothingOnEitherSide(t *testing.T) {
	g := newSMBLog(t)
	g.write(deletion("alice", "seen"))
	g.l.poll()
	g.write(deletion("alice", "last-of-the-old"))
	g.rotate()
	g.write(deletion("bob", "first-of-the-new"))
	g.l.poll()
	g.want("alice teams/team-a/seen", "alice teams/team-a/last-of-the-old", "bob teams/team-a/first-of-the-new")

	g.write(deletion("alice", "after"))
	g.l.poll()
	g.want("alice teams/team-a/seen", "alice teams/team-a/last-of-the-old", "bob teams/team-a/first-of-the-new", "alice teams/team-a/after")
}

// Which file it is says that it was replaced, and its size does not: a busy new
// one can be past where we were in the old before anybody looks.
func TestARotationIsNoticedWhenTheNewFileIsAlreadyLarger(t *testing.T) {
	g := newSMBLog(t)
	g.rotate()
	g.write(deletion("alice", "one") + deletion("alice", "two"))
	if fi, err := os.Stat(g.path); err != nil || fi.Size() <= g.l.size {
		t.Fatalf("the new file is %d and not larger than %d, %v", fi.Size(), g.l.size, err)
	}
	g.l.poll()
	g.want("alice teams/team-a/one", "alice teams/team-a/two")
}

// Between the rename and the new file there is nothing under the name. The old
// one is held on to until there is, since smbd may still be writing to it.
func TestTheOldFileIsFollowedUntilThereIsANewOne(t *testing.T) {
	g := newSMBLog(t)
	g.write(deletion("alice", "one"))
	g.rotate()
	g.l.poll()
	g.want("alice teams/team-a/one")

	old, err := os.OpenFile(g.path+".old", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := old.WriteString(deletion("alice", "two")); err != nil {
		t.Fatal(err)
	}
	g.write(deletion("bob", "three"))
	g.l.poll()
	g.want("alice teams/team-a/one", "alice teams/team-a/two", "bob teams/team-a/three")
}

// Nothing will come after the end of a file that was replaced, so a line without
// its newline there is as whole as it will ever be. It is an event if it reads
// as one, and is never the beginning of the new file's first line.
func TestTheEndOfAReplacedFileIsNotTheStartOfTheNext(t *testing.T) {
	for left, want := range map[string][]string{
		"  alice|127.0.0.1|team-a|unlinkat|ok|/srv/data/teams/team-a/a.txt": {"alice teams/team-a/a.txt", "bob teams/team-a/b.txt"},
		"  alice|127.0.0.1|te": {"bob teams/team-a/b.txt"},
	} {
		g := newSMBLog(t)
		g.write(left)
		g.l.poll()
		g.want()
		g.rotate()
		g.write("  bob|127.0.0.1|team-a|unlinkat|ok|/srv/data/teams/team-a/b.txt\n")
		g.l.poll()
		g.want(want...)
	}
}

// The same file emptied where it is, as an operator or logrotate's copytruncate
// does, is still the same file; only its size says so.
func TestALogTruncatedInPlaceIsFollowed(t *testing.T) {
	g := newSMBLog(t)
	g.write(deletion("alice", "one"))
	g.l.poll()
	if err := os.Truncate(g.path, 0); err != nil {
		t.Fatal(err)
	}
	g.write(deletion("bob", "two"))
	g.l.poll()
	g.want("alice teams/team-a/one", "bob teams/team-a/two")
}

// The end that is skipped to can be inside a line as well. The rest of that line
// is of one that was there before us, and read for a whole one it is by somebody
// who does not exist.
func TestFollowingDoesNotStartInTheMiddleOfALine(t *testing.T) {
	g := unopenedSMBLog(t)
	g.write(deletion("before", "history") + "  al")
	g.l.poll()
	g.want()
	// However many ticks the rest of it takes.
	g.write("ice|127.0.0.1|team-a|unlinkat|ok|/srv/data/teams/te")
	g.l.poll()
	g.want()
	g.write("am-a/a.txt\n" + deletion("bob", "b.txt"))
	g.l.poll()
	g.want("bob teams/team-a/b.txt")
}

// Nor is it taken for a line when the file it was in is replaced before it ends.
func TestTheRestOfASkippedLineIsNotAnEventAtTheEndOfTheFile(t *testing.T) {
	g := unopenedSMBLog(t)
	g.write("  al")
	g.l.poll()
	g.write("ice|127.0.0.1|team-a|unlinkat|ok|/srv/data/teams/team-a/a.txt")
	g.rotate()
	g.write(deletion("bob", "b.txt"))
	g.l.poll()
	g.want("bob teams/team-a/b.txt")
}

// smbd makes its log when the first client connects, which can be long after
// this began. All of it is then news, its first lines too.
func TestALogThatAppearsLaterIsReadFromItsStart(t *testing.T) {
	g := unopenedSMBLog(t)
	g.l.poll()
	g.write(deletion("alice", "first"))
	g.l.poll()
	g.want("alice teams/team-a/first")
}
