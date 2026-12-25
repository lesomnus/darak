//darak:local-state — this file opens two OPERATOR-CONFIGURED paths: the
// activity directory it owns, and smbd's log, which it only ever reads. Neither
// is derived from a request and neither is in the served tree, so the rule the
// lint enforces (the server never resolves a path a REQUEST supplied) is not
// what is happening here. Every other file in this package is pure.

package activity

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Store keeps a rolling window of events as one JSONL file per day.
//
// Per-day files rather than one growing file, and JSONL rather than a database,
// because of what retention is here: the window is short and permanent
// retention is a backup's job. Copying a directory of dated text files is
// something an operator can do with the tools they already have, and can read
// years later without this program.
type Store struct {
	dir  string
	keep time.Duration
	now  func() time.Time
	mu   sync.Mutex
	day  string
	file *os.File
}

// DefaultKeep is the rolling window.
const DefaultKeep = 30 * 24 * time.Hour

// NewStore opens (and creates) the activity directory.
func NewStore(dir string, keep time.Duration) (*Store, error) {
	if dir == "" {
		return nil, errors.New("activity: a directory is required")
	}
	if keep <= 0 {
		keep = DefaultKeep
	}
	// 0700: an audit record names who did what, and the people it names have no
	// business reading it.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("activity: create %s: %w", dir, err)
	}
	return &Store{dir: dir, keep: keep, now: time.Now}, nil
}

// Record appends an event.
//
// Failures are returned, not swallowed, but every caller treats them as
// non-fatal: a file operation that succeeded must not be reported as failed
// because the note about it could not be written. The caller logs instead.
func (s *Store) Record(e Event) error {
	if e.At.IsZero() {
		e.At = s.now()
	}
	line, err := e.MarshalLine()
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.rollLocked(e.At); err != nil {
		return err
	}
	// One direct write per event, not a buffered writer: the day file is opened
	// O_APPEND, and a single write() to it appends atomically, so two replicas
	// writing the same file cannot interleave a line — which a buffer's flush,
	// split across write()s for a long line, could. It is also why the reason to
	// look here (something went wrong) always finds the last event on disk rather
	// than in a buffer a crash discarded.
	_, err = s.file.Write(line)
	return err
}

// rollLocked switches to the file for the event's day, pruning old ones.
func (s *Store) rollLocked(at time.Time) error {
	day := at.UTC().Format("2006-01-02")
	if s.file != nil && s.day == day {
		return nil
	}
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	f, err := os.OpenFile(filepath.Join(s.dir, day+".jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("activity: open the day's file: %w", err)
	}
	s.file, s.day = f, day
	s.pruneLocked(at)
	return nil
}

// pruneLocked deletes files outside the window.
//
// By the DATE IN THE NAME, not by mtime: an operator who copies the directory
// for permanent retention would otherwise find their backup deciding what to
// delete based on when it was copied.
func (s *Store) pruneLocked(now time.Time) {
	cutoff := now.UTC().Add(-s.keep).Format("2006-01-02")
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		if day := strings.TrimSuffix(name, ".jsonl"); day < cutoff {
			_ = os.Remove(filepath.Join(s.dir, name))
		}
	}
}

// Close flushes and closes the current file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// Query returns matching events, newest first.
//
// Read newest day first and stopped as soon as the limit is reached, so the
// common case — "what happened recently" — does not read a month of files.
func (s *Store) Query(q Query) ([]Event, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("activity: read %s: %w", s.dir, err)
	}
	days := []string{}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".jsonl") {
			days = append(days, entry.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))

	// No flush needed before reading: Record writes each event straight to the
	// file (O_APPEND), so an event recorded a moment ago is already on disk for
	// the page asking about it.
	out := []Event{}
	for _, name := range days {
		if !q.Since.IsZero() {
			day := strings.TrimSuffix(name, ".jsonl")
			if day < q.Since.UTC().Format("2006-01-02") {
				break
			}
		}
		es, err := readDay(filepath.Join(s.dir, name), q, limit)
		if err != nil {
			return nil, err
		}
		out = append(out, es...)
		if len(out) >= limit {
			break
		}
	}
	sortNewestFirst(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// maxLine is the longest line read as an event. One is a couple of paths and
// some names, so nothing that is one comes near it.
const maxLine = 1 << 20

// readDay is the day's newest matching events, no more than limit of them.
//
// A day of copying is hundreds of thousands of lines, and what is held of it is
// bounded by the limit: the newest so far are kept, and cut back to the limit
// whenever there are twice as many. The last lines of the file would not do. It
// is only nearly in order, since an event's time is taken before its turn to be
// written and two replicas write one file; and of events in the same moment the
// ones recorded first are kept, as sorting the whole day would.
func readDay(path string, q Query, limit int) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil // pruned between the listing and here
		}
		return nil, err
	}
	defer f.Close()

	out := []Event{}
	newest := func() {
		sortNewestFirst(out)
		if len(out) > limit {
			clear(out[limit:]) // or their strings stay for as long as out does
			out = out[:limit]
		}
	}
	r := bufio.NewReaderSize(f, 64<<10)
	var buf []byte
	for {
		line, err := readLine(r, buf[:0])
		if err != nil && err != io.EOF {
			return nil, err
		}
		if len(line) > 0 {
			buf = line
			// A torn last line after a crash is not a reason to refuse the
			// whole day. Everything before it is still true.
			if e, bad := ParseLine(line); bad == nil && q.matches(e) {
				out = append(out, e)
				if len(out)-limit >= limit {
					newest()
				}
			}
		}
		if err == io.EOF {
			newest()
			return out, nil
		}
	}
}

// readLine reads the next line into buf, and io.EOF with the last. One longer
// than maxLine is read past and answered as an empty one: something that is not
// ours is in the file, and the lines after it still are. A bufio.Scanner ends
// for good at such a line, which was the whole query failing.
func readLine(r *bufio.Reader, buf []byte) ([]byte, error) {
	long := false
	for {
		part, err := r.ReadSlice('\n')
		if long = long || len(buf)+len(part) > maxLine; !long {
			buf = append(buf, part...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if long {
			buf = buf[:0]
		}
		return buf, err
	}
}

// --- smbd log tailer ---

// Tail follows smbd's log and records the audit events in it.
//
// It runs until ctx ends. A missing log is not an error: smbd creates it when
// the first client connects, which on a quiet server can be much later than
// startup.
//
// Reading from the END of a log that is there when this begins, so a restart does
// not re-record however many days of history it happens to hold. The cost is that
// events during a darak restart are missed, which is the right trade for a
// rolling window whose purpose is "who touched my file recently".
func (s *Store) Tail(done <-chan struct{}, logPath, root string, onErr func(error)) {
	l := s.follow(logPath, root, onErr)
	defer l.close()
	// Before the first tick, since what is in the log by then is taken for history.
	l.poll()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		l.poll()
	}
}

// follow is Tail without its clock.
//
// What it learns of the log's format is the follower's, across every file that
// takes the name.
func (s *Store) follow(logPath, root string, onErr func(error)) *follower {
	var log framing
	return &follower{path: logPath, line: func(line string) {
		payload, ok := log.payload(line)
		if !ok {
			return
		}
		e, ok := ParseAuditLine(payload, root, time.Now())
		if !ok {
			return
		}
		if err := s.Record(e); err != nil && onErr != nil {
			onErr(err)
		}
	}}
}

// follower reads the lines a log gains. It is apart from Tail's clock so that
// what happens between two ticks can be a test's to say.
type follower struct {
	path   string
	line   func(string)
	f      *os.File
	begun  bool // whether the log was looked for before, there or not
	skip   bool // the line being read was begun before we were
	reader *bufio.Reader
	size   int64  // how much of f has been read
	part   string // the beginning of a line whose end has not been written yet
}

func (l *follower) close() {
	if l.f != nil {
		l.f.Close()
		l.f = nil
	}
}

// open opens what is under the log's name now: at its end if it was there when
// following began, for Tail's reason, and at its start every time after. By then
// it is a file that was not there before, or took the place of one we were
// following, and everything in it is new.
func (l *follower) open() bool {
	f, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			l.begun = true
		}
		return false
	}
	size, skip := int64(0), false
	if !l.begun {
		if size, skip, err = seekEnd(f); err != nil {
			f.Close()
			return false
		}
	}
	l.f, l.size, l.reader = f, size, bufio.NewReader(f)
	l.begun, l.skip = true, skip
	return true
}

// seekEnd goes to the end of f, and says whether that is inside a line: smbd may
// be writing one, and what it has yet to write of it is not a line of its own.
func seekEnd(f *os.File) (size int64, inside bool, err error) {
	size, err = f.Seek(0, io.SeekEnd)
	if err != nil || size == 0 {
		return size, false, err
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return 0, false, err
	}
	return size, last[0] != '\n', nil
}

// poll is one tick: every line that is there now and was not at the last.
//
// Samba rotates this log itself (`max log size`) by renaming it and beginning
// another. Whether that happened is asked of which file is under the name, not
// of its size: a new file can be past the old offset before the next tick, and
// the old one would then be followed for ever.
func (l *follower) poll() {
	if l.f == nil && !l.open() {
		return
	}
	// Asked before the old file is read, so that everything written to it before
	// it was replaced is there to be read below.
	replaced := l.replaced()

	// The same file cut short where it is. Its size is all there is to tell by,
	// so one that has grown past where we were by now is not noticed.
	if fi, err := l.f.Stat(); err == nil && fi.Size() < l.size {
		if _, err := l.f.Seek(0, io.SeekStart); err != nil {
			return
		}
		l.finish()
		l.reader.Reset(l.f)
		l.size = 0
	}
	l.read()

	if !replaced {
		return
	}
	l.finish()
	l.close()
	if l.open() {
		l.read()
	}
}

// replaced is whether another file is under the log's name. When there is none
// the answer is no: that is the moment between the rename and the new file, and
// what we hold is still the only log there is.
func (l *follower) replaced() bool {
	now, err := os.Stat(l.path)
	if err != nil {
		return false
	}
	held, err := l.f.Stat()
	return err == nil && !os.SameFile(held, now)
}

// finish is for the end of a file nothing will be added to. A line without its
// newline there will not be completed, so it is taken as it is: an event if it
// reads as one, and otherwise dropped where it is looked at.
func (l *follower) finish() {
	if l.part != "" && !l.skip {
		l.line(l.part)
	}
	l.part, l.skip = "", false
}

// read hands on every whole line up to the end of the file.
//
// The end can fall inside a line smbd is still writing, and ReadString then
// answers what there is of it together with the error. That much is kept for the
// next tick: dropped, the event is lost, or worse — a cut inside the user's name
// leaves a rest that still parses, as something done by a person who does not
// exist.
func (l *follower) read() {
	for {
		v, err := l.reader.ReadString('\n')
		l.size += int64(len(v))
		l.part += v
		if err != nil {
			return
		}
		line := l.part
		l.part = ""
		if l.skip {
			l.skip = false
			continue
		}
		l.line(line)
	}
}
