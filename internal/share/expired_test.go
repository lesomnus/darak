package share

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// expiredFile writes a store holding one link that lasts and one that has since
// expired, and returns when "since" is.
func expiredFile(t *testing.T) (path string, lasting, expired *Link, later time.Time) {
	t.Helper()
	at := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
	path = filepath.Join(t.TempDir(), "shares.json")
	s, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return at }
	if lasting, err = s.Create("alice", "homes/alice/lasting", "", 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if expired, err = s.Create("alice", "homes/alice/expired", "pw", time.Hour); err != nil {
		t.Fatal(err)
	}
	return path, lasting, expired, at.Add(2 * time.Hour)
}

// A sweep takes an expired link out of the file, not only out of sight: its
// token and the hash of its password have no reason to be kept. The load that
// comes before every write must leave it there for the sweep to find.
func TestSweepClearsExpiredLinksFromTheFile(t *testing.T) {
	path, lasting, expired, later := expiredFile(t)
	s, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return later }
	if err := s.Sweep(); err != nil {
		t.Fatal(err)
	}
	swept, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(swept), expired.Token) {
		t.Errorf("the expired link is still in the file after a sweep:\n%s", swept)
	}
	if !strings.Contains(string(swept), lasting.Token) {
		t.Errorf("the sweep took a link that has not expired:\n%s", swept)
	}

	// With nothing left to clear the file is not written again: every write is a
	// new file, which every replica then reads.
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Sweep(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("a sweep with nothing to do rewrote the file")
	}
}

// Until it is swept an expired link is in memory as it is in the file, and no
// question about links may answer with it.
func TestAnExpiredLinkFromTheFileIsNoLink(t *testing.T) {
	path, lasting, expired, later := expiredFile(t)
	open := func(t *testing.T) *Store {
		t.Helper()
		s, err := NewFileStore(path)
		if err != nil {
			t.Fatal(err)
		}
		s.Now = func() time.Time { return later }
		return s
	}
	// Each asks a store of its own, since Resolve forgets the link it refuses.
	t.Run("Resolve", func(t *testing.T) {
		if _, err := open(t).Resolve(expired.Token, "pw"); !errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v; want ErrNotFound", err)
		}
	})
	t.Run("Get", func(t *testing.T) {
		if _, err := open(t).Get(expired.Token); !errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v; want ErrNotFound", err)
		}
	})
	t.Run("ListByOwner", func(t *testing.T) {
		if got := open(t).ListByOwner("alice"); len(got) != 1 || got[0].Token != lasting.Token {
			t.Errorf("listed %+v; want only the lasting link", got)
		}
	})
	t.Run("Len", func(t *testing.T) {
		if n := open(t).Len(); n != 1 {
			t.Errorf("Len = %d; want 1", n)
		}
	})
	t.Run("Marshal", func(t *testing.T) {
		b, err := open(t).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), expired.Token) {
			t.Errorf("the expired link is saved again:\n%s", b)
		}
	})
}
