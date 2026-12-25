package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// smallBodyTimeout is how long a request's body may take to arrive, where it is
// not an upload that has been taken.
//
// The server has no ReadTimeout, because an upload takes as long as it takes,
// and that left every other body without one too: a client that sent its headers
// and then nothing held a connection and a goroutine for as long as it liked,
// with no session. Half a minute is far more than such a body needs over a bad
// connection and far less than forever.
const smallBodyTimeout = 30 * time.Second

// bodyTimeout is smallBodyTimeout, and a variable only so that a test does not
// have to wait for it.
var bodyTimeout = smallBodyTimeout

// maxSmallBody is the most of a body that is not an upload that is read. It is
// the limit of the handlers that take the most (handleTeamsApply and
// handleTeamGrants, which are written in terms of it); a handler with a larger
// one would never be given that much.
const maxSmallBody = 256 << 10

// punctual gives every request's body bodyTimeout to arrive, on every route.
//
// Not only on those that read one. What a handler leaves unread the server reads
// itself, before the answer or after it, so a sign-out or a 401 could be held
// open by a body nobody had asked for. A body is therefore read here, whole,
// before the handler runs. Nothing is then left for the server to wait for, and
// no deadline is pending while the handler works, however long that takes.
//
// A request with no body is not touched. The server is already listening for its
// client to go away, and a deadline that passes looks like that: it would end a
// long download.
//
// The handler gets a copy of the request, which is not this one's to change.
func punctual(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
			next.ServeHTTP(w, r)
			return
		}

		// A writer that has no deadlines to set, such as a test's recorder, goes
		// without.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(bodyTimeout))
		r2 := new(http.Request)
		*r2 = *r

		if isUpload(r) {
			up := &uploadBody{ReadCloser: r.Body, rc: rc}
			r2.Body = up
			next.ServeHTTP(w, r2)
			up.bound()
			return
		}

		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSmallBody))
		var tooLong *http.MaxBytesError
		switch {
		case err == nil:
			_ = rc.SetReadDeadline(time.Time{})
			r2.Body = io.NopCloser(bytes.NewReader(b))
		case errors.As(err, &tooLong):
			// Not answered here: a handler that reads it finds it too long and says
			// so in its own words, and one that does not never cared. The deadline
			// stays for what the server reads of the rest.
			w.Header().Set("Connection", "close")
			r2.Body = io.NopCloser(io.MultiReader(bytes.NewReader(b), failing{err}))
		default:
			w.Header().Set("Connection", "close")
			writeError(w, http.StatusRequestTimeout, "the request's body did not arrive")
			return
		}
		next.ServeHTTP(w, r2)
	})
}

// isUpload reports whether a request is for a route that takes a body of any
// size. By the path as well as the method: a PUT to anything else reaches the
// interface's proxy, which reads whatever it is sent without asking who sent it.
func isUpload(r *http.Request) bool {
	return r.Method == http.MethodPut &&
		(strings.HasPrefix(r.URL.Path, "/api/files/") || strings.HasPrefix(r.URL.Path, "/dav/"))
}

// patient has the uploads next takes given up once they stop arriving, after
// cfg.UploadIdle. It goes around the routes that take one, directly, since the
// body is punctual's and what else is around a route may put its own in place of
// it.
func (s *Server) patient(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if up, ok := r.Body.(*uploadBody); ok {
			up.idle = s.cfg.UploadIdle
		}
		next(w, r)
	}
}

// errStalled is what an upload that stopped arriving ends with. It is an error of
// its own because a deadline passing says only that one did: the helper's socket
// has them too, and a client that went away is another matter, with nobody to
// tell.
var errStalled = errors.New("the upload stopped arriving")

// uploadBody is an upload's body, which has bodyTimeout until it is read, and
// from then on as long as it goes on arriving.
//
// A handler starts to read once it has decided to take the upload, and from then
// it may take as long as it takes. Every refusal comes before that, and leaves
// the deadline for what the server reads of a body that was refused. An upload
// given up half way is the same from there, so the deadline is put back when the
// handler is done with one that has not ended.
//
// What it may not do is stop. One that did held its connection, a temporary file
// and a helper for as long as its client liked, and where a folder may be
// written by anybody that client has said nothing of who it is.
type uploadBody struct {
	io.ReadCloser
	rc      *http.ResponseController
	idle    time.Duration // the longest it may go without a byte; 0 is no limit
	reading bool
	armed   time.Time // when the deadline was last set for idle
	ended   bool
	stalled bool
}

func (b *uploadBody) Read(p []byte) (int, error) {
	b.expect()
	n, err := b.ReadCloser.Read(p)
	switch {
	case err == io.EOF:
		b.ended = true
		if b.idle > 0 {
			// The body is here and what is done with it takes as long as it takes.
			// Left behind, the deadline would look like the client going away.
			_ = b.rc.SetReadDeadline(time.Time{})
		}
	case errors.Is(err, os.ErrDeadlineExceeded):
		b.stalled = true
		err = errStalled
	}
	return n, err
}

// expect moves the deadline on, before a read that may wait.
//
// Not before each: over HTTP/2 it is a message to whoever serves the connection,
// and a fast upload is read thousands of times a second. A quarter of idle has to
// have passed since the last time, and that quarter is given on top, so that
// whenever a stall begins it is allowed no less than idle, and at most a quarter
// more.
//
// It is here and not after a read, so that time the handler spends writing what
// it has is not taken for the client's. Over HTTP/1 that is all there is to it.
// Over HTTP/2 a deadline that passes ends the body for good even while nobody is
// reading, so there a disk that takes longer than idle over one piece ends the
// upload as well. That is accepted: it is minutes.
func (b *uploadBody) expect() {
	if b.idle <= 0 {
		if !b.reading {
			b.reading = true
			_ = b.rc.SetReadDeadline(time.Time{})
		}
		return
	}
	now := time.Now()
	if b.reading && now.Sub(b.armed) < b.idle/4 {
		return
	}
	b.reading, b.armed = true, now
	_ = b.rc.SetReadDeadline(now.Add(b.idle + b.idle/4))
}

// bound is for what is left of an upload nobody will read. One that stalled has
// had its time: its deadline has passed, and stays so.
func (b *uploadBody) bound() {
	if b.reading && !b.ended && !b.stalled {
		b.reading = false
		_ = b.rc.SetReadDeadline(time.Now().Add(bodyTimeout))
	}
}

// Close reads what is left, up to a point, so it is bounded first.
func (b *uploadBody) Close() error {
	b.bound()
	return b.ReadCloser.Close()
}

// failing is a reader that has only an error to give.
type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

// smallBody reads a body of at most limit bytes, all of it. limit is at most
// maxSmallBody, which is all there is to read; how long it may take to arrive is
// punctual's to say.
func smallBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
}

// decodeSmall is smallBody for JSON, leaving the answer to the caller where it
// has something better to say than decodeBody does.
func decodeSmall(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	b, err := smallBody(w, r, limit)
	if err != nil {
		return err
	}
	return json.NewDecoder(bytes.NewReader(b)).Decode(v)
}
