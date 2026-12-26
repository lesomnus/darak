package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/share"
	"github.com/lesomnus/darak/internal/vfs"
	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// filesDoer stands between the server and a real helper. It remembers what was
// asked for, and before lets a test do something at the moment a request is on
// its way, or answer it instead by returning a response.
type filesDoer struct {
	next   vfs.Doer
	before func(req *wire.Request) (*wire.Response, *os.File)

	mu  sync.Mutex
	ops []wire.Op
}

func (d *filesDoer) Do(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error) {
	d.mu.Lock()
	d.ops = append(d.ops, req.Op)
	d.mu.Unlock()
	if d.before != nil {
		if resp, file := d.before(req); resp != nil {
			return resp, file, nil
		}
	}
	return d.next.Do(ctx, user, req)
}

func (d *filesDoer) asked(op wire.Op) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Contains(d.ops, op)
}

// filesHarness serves one tree every way there is to a file: /api/files/, /dav/
// and /s/.
func filesHarness(t *testing.T, maxUpload int64) (*harness, *filesDoer) {
	t.Helper()
	h := newHarness(t, fakeAuth{ok: true})
	d := &filesDoer{next: h.doer}
	cfg := Config{
		FS: &vfs.FS{Pool: d}, Auth: fakeAuth{ok: true},
		Shares: share.NewStore(), MaxUpload: maxUpload,
	}
	keyed, _, _ := withKeys(t)
	keyed(&cfg)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	return h, d
}

// filesPut uploads as alice, with a session or with a key as the route wants.
// Chunked hides how long the body is, which is how a client streams one.
func filesPut(h *harness, target, body string, chunked bool, c *http.Cookie) *httptest.ResponseRecorder {
	h.t.Helper()
	var src io.Reader = strings.NewReader(body)
	if chunked {
		src = io.MultiReader(src)
	}
	req := httptest.NewRequest("PUT", target, src)
	if strings.HasPrefix(target, "/dav/") {
		req.Header.Set("Authorization", basic("rt_all"))
	} else {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

// A body over the limit is the request's fault and says so. As a 500 it read as
// a fault here, and tools answer one of those by sending the same body again.
func TestAnUploadOverTheLimitIs413(t *testing.T) {
	h, d := filesHarness(t, 8)
	c := h.login("alice")
	for _, route := range []string{"/api/files/", "/dav/"} {
		for name, chunked := range map[string]bool{"with a length": false, "chunked": true} {
			t.Run(route+" "+name, func(t *testing.T) {
				d.ops = nil
				rec := filesPut(h, route+"homes/alice/big.txt", "123456789", chunked, c)
				if rec.Code != http.StatusRequestEntityTooLarge {
					t.Errorf("got %d %s, want 413", rec.Code, rec.Body)
				}
				// Said up front, it is refused before there is anything to clean up.
				if !chunked && d.asked(wire.OpOpen) {
					t.Error("a file was opened for a body already known to be too long")
				}
				ents, err := os.ReadDir(filepath.Join(h.root, "homes/alice"))
				if err != nil || len(ents) != 0 {
					t.Errorf("left behind: %v, %v", ents, err)
				}
			})
		}
		// The limit itself is allowed.
		if rec := filesPut(h, route+"homes/alice/fits.txt", "12345678", false, c); rec.Code >= 300 {
			t.Errorf("%s: exactly the limit = %d %s", route, rec.Code, rec.Body)
		}
		for _, name := range []string{"fits.txt", vfs.TrashDir} {
			if err := os.RemoveAll(filepath.Join(h.root, "homes/alice", name)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Running out of room part-way is the ordinary way to run out of it, and is the
// same 507 as being refused at the start.
func TestADiskFullUploadIs507(t *testing.T) {
	h, d := filesHarness(t, 0)
	c := h.login("alice")
	d.before = func(req *wire.Request) (*wire.Response, *os.File) {
		if req.Op != wire.OpOpen || req.Flags&unix.O_CREAT == 0 {
			return nil, nil
		}
		f, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		return &wire.Response{Has: wire.HasFD}, f
	}
	for _, route := range []string{"/api/files/", "/dav/"} {
		if rec := filesPut(h, route+"homes/alice/x.txt", "content", false, c); rec.Code != http.StatusInsufficientStorage {
			t.Errorf("%s = %d %s, want 507", route, rec.Code, rec.Body)
		}
	}
}

// Whether something is being moved into itself is about the two places and not
// about how they were written. A doubled slash is the same folder, and was
// enough to get past the check and come back as a fault of this server. (It is
// escaped here because the router answers a plain one with a redirect.)
func TestMovingIntoItselfIsRefusedHoweverItIsSpelled(t *testing.T) {
	h, d := filesHarness(t, 0)
	c := h.login("alice")
	for _, p := range []string{"homes/alice/box/inner", "homes/alice/other"} {
		if err := os.MkdirAll(filepath.Join(h.root, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name, from, dir string
		want            int
	}{
		{"cleaned", "homes/alice/box", "homes/alice/box/inner", 400},
		{"a doubled slash in the source", "homes/alice%2F%2Fbox", "homes/alice/box/inner", 400},
		{"a doubled slash in the destination", "homes/alice/box", "homes/alice//box/inner", 400},
		{"a slash at the end", "homes/alice/box/", "homes/alice/box/inner", 400},
		{"where it is already", "homes/alice%2F%2Fbox", "homes/alice", 204},
	} {
		t.Run("move/"+tt.name, func(t *testing.T) {
			d.ops = nil
			rec := h.do("POST", "/api/move/"+tt.from, strings.NewReader(`{"dir":"`+tt.dir+`"}`), c)
			if rec.Code != tt.want {
				t.Errorf("got %d %s, want %d", rec.Code, rec.Body, tt.want)
			}
			if d.asked(wire.OpRename) {
				t.Error("the filesystem was asked to do it")
			}
		})
	}
	for _, tt := range []struct{ name, from, to string }{
		{"cleaned", "homes/alice/box", "homes/alice/box/inner/box"},
		{"a doubled slash in the destination", "homes/alice/box", "homes/alice//box/inner/box"},
		{"a dot in the destination", "homes/alice/box", "homes/alice/./box/inner/box"},
		{"a doubled slash in the source", "homes/alice%2F%2Fbox", "homes/alice/box/inner/box"},
		{"itself", "homes/alice/box", "homes/alice//box"},
	} {
		t.Run("dav/"+tt.name, func(t *testing.T) {
			d.ops = nil
			rec := h.dav("MOVE", "/dav/"+tt.from, "rt_all", "", "Destination", "/dav/"+tt.to)
			if rec.Code != http.StatusForbidden {
				t.Errorf("got %d %s, want 403", rec.Code, rec.Body)
			}
			if d.asked(wire.OpRename) {
				t.Error("the filesystem was asked to do it")
			}
		})
	}
	if _, err := os.Stat(filepath.Join(h.root, "homes/alice/box/inner")); err != nil {
		t.Errorf("a refused move must leave the folder intact: %v", err)
	}
}

// The helper takes the last component of a path as a name, and after a slash at
// the end there is none. That is the request's doing, on every route that makes,
// moves or removes a name.
func TestAPathEndingInASlashIs400(t *testing.T) {
	h, _ := filesHarness(t, 0)
	c := h.login("alice")
	for _, p := range []string{"homes/alice/box", "homes/alice/other"} {
		if err := os.Mkdir(filepath.Join(h.root, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct{ method, target, body string }{
		{"POST", "/api/move/homes/alice/box/", `{"dir":"homes/alice/other"}`},
		{"PUT", "/api/files/homes/alice/box/", "x"},
		{"DELETE", "/api/files/homes/alice/box/", ""},
		{"POST", "/api/dirs/homes/alice/made/", ""},
	} {
		if rec := h.do(tt.method, tt.target, strings.NewReader(tt.body), c); rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s = %d %s, want 400", tt.method, tt.target, rec.Code, rec.Body)
		}
	}
	if rec := h.do("DELETE", "/api/files/stray.txt", nil, c); rec.Code != http.StatusForbidden {
		t.Errorf("DELETE outside a permission domain = %d %s, want 403", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(h.root, "homes/alice/box")); err != nil {
		t.Errorf("a refused request must leave the folder intact: %v", err)
	}
}

// chmod follows a link, so changing the mode of one changes the file it points
// at, which may be nowhere near the folder the person is looking at. A link has
// no mode of its own to change, and that is the answer.
func TestChmodOfALinkIsRefusedAndLeavesItsTargetAlone(t *testing.T) {
	h, d := filesHarness(t, 0)
	c := h.login("alice")
	target := filepath.Join(h.root, "homes/alice/target.txt")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.txt", filepath.Join(h.root, "homes/alice/link.txt")); err != nil {
		t.Fatal(err)
	}
	rec := h.do("POST", "/api/mode/homes/alice/link.txt", strings.NewReader(`{"mode":"0644"}`), c)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("got %d %s, want 400", rec.Code, rec.Body)
	}
	if d.asked(wire.OpChmod) {
		t.Error("the helper was asked to change it")
	}
	st, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Mode().Perm(); got != 0o600 {
		t.Errorf("the target's mode = %04o, want it left at 0600", got)
	}
}

// The helper refuses what is neither a file nor a folder with EOPNOTSUPP. It is
// about the thing that was asked for, so it is not a fault of this server.
func TestAnUnsupportedKindOfFileIs400(t *testing.T) {
	rec := httptest.NewRecorder()
	writeFSError(rec, &vfs.Errno{Op: "open", Path: "homes/alice/fifo", Err: unix.EOPNOTSUPP})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("EOPNOTSUPP = %d %s, want 400", rec.Code, rec.Body)
	}
}

func TestBusyPublishCanBeRetried(t *testing.T) {
	rec := httptest.NewRecorder()
	writeFSError(rec, &vfs.Errno{Op: "publish", Path: "homes/alice/f.txt", Err: unix.EWOULDBLOCK})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "publish-busy") {
		t.Fatalf("busy publish = %d %s", rec.Code, rec.Body)
	}
}

// filesDownloads is each way to download homes/alice/f.txt, as a function that
// does it.
func filesDownloads(t *testing.T, h *harness) map[string]func() *httptest.ResponseRecorder {
	t.Helper()
	c := h.login("alice")
	link := createShare(t, h, c, "homes/alice/f.txt", "")
	return map[string]func() *httptest.ResponseRecorder{
		"api":  func() *httptest.ResponseRecorder { return h.do("GET", "/api/files/homes/alice/f.txt", nil, c) },
		"dav":  func() *httptest.ResponseRecorder { return h.dav("GET", "/dav/homes/alice/f.txt", "rt_read", "") },
		"link": func() *httptest.ResponseRecorder { return h.do("GET", "/s/"+link.Token, nil, nil) },
	}
}

// filesValidators is what a file's ETag and Last-Modified have to be, worked out
// from the disk and not by the code that is under test.
func filesValidators(t *testing.T, p string) (etag, modified string) {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		t.Fatal(err)
	}
	hex := func(v int64) string { return strconv.FormatInt(v, 16) }
	etag = `"` + hex(int64(st.Ino)) + "-" + hex(st.Size) + "-" + hex(st.Mtim.Sec) + "." + hex(st.Mtim.Nsec) + `"`
	return etag, time.Unix(st.Mtim.Sec, 0).UTC().Format(http.TimeFormat)
}

// Every client that holds a copy holds the ETag it was given with it. Writing it
// any other way, for a file that has not changed, would have each of them
// download everything again.
func TestTheETagOfAnUnchangedFileStaysWhatItWas(t *testing.T) {
	h, _ := filesHarness(t, 0)
	p := filepath.Join(h.root, "homes/alice/f.txt")
	if err := os.WriteFile(p, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 8, 8, 13, 22, 5, 1234567, time.UTC)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	etag, modified := filesValidators(t, p)
	for name, get := range filesDownloads(t, h) {
		rec := get()
		if got := rec.Header().Get("ETag"); rec.Code != http.StatusOK || got != etag {
			t.Errorf("%s: %d, ETag = %s, want %s", name, rec.Code, got, etag)
		}
		if got := rec.Header().Get("Last-Modified"); got != modified {
			t.Errorf("%s: Last-Modified = %s, want %s", name, got, modified)
		}
	}
	// And a folder's listing gives the same one.
	v := h.propfind("/dav/homes/alice/f.txt", "0", "")
	if got := v.Responses[0].Propstat[0].Prop.ETag; got == nil || *got != etag {
		t.Errorf("PROPFIND's ETag = %v, want %s", got, etag)
	}
}

// A write replaces the file by a rename, and one can land between looking at the
// path and opening it. The validators have to be of the version that is sent:
// the old ones on the new content have a client resume with half of each.
func TestValidatorsAreOfTheVersionThatIsSent(t *testing.T) {
	h, d := filesHarness(t, 0)
	p := filepath.Join(h.root, "homes/alice/f.txt")
	put := func(p, content string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Date(2026, 8, 8, 13, 22, 5, 0, time.UTC)
	put(p, "old", old)

	for name, get := range filesDownloads(t, h) {
		t.Run(name, func(t *testing.T) {
			put(p, "old", old)
			next := filepath.Join(h.root, "next")
			put(next, "the new version", old.Add(time.Hour))
			swapped := false
			d.before = func(req *wire.Request) (*wire.Response, *os.File) {
				if req.Op == wire.OpOpen && !swapped {
					swapped = true
					if err := os.Rename(next, p); err != nil {
						t.Error(err)
					}
				}
				return nil, nil
			}
			defer func() { d.before = nil }()

			rec := get()
			if !swapped || rec.Code != http.StatusOK || rec.Body.String() != "the new version" {
				t.Fatalf("got %d %q (swapped: %v), want the new version", rec.Code, rec.Body, swapped)
			}
			etag, modified := filesValidators(t, p)
			if got := rec.Header().Get("ETag"); got != etag {
				t.Errorf("ETag = %s, want that of what was sent, %s", got, etag)
			}
			if got := rec.Header().Get("Last-Modified"); got != modified {
				t.Errorf("Last-Modified = %s, want that of what was sent, %s", got, modified)
			}
		})
	}
}

// A file that changed is a different one to every way of asking about the copy a
// client holds. None of them may be answered with a piece of the new file that
// passes for the whole of it, and where a piece is what was asked for, the answer
// says of how much.
func TestARangeOfAFileThatChangedSaysSo(t *testing.T) {
	h, _ := filesHarness(t, 0)
	c := h.login("alice")
	const before, after = "0123456789", "0123456789abcdef"
	get := func(headers ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/files/homes/alice/f.txt", nil)
		req.AddCookie(c)
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		return rec
	}

	filesPut(h, "/api/files/homes/alice/f.txt", before, false, c)
	first := get("Range", "bytes=0-9")
	old := first.Header().Get("ETag")
	if first.Code != http.StatusPartialContent || first.Body.String() != before {
		t.Fatalf("before: %d %q", first.Code, first.Body)
	}
	filesPut(h, "/api/files/homes/alice/f.txt", after, false, c)
	now, _ := filesValidators(t, filepath.Join(h.root, "homes/alice/f.txt"))

	for _, tt := range []struct {
		name       string
		headers    []string
		code       int
		body, span string
	}{
		{"the same range, if it is the same file", []string{"Range", "bytes=0-9", "If-Range", old}, 200, after, ""},
		{"the rest, if it is the same file", []string{"Range", "bytes=10-", "If-Range", old}, 200, after, ""},
		{"the whole, unless it is the same file", []string{"If-None-Match", old}, 200, after, ""},
		{"the range of whatever is there", []string{"Range", "bytes=0-9"}, 206, before, "bytes 0-9/16"},
		// What Chromium sends for the whole of a file it holds a range of. It is
		// told that there is more.
		{"the range, unless it is the same file", []string{"Range", "bytes=0-9", "If-None-Match", old}, 206, before, "bytes 0-9/16"},
	} {
		rec := get(tt.headers...)
		if rec.Code != tt.code || rec.Body.String() != tt.body {
			t.Errorf("%s: %d %q, want %d %q", tt.name, rec.Code, rec.Body, tt.code, tt.body)
		}
		if got := rec.Header().Get("Content-Range"); got != tt.span {
			t.Errorf("%s: Content-Range = %q, want %q", tt.name, got, tt.span)
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(tt.body)) {
			t.Errorf("%s: Content-Length = %s, want %d", tt.name, got, len(tt.body))
		}
		if got := rec.Header().Get("ETag"); got != now || got == old {
			t.Errorf("%s: ETag = %s, want the new one, %s", tt.name, got, now)
		}
	}
}
