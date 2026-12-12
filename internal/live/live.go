// Package live is the live layer of the roster: the permissions an operator
// changes from the web, which take effect in seconds instead of waiting on a
// commit to the roster's repository.
//
// The roster is two layers (lesomnus/darak#49, lesomnus/usersync#36):
//
//	roster.yaml        git. Every account, group, uid and gid — declared there only.
//	roster.live.json   this package. Permissions only: members, owners and readers
//	                   added or REVOKED, and accounts suspended.
//
// usersync merges them, the live layer winning for permissions, and applies the
// result in every pod that serves data; the file is what it reads. darak is the
// only writer. The live layer may narrow an account (suspend it) but never
// widen one (re-enable an account git has stopped) and never create anything,
// so losing the file loses the grants and blocks made from the web — never an
// account and never who owns a file.
//
// Nothing here decides an access. darak's admin package decides who may make a
// change; usersync decides what the merged roster means; the kernel decides
// every open.
package live

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lesomnus/darak/internal/statefile"
)

// Op is what an entry does to the roster's list.
type Op string

const (
	// Add puts a name in the list that git does not.
	Add Op = "add"
	// Remove takes a name out, including one git put there — the revocation.
	Remove Op = "remove"
)

// Field is a group's list the live layer may change.
type Field string

const (
	Members Field = "members"
	Owners  Field = "owners"
	Readers Field = "readers"
)

// ParseField maps the API's spelling to a Field.
func ParseField(s string) (Field, error) {
	switch f := Field(s); f {
	case Members, Owners, Readers:
		return f, nil
	}
	return "", fmt.Errorf("live: %q is not a field the live layer may change", s)
}

// Entry is one change to one list.
type Entry struct {
	Name   string    `json:"name"`
	Op     Op        `json:"op"`
	By     string    `json:"by"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

// Group is the live layer's changes to one group.
type Group struct {
	Name    string  `json:"name"`
	Members []Entry `json:"members,omitempty"`
	Owners  []Entry `json:"owners,omitempty"`
	Readers []Entry `json:"readers,omitempty"`
}

func (g *Group) list(f Field) *[]Entry {
	switch f {
	case Members:
		return &g.Members
	case Owners:
		return &g.Owners
	default:
		return &g.Readers
	}
}

func (g *Group) empty() bool {
	return len(g.Members) == 0 && len(g.Owners) == 0 && len(g.Readers) == 0
}

// Suspended is the only account state the live layer may set.
const Suspended = "disabled"

// User is a suspension.
type User struct {
	Name   string    `json:"name"`
	Status string    `json:"status"`
	By     string    `json:"by"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

// Overlay is the whole file.
type Overlay struct {
	// Generation counts writes. usersync reports which one each pod applied,
	// which is how darak knows a change has landed everywhere.
	Generation uint64  `json:"generation"`
	Groups     []Group `json:"groups"`
	Users      []User  `json:"users"`
}

func (o *Overlay) group(name string, create bool) *Group {
	for i := range o.Groups {
		if o.Groups[i].Name == name {
			return &o.Groups[i]
		}
	}
	if !create {
		return nil
	}
	o.Groups = append(o.Groups, Group{Name: name})
	return &o.Groups[len(o.Groups)-1]
}

// Set records op for name in a group's field, replacing any earlier entry for
// the same name: one entry per name, the latest decision.
func (o *Overlay) Set(group string, f Field, e Entry) {
	l := o.group(group, true).list(f)
	*l = slices.DeleteFunc(*l, func(x Entry) bool { return x.Name == e.Name })
	*l = append(*l, e)
}

// Clear drops any entry for name, returning the list to what git says.
func (o *Overlay) Clear(group string, f Field, name string) {
	g := o.group(group, false)
	if g == nil {
		return
	}
	l := g.list(f)
	*l = slices.DeleteFunc(*l, func(x Entry) bool { return x.Name == name })
	o.compact()
}

// Suspend records a suspension, replacing an earlier one.
func (o *Overlay) Suspend(u User) {
	u.Status = Suspended
	o.Users = slices.DeleteFunc(o.Users, func(x User) bool { return x.Name == u.Name })
	o.Users = append(o.Users, u)
}

// Resume drops a suspension. It can only lift what the live layer imposed:
// an account git has stopped stays stopped, because there is nothing here to
// remove.
func (o *Overlay) Resume(name string) {
	o.Users = slices.DeleteFunc(o.Users, func(x User) bool { return x.Name == name })
}

// Prune drops the entries usersync reported as having nothing left to do: the
// ones git now agrees with, and the ones naming something git no longer has.
// It is what keeps the live layer from growing into a second roster — a grant
// that has been written into git is no longer the live layer's to hold.
func (o *Overlay) Prune(issues []Issue) {
	for _, is := range issues {
		if is.Kind != IssueRedundant && is.Kind != IssueDangling {
			continue
		}
		switch {
		case is.Field == "status" || is.User != "":
			// usersync names an account's entry by field "status" and the
			// account in Name; User is accepted too.
			name := is.Name
			if is.User != "" {
				name = is.User
			}
			o.Users = slices.DeleteFunc(o.Users, func(x User) bool { return x.Name == name })
		case is.Group != "" && is.Field == "":
			o.Groups = slices.DeleteFunc(o.Groups, func(x Group) bool { return x.Name == is.Group })
		case is.Group != "":
			if f, err := ParseField(is.Field); err == nil {
				o.Clear(is.Group, f, is.Name)
			}
		}
	}
	o.compact()
}

func (o *Overlay) compact() {
	o.Groups = slices.DeleteFunc(o.Groups, func(g Group) bool { return g.empty() })
}

// Issue is one overlay entry usersync did not apply, as it reports it.
type Issue struct {
	Kind   string `json:"kind"`
	Group  string `json:"group,omitempty"`
	User   string `json:"user,omitempty"`
	Field  string `json:"field,omitempty"`
	Name   string `json:"name,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// The issue kinds usersync reports.
const (
	IssueDangling  = "dangling"
	IssueRedundant = "redundant"
	IssueInvalid   = "invalid"
)

// Store reads and writes the overlay file.
//
// Writes go through statefile: an advisory lock across the read-modify-write
// and an atomic replace, so a reader — usersync in another pod — sees the old
// file or the new one, never half of one.
type Store struct {
	mu    sync.Mutex
	guard *statefile.Guard
	cur   Overlay
}

// Open returns the store for the file at path. A file that does not exist yet
// is an empty overlay at generation 0, which is also what usersync makes of it.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("live: no overlay path")
	}
	s := &Store{guard: statefile.New(path)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guard.Fresh(s.load); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load(b []byte) error {
	var o Overlay
	if len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &o); err != nil {
			return fmt.Errorf("live: parse the overlay: %w", err)
		}
	}
	s.cur = o
	return nil
}

func (s *Store) marshal() ([]byte, error) {
	// Lists, never null: usersync decodes the file strictly, and an empty
	// list is the unambiguous spelling of "nothing here".
	if s.cur.Groups == nil {
		s.cur.Groups = []Group{}
	}
	if s.cur.Users == nil {
		s.cur.Users = []User{}
	}
	b, err := json.MarshalIndent(s.cur, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Read returns a copy of the overlay as it is on disk now.
func (s *Store) Read() (Overlay, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.guard.Fresh(s.load); err != nil {
		return Overlay{}, err
	}
	return clone(s.cur), nil
}

// Update applies fn to the overlay and writes it, one generation later, unless
// fn reports nothing changed. It returns the generation the file is at after —
// the one to wait for.
func (s *Store) Update(fn func(o *Overlay) (changed bool, err error)) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.guard.Write(s.load, func() (bool, error) {
		next := clone(s.cur)
		changed, err := fn(&next)
		if err != nil || !changed {
			return false, err
		}
		next.compact()
		next.Generation = s.cur.Generation + 1
		s.cur = next
		return true, nil
	}, s.marshal)
	return s.cur.Generation, err
}

func clone(o Overlay) Overlay {
	b, _ := json.Marshal(o)
	var c Overlay
	_ = json.Unmarshal(b, &c)
	return c
}
