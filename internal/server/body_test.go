package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lesomnus/darak/internal/uiproc"
	"github.com/lesomnus/darak/internal/vfs"
)

// hardenPatience gives bodies d to arrive, for this test. It comes before the
// servers of one, so that it is put back after they are closed.
func hardenPatience(t *testing.T, d time.Duration) {
	t.Helper()
	was := bodyTimeout
	bodyTimeout = d
	t.Cleanup(func() { bodyTimeout = was })
}

// hardenServe serves handler on a real connection. Only a real one has
// deadlines: a recorder has nothing to set them on.
func hardenServe(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	hardenClose(t, srv)
	return srv
}

// hardenServe2 is hardenServe over HTTP/2.
func hardenServe2(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	hardenClose(t, srv)
	return srv
}

func hardenClose(t *testing.T, srv *httptest.Server) {
	t.Cleanup(func() {
		// Whatever a failing test left stalled would hold Close forever.
		srv.CloseClientConnections()
		srv.Close()
	})
}

func hardenDial(t *testing.T, srv *httptest.Server) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// hardenInterface is a server with an interface behind its proxy.
func hardenInterface(t *testing.T) *httptest.Server {
	t.Helper()
	ui := hardenServe(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `<div id="root"></div>`)
	}))
	target, err := url.Parse(ui.URL)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, fakeAuth{ok: true})
	s, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, UI: uiproc.Proxy(target, nil)})
	if err != nil {
		t.Fatal(err)
	}
	return hardenServe(t, s.Handler())
}

// A client that sends its headers and then stops in the body is disconnected,
// whatever it asked for: a route that reads the body, one that does not, one
// that refuses first, and one that is not there.
func TestAStalledBodyIsNotWaitedForForever(t *testing.T) {
	hardenPatience(t, 50*time.Millisecond)

	h, _ := newShareHarness(t)
	alice := h.login("alice")
	hardenUpload(t, h, alice, "x")
	link := createShare(t, h, alice, "homes/alice/f.txt", "pw")
	shares := hardenServe(t, h.srv)

	h, _ = adminHarness(t)
	admin := h.login("alice")
	admins := hardenServe(t, h.srv)

	h, _ = davHarness(t)
	dav := hardenServe(t, h.srv)

	ui := hardenInterface(t)

	as := func(c *http.Cookie) string { return "Cookie: " + c.String() + "\r\n" }
	for _, tc := range []struct {
		what   string
		srv    *httptest.Server
		start  string
		header string
		sent   string // of a body said to be longer than this
		want   string
	}{
		{"sign-in", shares, "POST /api/login", "", `{"user":`, "408"},
		// The JSON is whole, so a decoder would be content.
		{"sign-in, whole but not ended", shares, "POST /api/login", "", `{"user":"alice","password":"pw"}`, "408"},
		{"sign-in, answer compressed", shares, "POST /api/login", "Accept-Encoding: gzip\r\n", `{"user":`, "408"},
		{"share password", shares, "POST /s/" + link.Token, "", "password=", "408"},
		{"team batch", admins, "POST /api/teams/apply", as(admin), `{"changes":`, "408"},
		{"propfind", dav, "PROPFIND /dav/", "Depth: 0\r\nAuthorization: Bearer rt_all\r\n", "<", "408"},

		{"a refusal", shares, "POST /api/shares", "", "{", "408"},
		{"sign-out", shares, "POST /api/logout", "", "{", "408"},
		{"a GET with a body", shares, "GET /api/branding", "", "{", "408"},
		{"no such route", shares, "POST /nowhere", "", "{", "408"},
		{"the interface", ui, "POST /teams", "", "{", "408"},
		{"a PUT that is not an upload", ui, "PUT /teams", "", "{", "408"},

		{"an upload with no session", shares, "PUT /api/files/x", "", "{", "401"},
		{"an upload with no key", dav, "PUT /dav/x", "", "{", "401"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			// Together, because the server lingers for half a second over each
			// connection it closes on a client that has more to send.
			t.Parallel()
			c := hardenDial(t, tc.srv)
			fmt.Fprintf(c, "%s HTTP/1.1\r\nHost: x\r\n%sContent-Length: 1000\r\n\r\n%s", tc.start, tc.header, tc.sent)

			// To the end of the connection, and not only to an answer: the
			// connection is what was being held.
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			got, err := io.ReadAll(c)
			if err != nil {
				t.Fatalf("still connected long after the deadline: %v; answered %q", err, got)
			}
			if !strings.HasPrefix(string(got), "HTTP/1.1 "+tc.want+" ") || !strings.Contains(string(got), "Connection: close\r\n") {
				t.Errorf("answered %q, want %s and Connection: close", got, tc.want)
			}
		})
	}
}

// hardenContent is a file too long to sit in one buffer on the way.
func hardenContent() []byte { return bytes.Repeat([]byte("0123456789abcde\n"), 20<<10) }

// hardenSlowUpload sends content in two halves with a pause between them.
func hardenSlowUpload(t *testing.T, srv *httptest.Server, target, header, value string, content []byte, pause time.Duration) *http.Response {
	t.Helper()
	pr, pw := io.Pipe()
	go func() {
		half := len(content) / 2
		_, _ = pw.Write(content[:half])
		time.Sleep(pause)
		_, _ = pw.Write(content[half:])
		pw.Close()
	}()
	req, err := http.NewRequest("PUT", srv.URL+target, pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(header, value)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", target, err)
	}
	res.Body.Close()
	return res
}

// An upload that has been taken may stop for longer than any other body is
// given, and arrives whole.
func TestAnUploadMayPauseForLongerThanTheDeadline(t *testing.T) {
	const wait = 50 * time.Millisecond
	hardenPatience(t, wait)
	content := hardenContent()

	files, _ := newShareHarness(t)
	alice := files.login("alice")
	dav, _ := davHarness(t)

	for proto, serve := range map[string]func(*testing.T, http.Handler) *httptest.Server{
		"HTTP/1.1": hardenServe, "HTTP/2.0": hardenServe2,
	} {
		for _, tc := range []struct {
			h                     *harness
			target, header, value string
		}{
			{files, "/api/files/", "Cookie", alice.String()},
			{dav, "/dav/", "Authorization", "Bearer rt_all"},
		} {
			t.Run(proto+tc.target, func(t *testing.T) {
				name := "homes/alice/slow-" + proto[5:6] + ".bin"
				res := hardenSlowUpload(t, serve(t, tc.h.srv), tc.target+name, tc.header, tc.value, content, 4*wait)
				if res.Proto != proto {
					t.Fatalf("spoke %s, want %s", res.Proto, proto)
				}
				if res.StatusCode/100 != 2 {
					t.Fatalf("= %d, want it taken", res.StatusCode)
				}
				got, err := os.ReadFile(filepath.Join(tc.h.root, name))
				if err != nil || !bytes.Equal(got, content) {
					t.Errorf("stored %d bytes (%v), want the %d that were sent", len(got), err, len(content))
				}
			})
		}
	}
}

// Over HTTP/2 a stall holds a stream rather than the connection, and it ends.
func TestAStalledBodyIsNotWaitedForOverHTTP2(t *testing.T) {
	hardenPatience(t, 50*time.Millisecond)
	h, _ := newShareHarness(t)
	srv := hardenServe2(t, h.srv)
	client := srv.Client()
	client.Timeout = 3 * time.Second

	for _, tc := range []struct {
		method, target string
		want           int
	}{
		{"POST", "/api/logout", http.StatusRequestTimeout},
		{"PUT", "/api/files/x", http.StatusUnauthorized},
	} {
		pr, pw := io.Pipe()
		defer pw.Close()
		go func() { _, _ = pw.Write([]byte("{")) }()
		req, err := http.NewRequest(tc.method, srv.URL+tc.target, pr)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Errorf("%s %s: %v", tc.method, tc.target, err)
			continue
		}
		_, err = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.ProtoMajor != 2 || res.StatusCode != tc.want || err != nil {
			t.Errorf("%s %s = %s %d (%v), want %d over HTTP/2", tc.method, tc.target, res.Proto, res.StatusCode, err, tc.want)
		}
	}
}

// An upload given up half way is one more body nobody will read, and what is
// left of it has a deadline again.
func TestAnUploadGivenUpHalfWayIsNotWaitedFor(t *testing.T) {
	hardenPatience(t, 50*time.Millisecond)
	h := newHarness(t, fakeAuth{ok: true})
	s, err := New(Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, MaxUpload: 4})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	alice := h.login("alice")
	c := hardenDial(t, hardenServe(t, h.srv))
	fmt.Fprintf(c, "PUT /api/files/homes/alice/big HTTP/1.1\r\nHost: x\r\nCookie: %s\r\nContent-Length: 1000\r\n\r\ntoo long", alice)

	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("still connected long after the deadline: %v; answered %q", err, got)
	}
	// What it is refused with is the handler's to say; that it is refused is what
	// makes this the case it is meant to be.
	if !strings.HasPrefix(string(got), "HTTP/1.1 4") && !strings.HasPrefix(string(got), "HTTP/1.1 5") {
		t.Errorf("answered %q, want a refusal", got)
	}
}

// The deadline is the body's and not the connection's: a browser signs in and
// uploads over one connection, and the upload may take as long as it takes.
func TestABodysDeadlineIsGoneByTheNextRequest(t *testing.T) {
	h, _ := newShareHarness(t)
	alice := h.login("alice")
	const wait = 50 * time.Millisecond
	hardenPatience(t, wait)
	c := hardenDial(t, hardenServe(t, h.srv))
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(c)

	const in = `{"user":"alice","password":"pw"}`
	fmt.Fprintf(c, "POST /api/login HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(in), in)
	res, err := http.ReadResponse(r, nil)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("sign-in = %v %v", res, err)
	}
	_, _ = io.Copy(io.Discard, res.Body)

	fmt.Fprintf(c, "PUT /api/files/homes/alice/slow.txt HTTP/1.1\r\nHost: x\r\nCookie: %s\r\nContent-Length: 4\r\n\r\nab", alice)
	time.Sleep(3 * wait)
	fmt.Fprint(c, "cd")
	res, err = http.ReadResponse(r, nil)
	if err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("an upload slower than the deadline = %v %v, want 204", res, err)
	}
}

// Nor is it the handler's: what is done with a request may take longer than its
// body was given. Once a body has ended the server listens for the client to go
// away, and a deadline left behind would look like that.
func TestABodysDeadlineDoesNotEndTheRequest(t *testing.T) {
	const wait = 40 * time.Millisecond
	hardenPatience(t, wait)
	cut := make(chan bool, 1)
	srv := hardenServe(t, punctual(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			cut <- true
		case <-time.After(4 * wait):
			cut <- false
		}
		_, _ = io.Copy(w, r.Body)
	})))
	for _, tc := range []struct{ what, request, body string }{
		{"a small body", "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}", "{}"},
		{"a chunked body with nothing in it", "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n", ""},
		{"no body", "GET / HTTP/1.1\r\nHost: x\r\n\r\n", ""},
	} {
		c := hardenDial(t, srv)
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		fmt.Fprint(c, tc.request)
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.what, err)
		}
		got, err := io.ReadAll(res.Body)
		if <-cut {
			t.Errorf("%s: the request was ended by its body's deadline", tc.what)
		}
		if err != nil || res.StatusCode != http.StatusOK || string(got) != tc.body {
			t.Errorf("%s = %d %q (%v), want 200 %q", tc.what, res.StatusCode, got, err, tc.body)
		}
	}
}

// A body longer than anything here takes is refused by the handler that reads
// it, in the words it has for that, and is nothing to one that does not. Either
// way the connection it was coming over is closed.
func TestABodyOverTheBoundIsTheHandlersToRefuse(t *testing.T) {
	h, _ := newShareHarness(t)
	srv := hardenServe(t, h.srv)
	ui := hardenInterface(t)

	body := `{"user":"alice","password":"pw","x":"` + strings.Repeat("a", maxSmallBody) + `"}`
	for _, tc := range []struct {
		what   string
		srv    *httptest.Server
		start  string
		status int
		body   string
	}{
		{"a route that reads it", srv, "POST /api/login", http.StatusBadRequest, "malformed request"},
		{"one that does not", srv, "GET /api/branding", http.StatusOK, DefaultBrandName},
		{"one that answers nothing", srv, "POST /api/logout", http.StatusNoContent, ""},
		// The proxy reads it, to send it on, and has only this to say.
		{"the interface", ui, "POST /teams", http.StatusBadGateway, "interface unavailable"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			t.Parallel()
			c := hardenDial(t, tc.srv)
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			go fmt.Fprintf(c, "%s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", tc.start, len(body), body)
			r := bufio.NewReader(c)
			res, err := http.ReadResponse(r, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != tc.status || !strings.Contains(string(got), tc.body) {
				t.Errorf("= %d %q (%v), want %d %q", res.StatusCode, got, err, tc.status, tc.body)
			}
			if _, err := r.ReadByte(); !res.Close || err != io.EOF {
				t.Errorf("Connection: close = %v, then %v; want the connection closed", res.Close, err)
			}
		})
	}
}

// The bound is the largest limit a handler has, so the largest body one takes
// reaches it whole.
func TestTheLargestBodyAHandlerTakesReachesIt(t *testing.T) {
	h, _ := adminHarness(t)
	alice := h.login("alice")
	body := `{"changes":[{"team":"team-a","user":"alice","member":true}]}`
	body += strings.Repeat(" ", maxSmallBody-len(body))

	rec := h.do("POST", "/api/teams/apply", strings.NewReader(body), alice)
	var got struct{ Generation uint64 }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.Generation != 1 {
		t.Errorf("a batch of %d bytes = %d %s, want it applied", len(body), rec.Code, rec.Body)
	}
}

// A client that asks before it sends an upload is refused without being told to
// send it, and at once: the deadline is far away here, and the answer is not.
func TestAnUploadRefusedBeforeItIsSentIsNotAskedFor(t *testing.T) {
	hardenPatience(t, time.Minute)
	h, _ := newShareHarness(t)
	c := hardenDial(t, hardenServe(t, h.srv))
	fmt.Fprint(c, "PUT /api/files/homes/alice/x HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nContent-Length: 1000\r\n\r\n")

	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 401 ") {
		t.Errorf("answered %q (%v), want the 401 and nothing before it", line, err)
	}
}

// idleHarness serves uploads that are given up after idle without a byte. The
// file they are of is there already.
func idleHarness(t *testing.T, idle time.Duration) (*harness, []idleRoute) {
	t.Helper()
	h := newHarness(t, fakeAuth{ok: true})
	cfg := Config{FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, UploadIdle: idle}
	keyed, _, _ := withKeys(t)
	keyed(&cfg)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	hardenUpload(t, h, h.login("alice"), "as it was")
	return h, []idleRoute{
		{"/api/files/homes/alice/f.txt", "Cookie", h.login("alice").String()},
		{"/dav/homes/alice/f.txt", "Authorization", "Bearer rt_all"},
	}
}

type idleRoute struct{ target, header, value string }

// idlePut uploads what is written to the pipe, and answers with the response's
// body read.
func idlePut(t *testing.T, srv *httptest.Server, to idleRoute, body io.Reader) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest("PUT", srv.URL+to.target, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(to.header, to.value)
	client := srv.Client()
	client.Timeout = 3 * time.Second
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", to.target, err)
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("PUT %s: %v", to.target, err)
	}
	return res, string(got)
}

// idleTree is everything in alice's folder, the trash and temporary files with it.
func idleTree(t *testing.T, h *harness) (names []string) {
	t.Helper()
	err := filepath.WalkDir(filepath.Join(h.root, "homes/alice"), func(p string, _ os.DirEntry, err error) error {
		names = append(names, p)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// idleEach runs f for every way there is to upload, over each protocol: the
// deadline is the connection's in one and the stream's in the other.
func idleEach(t *testing.T, idle time.Duration, f func(t *testing.T, h *harness, srv *httptest.Server, to idleRoute)) {
	for proto, serve := range map[string]func(*testing.T, http.Handler) *httptest.Server{
		"HTTP/1.1": hardenServe, "HTTP/2.0": hardenServe2,
	} {
		h, routes := idleHarness(t, idle)
		for _, to := range routes {
			t.Run(proto+to.target, func(t *testing.T) { f(t, h, serve(t, h.srv), to) })
		}
	}
}

// An upload that was taken and then stops arriving is given up, and told so. It
// is as if it had not been begun: the file it was to replace is what it was, and
// there is nothing beside it, in the trash either.
//
// The patience for other bodies is far longer here, so that being answered in
// time also says that what is left of the upload is not waited for again.
func TestAnUploadThatStopsArrivingIsGivenUp(t *testing.T) {
	hardenPatience(t, time.Minute)
	idleEach(t, 60*time.Millisecond, func(t *testing.T, h *harness, srv *httptest.Server, to idleRoute) {
		pr, pw := io.Pipe()
		defer pw.Close()
		// The client waits for its own body before it gives up on an answer.
		late := time.AfterFunc(2*time.Second, func() { pw.CloseWithError(errors.New("still waited for after two seconds")) })
		defer late.Stop()
		was := idleTree(t, h)
		go func() { _, _ = pw.Write(hardenContent()) }()

		res, body := idlePut(t, srv, to, pr)
		if res.StatusCode != http.StatusRequestTimeout || !strings.Contains(body, "stopped arriving") {
			t.Errorf("= %d %s, want 408", res.StatusCode, body)
		}
		if res.ProtoMajor == 1 && !res.Close {
			t.Error("the connection was kept, with the rest of an upload to come on it")
		}
		if got := idleTree(t, h); !slices.Equal(got, was) {
			t.Errorf("there is %q now, and was %q", got, was)
		}
		if got, err := os.ReadFile(filepath.Join(h.root, "homes/alice/f.txt")); string(got) != "as it was" {
			t.Errorf("the file is %q (%v) now", got, err)
		}
	})
}

// It is time without progress that is limited. One that takes several times as
// long, a byte at a time, is progress.
func TestAnUploadThatTricklesIsStoredWhole(t *testing.T) {
	const idle = 240 * time.Millisecond
	const content = "123456789"
	idleEach(t, idle, func(t *testing.T, h *harness, srv *httptest.Server, to idleRoute) {
		t.Parallel()
		// Its own file, since these run together.
		to.target += "-" + srv.Listener.Addr().String()
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			for i := range content {
				_, _ = pw.Write([]byte{content[i]})
				time.Sleep(idle / 3)
			}
		}()
		if res, body := idlePut(t, srv, to, pr); res.StatusCode/100 != 2 {
			t.Fatalf("= %d %s, want it taken", res.StatusCode, body)
		}
		got, err := os.ReadFile(filepath.Join(h.root, to.target[strings.Index(to.target, "homes/"):]))
		if string(got) != content {
			t.Errorf("stored %q (%v), want %q", got, err, content)
		}
	})
}

// Nor does it matter how much there is.
func TestALargeUploadIsStoredWhole(t *testing.T) {
	content := bytes.Repeat(hardenContent(), 32) // 10 MiB
	idleEach(t, 200*time.Millisecond, func(t *testing.T, h *harness, srv *httptest.Server, to idleRoute) {
		if res, body := idlePut(t, srv, to, bytes.NewReader(content)); res.StatusCode/100 != 2 {
			t.Fatalf("= %d %s, want it taken", res.StatusCode, body)
		}
		if got, err := os.ReadFile(filepath.Join(h.root, "homes/alice/f.txt")); !bytes.Equal(got, content) {
			t.Errorf("stored %d bytes (%v), want the %d that were sent", len(got), err, len(content))
		}
	})
}

// idleWriter remembers the deadlines it is given.
type idleWriter struct {
	*httptest.ResponseRecorder
	set []time.Time
}

func (w *idleWriter) SetReadDeadline(at time.Time) error {
	w.set = append(w.set, at)
	return nil
}

// A deadline is a call into the connection, or over HTTP/2 a message to it, and
// a fast upload is read thousands of times a second. It is moved when there is
// something to gain by it, and is gone when the body has ended, whatever is done
// with it then. With no limit it is lifted once and left alone.
func TestAnUploadsDeadlineIsNotSetForEveryRead(t *testing.T) {
	for idle, want := range map[time.Duration]int{time.Minute: 3, 0: 2} {
		s := &Server{cfg: Config{UploadIdle: idle}}
		w := &idleWriter{ResponseRecorder: httptest.NewRecorder()}
		r := httptest.NewRequest("PUT", "/api/files/x", iotest.OneByteReader(bytes.NewReader(hardenContent()[:10000])))
		punctual(s.patient(func(w http.ResponseWriter, r *http.Request) {
			if n, err := io.Copy(io.Discard, r.Body); n != 10000 || err != nil {
				t.Errorf("read %d, %v", n, err)
			}
		})).ServeHTTP(w, r)
		if len(w.set) != want || !w.set[len(w.set)-1].IsZero() {
			t.Errorf("with a limit of %v the deadline was set to %v, want %d of them and none at the end", idle, w.set, want)
		}
	}
}
