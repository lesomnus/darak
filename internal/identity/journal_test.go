package identity

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func openJournal(t *testing.T) (string, *Journal) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sso-journal.jsonl")
	j, err := NewJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, j
}

func appendSubjects(t *testing.T, j *Journal, subjects ...string) {
	t.Helper()
	for _, s := range subjects {
		if err := j.Append(JournalEntry{At: now, Action: "sign-in", Account: "alice", Issuer: idp, Subject: s}); err != nil {
			t.Fatal(err)
		}
	}
}

// appendRaw puts bytes at the end of the file as something other than a whole
// Append would leave them.
func appendRaw(t *testing.T, path, raw string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(raw); err != nil {
		t.Fatal(err)
	}
}

func tailSubjects(t *testing.T, j *Journal, n int) []string {
	t.Helper()
	entries, err := j.Tail(n)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Subject)
	}
	return out
}

// An append cut short loses the entry it was writing and no other: the next one
// starts on a line of its own.
func TestJournalAppendAfterATornLine(t *testing.T) {
	path, j := openJournal(t)
	appendSubjects(t, j, "s1")
	appendRaw(t, path, `{"at":"2026-12-22T09:00:00Z","action":"sign-`)
	appendSubjects(t, j, "s2", "s3")
	if got, want := tailSubjects(t, j, 10), []string{"s3", "s2", "s1"}; !slices.Equal(got, want) {
		t.Errorf("Tail = %q; want %q", got, want)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(b, []byte("\n")); n != 4 {
		t.Errorf("%d lines; want 4, the torn one ended and nothing else added:\n%s", n, b)
	}
}

// Tail returns the newest entries, newest first, wherever the lines fall on the
// blocks it reads by, and all of them when there are fewer than asked for.
func TestJournalTailReturnsTheNewest(t *testing.T) {
	path, j := openJournal(t)
	const total = 3000
	var lines strings.Builder
	want := make([]string, total)
	for i := range total {
		// Lines of different lengths, so they do not fall on the blocks evenly.
		s := fmt.Sprintf("s%d-%s", i, strings.Repeat("x", i%97))
		want[total-1-i] = s
		fmt.Fprintf(&lines, `{"at":%q,"action":"sign-in","account":"alice","subject":%q}`+"\n", now.Format(time.RFC3339), s)
	}
	appendRaw(t, path, lines.String())
	for _, n := range []int{1, 3, 1000, total, total + 1} {
		if got := tailSubjects(t, j, n); !slices.Equal(got, want[:min(n, total)]) {
			t.Errorf("Tail(%d) returned %d entries that are not the newest, newest first", n, len(got))
		}
	}
	if got := tailSubjects(t, j, 0); len(got) != 0 {
		t.Errorf("Tail(0) = %q", got)
	}
}

// A line too long to be an entry is passed over like any other damaged one,
// wherever it is; it must not end the history.
func TestJournalTailSkipsALineTooLong(t *testing.T) {
	long := strings.Repeat("x", 3<<20)
	for name, write := range map[string]func(t *testing.T, path string, j *Journal){
		"first": func(t *testing.T, path string, j *Journal) {
			appendRaw(t, path, long+"\n")
			appendSubjects(t, j, "s1", "s2")
		},
		"between": func(t *testing.T, path string, j *Journal) {
			appendSubjects(t, j, "s1")
			appendRaw(t, path, long+"\n")
			appendSubjects(t, j, "s2")
		},
		"last and torn": func(t *testing.T, path string, j *Journal) {
			appendSubjects(t, j, "s1", "s2")
			appendRaw(t, path, long)
		},
	} {
		t.Run(name, func(t *testing.T) {
			path, j := openJournal(t)
			write(t, path, j)
			if got, want := tailSubjects(t, j, 10), []string{"s2", "s1"}; !slices.Equal(got, want) {
				t.Errorf("Tail = %q; want %q", got, want)
			}
		})
	}
}

// lowest is a ReaderAt that remembers how far back it was read.
type lowest struct {
	io.ReaderAt
	off int64
}

func (r *lowest) ReadAt(p []byte, off int64) (int, error) {
	r.off = min(r.off, off)
	return r.ReaderAt.ReadAt(p, off)
}

// The last lines are read without the rest of the file, however long it is.
func TestLinesBackwardsReadsNoFurtherThanAsked(t *testing.T) {
	data := strings.Repeat("a line\n", 200_000)
	size := int64(len(data))
	r := &lowest{ReaderAt: strings.NewReader(data), off: size}
	n := 0
	if err := linesBackwards(r, size, func([]byte) bool { n++; return n < 10 }); err != nil {
		t.Fatal(err)
	}
	if n != 10 || r.off < size-journalBlock {
		t.Errorf("%d lines, read from %d of %d; want 10 from the last block", n, r.off, size)
	}
}
