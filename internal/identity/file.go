//darak:local-state
//
// This file resolves paths, which the rest of the server must never do. The
// exemption is the same one internal/share/file.go carries and rests on the same
// two facts: the paths come from command-line flags rather than from a request,
// and they name server state rather than anything in the served tree. No user
// owns them, so there is no helper that could open them — which is precisely why
// they live outside the data volume, as nas-design.md §7 requires.
//
// See internal/lint for the check this marker is read by.

package identity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lesomnus/darak/internal/statefile"
)

// OpenLogins loads the sign-in record from path, or starts it, and persists
// every change back to it.
//
// When there is no record yet and the mapping file darak kept before (legacy)
// exists, the record starts from who each account was pinned to at issuer
// (FromPins), so that keys keep finding their accounts across the upgrade. The
// old file is read and nothing else: going back to an older darak finds it as it
// was. What was brought over is returned, for the journal.
//
// A missing file is the normal first run. A malformed one is an error, because
// starting empty would end every key's way to its account without saying why.
func OpenLogins(path, legacy, issuer string) (*Logins, []Login, error) {
	s := NewLogins()
	s.guard = statefile.New(path)
	_, statErr := os.Stat(path)
	s.mu.Lock()
	err := s.guard.Fresh(s.loadLocked)
	s.mu.Unlock()
	if err != nil {
		return nil, nil, fmt.Errorf("identity: %s: %w", path, err)
	}
	if legacy == "" || !errors.Is(statErr, os.ErrNotExist) {
		return s, nil, nil
	}
	data, err := os.ReadFile(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("identity: %s: %w", legacy, err)
	}
	list, err := FromPins(data, issuer)
	if err != nil {
		return nil, nil, fmt.Errorf("identity: %s: %w", legacy, err)
	}
	added, err := s.seed(list)
	if err != nil {
		return nil, nil, fmt.Errorf("identity: %s: %w", path, err)
	}
	return s, added, nil
}

// JournalEntry is one change to who may sign in as whom.
type JournalEntry struct {
	At time.Time `json:"at"`
	// By is the administrator who made the change, or empty when the server did
	// it on its own — recording a sign-in is the server's doing, and reads wrong
	// attributed to whoever last touched the page.
	By string `json:"by,omitempty"`
	// Action is sign-in (a subject that did not answer for the account before
	// signed in to it), import (brought over from the pins at an upgrade) or
	// forget. Entries written before lesomnus/darak#59 also say approve, pin,
	// link, attach, trust-email or discard.
	Action  string   `json:"action"`
	Account string   `json:"account,omitempty"`
	Issuer  string   `json:"issuer,omitempty"`
	Subject string   `json:"subject,omitempty"`
	Emails  []string `json:"emails,omitempty"`
	// Was is the subject the account answered to before a sign-in by another.
	Was string `json:"was,omitempty"`
	// Declared is true when the roster names this subject for the account, so
	// the sign-in was matched on both the name and the subject.
	Declared bool `json:"declared,omitempty"`
}

// Journal is an append-only record of who started signing in to which account.
//
// The sign-in record is rewritten in place, so on its own it cannot say who an
// account answered to last month. A different person taking over an account the
// roster names by address only is exactly what a reassigned address looks like,
// and this is where that can be found afterwards.
//
// It is JSONL in the same directory as the store, for the reason the activity
// log is: copying the directory is the whole of backing it up.
type Journal struct {
	mu   sync.Mutex
	path string
}

// NewJournal opens (or creates) the journal at path.
func NewJournal(path string) (*Journal, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("identity: %s: %w", filepath.Dir(path), err)
	}
	return &Journal{path: path}, nil
}

// Append records one change.
//
// Failure is returned rather than swallowed, but callers treat it as a warning:
// refusing a sign-in because the note about it could not be written would
// make the audit trail able to take the feature down.
func (j *Journal) Append(e JournalEntry) error {
	if j == nil {
		return nil
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	// Readable as well, to see how the file ends.
	f, err := os.OpenFile(j.path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("identity: %s: %w", j.path, err)
	}
	defer f.Close()
	torn, err := endsMidLine(f)
	if err != nil {
		return fmt.Errorf("identity: %s: %w", j.path, err)
	}
	line = append(line, '\n')
	if torn {
		// An append that was cut short, by a full disk or a crash, left part of an
		// entry. Carrying on from there would make one unreadable line of the two;
		// ending it first loses only the one that was already lost.
		line = append([]byte{'\n'}, line...)
	}
	if _, err := f.Write(line); err != nil {
		return err
	}
	return f.Sync()
}

// endsMidLine reports whether f has something in it that no newline ends.
func endsMidLine(f *os.File) (bool, error) {
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return false, err
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], fi.Size()-1); err != nil {
		return false, err
	}
	return last[0] != '\n', nil
}

const (
	// journalBlock is how much of the journal Tail reads at a time.
	journalBlock = 64 << 10
	// journalMaxLine is the longest line Tail takes for an entry. An entry is a
	// few hundred bytes; the bound is there so that a damaged file cannot have it
	// all held in memory as one line.
	journalMaxLine = 1 << 20
)

// Tail returns the most recent entries, newest first.
//
// It reads back from the end and stops once it has them: the journal is never
// cut, so reading all of it for the last few would cost more every month.
func (j *Journal) Tail(n int) ([]JournalEntry, error) {
	if j == nil || n <= 0 {
		return []JournalEntry{}, nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	f, err := os.Open(j.path)
	if errors.Is(err, os.ErrNotExist) {
		return []JournalEntry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("identity: %s: %w", j.path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("identity: %s: %w", j.path, err)
	}

	out := []JournalEntry{}
	err = linesBackwards(f, fi.Size(), func(line []byte) bool {
		var e JournalEntry
		// A damaged line is skipped rather than failing the read: this is a
		// history, and one bad record must not hide the rest of it.
		if err := json.Unmarshal(line, &e); err == nil {
			out = append(out, e)
		}
		return len(out) < n
	})
	if err != nil {
		return nil, fmt.Errorf("identity: %s: %w", j.path, err)
	}
	return out, nil
}

// linesBackwards calls yield with each line of the first size bytes of r, the
// last one first, until yield returns false. What follows the last newline is a
// line too, if an empty one. A line longer than journalMaxLine is passed over,
// and never held whole.
func linesBackwards(r io.ReaderAt, size int64, yield func(line []byte) bool) error {
	var (
		block = make([]byte, journalBlock)
		// rest is the end of a line whose beginning has not been read yet, and
		// tooLong is that there is already too much of it to keep.
		rest    []byte
		tooLong bool
	)
	for end := size; end > 0; {
		b := block[:min(end, journalBlock)]
		end -= int64(len(b))
		if _, err := r.ReadAt(b, end); err != nil {
			return err
		}
		for {
			i := bytes.LastIndexByte(b, '\n')
			if !tooLong && len(b)-(i+1)+len(rest) > journalMaxLine {
				rest, tooLong = nil, true
			}
			if !tooLong {
				rest = slices.Concat(b[i+1:], rest)
			}
			if i < 0 {
				break // the line begins in an earlier block
			}
			if !tooLong && !yield(rest) {
				return nil
			}
			rest, tooLong = nil, false
			b = b[:i]
		}
	}
	if !tooLong {
		yield(rest)
	}
	return nil
}
