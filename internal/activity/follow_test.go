package activity

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// smbLog is smbd's log and a store following it, with the ticks the test's to
// give. It has already been opened once, so what is written from here on is new.
type smbLog struct {
	t    *testing.T
	path string
	dir  string // the store's
	l    *follower
}

func newSMBLog(t *testing.T) *smbLog {
	t.Helper()
	g := &smbLog{t: t, path: filepath.Join(t.TempDir(), "log.smbd"), dir: t.TempDir()}
	s, err := NewStore(g.dir, DefaultKeep)
	if err != nil {
		t.Fatal(err)
	}
	g.l = s.follow(g.path, root, func(err error) { t.Error(err) })
	t.Cleanup(func() { g.l.close(); s.Close() })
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
