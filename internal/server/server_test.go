package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/helper"
	"github.com/lesomnus/darak/internal/helperpool"
	"github.com/lesomnus/darak/internal/share"
	"github.com/lesomnus/darak/internal/vfs"
	"github.com/lesomnus/darak/internal/wire"
	"golang.org/x/sys/unix"
)

// recordingDoer runs against one real helper and remembers which user each
// request claimed to be for. Everything the server does to a file is decided by
// that name, so a test needs to see it.
type recordingDoer struct {
	c *helperpool.Client

	mu    sync.Mutex
	users []string
}

func (d *recordingDoer) Do(ctx context.Context, user string, req *wire.Request) (*wire.Response, *os.File, error) {
	d.mu.Lock()
	d.users = append(d.users, user)
	d.mu.Unlock()
	return d.c.Do(ctx, req)
}

func (d *recordingDoer) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.users...)
}

type fakeAuth struct {
	ok  bool
	err error
}

func (f fakeAuth) Authenticate(context.Context, string, string) (bool, error) {
	return f.ok, f.err
}

type harness struct {
	t    *testing.T
	srv  http.Handler
	root string
	doer *recordingDoer
}

func newHarness(t *testing.T, a auth.Authenticator) *harness {
	t.Helper()
	root := t.TempDir()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	helperEnd := os.NewFile(uintptr(fds[0]), "helper")
	clientEnd := os.NewFile(uintptr(fds[1]), "client")

	h, err := helper.New(root, helperEnd)
	helperEnd.Close()
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = h.Serve() }()

	conn, err := net.FileConn(clientEnd)
	clientEnd.Close()
	if err != nil {
		t.Fatal(err)
	}
	c := helperpool.NewClient(conn.(*net.UnixConn))
	t.Cleanup(func() { c.Close(); h.Close() })

	doer := &recordingDoer{c: c}
	s, err := New(Config{
		FS:   &vfs.FS{Pool: doer},
		Auth: a,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Realistic domain perms: the roots are traversable (0755), a home is private
	// (0700), a team folder is setgid group-only (2770, no "other" bits). This
	// matters because a new object now inherits its parent's "other" bits, so a
	// harness that left every parent world-readable would mask that behaviour.
	for _, d := range []struct {
		path string
		mode os.FileMode
	}{
		{"homes", 0o755}, {"homes/alice", 0o700},
		{"teams", 0o755}, {"teams/design", 0o2770},
	} {
		if err := os.Mkdir(filepath.Join(root, d.path), d.mode); err != nil {
			t.Fatal(err)
		}
		// Mkdir is subject to umask; force the exact mode (esp. setgid).
		if err := os.Chmod(filepath.Join(root, d.path), d.mode); err != nil {
			t.Fatal(err)
		}
	}
	return &harness{t: t, srv: s.Handler(), root: root, doer: doer}
}

// login returns a request cookie for a successful sign-in.
func (h *harness) login(user string) *http.Cookie {
	h.t.Helper()
	body := strings.NewReader(`{"user":"` + user + `","password":"pw"}`)
	req := httptest.NewRequest("POST", "/api/login", body)
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == CookieName {
			return c
		}
	}
	h.t.Fatal("login set no session cookie")
	return nil
}

func (h *harness) do(method, target string, body io.Reader, c *http.Cookie) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, target, body)
	if c != nil {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	return rec
}

func TestUnauthenticatedIsRefused(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	for _, tt := range []struct{ method, target string }{
		{"GET", "/api/files/homes/alice"},
		{"PUT", "/api/files/homes/alice/x.txt"},
		{"DELETE", "/api/files/homes/alice/x.txt"},
		{"POST", "/api/dirs/homes/alice/sub"},
		{"GET", "/api/whoami"},
	} {
		rec := h.do(tt.method, tt.target, strings.NewReader(""), nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401", tt.method, tt.target, rec.Code)
		}
	}
	if got := h.doer.seen(); len(got) != 0 {
		t.Errorf("the filesystem was touched without a session: %v", got)
	}
}

func TestLoginOutcomes(t *testing.T) {
	t.Run("wrong password", func(t *testing.T) {
		h := newHarness(t, fakeAuth{ok: false})
		rec := h.do("POST", "/api/login", strings.NewReader(`{"user":"alice","password":"x"}`), nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("got %d, want 401", rec.Code)
		}
	})
	t.Run("store unavailable", func(t *testing.T) {
		// Not 401: answering "wrong password" when the credential store is down
		// makes every user look like they forgot theirs at once, and sends whoever
		// is on call to the wrong system.
		h := newHarness(t, fakeAuth{err: auth.ErrUnavailable})
		rec := h.do("POST", "/api/login", strings.NewReader(`{"user":"alice","password":"x"}`), nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("got %d, want 503", rec.Code)
		}
	})
	t.Run("malformed body", func(t *testing.T) {
		h := newHarness(t, fakeAuth{ok: true})
		rec := h.do("POST", "/api/login", strings.NewReader(`not json`), nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("got %d, want 400", rec.Code)
		}
	})
}

func TestSessionCookieIsHardened(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")
	if !c.HttpOnly {
		t.Error("cookie must be HttpOnly: the page renders user-supplied names and content")
	}
	if c.SameSite != http.SameSiteLaxMode {
		t.Error("cookie must be SameSite, or a cross-site form can act as the signed-in user")
	}
	if c.Value == "" {
		t.Error("empty session token")
	}
}

// Every permission decision downstream is made by running as whoever the session
// says. If any part of the request could change that name, the whole model is
// gone — so the name must come from the session and nowhere else.
func TestIdentityComesOnlyFromTheSession(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	req := httptest.NewRequest("GET", "/api/files/homes/alice?user=bob&as=bob", nil)
	req.AddCookie(c)
	req.Header.Set("X-User", "bob")
	req.Header.Set("Authorization", "Basic Ym9iOng=")
	req.SetBasicAuth("bob", "x")
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	for _, u := range h.doer.seen() {
		if u != "alice" {
			t.Fatalf("the filesystem was accessed as %q; only the session's user may be used", u)
		}
	}
}

func TestListDirectory(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	if err := os.WriteFile(filepath.Join(h.root, "homes/alice/report.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(h.root, "homes/alice/sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A crashed upload: present on disk, and not something the user asked for.
	if err := os.WriteFile(filepath.Join(h.root, "homes/alice/.upload-abc123"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The trash IS listed — restoring from it is the point of keeping it.
	if err := os.Mkdir(filepath.Join(h.root, "homes/alice/.trash"), 0o700); err != nil {
		t.Fatal(err)
	}

	rec := h.do("GET", "/api/files/homes/alice", nil, c)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Path    string  `json:"path"`
		Entries []Entry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	byName := map[string]Entry{}
	for _, e := range out.Entries {
		byName[e.Name] = e
	}
	if _, ok := byName[".upload-abc123"]; ok {
		t.Error("a partial upload must not be listed; the user has no idea what it is")
	}
	if _, ok := byName[".trash"]; !ok {
		t.Error("the trash must be listed, or nothing can be restored from it")
	}
	if e := byName["report.txt"]; e.Dir || e.Size != 5 || e.Mode != "0600" {
		t.Errorf("report.txt = %#v", e)
	}
	if e := byName["sub"]; !e.Dir {
		t.Errorf("sub = %#v, want a directory", e)
	}
}

func TestDownloadSupportsRangeAndConditionalGet(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	const content = "0123456789abcdef"
	if err := os.WriteFile(filepath.Join(h.root, "homes/alice/f.bin"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	full := h.do("GET", "/api/files/homes/alice/f.bin", nil, c)
	if full.Code != http.StatusOK || full.Body.String() != content {
		t.Fatalf("full get: %d %q", full.Code, full.Body)
	}
	etag := full.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag, so a client can never revalidate a cached copy")
	}
	if got := full.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Error("user content must not be sniffed into an executable type")
	}

	// Range: video scrubbing and resumed downloads depend on it.
	req := httptest.NewRequest("GET", "/api/files/homes/alice/f.bin", nil)
	req.AddCookie(c)
	req.Header.Set("Range", "bytes=4-7")
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("range get = %d, want 206", rec.Code)
	}
	if rec.Body.String() != "4567" {
		t.Errorf("range body = %q, want 4567", rec.Body)
	}

	// Conditional GET.
	req = httptest.NewRequest("GET", "/api/files/homes/alice/f.bin", nil)
	req.AddCookie(c)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Errorf("conditional get = %d, want 304", rec.Code)
	}
}

// The write protocol publishes a new inode, so a client holding the old ETag
// must not be told its copy is still current.
func TestETagChangesWhenTheFileIsReplaced(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	if rec := h.do("PUT", "/api/files/homes/alice/f.txt", strings.NewReader("v1"), c); rec.Code != http.StatusNoContent {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	first := h.do("GET", "/api/files/homes/alice/f.txt", nil, c).Header().Get("ETag")

	if rec := h.do("PUT", "/api/files/homes/alice/f.txt", strings.NewReader("v2-longer"), c); rec.Code != http.StatusNoContent {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	second := h.do("GET", "/api/files/homes/alice/f.txt", nil, c).Header().Get("ETag")

	if first == second {
		t.Errorf("ETag did not change across a replacement: %s", first)
	}
}

// A file uploaded through the web and one dropped into the SMB share have to end
// up with the same mode, or "same data, same permission rules" fails exactly
// where a user would notice: a teammate who cannot edit what you uploaded.
// A public folder (its "other" bits opened by usersync) propagates that reach to
// what is created inside it over the web, with no roster lookup: a file becomes
// world-readable under a 2775 folder and world-writable under 2777, a subdir
// world-traversable, and a file never gains execute.
func TestUploadInheritsPublicOtherBits(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	for _, tt := range []struct {
		dir               string
		dirMode           os.FileMode
		wantFile, wantSub os.FileMode
	}{
		{"teams/pub-r", 0o2775, 0o664, 0o2775},
		{"teams/pub-w", 0o2777, 0o666, 0o2777},
	} {
		if err := os.Mkdir(filepath.Join(h.root, tt.dir), tt.dirMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(h.root, tt.dir), tt.dirMode); err != nil {
			t.Fatal(err)
		}

		if rec := h.do("PUT", "/api/files/"+tt.dir+"/doc.txt", strings.NewReader("x"), c); rec.Code != http.StatusNoContent {
			t.Fatalf("put into %s: %d %s", tt.dir, rec.Code, rec.Body)
		}
		if fi, err := os.Stat(filepath.Join(h.root, tt.dir, "doc.txt")); err != nil {
			t.Fatal(err)
		} else if fi.Mode().Perm() != tt.wantFile {
			t.Errorf("%s file mode = %04o, want %04o", tt.dir, fi.Mode().Perm(), tt.wantFile)
		}

		if rec := h.do("POST", "/api/dirs/"+tt.dir+"/sub", nil, c); rec.Code != http.StatusNoContent {
			t.Fatalf("mkdir under %s: %d %s", tt.dir, rec.Code, rec.Body)
		}
		if fi, err := os.Stat(filepath.Join(h.root, tt.dir, "sub")); err != nil {
			t.Fatal(err)
		} else if fi.Mode().Perm() != tt.wantSub&0o777 {
			t.Errorf("%s subdir perm = %03o, want %03o", tt.dir, fi.Mode().Perm(), tt.wantSub&0o777)
		}
	}
}

func TestUploadModeMatchesTheDomain(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	for p, want := range map[string]os.FileMode{
		"homes/alice/x.txt":  0o600,
		"teams/design/y.txt": 0o660,
	} {
		if rec := h.do("PUT", "/api/files/"+p, strings.NewReader("data"), c); rec.Code != http.StatusNoContent {
			t.Fatalf("put %s: %d %s", p, rec.Code, rec.Body)
		}
		fi, err := os.Stat(filepath.Join(h.root, p))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode = %04o, want %04o", p, fi.Mode().Perm(), want)
		}
	}
}

func TestMkdirModeMatchesTheDomain(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	if rec := h.do("POST", "/api/dirs/teams/design/sub", nil, c); rec.Code != http.StatusNoContent {
		t.Fatalf("mkdir: %d %s", rec.Code, rec.Body)
	}
	fi, err := os.Stat(filepath.Join(h.root, "teams/design/sub"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSetgid == 0 {
		t.Error("a team directory must be setgid, or files created inside take the creator's group")
	}
}

func TestDeleteMovesToTrash(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	if rec := h.do("PUT", "/api/files/homes/alice/x.txt", strings.NewReader("bye"), c); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body)
	}
	if rec := h.do("DELETE", "/api/files/homes/alice/x.txt", nil, c); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(h.root, "homes/alice/x.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the file should have left its name")
	}
	ents, err := os.ReadDir(filepath.Join(h.root, "homes/alice", vfs.TrashDir))
	if err != nil || len(ents) != 1 {
		t.Fatalf("trash = %v (%v), want the deleted file", ents, err)
	}
}

func TestErrnoToStatus(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	for name, tt := range map[string]struct {
		method, target string
		body           io.Reader
		want           int
	}{
		"missing file":     {"GET", "/api/files/homes/alice/nope", nil, http.StatusNotFound},
		"escaping path":    {"GET", "/api/files/homes/alice/%2e%2e%2f%2e%2e%2fetc/shadow", nil, http.StatusNotFound},
		"outside a domain": {"PUT", "/api/files/stray.txt", strings.NewReader("x"), http.StatusBadRequest},
		"no path":          {"GET", "/api/files/", nil, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			rec := h.do(tt.method, tt.target, tt.body, c)
			if rec.Code != tt.want {
				t.Errorf("got %d, want %d (%s)", rec.Code, tt.want, rec.Body)
			}
		})
	}
}

// A write into a reader's read-only view fails with EROFS in the helper. That is
// a refusal, and it has to read as one: 403, not a 500 that sends somebody
// looking for a server fault.
func TestReadOnlyMountIsForbidden(t *testing.T) {
	rec := httptest.NewRecorder()
	writeFSError(rec, &vfs.Errno{Op: "create", Path: "views/r/t/x", Err: unix.EROFS})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("EROFS = %d %s, want 403", rec.Code, rec.Body)
	}
}

func TestLogoutClearsTheCookie(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")

	if rec := h.do("GET", "/api/whoami", nil, c); rec.Code != http.StatusOK {
		t.Fatalf("whoami before logout: %d", rec.Code)
	}
	rec := h.do("POST", "/api/logout", nil, c)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout: %d", rec.Code)
	}
	// A signed cookie holds no server-side state to revoke, so logout's job is to
	// clear the browser's cookie: the response must send a Set-Cookie that expires
	// it. A token a client chooses to KEEP stays valid until its TTL — that is the
	// one thing a stateless session gives up, bounded by HttpOnly/Secure and the
	// TTL rather than by a table the server could empty.
	cleared := false
	for _, sc := range rec.Result().Cookies() {
		if sc.Name == CookieName && sc.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Error("logout did not send a cookie-clearing Set-Cookie")
	}
}

func TestSessionExpiry(t *testing.T) {
	s := NewSessions(20*time.Millisecond, nil, nil)
	tok, err := s.Create("alice")
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := s.Lookup(tok); !ok || u != "alice" {
		t.Fatalf("fresh lookup = %q %v", u, ok)
	}
	time.Sleep(40 * time.Millisecond)
	if _, ok := s.Lookup(tok); ok {
		t.Error("an expired token must not verify")
	}
}

// A signed cookie is only good under its own key, and any tampering with it — or
// garbage in the cookie slot — is refused, not trusted and not panicked on.
func TestSignedCookieVerification(t *testing.T) {
	s := NewSessions(time.Hour, []byte("key-one-key-one-key-one-key-one!"), nil)
	tok, _ := s.Create("alice")
	if u, ok := s.Lookup(tok); !ok || u != "alice" {
		t.Fatalf("valid token = %q %v", u, ok)
	}

	// A different signing key must not verify the token.
	other := NewSessions(time.Hour, []byte("key-two-key-two-key-two-key-two!"), nil)
	if _, ok := other.Lookup(tok); ok {
		t.Error("a token verified under a different key")
	}

	// Flipping any byte of the token breaks the MAC.
	flip := []byte(tok)
	flip[len(flip)-1] ^= 0x01
	if _, ok := s.Lookup(string(flip)); ok {
		t.Error("a tampered token verified")
	}

	// Malformed values are rejected, never panicked on.
	for _, bad := range []string{"", "no-dot", "a.b", "...", tok + "x"} {
		if _, ok := s.Lookup(bad); ok {
			t.Errorf("garbage token %q verified", bad)
		}
	}
}

// A password change bumps the user's epoch, so tokens issued before it stop
// verifying — the stateless "log out my other sessions". The caller's re-issued
// cookie (a later iat) still verifies, and another user is untouched.
func TestPasswordEpochClosesOldSessions(t *testing.T) {
	ep := newEpochStore(filepath.Join(t.TempDir(), "epochs.json"))
	s := NewSessions(time.Hour, []byte("key-one-key-one-key-one-key-one!"), ep)

	old, _ := s.Create("alice")
	if _, ok := s.Lookup(old); !ok {
		t.Fatal("fresh token should verify")
	}
	time.Sleep(2 * time.Millisecond) // a later epoch than the token's iat
	s.DeleteOthers("alice", "")

	if _, ok := s.Lookup(old); ok {
		t.Error("a token issued before the password change still verifies")
	}
	if fresh, _ := s.Create("alice"); func() bool { _, ok := s.Lookup(fresh); return !ok }() {
		t.Error("a token issued after the change should verify")
	}
	if bob, _ := s.Create("bob"); func() bool { _, ok := s.Lookup(bob); return !ok }() {
		t.Error("another user's session must not be closed")
	}
}

// --- share links ---

func newShareHarness(t *testing.T) (*harness, *share.Store) {
	t.Helper()
	h := newHarness(t, fakeAuth{ok: true})
	st := share.NewStore()
	s, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, Shares: st})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	return h, st
}

func createShare(t *testing.T, h *harness, c *http.Cookie, path, password string) shareView {
	t.Helper()
	body := fmt.Sprintf(`{"path":%q,"password":%q,"ttl_hours":24}`, path, password)
	rec := h.do("POST", "/api/shares", strings.NewReader(body), c)
	if rec.Code != http.StatusOK {
		t.Fatalf("create share: %d %s", rec.Code, rec.Body)
	}
	var v shareView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestShareLinkServesTheFile(t *testing.T) {
	h, _ := newShareHarness(t)
	c := h.login("alice")
	if rec := h.do("PUT", "/api/files/homes/alice/doc.txt", strings.NewReader("shared content"), c); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body)
	}

	v := createShare(t, h, c, "homes/alice/doc.txt", "")
	if v.Token == "" || !strings.HasSuffix(v.URL, "/s/"+v.Token) {
		t.Fatalf("link = %#v", v)
	}
	if v.Protected {
		t.Error("no password was set")
	}

	// No session at all: the URL is the whole credential.
	rec := h.do("GET", "/s/"+v.Token, nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "shared content" {
		t.Fatalf("public fetch = %d %q", rec.Code, rec.Body)
	}
	// Nothing in between should hold a copy of somebody's private file.
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestShareLinkRefusesADirectory(t *testing.T) {
	h, _ := newShareHarness(t)
	c := h.login("alice")
	rec := h.do("POST", "/api/shares", strings.NewReader(`{"path":"homes/alice"}`), c)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("sharing a directory = %d, want 400", rec.Code)
	}
}

// Only something the creator can actually read may be shared, and the check is
// made by opening it as them rather than by any rule written here.
func TestShareLinkRefusesWhatTheCreatorCannotRead(t *testing.T) {
	h, _ := newShareHarness(t)
	c := h.login("alice")
	rec := h.do("POST", "/api/shares", strings.NewReader(`{"path":"homes/alice/missing.txt"}`), c)
	if rec.Code != http.StatusNotFound {
		t.Errorf("sharing a missing file = %d, want 404", rec.Code)
	}
}

func TestShareLinkPassword(t *testing.T) {
	h, _ := newShareHarness(t)
	c := h.login("alice")
	if rec := h.do("PUT", "/api/files/homes/alice/secret.txt", strings.NewReader("classified"), c); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body)
	}
	v := createShare(t, h, c, "homes/alice/secret.txt", "openme")
	if !v.Protected {
		t.Fatal("link should be protected")
	}

	// Without the password: a form, and definitely not the file.
	rec := h.do("GET", "/s/"+v.Token, nil, nil)
	if strings.Contains(rec.Body.String(), "classified") {
		t.Fatal("the file was served without the password")
	}
	if !strings.Contains(rec.Body.String(), "<form") {
		t.Errorf("expected a password form, got: %s", rec.Body)
	}

	// Wrong password: still no file.
	req := httptest.NewRequest("POST", "/s/"+v.Token, strings.NewReader("password=nope"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "classified") {
		t.Fatal("a wrong password served the file")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong password = %d, want 401", rec.Code)
	}

	// Right password: a redirect plus the cookie that remembers it.
	req = httptest.NewRequest("POST", "/s/"+v.Token, strings.NewReader("password=openme"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("correct password = %d, want 303", rec.Code)
	}
	var unlock *http.Cookie
	for _, ck := range rec.Result().Cookies() {
		if strings.HasPrefix(ck.Name, "darak_unlock_") {
			unlock = ck
		}
	}
	if unlock == nil {
		t.Fatal("no unlock cookie was set")
	}

	req = httptest.NewRequest("GET", "/s/"+v.Token, nil)
	req.AddCookie(unlock)
	rec = httptest.NewRecorder()
	h.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "classified" {
		t.Errorf("unlocked fetch = %d %q", rec.Code, rec.Body)
	}
}

// Whoever has the link already has the token, so a cookie they could set
// themselves would make the password decorative.
func TestUnlockCookieCannotBeForged(t *testing.T) {
	h, _ := newShareHarness(t)
	c := h.login("alice")
	if rec := h.do("PUT", "/api/files/homes/alice/s.txt", strings.NewReader("classified"), c); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body)
	}
	v := createShare(t, h, c, "homes/alice/s.txt", "openme")

	for _, guess := range []string{"1", "true", "yes", v.Token} {
		req := httptest.NewRequest("GET", "/s/"+v.Token, nil)
		req.AddCookie(&http.Cookie{Name: "darak_unlock_" + v.Token, Value: guess})
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), "classified") {
			t.Fatalf("a forged unlock cookie %q served the file", guess)
		}
	}
}

func TestShareRevokeAndOwnership(t *testing.T) {
	h, st := newShareHarness(t)
	alice := h.login("alice")
	if rec := h.do("PUT", "/api/files/homes/alice/x.txt", strings.NewReader("data"), alice); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body)
	}
	v := createShare(t, h, alice, "homes/alice/x.txt", "")

	// A different session must not be able to revoke it, nor learn it exists.
	bob := h.login("bob")
	if rec := h.do("DELETE", "/api/shares/"+v.Token, nil, bob); rec.Code != http.StatusNotFound {
		t.Errorf("bob revoking alice's link = %d, want 404", rec.Code)
	}
	if rec := h.do("GET", "/s/"+v.Token, nil, nil); rec.Code != http.StatusOK {
		t.Error("the link should still work")
	}

	if rec := h.do("DELETE", "/api/shares/"+v.Token, nil, alice); rec.Code != http.StatusNoContent {
		t.Fatalf("alice revoking her own link = %d", rec.Code)
	}
	// Revoked and never-existed look the same from outside.
	if rec := h.do("GET", "/s/"+v.Token, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("revoked link = %d, want 404", rec.Code)
	}
	if st.Len() != 0 {
		t.Errorf("store still holds %d links", st.Len())
	}
}

func TestShareListShowsOnlyYourOwn(t *testing.T) {
	h, _ := newShareHarness(t)
	alice := h.login("alice")
	for _, n := range []string{"a.txt", "b.txt"} {
		if rec := h.do("PUT", "/api/files/homes/alice/"+n, strings.NewReader("x"), alice); rec.Code != http.StatusNoContent {
			t.Fatal(rec.Body)
		}
		createShare(t, h, alice, "homes/alice/"+n, "")
	}

	rec := h.do("GET", "/api/shares", nil, alice)
	var out struct {
		Links []shareView `json:"links"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Links) != 2 {
		t.Errorf("alice sees %d links, want 2", len(out.Links))
	}

	bob := h.login("bob")
	rec = h.do("GET", "/api/shares", nil, bob)
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Links) != 0 {
		t.Errorf("bob sees %d of alice's links, want 0", len(out.Links))
	}
}

// Sharing has to be off unless it was wired, rather than accepting requests it
// cannot honour.
func TestSharingDisabled(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")
	if rec := h.do("POST", "/api/shares", strings.NewReader(`{"path":"homes/alice/x"}`), c); rec.Code != http.StatusNotImplemented {
		t.Errorf("got %d, want 501", rec.Code)
	}
	if rec := h.do("GET", "/s/anything", nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("public endpoint = %d, want 404", rec.Code)
	}
}

// The mode is the thing that decides who else can open a shared file, so the
// route exists — but it decides nothing itself. The kernel does, exactly as it
// does for a read.
func TestChmod(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	alice := h.login("alice")

	if rec := h.do("PUT", "/api/files/homes/alice/f.txt", strings.NewReader("x"), alice); rec.Code != http.StatusNoContent {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}

	rec := h.do("POST", "/api/mode/homes/alice/f.txt", strings.NewReader(`{"mode":"0640"}`), alice)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("chmod: %d %s", rec.Code, rec.Body)
	}
	st, err := os.Stat(filepath.Join(h.root, "homes/alice/f.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Mode().Perm(); got != 0o640 {
		t.Errorf("mode = %04o; want 0640", got)
	}
}

// Octal as a string. A JSON number would arrive as 640 decimal, which is 1200
// octal — a mode nobody asked for, with the setuid bit in it.
func TestChmodRefusesANonOctalMode(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	alice := h.login("alice")
	h.do("PUT", "/api/files/homes/alice/f.txt", strings.NewReader("x"), alice)

	for _, body := range []string{`{"mode":"999"}`, `{"mode":"0100640"}`, `{"mode":""}`, `{"mode":"rwx"}`} {
		if rec := h.do("POST", "/api/mode/homes/alice/f.txt", strings.NewReader(body), alice); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d; want 400", body, rec.Code)
		}
	}
}

// Dropping setgid from a team folder keeps everything already in it working and
// quietly breaks everything created afterwards. Nothing fails at the time,
// which is why this is refused rather than merely warned about.
func TestChmodRefusesToDropSetgidOnATeamFolder(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	alice := h.login("alice")

	if rec := h.do("POST", "/api/dirs/teams/design/sub", nil, alice); rec.Code != http.StatusNoContent {
		t.Fatalf("mkdir: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do("POST", "/api/mode/teams/design/sub", strings.NewReader(`{"mode":"0770"}`), alice); rec.Code != http.StatusConflict {
		t.Errorf("dropping setgid = %d; want 409", rec.Code)
	}
	// With it kept, the same change goes through.
	if rec := h.do("POST", "/api/mode/teams/design/sub", strings.NewReader(`{"mode":"2750"}`), alice); rec.Code != http.StatusNoContent {
		t.Errorf("keeping setgid = %d; want 204", rec.Code)
	}
	// A file inside it is not a directory, so the rule does not apply.
	h.do("PUT", "/api/files/teams/design/sub/f.txt", strings.NewReader("x"), alice)
	if rec := h.do("POST", "/api/mode/teams/design/sub/f.txt", strings.NewReader(`{"mode":"0640"}`), alice); rec.Code != http.StatusNoContent {
		t.Errorf("file chmod = %d; want 204", rec.Code)
	}
}

// The mode dialog asks for a file's mode and whether it carries an ACL. Without
// ACL tooling on the test host the honest answer is false, and the endpoint
// still returns the mode — the dialog degrades to its generic warning rather
// than failing.
func TestModeInfo(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	alice := h.login("alice")
	h.do("PUT", "/api/files/homes/alice/f.txt", strings.NewReader("x"), alice)
	if err := os.Chmod(filepath.Join(h.root, "homes/alice/f.txt"), 0o640); err != nil {
		t.Fatal(err)
	}

	rec := h.do("GET", "/api/mode/homes/alice/f.txt", nil, alice)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var got struct {
		Mode string `json:"mode"`
		Dir  bool   `json:"dir"`
		ACL  bool   `json:"acl"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Mode != "0640" || got.Dir {
		t.Errorf("got %+v; want mode 0640, dir false", got)
	}
	// A plain file with no ACL set must report acl:false — the base POSIX ACL
	// (three entries) is just the mode bits and does not count.
	if got.ACL {
		t.Error("a file with no extended ACL reported acl:true")
	}
}

// A directory has an ACL too if setfacl put one there; the base three-entry ACL
// on an ordinary file/dir must not trip the warning. Runs only where setfacl is
// available; elsewhere the false-path above covers the parsing threshold.
func TestModeInfoDetectsAnExtendedACL(t *testing.T) {
	if _, err := execLookPath("setfacl"); err != nil {
		t.Skip("setfacl not installed")
	}
	h := newHarness(t, fakeAuth{ok: true})
	alice := h.login("alice")
	h.do("PUT", "/api/files/homes/alice/f.txt", strings.NewReader("x"), alice)
	// Grant a named group read: this adds a fourth entry + mask, which is what
	// HasACL keys on.
	if err := setfaclCmd(filepath.Join(h.root, "homes/alice/f.txt"), "g:0:r"); err != nil {
		t.Fatalf("setfacl: %v", err)
	}
	rec := h.do("GET", "/api/mode/homes/alice/f.txt", nil, alice)
	var got struct {
		ACL bool `json:"acl"`
	}
	json.NewDecoder(rec.Body).Decode(&got)
	if !got.ACL {
		t.Error("a file with a named-group ACL reported acl:false")
	}
}

func execLookPath(name string) (string, error) { return exec.LookPath(name) }
func setfaclCmd(path, spec string) error {
	return exec.Command("setfacl", "-m", spec, path).Run()
}

func TestRename(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")
	mk := func(rel, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(h.root, rel), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(rel string) bool {
		_, err := os.Stat(filepath.Join(h.root, rel))
		return err == nil
	}

	t.Run("renames a file in place", func(t *testing.T) {
		mk("homes/alice/report.txt", "hi")
		rec := h.do("POST", "/api/rename/homes/alice/report.txt", strings.NewReader(`{"name":"renamed.txt"}`), c)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("got %d %s", rec.Code, rec.Body)
		}
		if exists("homes/alice/report.txt") || !exists("homes/alice/renamed.txt") {
			t.Fatal("the file was not renamed on disk")
		}
	})

	t.Run("renames a directory", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(h.root, "homes/alice/olddir"), 0o700); err != nil {
			t.Fatal(err)
		}
		rec := h.do("POST", "/api/rename/homes/alice/olddir", strings.NewReader(`{"name":"newdir"}`), c)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("got %d %s", rec.Code, rec.Body)
		}
		if exists("homes/alice/olddir") || !exists("homes/alice/newdir") {
			t.Fatal("the directory was not renamed")
		}
	})

	// A slash (or "..") in the new name would move the file elsewhere; it must be
	// refused before the filesystem is touched at all.
	t.Run("a name with a separator is refused and touches nothing", func(t *testing.T) {
		mk("homes/alice/keep.txt", "x")
		rec := h.do("POST", "/api/rename/homes/alice/keep.txt", strings.NewReader(`{"name":"../escape.txt"}`), c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("got %d, want 400", rec.Code)
		}
		if !exists("homes/alice/keep.txt") || exists("homes/alice/escape.txt") {
			t.Fatal("a refused rename must leave the file exactly where it was")
		}
	})

	// RENAME_NOREPLACE: a rename onto a name already taken must fail loudly, not
	// silently destroy what was there.
	t.Run("refuses to overwrite an existing name", func(t *testing.T) {
		mk("homes/alice/a.txt", "aaa")
		mk("homes/alice/b.txt", "bbb")
		rec := h.do("POST", "/api/rename/homes/alice/a.txt", strings.NewReader(`{"name":"b.txt"}`), c)
		if rec.Code != http.StatusConflict {
			t.Fatalf("got %d, want 409", rec.Code)
		}
		if got, _ := os.ReadFile(filepath.Join(h.root, "homes/alice/b.txt")); string(got) != "bbb" {
			t.Fatalf("b.txt was clobbered by the refused rename: %q", got)
		}
		if !exists("homes/alice/a.txt") {
			t.Fatal("a.txt should be untouched after a refused rename")
		}
	})
}

func TestMove(t *testing.T) {
	h := newHarness(t, fakeAuth{ok: true})
	c := h.login("alice")
	mk := func(rel, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(h.root, rel), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mkdir := func(rel string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(h.root, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(rel string) bool {
		_, err := os.Stat(filepath.Join(h.root, rel))
		return err == nil
	}

	t.Run("moves a file into a subdirectory, keeping its name", func(t *testing.T) {
		mk("homes/alice/note.txt", "hi")
		mkdir("homes/alice/archive")
		rec := h.do("POST", "/api/move/homes/alice/note.txt", strings.NewReader(`{"dir":"homes/alice/archive"}`), c)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("got %d %s", rec.Code, rec.Body)
		}
		if exists("homes/alice/note.txt") || !exists("homes/alice/archive/note.txt") {
			t.Fatal("the file was not moved on disk")
		}
	})

	// The whole safety story: a move may not carry a file out of its permission
	// domain (here, alice's home) into another (bob's), even for a signed-in user
	// -- vfs.Move refuses it before the helper is asked.
	t.Run("refuses to move across a permission domain", func(t *testing.T) {
		mk("homes/alice/leak.txt", "secret")
		mkdir("homes/bob")
		rec := h.do("POST", "/api/move/homes/alice/leak.txt", strings.NewReader(`{"dir":"homes/bob"}`), c)
		if rec.Code == http.StatusNoContent {
			t.Fatal("a cross-domain move must not succeed")
		}
		if !exists("homes/alice/leak.txt") || exists("homes/bob/leak.txt") {
			t.Fatal("a refused move must leave the file where it was")
		}
	})

	// RENAME_NOREPLACE again: dropping onto a directory that already holds that
	// name fails rather than destroying the file there.
	t.Run("refuses to overwrite an existing name at the destination", func(t *testing.T) {
		mk("homes/alice/dup.txt", "new")
		mkdir("homes/alice/dest")
		mk("homes/alice/dest/dup.txt", "old")
		rec := h.do("POST", "/api/move/homes/alice/dup.txt", strings.NewReader(`{"dir":"homes/alice/dest"}`), c)
		if rec.Code != http.StatusConflict {
			t.Fatalf("got %d, want 409", rec.Code)
		}
		if got, _ := os.ReadFile(filepath.Join(h.root, "homes/alice/dest/dup.txt")); string(got) != "old" {
			t.Fatalf("the destination file was clobbered: %q", got)
		}
	})

	t.Run("refuses to move a directory inside itself", func(t *testing.T) {
		mkdir("homes/alice/box/inner")
		rec := h.do("POST", "/api/move/homes/alice/box", strings.NewReader(`{"dir":"homes/alice/box/inner"}`), c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("got %d, want 400", rec.Code)
		}
		if !exists("homes/alice/box/inner") {
			t.Fatal("a refused move must leave the directory intact")
		}
	})
}
