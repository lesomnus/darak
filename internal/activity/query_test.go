package activity

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// dayOf writes a day's file as Record would have, and the store it is in.
func dayOf(t *testing.T, lines ...string) *Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "2026-08-08.jsonl"), []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(dir, DefaultKeep)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func lineOf(t *testing.T, e Event) string {
	t.Helper()
	b, err := e.MarshalLine()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func paths(es []Event) []string {
	out := []string{}
	for _, e := range es {
		out = append(out, e.Path)
	}
	return out
}

// What a day's query holds is the limit and not the day, and it answers what
// sorting the whole day would have. The file is only nearly in order — an
// event's time is taken before its turn to be written, and two replicas write
// one file — so the newest are not simply its last lines; and events of the same
// moment keep the order they were recorded in, at the limit's edge too.
func TestALimitedDayIsItsNewest(t *testing.T) {
	base := time.Date(2026, 8, 8, 10, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewPCG(1, 2))
	var (
		all   []Event
		lines []string
	)
	for i := range 2000 {
		// A second is shared by several, and any line can be some seconds late.
		at := base.Add(time.Duration(i/5-rng.IntN(4)) * time.Second)
		e := Event{At: at, User: "alice", Action: Created, Path: fmt.Sprint(i), Source: SourceWeb}
		if i%3 == 0 {
			e.User = "bob"
		}
		all, lines = append(all, e), append(lines, lineOf(t, e))
	}
	s := dayOf(t, lines...)

	for _, q := range []Query{{Limit: 1}, {Limit: 7}, {Limit: 100, User: "bob"}, {}, {Limit: 1999}, {Limit: 2000}, {Limit: 5000}} {
		want := []Event{}
		for _, e := range all {
			if q.matches(e) {
				want = append(want, e)
			}
		}
		sortNewestFirst(want)
		limit := q.Limit
		if limit == 0 {
			limit = DefaultLimit
		}
		want = want[:min(limit, len(want))]

		got, err := s.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(paths(got), paths(want)) {
			t.Errorf("%+v = %v\nwant %v", q, paths(got), paths(want))
		}

		held, err := readDay(filepath.Join(s.dir, "2026-08-08.jsonl"), q, limit)
		if err != nil || len(held) > limit {
			t.Errorf("%+v held %d, %v", q, len(held), err)
		}
	}
}

// One line that no event is as long as is somebody else's damage to the file,
// and not a reason to be told nothing of the day.
func TestALineTooLongIsSkippedAndNotTheDay(t *testing.T) {
	at := time.Date(2026, 8, 8, 10, 0, 0, 0, time.UTC)
	event := func(name string) string {
		at = at.Add(time.Second)
		return lineOf(t, Event{At: at, User: "alice", Action: Deleted, Path: name, Source: SourceSMB})
	}
	long := strings.Repeat("x", 3<<20)
	// Long, and still a line: more than one read of the file, and no more than a
	// line may be.
	big := strings.Repeat("y", 900<<10)
	s := dayOf(t, event("before"), long+"\n", event(big), event("after"), long)

	got, err := s.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"after", big, "before"}; !slices.Equal(paths(got), want) {
		t.Errorf("got %d events, want %d", len(got), len(want))
	}
}
