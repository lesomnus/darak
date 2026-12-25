package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// nas is a server as far as this client asks it: files in memory, one person, and
// the keys that are good.
type nas struct {
	*httptest.Server
	files map[string]string // a folder's value is dir
	keys  map[string]bool
	asked []string
	// refuse answers a request instead, where it says so.
	refuse func(w http.ResponseWriter, r *http.Request) bool
	made   map[string]any
	names  map[string]string // of the keys that are good, by the key
	signed int               // how many keys sign-ins have been given
	answer string            // what the account app's poll answers, where that is not a key
}

const dir = "\x00dir"

func newNas(t *testing.T) *nas {
	t.Helper()
	n := &nas{
		keys:  map[string]bool{"rt_good": true},
		names: map[string]string{"rt_good": "x"},
		files: map[string]string{"homes": dir, "homes/alice": dir, "homes/alice/a.txt": "hello", "homes/alice/sub": dir, "teams": dir, "teams/design": dir},
	}
	no := func(w http.ResponseWriter, status int, msg string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/branding", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "x", "terminal": map[string]string{"app": "nas", "account": n.URL}})
	})
	mux.HandleFunc("POST /device/begin", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("a key went to the account app")
		}
		_ = json.NewDecoder(r.Body).Decode(&n.made)
		_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "d", "user_code": "ABCD-EFGH", "verification_uri": "https://account.example/device", "verification_uri_complete": "https://account.example/device?user_code=ABCD-EFGH", "expires_in": 60, "interval": 1})
	})
	mux.HandleFunc("POST /device/poll", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		answer, name := n.answer, n.made["name"].(string)
		// Said here and not at the beginning, which is how the account app has it.
		if answer == "" && slices.Contains(slices.Collect(maps.Values(n.names)), name) {
			answer = `{"error":"refused","error_description":"you already have a key called that"}`
		}
		if answer != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, answer)
			return
		}
		key := "rt_new"
		if n.signed++; n.signed > 1 {
			key += strconv.Itoa(n.signed)
		}
		n.keys[key], n.names[key] = true, name
		_ = json.NewEncoder(w).Encode(map[string]string{"token": key})
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !n.keys[key] {
			no(w, http.StatusUnauthorized, "this key does not work")
			return
		}
		what, p, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/"), "/")
		var in struct{ Name, Dir string }
		put := func(to string) {
			if _, ok := n.files[to]; ok {
				no(w, http.StatusConflict, "already exists")
				return
			}
			for k, v := range n.files {
				if k == p || strings.HasPrefix(k, p+"/") {
					delete(n.files, k)
					n.files[to+strings.TrimPrefix(k, p)] = v
				}
			}
			w.WriteHeader(http.StatusNoContent)
		}
		switch r.Method + " " + what {
		case "GET whoami":
			_ = json.NewEncoder(w).Encode(map[string]any{"user": "alice", "key": map[string]bool{"read": true, "write": true}})
		case "DELETE keys":
			if p != "this" {
				t.Errorf("ended %q", p)
			}
			delete(n.keys, key)
			delete(n.names, key)
			w.WriteHeader(http.StatusNoContent)
		case "GET files":
			v, ok := n.files[p]
			if !ok {
				no(w, http.StatusNotFound, "not found")
				return
			}
			if v != dir {
				w.Header().Set("ETag", `"1"`)
				http.ServeContent(w, r, "x", time.Unix(1700000000, 0), strings.NewReader(v))
				return
			}
			list := []map[string]any{}
			for k, v := range n.files {
				if rest, ok := strings.CutPrefix(k, p+"/"); ok && !strings.Contains(rest, "/") {
					list = append(list, map[string]any{"name": rest, "dir": v == dir, "size": len(v), "mod_time": time.Unix(1700000000, 0)})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"entries": list})
		case "PUT files":
			b, _ := io.ReadAll(r.Body)
			n.files[p] = string(b)
			w.WriteHeader(http.StatusNoContent)
		case "DELETE files":
			if _, ok := n.files[p]; !ok {
				no(w, http.StatusNotFound, "not found")
				return
			}
			delete(n.files, p)
			w.WriteHeader(http.StatusNoContent)
		case "POST dirs":
			n.files[p] = dir
			w.WriteHeader(http.StatusNoContent)
		case "POST rename":
			_ = json.NewDecoder(r.Body).Decode(&in)
			put(p[:strings.LastIndex(p, "/")+1] + in.Name)
		case "POST move":
			_ = json.NewDecoder(r.Body).Decode(&in)
			put(in.Dir + p[strings.LastIndex(p, "/"):])
		default:
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
	})
	n.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.asked = append(n.asked, r.Method+" "+r.URL.EscapedPath())
		if n.refuse != nil && n.refuse(w, r) {
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(n.Close)
	return n
}

// shell is a terminal with nobody signed in.
type shell struct {
	t        *testing.T
	env      *env
	vars     map[string]string
	out, err bytes.Buffer
}

func newShell(t *testing.T) *shell {
	s := &shell{t: t, vars: map[string]string{}}
	s.env = &env{
		in: strings.NewReader(""), out: &s.out, err: &s.err,
		get:  func(k string) string { return s.vars[k] },
		keep: filepath.Join(t.TempDir(), "darak", "login.json"),
		host: func() (string, error) { return "Alice's MacBook Pro.local", nil },
	}
	return s
}

func (s *shell) run(args ...string) error {
	s.out.Reset()
	s.err.Reset()
	return run(s.t.Context(), s.env, args)
}

func (s *shell) must(args ...string) string {
	s.t.Helper()
	if err := s.run(args...); err != nil {
		s.t.Fatalf("%v: %v", args, err)
	}
	return s.out.String()
}

func (s *shell) signIn(n *nas, key string) {
	s.t.Helper()
	if err := s.env.remember(kept{Server: n.URL, Token: key, Name: "x"}); err != nil {
		s.t.Fatal(err)
	}
}

func TestSigningInAndOut(t *testing.T) {
	n, s := newNas(t), newShell(t)
	if err := s.run("ls", "me"); !errors.Is(err, errSignedOut) {
		t.Errorf("before it = %v", err)
	}
	s.must("login", n.URL)
	if !strings.Contains(s.err.String(), "https://account.example/device?user_code=ABCD-EFGH") || !strings.Contains(s.err.String(), "alice") {
		t.Errorf("said %q", s.err.String())
	}
	if s.out.Len() != 0 || strings.Contains(s.err.String(), "rt_") {
		t.Errorf("the key was shown: %q %q", s.out.String(), s.err.String())
	}
	ends, _ := time.Parse(time.RFC3339, n.made["date_expired"].(string))
	if !called(n, "alice-s-macbook-pro-local") || n.made["app"] != "nas" || len(n.made["allow"].([]any)) != 2 || time.Until(ends) < 89*24*time.Hour {
		t.Errorf("asked for %v", n.made)
	}
	st, err := os.Stat(s.env.keep)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("kept as %v, %v", st, err)
	}
	if d, _ := os.Stat(filepath.Dir(s.env.keep)); d.Mode().Perm() != 0o700 {
		t.Errorf("in %v", d.Mode())
	}
	if got := s.must("whoami"); got != "alice\t"+n.URL+"\t읽기·쓰기\n" {
		t.Errorf("whoami = %q", got)
	}

	s.must("logout")
	if n.keys["rt_new"] {
		t.Error("signed out, and the key still works")
	}
	if _, err := os.Stat(s.env.keep); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("still kept: %v", err)
	}
	if err := s.run("logout"); !errors.Is(err, errSignedOut) {
		t.Errorf("again = %v", err)
	}
}

// Another sign-in from the same place ends the one before it, and one from
// another place does not.
func TestSigningInAgain(t *testing.T) {
	n, other, s := newNas(t), newNas(t), newShell(t)
	s.signIn(n, "rt_good")
	s.must("login", "-read-only", "-days=7", "-name", "Read Only!")
	if n.keys["rt_good"] || !called(n, "read-only") || len(n.made["allow"].([]any)) != 1 {
		t.Errorf("keys %v, asked for %v", n.keys, n.made)
	}
	s.must("login", other.URL)
	if !n.keys["rt_new"] {
		t.Error("signing in at one server ended the key of another")
	}
	if slices.Contains(other.asked, "DELETE /api/keys/this") {
		t.Error("a key was sent to a server it is not for")
	}
}

// called is whether the last key asked for was named after `v`.
func called(n *nas, v string) bool {
	name, _ := n.made["name"].(string)
	return regexp.MustCompile("^" + v + "-[a-z0-9]{5}$").MatchString(name)
}

// Whatever comes between asking for a key and keeping it, this machine is signed
// in as it was: the same file, and the key in it still good.
func TestASignInThatFailsLeavesTheOneBeforeIt(t *testing.T) {
	answers := func(v string) func(*nas, *shell, context.CancelFunc) {
		return func(n *nas, _ *shell, _ context.CancelFunc) { n.answer = v }
	}
	at := func(path string, do func(w http.ResponseWriter) bool) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool { return r.URL.Path == path && do(w) }
	}
	for name, breaks := range map[string]func(*nas, *shell, context.CancelFunc){
		"declined":     answers(`{"error":"access_denied"}`),
		"timed out":    answers(`{"error":"expired_token"}`),
		"not allowed":  answers(`{"error":"refused","error_description":"a terminal cannot be allowed more than you hold"}`),
		"name is used": answers(`{"error":"refused","error_description":"you already have a key called that"}`),
		"not started": func(n *nas, _ *shell, _ context.CancelFunc) {
			n.refuse = at("/device/begin", func(w http.ResponseWriter) bool {
				http.Error(w, "too many terminals are waiting", http.StatusServiceUnavailable)
				return true
			})
		},
		"Ctrl-C": func(n *nas, _ *shell, stop context.CancelFunc) {
			n.answer = `{"error":"authorization_pending"}`
			n.refuse = at("/device/poll", func(http.ResponseWriter) bool { stop(); return false })
		},
		// The folder is moved aside once somebody has said yes, with a file where it
		// was: the new key has nowhere to go, and what the old one is in can still be
		// looked at.
		"not kept": func(n *nas, s *shell, _ context.CancelFunc) {
			dir := filepath.Dir(s.env.keep)
			n.refuse = at("/device/poll", func(http.ResponseWriter) bool {
				if err := errors.Join(os.Rename(dir, dir+".was"), os.WriteFile(dir, nil, 0o600)); err != nil {
					t.Error(err)
				}
				return false
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			n, s := newNas(t), newShell(t)
			s.signIn(n, "rt_good")
			before, err := os.ReadFile(s.env.keep)
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			breaks(n, s, stop)
			if err := run(ctx, s.env, []string{"login", n.URL}); err == nil {
				t.Error("signed in")
			}
			if !n.keys["rt_good"] {
				t.Error("the key from before was ended")
			}
			if len(n.keys) != 1 {
				t.Errorf("a key was left that nobody has: %v", n.keys)
			}
			keep := s.env.keep
			if name == "not kept" {
				keep = filepath.Join(filepath.Dir(keep)+".was", filepath.Base(keep))
			}
			if after, err := os.ReadFile(keep); err != nil || !bytes.Equal(before, after) {
				t.Errorf("kept %q, %v; was %q", after, err, before)
			}
		})
	}
}

// The key from before is ended when the new one is in its place, and not sooner.
func TestTheKeyBeforeIsEndedOnceTheNewOneIsKept(t *testing.T) {
	n, s := newNas(t), newShell(t)
	s.signIn(n, "rt_good")
	ended := false
	n.refuse = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete {
			ended = true
			if v, err := s.env.remembered(); err != nil || v.Token != "rt_new" || r.Header.Get("Authorization") != "Bearer rt_good" {
				t.Errorf("ended %q with %+v kept, %v", r.Header.Get("Authorization"), v, err)
			}
		}
		return false
	}
	s.must("login")
	if !ended || n.keys["rt_good"] || !n.keys["rt_new"] {
		t.Errorf("asked to: %v; keys %v", ended, n.keys)
	}
}

// One that cannot be ended is named, for whoever has to do it, and the sign-in is
// one all the same. One that had ended already is nothing to be told about.
func TestAKeyThatCannotBeEndedIsNamed(t *testing.T) {
	for status, told := range map[int]bool{http.StatusServiceUnavailable: true, http.StatusUnauthorized: false} {
		n, s := newNas(t), newShell(t)
		s.signIn(n, "rt_good")
		n.refuse = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodDelete {
				w.WriteHeader(status)
				return true
			}
			return false
		}
		s.must("login")
		if got := strings.Contains(s.err.String(), "이전 토큰 x "); got != told {
			t.Errorf("%d: named it: %v; said %q", status, got, s.err.String())
		}
		if v, err := s.env.remembered(); err != nil || v.Token != "rt_new" {
			t.Errorf("%d: kept %+v, %v", status, v, err)
		}
		s.must("whoami")
	}
}

// The key before is still good when the next is approved, so they cannot have one
// name: not the machine's, and not one that was asked for twice.
func TestOneSignInAfterAnotherDoesNotWantItsName(t *testing.T) {
	for _, args := range [][]string{{"login"}, {"login", "-name", "build-server"}} {
		n, s := newNas(t), newShell(t)
		s.vars["DARAK_SERVER"] = n.URL
		for range 3 {
			s.must(args...)
		}
		if !n.keys["rt_new3"] || n.keys["rt_new2"] || n.keys["rt_new"] {
			t.Errorf("%v: keys %v", args, n.keys)
		}
	}
}

func TestNotSignedIn(t *testing.T) {
	for answer, want := range map[string]string{
		`{"error":"access_denied"}`: "승인하지 않아",
		`{"error":"expired_token"}`: "시간이 지났습니다",
		`{"error":"refused","error_description":"a terminal cannot be allowed more than you hold"}`: "웹에 회사 계정으로",
		`{"error":"refused","error_description":"you already have a key called that"}`:              "이미 있습니다",
	} {
		n, s := newNas(t), newShell(t)
		n.answer = answer
		if err := s.run("login", n.URL); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = %v", answer, err)
		}
		if _, err := os.Stat(s.env.keep); err == nil {
			t.Errorf("%s: something was kept", answer)
		}
	}
	// A key with nowhere to be kept is ended. There is a place until somebody has
	// said yes, and then a file where its folder would be.
	n, s := newNas(t), newShell(t)
	polled := false
	n.refuse = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/device/poll" {
			polled = true
			if err := os.WriteFile(filepath.Dir(s.env.keep), nil, 0o600); err != nil {
				t.Error(err)
			}
		}
		return false
	}
	if err := s.run("login", n.URL); err == nil || !polled || n.keys["rt_new"] {
		t.Errorf("= %v, and the key is good: %v", err, n.keys["rt_new"])
	}
	if !slices.Contains(n.asked, "DELETE /api/keys/this") {
		t.Errorf("asked %q", n.asked)
	}
}

// What a key is sent to.
func TestAKeyGoesWhereItIsFor(t *testing.T) {
	n, s := newNas(t), newShell(t)
	for _, v := range []string{"http://nas.example.com", "ftp://nas.example.com", "https://"} {
		// Refused for what it is, before anything is sent: one that went there and
		// found nobody is an error too.
		var u errUsage
		if err := s.run("login", v); !errors.As(err, &u) {
			t.Errorf("login %q = %v", v, err)
		}
	}
	if v, err := serverOf("nas.example.com/teams?x"); err != nil || v != "https://nas.example.com" {
		t.Errorf("= %q, %v", v, err)
	}

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the key was sent on") }))
	defer elsewhere.Close()
	s.signIn(n, "rt_good")
	n.refuse = func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
		return true
	}
	if err := s.run("ls", "teams"); err == nil {
		t.Error("followed a redirect")
	}
	n.refuse = nil

	// The environment says both or neither, and over the file.
	s.vars["DARAK_TOKEN"] = "rt_good"
	if err := s.run("ls", "teams"); err == nil {
		t.Error("a key from the environment went to the server of the file")
	}
	s.signIn(n, "rt_none")
	s.vars["DARAK_SERVER"] = n.URL
	s.must("ls", "teams")
	// And there is no saying it where it would be seen.
	for _, v := range []string{"-token", "--token=rt_x", "-key"} {
		if err := s.run("ls", v, "x"); err == nil {
			t.Errorf("took %s", v)
		}
	}
}

func TestFiles(t *testing.T) {
	n, s := newNas(t), newShell(t)
	s.signIn(n, "rt_good")
	here := t.TempDir()
	t.Chdir(here)

	if got := s.must("ls"); got != "me/\nteams/\n" {
		t.Errorf("the top = %q", got)
	}
	if got := s.must("ls", "me"); got != "a.txt\nsub/\n" {
		t.Errorf("ls ~ = %q", got)
	}
	if got := s.must("ls", "-l", "homes/alice/a.txt"); !strings.Contains(got, " 5 ") || !strings.HasSuffix(got, "a.txt\n") {
		t.Errorf("ls -l = %q", got)
	}
	n.files["homes/alice/\x1b[2Jbad"] = "x"
	if got := s.must("ls", "me"); strings.Contains(got, "\x1b") {
		t.Errorf("a name moved the cursor: %q", got)
	}
	delete(n.files, "homes/alice/\x1b[2Jbad")

	s.must("get", "me/a.txt")
	if b, _ := os.ReadFile("a.txt"); string(b) != "hello" {
		t.Errorf("got %q", b)
	}
	if err := s.run("get", "me/a.txt"); err == nil {
		t.Error("wrote over a file that was there")
	}
	s.must("get", "me/a.txt", "-f")
	s.must("get", "me/a.txt", "b.txt")
	if got := s.must("get", "me/a.txt", "-"); got != "hello" {
		t.Errorf("to the screen = %q", got)
	}
	if err := s.run("get", "me/sub"); err == nil || !strings.Contains(err.Error(), "rclone") {
		t.Errorf("a folder = %v", err)
	}

	s.must("put", "b.txt", "me/sub")
	s.must("put", "b.txt", "me/sub/")
	s.must("put", "b.txt", "teams/design/보고서 #1.txt")
	s.env.in = strings.NewReader("piped")
	s.must("put", "-", "me/piped.txt")
	if err := os.WriteFile("empty", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.must("put", "empty", "me/empty")
	for p, want := range map[string]string{"homes/alice/sub/b.txt": "hello", "teams/design/보고서 #1.txt": "hello", "homes/alice/piped.txt": "piped", "homes/alice/empty": "", "homes/alice/sub": dir} {
		if got, ok := n.files[p]; !ok || got != want {
			t.Errorf("%s = %q, %v", p, got, ok)
		}
	}

	s.must("mkdir", "me/new")
	s.must("mv", "me/piped.txt", "me/renamed.txt")
	s.must("mv", "me/renamed.txt", "me/new/")
	s.must("mv", "me/new/renamed.txt", "me/sub/both.txt")
	if n.files["homes/alice/sub/both.txt"] != "piped" {
		t.Errorf("moved to %v", n.files)
	}
	if err := s.run("mv", "me/a.txt", "me/none/"); err == nil {
		t.Error("moved into a folder that is not there")
	}

	if err := s.run("rm", "me/nothing", "me/a.txt"); err == nil || !strings.Contains(err.Error(), "me/nothing") {
		t.Errorf("rm = %v", err)
	}
	if _, ok := n.files["homes/alice/a.txt"]; ok {
		t.Error("the one that was there was not removed for the one that was not")
	}
	if err := s.run("rm", "-rf", "me/sub"); err == nil {
		t.Error("a flag that is none was read past")
	}
	if _, ok := n.files["homes/alice/sub"]; !ok {
		t.Error("and its path removed")
	}
	// What a shell makes of `~`, and what is not at the top, are not asked for.
	before := len(n.asked)
	for _, v := range []string{"/", "/home/alice/a.txt", "a.txt", "me/../../etc", ".."} {
		if err := s.run("rm", v); err == nil {
			t.Errorf("removed %q", v)
		}
	}
	if len(n.asked) != before {
		t.Errorf("asked %q", n.asked[before:])
	}
}

// A rename that worked and a move that did not leave the file where it was.
func TestHalfAMoveIsPutBack(t *testing.T) {
	n, s := newNas(t), newShell(t)
	s.signIn(n, "rt_good")
	n.refuse = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasPrefix(r.URL.Path, "/api/move/") {
			return false
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"접근 권한이 다른 곳으로는 옮길 수 없습니다"}`)
		return true
	}
	err := s.run("mv", "me/a.txt", "teams/design/b.txt")
	if err == nil || !strings.Contains(err.Error(), "접근 권한이") || strings.Contains(err.Error(), "이름만") {
		t.Errorf("= %v", err)
	}
	if n.files["homes/alice/a.txt"] != "hello" {
		t.Errorf("it is at %v", n.files)
	}
}

func TestADownloadThatStopsLeavesNothing(t *testing.T) {
	n, s := newNas(t), newShell(t)
	s.signIn(n, "rt_good")
	t.Chdir(t.TempDir())
	n.refuse = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasPrefix(r.URL.Path, "/api/files/") {
			return false
		}
		w.Header().Set("ETag", `"1"`)
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, "half")
		return true
	}
	if err := s.run("get", "me/a.txt"); err == nil {
		t.Error("half a file was a whole one")
	}
	if left, _ := os.ReadDir("."); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestNamesForAKey(t *testing.T) {
	for in, want := range map[string]string{"laptop": "laptop", "DESKTOP-4F2": "desktop-4f2", "한글": "cli", "2nd": "cli-2nd", "": "cli", strings.Repeat("ab-", 40): "ab-ab-ab-ab-ab-ab-ab-ab-ab-ab-ab-ab-ab-a"} {
		if got := nameOf(in); got != want {
			t.Errorf("%q = %q; want %q", in, got, want)
		}
		// What a key is called is that and a little more, and still what both the
		// service (payday's slug) and the web page (token.Name, token.MaxName) take.
		got := freshName(in, "")
		if !strings.HasPrefix(got, want+"-") || len(got) > 48 || !regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`).MatchString(got) {
			t.Errorf("%q is called %q", in, got)
		}
		if again := freshName(in, got); again == got {
			t.Errorf("%q is called %q twice", in, got)
		}
	}
}

func TestUsage(t *testing.T) {
	s := newShell(t)
	if got := s.must(); got != usage {
		t.Errorf("= %q", got)
	}
	var u errUsage
	if err := s.run("nonsense"); !errors.As(err, &u) {
		t.Errorf("= %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	n := newNas(t)
	s.signIn(n, "rt_good")
	if err := run(ctx, s.env, []string{"rm", "me/a.txt", "me/sub"}); !errors.Is(err, context.Canceled) || len(n.files) != 6 {
		t.Errorf("stopped = %v, %v", err, n.files)
	}
}

// A server that takes the connection and says nothing is an error in the end,
// and not a command that never comes back.
func TestAServerThatNeverAnswersIsNotWaitedForForEver(t *testing.T) {
	stop := make(chan struct{})
	mute := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-stop
	}))
	defer mute.Close()
	defer close(stop)

	// The test's own end, for a client that has none.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c := newClientWithin(mute.URL, "rt_good", 50*time.Millisecond, time.Hour)
	_, err := c.whoami(ctx)
	var late net.Error
	if ctx.Err() != nil || !errors.As(err, &late) || !late.Timeout() {
		t.Errorf("whoami = %v, and the test's own time is up: %v", err, ctx.Err())
	}

	// An upload is given longer: the server has all of it and is putting it on
	// its disk. So it is the other bound that ends one.
	c = newClientWithin(mute.URL, "rt_good", time.Hour, 50*time.Millisecond)
	_, err = c.ask(ctx, http.MethodPut, "/api/files/teams/a", strings.NewReader("x"), 1)
	if ctx.Err() != nil || !errors.As(err, &late) || !late.Timeout() {
		t.Errorf("put = %v, and the test's own time is up: %v", err, ctx.Err())
	}
}

// What a command is run with has both bounds, keeps the default's on connecting,
// and has none on the whole of a transfer.
func TestEveryClientHasItsBounds(t *testing.T) {
	c := newClient("https://nas.example.com", "")
	for name, v := range map[string]struct {
		http *http.Client
		want time.Duration
	}{"ordinary": {c.http, answerWithin}, "upload": {c.upload, storedWithin}} {
		tr, ok := v.http.Transport.(*http.Transport)
		if !ok || tr.ResponseHeaderTimeout != v.want || tr.TLSHandshakeTimeout == 0 || tr.DialContext == nil || tr.Proxy == nil {
			t.Errorf("%s: %+v", name, v.http.Transport)
		}
		if v.http.Timeout != 0 || v.http.CheckRedirect == nil {
			t.Errorf("%s: ends after %v, redirects refused: %v", name, v.http.Timeout, v.http.CheckRedirect != nil)
		}
	}
}
