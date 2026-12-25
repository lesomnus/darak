package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/auth"
)

// recordingRunner stands in for smbpasswd and keeps what it was handed, so a
// test can check that the password went in on STDIN and never into argv.
type recordingRunner struct {
	mu    sync.Mutex
	stdin string
	args  []string
	err   error
}

func (r *recordingRunner) Run(_ context.Context, stdin, name string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stdin = stdin
	r.args = append([]string{name}, args...)
	return "", r.err
}

// authFunc lets a test vary what the credential store says about the current
// password.
type authFunc func(user, password string) (bool, error)

func (f authFunc) Authenticate(_ context.Context, user, password string) (bool, error) {
	return f(user, password)
}

func passwordServer(t *testing.T, a auth.Authenticator, runner *recordingRunner) *Server {
	t.Helper()
	ep := newEpochStore(filepath.Join(t.TempDir(), "epochs.json"))
	return &Server{
		cfg: Config{
			Auth:      a,
			Passwords: &auth.PasswordStore{Runner: runner, Path: "smbpasswd"},
		},
		checks:   make(chan struct{}, checksMost),
		sessions: NewSessions(time.Hour, []byte("test-key-test-key-test-key-test!"), ep),
	}
}

func change(t *testing.T, s *Server, user, token, current, next string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"current": current, "new": next})
	r := httptest.NewRequest(http.MethodPost, "/api/password", strings.NewReader(string(body)))
	if token != "" {
		r.AddCookie(&http.Cookie{Name: CookieName, Value: token})
	}
	w := httptest.NewRecorder()
	s.handlePassword(w, r.WithContext(contextWithUser(r.Context(), user)))
	return w
}

func TestPasswordChange(t *testing.T) {
	runner := &recordingRunner{}
	s := passwordServer(t, authFunc(func(_, password string) (bool, error) {
		return password == "old-password", nil
	}), runner)

	w := change(t, s, "alice", "", "old-password", "a-new-password")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}

	// Twice, because `smbpasswd -s` reads the new password and its confirmation.
	if runner.stdin != "a-new-password\na-new-password\n" {
		t.Errorf("stdin = %q", runner.stdin)
	}
	// The password must never appear in argv: /proc makes that world-readable,
	// which on a file server means handing it to the very people the
	// permissions exist to separate.
	for _, arg := range runner.args {
		if strings.Contains(arg, "a-new-password") || strings.Contains(arg, "old-password") {
			t.Fatalf("a password reached the command line: %v", runner.args)
		}
	}
	if runner.args[0] != "smbpasswd" {
		t.Errorf("ran %v", runner.args)
	}
}

// A session is a bearer token that lasts twelve hours. One that leaks must not
// be enough to take the account away from the person who owns it.
func TestPasswordChangeRequiresTheCurrentOne(t *testing.T) {
	runner := &recordingRunner{}
	s := passwordServer(t, authFunc(func(_, password string) (bool, error) {
		return password == "old-password", nil
	}), runner)

	w := change(t, s, "alice", "", "guessing", "a-new-password")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d; want 401", w.Code)
	}
	if runner.stdin != "" {
		t.Error("the password was changed anyway")
	}
}

// "Wrong password" and "cannot ask" have to stay apart, here for the same
// reason they do at login: one sends somebody to reset a password they have not
// forgotten.
func TestPasswordChangeWhenTheStoreCannotBeAsked(t *testing.T) {
	runner := &recordingRunner{}
	s := passwordServer(t, authFunc(func(string, string) (bool, error) {
		return false, auth.ErrUnavailable
	}), runner)

	w := change(t, s, "alice", "", "old-password", "a-new-password")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d; want 503", w.Code)
	}
	if runner.stdin != "" {
		t.Error("the password was changed without verifying the old one")
	}
}

func TestPasswordRules(t *testing.T) {
	for name, tt := range map[string]struct {
		next string
		want int
	}{
		"too short":       {next: "short", want: http.StatusBadRequest},
		"empty":           {next: "", want: http.StatusBadRequest},
		"carries newline": {next: "line-one\nline-two", want: http.StatusBadRequest},
		"unchanged":       {next: "old-password", want: http.StatusBadRequest},
		"long enough":     {next: "a-new-password", want: http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			runner := &recordingRunner{}
			s := passwordServer(t, authFunc(func(_, password string) (bool, error) {
				return password == "old-password", nil
			}), runner)

			if got := change(t, s, "alice", "", "old-password", tt.next).Code; got != tt.want {
				t.Errorf("status = %d; want %d", got, tt.want)
			}
		})
	}
}

// Somebody who changes their password because they think it was learned expects
// the other sessions to close. It is the only lever they have — SMB holds no
// session, so a client there has to present the new password anyway.
func TestPasswordChangeClosesOtherSessions(t *testing.T) {
	runner := &recordingRunner{}
	s := passwordServer(t, authFunc(func(_, password string) (bool, error) {
		return password == "old-password", nil
	}), runner)

	mine, _ := s.sessions.Create("alice")
	elsewhere, _ := s.sessions.Create("alice")
	somebodyElse, _ := s.sessions.Create("bob")
	time.Sleep(2 * time.Millisecond) // the sessions predate the change's epoch

	w := change(t, s, "alice", mine, "old-password", "a-new-password")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}

	// The change closes every alice token issued before it — including the one it
	// was made from. The caller keeps their session through the cookie the response
	// re-issues, which is what the browser sends next.
	reissued := ""
	for _, c := range w.Result().Cookies() {
		if c.Name == CookieName {
			reissued = c.Value
		}
	}
	if u, ok := s.sessions.Lookup(reissued); !ok || u != "alice" {
		t.Errorf("the response did not re-issue a working session: %q %v", u, ok)
	}
	if _, ok := s.sessions.Lookup(elsewhere); ok {
		t.Error("another session of the same person survived")
	}
	if _, ok := s.sessions.Lookup(somebodyElse); !ok {
		t.Error("somebody else's session was closed")
	}
}

// A deployment that cannot reach smbpasswd should not offer the route at all,
// rather than offer it and fail.
func TestPasswordRouteIsAbsentWithoutAStore(t *testing.T) {
	s := &Server{cfg: Config{Auth: fakeAuth{ok: true}}, sessions: NewSessions(time.Hour, nil, nil)}
	if got := change(t, s, "alice", "", "old-password", "a-new-password").Code; got != http.StatusNotFound {
		t.Errorf("status = %d; want 404", got)
	}
}

func TestPasswordStoreRejectsAnImpossibleUser(t *testing.T) {
	runner := &recordingRunner{}
	store := auth.PasswordStore{Runner: runner}
	if err := store.Set(context.Background(), "-rf", "a-new-password"); err == nil {
		t.Fatal("a name that could never be an account reached smbpasswd")
	}
	if runner.args != nil {
		t.Error("smbpasswd was run anyway")
	}
}

func TestPasswordStoreReportsAFailedCommand(t *testing.T) {
	runner := &recordingRunner{err: errors.New("smbpasswd: Failed to find entry for user")}
	store := auth.PasswordStore{Runner: runner}
	if err := store.Set(context.Background(), "alice", "a-new-password"); err == nil {
		t.Fatal("a failed smbpasswd was reported as success")
	}
}

// said is what an answer tells the page: its status, and the code without which
// the page puts its own words to a status and not these.
type said struct {
	status      int
	code, words string
}

func saidOf(t *testing.T, rec *httptest.ResponseRecorder) said {
	t.Helper()
	var v struct{ Error, Code string }
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Errorf("%s: %v", rec.Body, err)
	}
	return said{rec.Code, v.Code, v.Error}
}

// The page has words of its own for a 401 and a 503, about the session. Somebody
// who mistyped their password would be told to sign in, and one whose password
// nobody could look at that their session could not be.
func TestAPasswordChangeSaysWhichNoItWas(t *testing.T) {
	var down error
	runner := &recordingRunner{}
	h, _, _ := attemptsServer(t, func(c *Config) {
		c.Auth = authFunc(func(_, password string) (bool, error) { return password == "right", down })
		c.Passwords = &auth.PasswordStore{Runner: runner, Path: "smbpasswd"}
	})
	alice := signinSession(attemptsSignIn(h, "alice", "right", attemptsHere))
	change := func(c *http.Cookie, current string) said {
		return saidOf(t, attemptsChange(t.Context(), h, c, current, "a-new-password", attemptsHere))
	}

	if got, want := change(alice, "wrong"), (said{401, "wrong-password", "지금 쓰는 비밀번호가 맞지 않습니다."}); got != want {
		t.Errorf("a wrong one = %+v, want %+v", got, want)
	}
	runner.err = errors.New("smbpasswd: exit status 1")
	if got, want := change(alice, "right"), (said{503, "password-not-changed", "비밀번호를 바꾸지 못했습니다. 관리자에게 알려주세요."}); got != want {
		t.Errorf("one that could not be set = %+v, want %+v", got, want)
	}
	down = auth.ErrUnavailable
	if got, want := change(alice, "right"), (said{503, "password-unchecked", "지금 비밀번호를 확인할 수 없습니다. 잠시 후 다시 시도해 주세요."}); got != want {
		t.Errorf("one that could not be checked = %+v, want %+v", got, want)
	}
	// This one is about the session, and the page's words are the right ones.
	if got := change(&http.Cookie{Name: CookieName, Value: "over"}, "right"); got.status != 401 || got.code != "" {
		t.Errorf("without a session = %+v, want a 401 with no code", got)
	}
}
