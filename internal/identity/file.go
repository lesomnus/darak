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
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	f, err := os.OpenFile(j.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("identity: %s: %w", j.path, err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// Tail returns the most recent entries, newest first.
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

	all := []JournalEntry{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		var e JournalEntry
		// A damaged line is skipped rather than failing the read: this is a
		// history, and one bad record must not hide the rest of it.
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			continue
		}
		all = append(all, e)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	if len(all) > n {
		all = all[len(all)-n:]
	}
	out := make([]JournalEntry, 0, len(all))
	for i := len(all) - 1; i >= 0; i-- {
		out = append(out, all[i])
	}
	return out, nil
}
