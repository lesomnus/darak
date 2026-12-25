// The session-epoch file and the cookie-signing key live at operator-supplied
// paths, for state this server owns; no user's credentials gate them, so they do
// not (and cannot) go through the per-user helper.
//
//darak:local-state
package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lesomnus/darak/internal/statefile"
)

// ReadCookieKey reads the HMAC session-signing key from an operator-supplied
// file, trimming surrounding whitespace. An empty path returns a nil key, which
// makes Sessions fall back to a random per-process key (single replica only). A
// key under 16 bytes is refused — that is not a signing key.
func ReadCookieKey(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cookie key: %w", err)
	}
	b = bytes.TrimSpace(b)
	if len(b) < 16 {
		return nil, fmt.Errorf("cookie key in %s is too short (%d bytes); need at least 16", path, len(b))
	}
	return b, nil
}

// epochStore is the record of closed sessions, in a shared file so that every
// replica agrees. It holds two things:
//
//   - A per-user "sessions not valid before" time. Closing somebody's sessions
//     bumps their epoch to now, which makes every cookie issued earlier stop
//     verifying — the stateless equivalent of emptying their rows out of a
//     session table.
//   - The single sessions that were signed out of, each with the time its cookie
//     expires. From then on the cookie is refused for its age, so the entry is
//     dropped by whichever write comes next.
//
// The file is one flat map from names to unix milliseconds, as it was when it
// held only the first. An ended session is in it under endedPrefix, which no
// account name can start with. That is for the version before this one, during a
// rollout or after going back: it reads the file, takes those entries for
// accounts it is never asked about, and writes them back with its own changes.
// It does accept a cookie that was signed out of, as it always did. Given a file
// of another shape it would refuse every session there is.
//
// The file is coordinated by statefile.Guard, like every other state file the
// replicas share: a read is one stat unless the file changed, and a write is a
// read-modify-write under a cross-replica lock, published whole.
//
// The record is what closed sessions stay closed by, so losing it — or not being
// able to read it — opens them again. Both directions therefore refuse:
//
//   - Reading fails CLOSED. While the record cannot be read nobody can say which
//     cookies were closed, and notBefore says that instead of answering 0, which
//     would mean "none ever were". The request is answered 503 and its cookie
//     left alone (see Sessions.Verify), so it works again once the record does.
//   - Writing never clobbers. A file that is there and does not parse is left
//     alone; replacing it with what this process happens to remember would close
//     one person's sessions by re-opening everybody else's.
//
// An operator ends the refusal by repairing the file, or by deleting it: a file
// that does not exist is an empty record. Deleting forgets which sessions were
// closed, and those are then bounded only by their own expiry.
//
// An empty path keeps the record in memory. It works the same, for this process
// alone: a second replica would go on accepting what was closed here, and a
// restart forgets it.
type epochStore struct {
	path string

	mu    sync.Mutex
	guard *statefile.Guard // nil when the record is in memory only
	m     map[string]int64 // user -> not valid before
	ended map[string]int64 // session.id -> when its cookie expires

	// rejected is why the file's current contents are not a record, or nil. It
	// outlives the load that found out: the Guard is told those bytes were seen,
	// so later reads skip them and succeed, and must not be taken for an answer.
	rejected error
	// unseen is what load has just rejected, until settle tells the Guard.
	unseen []byte
	// logged is the failure last logged, so that it is said once and not on
	// every request.
	logged string
}

// endedPrefix marks an ended session in the file. An account name has no colon in
// it (auth.ValidName).
const endedPrefix = "ended:"

// endedMost is how many ended sessions are kept. Anybody who can sign in can sign
// in and out in a loop, and each time leaves an entry that stays until its cookie
// would have expired; the whole file is read and written each time one is added.
// This many is a few hundred kilobytes, and hundreds of people signing out
// several times within one session's life do not come near it.
const endedMost = 4096

func newEpochStore(path string) *epochStore {
	e := &epochStore{path: path, m: map[string]int64{}, ended: map[string]int64{}}
	if path != "" {
		e.guard = statefile.New(path)
	}
	return e
}

// closed reports whether c was signed out of, or was issued before its account's
// sessions were closed. An error means that cannot be told, and the caller must
// not accept a cookie on the strength of it.
func (e *epochStore) closed(c session) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.fresh(); err != nil {
		return false, err
	}
	_, ended := e.ended[c.id]
	return ended || c.iat < e.m[c.user], nil
}

// readable is nil while the record can be read, which is while closed has an
// answer.
func (e *epochStore) readable() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fresh()
}

// end closes the one session c. On an error it is still open.
//
// Where there is no room for another (endedMost), it closes all of the account's
// sessions instead, which takes one entry for an account however often it is
// done. Refusing would leave somebody signed in who asked not to be, and dropping
// an older entry would sign somebody back in. The cost is that whoever signs out
// while the record is full is signed out of their other devices too.
func (e *epochStore) end(c session, now time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.fresh(); err != nil {
		return err
	}
	err := e.guard.Write(e.load, func() (bool, error) {
		if e.rejected != nil {
			return false, e.rejected // as in bump
		}
		if _, ok := e.ended[c.id]; ok {
			return false, nil // another replica was asked the same
		}
		e.sweep(now)
		if len(e.ended) < endedMost {
			e.ended[c.id] = c.exp
			return true, nil
		}
		// Past the instant c was issued in, which can be this one, or a later one
		// by the clock of the replica that issued it.
		if to := max(now.UnixMilli(), c.iat+1); to > e.m[c.user] {
			e.m[c.user] = to
		}
		return true, nil
	}, e.marshal)
	e.settle()
	return err
}

// sweep drops the ended sessions whose cookies have expired by now. The caller
// holds mu and is about to write.
func (e *epochStore) sweep(now time.Time) {
	maps.DeleteFunc(e.ended, func(_ string, exp int64) bool { return exp <= now.UnixMilli() })
}

// bump closes the sessions user started before at. On an error nothing was
// recorded and they are all still open, here as well as on the other replicas.
func (e *epochStore) bump(user string, at time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.fresh(); err != nil {
		return err
	}

	was, had := e.m[user]
	moved := false
	err := e.guard.Write(e.load, func() (bool, error) {
		// The file can have broken since fresh looked, and Write does not have to
		// have re-read bytes the Guard was told were seen.
		if e.rejected != nil {
			return false, e.rejected
		}
		was, had = e.m[user]
		to := at.UnixMilli() // milliseconds, to match a cookie's iat
		if had && was >= to {
			// Never backwards. Two replicas' clocks differ, and the one behind
			// would re-open what the other closed.
			return false, nil
		}
		e.m[user], moved = to, true
		e.sweep(time.Now())
		return true, nil
	}, e.marshal)
	e.settle()
	if err != nil && moved {
		// Not written, so not closed: a replica that went on refusing would
		// disagree with the record, and with what the caller is about to say.
		if had {
			e.m[user] = was
		} else {
			delete(e.m, user)
		}
	}
	return err
}

// fresh brings the record up to date with the file, or says why it cannot be.
// The caller holds mu.
func (e *epochStore) fresh() error {
	if e.rejected != nil {
		// Deleting the file is one of the two ways out. The Guard does not reload
		// for a file that went away, since a copy in memory is as good as any
		// then — but there is none here, so start over with a Guard that has seen
		// nothing, to which a missing file is an empty record.
		if _, err := os.Stat(e.path); os.IsNotExist(err) {
			e.guard = statefile.New(e.path)
		}
	}
	err := e.guard.Fresh(e.load)
	e.settle()
	if err == nil {
		err = e.rejected // nothing new to load, and what was there was no good
	}

	switch {
	case err == nil && e.logged != "":
		slog.Info("the record of closed sessions can be read again", "path", e.path)
		e.logged = ""
	case err != nil && e.logged != err.Error():
		slog.Error("the record of closed sessions cannot be read; answering 503 to every session until it is repaired or deleted",
			"path", e.path, "err", err)
		e.logged = err.Error()
	}
	return err
}

// load replaces the record with the file's, for the Guard. nil is a file that
// does not exist, which is a record of nothing; an empty file is not that — it
// is what a write cut short by a power failure can leave.
func (e *epochStore) load(b []byte) error {
	m := map[string]int64{}
	if b != nil {
		err := json.Unmarshal(b, &m)
		if err == nil && m == nil {
			err = errors.New("it holds null")
		}
		if err != nil {
			e.rejected, e.unseen = fmt.Errorf("session epochs in %s: %w", e.path, err), b
			return e.rejected
		}
	}
	ended := map[string]int64{}
	for name, at := range m {
		if id, ok := strings.CutPrefix(name, endedPrefix); ok {
			ended[id] = at
			delete(m, name)
		}
	}
	e.m, e.ended, e.rejected = m, ended, nil
	return nil
}

// marshal is what load reads.
func (e *epochStore) marshal() ([]byte, error) {
	all := maps.Clone(e.m)
	for id, exp := range e.ended {
		all[endedPrefix+id] = exp
	}
	return json.Marshal(all)
}

// settle tells the Guard that the bytes load just rejected were seen, so they
// are not read and rejected again on every request until the file changes.
//
// Only those. A file that could not be reached or read at all has shown nothing
// to remember, and may become readable without changing, so it is tried again
// each time.
func (e *epochStore) settle() {
	if e.unseen == nil {
		return
	}
	e.guard.Seen()
	// Seen goes by the file as it is now. If it was repaired between the read and
	// this — an editor truncates and then writes — the Guard has just been told
	// the good one was seen, and nothing would ever load it.
	if b, err := os.ReadFile(e.path); err != nil || !bytes.Equal(b, e.unseen) {
		e.guard = statefile.New(e.path)
	}
	e.unseen = nil
}
