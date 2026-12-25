// Package identity keeps who signed in to which account with the company
// account, and the history of it.
//
// It decides nothing. Which account a sign-in is, is the roster's to say: the
// name in the person's address and, where the roster declares one, their `sub`
// as well (see resolveIdentity in internal/server). What is kept here is the one
// thing a sign-in knows and a key does not. A key says only whose it is, by
// `sub`; a sign-in also has the address that named the account. So each sign-in
// leaves behind the `sub` that last signed in to the account, and a key is
// matched to an account by that.
//
// # A record, not a pin
//
// This used to be a pin: the first `sub` to sign in owned the account from then
// on, a different one was refused, and an administrator approved it by hand.
// Changing issuers showed what that bought. Every pin had to be carried over,
// person by person, and nothing a pin had refused was ever anyone but the
// account's owner (lesomnus/darak#59). Now the roster says whose an account is
// where that matters (`sso_subject`), and where it does not, a different `sub`
// signing in to an account simply takes over its record. That is logged and
// journalled as what it is, because it is also what a reassigned address looks
// like.
//
// # Why this is not in the roster
//
// It changes at every sign-in, it is nobody's decision, and a person cannot be
// asked to commit it. What is a decision — this account is that person's — is
// in the roster.
package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/statefile"
)

// ErrNoLogin means nobody has signed in to that account with the company
// account, or the record was forgotten.
var ErrNoLogin = errors.New("identity: no sign-in recorded for that account")

// Login is who last signed in to an account with the company account.
type Login struct {
	Account string `json:"account"`
	// Issuer and Subject are the provider's name for the person: `sub` is only
	// unique within one issuer.
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
	// Since is when this subject first signed in to this account. A later
	// sign-in by the same subject leaves it; another subject resets it.
	Since time.Time `json:"since"`
	// Last is this subject's latest sign-in to this account.
	Last time.Time `json:"last"`
}

// Logins holds the last sign-in of each account.
//
// It lives in a file the operator names, outside the served tree, for the
// reason nas-design.md §7 gives, and the file is shared by every replica
// through internal/statefile.
type Logins struct {
	// guard coordinates the state file across replicas. Nil means in-memory
	// only, which is what tests use.
	guard *statefile.Guard

	mu sync.Mutex
	// byAccount is the record; bySubject is an index rebuilt with it.
	byAccount map[string]*Login
	bySubject map[string]string
}

// NewLogins returns an empty in-memory store.
func NewLogins() *Logins {
	s := &Logins{}
	s.reset()
	return s
}

func (s *Logins) reset() {
	s.byAccount = map[string]*Login{}
	s.bySubject = map[string]string{}
}

// subjectKey names a person. The issuer is part of it because `sub` is only
// unique within one provider.
func subjectKey(issuer, subject string) string { return issuer + "\x00" + subject }

// loadLocked replaces the contents from JSON; the caller holds the lock.
//
// A malformed or contradictory file is an error rather than an empty start: an
// empty start would end every key's way to its account without saying why. It
// changes nothing: the contents are replaced only once every entry has passed,
// since the entries ahead of a bad one are no record of anything.
func (s *Logins) loadLocked(data []byte) error {
	var list []Login
	if len(data) > 0 {
		if err := json.Unmarshal(data, &list); err != nil {
			return fmt.Errorf("identity: parse sign-ins: %w", err)
		}
	}
	byAccount := make(map[string]*Login, len(list))
	bySubject := make(map[string]string, len(list))
	for i := range list {
		l := list[i]
		if !auth.ValidName(l.Account) {
			return fmt.Errorf("identity: %q could not be an account", l.Account)
		}
		if l.Issuer == "" || l.Subject == "" {
			return fmt.Errorf("identity: the sign-in recorded for %q names nobody", l.Account)
		}
		if _, dup := byAccount[l.Account]; dup {
			return fmt.Errorf("identity: %q appears twice", l.Account)
		}
		k := subjectKey(l.Issuer, l.Subject)
		if other, dup := bySubject[k]; dup {
			return fmt.Errorf("identity: subject %q is recorded for both %q and %q", l.Subject, other, l.Account)
		}
		byAccount[l.Account] = &l
		bySubject[k] = l.Account
	}
	s.byAccount, s.bySubject = byAccount, bySubject
	return nil
}

// marshalLocked renders the store sorted by account, so a diff of the file shows
// what changed rather than how the map iterated. The caller holds the lock.
func (s *Logins) marshalLocked() ([]byte, error) {
	return json.MarshalIndent(s.list(), "", "  ")
}

// fresh reloads from the shared file if another replica has written. The caller
// holds the lock. A reload error is logged rather than failing a read: the
// last-known record is a better answer than none. A write over the same file
// still fails with it.
//
// A file that was read and rejected is marked as seen, so that it is reported
// once and not read again by every request until it changes. One that could not
// be read at all is not: nothing is known of what it holds, and the next request
// may well be able to read it.
func (s *Logins) fresh() {
	if s.guard == nil {
		return
	}
	rejected := false
	err := s.guard.Fresh(func(data []byte) error {
		err := s.loadLocked(data)
		rejected = err != nil
		return err
	})
	if err == nil {
		return
	}
	slog.Warn("could not reload the sign-in record; going on with the last one read", "err", err)
	if rejected {
		s.guard.Seen()
	}
}

// commit runs a mutation under the lock and persists it. mutate reports whether
// it changed anything; an error writes nothing.
func (s *Logins) commit(mutate func() (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.guard != nil {
		return s.guard.Write(s.loadLocked, mutate, s.marshalLocked)
	}
	_, err := mutate()
	return err
}

// list returns a copy sorted by account. The caller holds the lock.
func (s *Logins) list() []Login {
	out := make([]Login, 0, len(s.byAccount))
	for _, l := range s.byAccount {
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Account < out[j].Account })
	return out
}

// Recorded is what a sign-in changed.
type Recorded struct {
	// New is true when the subject did not answer for the account before: a
	// first sign-in, or another person's.
	New bool
	// Was is the subject the account answered to before, or "" when none did.
	Was string
	// From is the account this subject answered to before, or "" when none did
	// or it was this one.
	From string
}

// Record notes that subject at issuer signed in to account.
//
// The caller has already decided that it may: this records, it does not judge.
// One person answers for one account, so a subject recorded for another account
// is moved here, and the account's previous subject, if another, is replaced.
func (s *Logins) Record(account, issuer, subject string, now time.Time) (Recorded, error) {
	if !auth.ValidName(account) {
		return Recorded{}, fmt.Errorf("identity: %q could not be an account", account)
	}
	if issuer == "" || subject == "" {
		return Recorded{}, fmt.Errorf("identity: refusing to record a sign-in to %q by nobody", account)
	}
	var out Recorded
	err := s.commit(func() (bool, error) {
		out = Recorded{}
		k := subjectKey(issuer, subject)
		if l, ok := s.byAccount[account]; ok && l.Issuer == issuer && l.Subject == subject {
			l.Last = now
			return true, nil
		}
		out.New = true
		if other, ok := s.bySubject[k]; ok && other != account {
			out.From = other
			delete(s.byAccount, other)
		}
		if l, ok := s.byAccount[account]; ok {
			out.Was = l.Subject
			delete(s.bySubject, subjectKey(l.Issuer, l.Subject))
		}
		s.byAccount[account] = &Login{Account: account, Issuer: issuer, Subject: subject, Since: now, Last: now}
		s.bySubject[k] = account
		return true, nil
	})
	return out, err
}

// BySubject reports which account subject at issuer last signed in to.
func (s *Logins) BySubject(issuer, subject string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fresh()
	account, ok := s.bySubject[subjectKey(issuer, subject)]
	return account, ok
}

// SubjectOf reports who last signed in to account at issuer.
func (s *Logins) SubjectOf(account, issuer string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fresh()
	l, ok := s.byAccount[account]
	if !ok || l.Issuer != issuer {
		return "", false
	}
	return l.Subject, true
}

// List returns every record, sorted by account.
func (s *Logins) List() []Login {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fresh()
	return s.list()
}

// Forget removes an account's record, so that no key reaches the account until
// somebody signs in to it again.
//
// It is not how somebody is offboarded — that is `status: disabled` in the
// roster, which closes SMB and every way into the web at once.
func (s *Logins) Forget(account string) error {
	return s.commit(func() (bool, error) {
		l, ok := s.byAccount[account]
		if !ok {
			return false, fmt.Errorf("%w: %q", ErrNoLogin, account)
		}
		delete(s.bySubject, subjectKey(l.Issuer, l.Subject))
		delete(s.byAccount, account)
		return true, nil
	})
}

// seed adds records for accounts that have none, skipping any whose subject is
// already recorded elsewhere. It returns what it added.
func (s *Logins) seed(list []Login) ([]Login, error) {
	var added []Login
	err := s.commit(func() (bool, error) {
		added = nil
		for _, l := range list {
			if !auth.ValidName(l.Account) || l.Issuer == "" || l.Subject == "" {
				continue
			}
			k := subjectKey(l.Issuer, l.Subject)
			if _, ok := s.byAccount[l.Account]; ok {
				continue
			}
			if _, ok := s.bySubject[k]; ok {
				continue
			}
			c := l
			s.byAccount[l.Account] = &c
			s.bySubject[k] = l.Account
			added = append(added, l)
		}
		return len(added) > 0, nil
	})
	return added, err
}

// FromPins reads the mapping file darak kept before lesomnus/darak#59 — one
// entry per account, pinned under one issuer and possibly linked under others —
// and returns, for each account, who it was pinned to at issuer. Everything
// else in it (addresses, other issuers, approvals) is no longer anything's
// answer and is left out.
func FromPins(data []byte, issuer string) ([]Login, error) {
	type pin struct {
		Issuer  string    `json:"issuer"`
		Subject string    `json:"subject"`
		At      time.Time `json:"at"`
	}
	var list []struct {
		Account    string    `json:"account"`
		Issuer     string    `json:"issuer"`
		Subject    string    `json:"subject"`
		Others     []pin     `json:"others"`
		ApprovedAt time.Time `json:"approved_at"`
		UpdatedAt  time.Time `json:"updated_at"`
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, fmt.Errorf("identity: parse the old mappings: %w", err)
		}
	}
	var out []Login
	for _, m := range list {
		var at pin
		switch {
		case m.Subject != "" && m.Issuer == issuer:
			at = pin{Issuer: m.Issuer, Subject: m.Subject, At: m.UpdatedAt}
			if at.At.IsZero() {
				at.At = m.ApprovedAt
			}
		default:
			for _, p := range m.Others {
				if p.Issuer == issuer && p.Subject != "" {
					at = p
					break
				}
			}
		}
		if at.Subject == "" {
			continue
		}
		out = append(out, Login{Account: m.Account, Issuer: at.Issuer, Subject: at.Subject, Since: at.At, Last: at.At})
	}
	return out, nil
}

// NormalizeEmail lowercases and trims an address.
//
// SMTP says the local part is case-sensitive. No directory in practice treats it
// that way, and a provider will happily assert the same mailbox with different
// capitalisation depending on which claim it came from — so comparing raw would
// produce a person who can sign in on Monday and not on Tuesday.
func NormalizeEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// ValidEmail is a deliberately shallow check: one '@', something on each side,
// a dot in the domain, no spaces or control characters.
//
// It is not trying to decide whether mail would be delivered. It only refuses
// values that could not have come from a directory at all.
func ValidEmail(s string) bool {
	if s == "" || len(s) > 254 {
		return false
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return false
	}
	if !strings.Contains(domain, ".") {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}
