package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// How long an answer is waited for, from when the whole request has been sent to
// the first of what is said to it. Without one, a server that takes a connection
// and says nothing holds a command for ever, and a nightly script's pile up.
//
// A file sent is given much longer than anything else. The clock starts when the
// last of it has left here, and the server puts all of it safely on its disk
// before it answers, which for a large one on a busy disk is minutes and is not
// a server that has gone.
//
// Neither is a bound on the whole: how long a transfer takes is its size's to
// say.
const (
	answerWithin = 30 * time.Second
	storedWithin = 10 * time.Minute
)

// client is a server, and who we are to it.
type client struct {
	server, key string
	http        *http.Client
	upload      *http.Client // for a request that carries a file
}

func newClient(server, key string) *client {
	return newClientWithin(server, key, answerWithin, storedWithin)
}

func newClientWithin(server, key string, answer, stored time.Duration) *client {
	within := func(d time.Duration) *http.Client {
		// The default's own, for the bounds it has on connecting.
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = d
		return &http.Client{
			Transport: t,
			// The key is on every request, and a redirect would take it to wherever it
			// says.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &client{server: server, key: key, http: within(answer), upload: within(stored)}
}

// serverOf is an address as somebody types one.
func serverOf(v string) (string, error) {
	v = strings.TrimSpace(v)
	if !strings.Contains(v, "://") {
		v = "https://" + v
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errUsage("서버 주소가 아닙니다: " + v)
	}
	// What is sent there is a key, and over http it is anybody's on the way.
	if u.Scheme == "http" {
		if h := u.Hostname(); h != "localhost" && h != "127.0.0.1" && h != "::1" {
			return "", errUsage("https 주소여야 합니다: " + v)
		}
	}
	return u.Scheme + "://" + u.Host, nil
}

// refused is the server saying no, in a person's words where there are any.
type refused struct {
	status    int
	code, msg string
}

func (r *refused) Error() string {
	switch {
	case r.status == http.StatusUnauthorized:
		return "토큰이 더 이상 유효하지 않습니다. darak-cli login 으로 다시 로그인하세요"
	case strings.Contains(r.msg, "linked to this key's owner"):
		return "이 사람의 NAS 계정이 아직 연결되지 않았습니다. 웹에 회사 계정으로 한 번 로그인한 뒤 다시 하세요"
	case strings.Contains(r.msg, "may only read"):
		return "읽기 전용 토큰입니다. 바꾸려면 다시 로그인하세요"
	case strings.Contains(r.msg, "account cannot be used"):
		return "지금 쓸 수 없는 계정입니다. 관리자에게 문의하세요"
	case strings.HasPrefix(r.msg, "read-only"):
		return "읽을 수만 있는 폴더입니다"
	case r.status == http.StatusForbidden:
		return "권한이 없습니다"
	case r.status == http.StatusNotFound:
		return "없는 파일이나 폴더입니다"
	case r.status == http.StatusConflict && r.msg == "already exists":
		return "같은 이름이 이미 있습니다"
	case r.status == http.StatusInsufficientStorage:
		return "저장 공간이 부족합니다"
	case r.status == http.StatusServiceUnavailable:
		return "지금은 서버가 확인할 수 없습니다. 잠시 뒤에 다시 하세요"
	case r.status >= 300 && r.status < 400:
		return "서버가 다른 주소로 보냅니다. 서버 주소를 확인하세요"
	case r.msg != "":
		return r.msg
	}
	return fmt.Sprintf("서버가 거절했습니다 (%d)", r.status)
}

// ask sends one request. The answer's body is the caller's to close.
func (c *client) ask(ctx context.Context, method, at string, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.server+at, body)
	if err != nil {
		return nil, err
	}
	if size >= 0 && body != nil {
		req.ContentLength = size
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	cl := c.http
	if method == http.MethodPut { // which is a file, and nothing else here is
		cl = c.upload
	}
	res, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode/100 == 2 {
		return res, nil
	}
	defer res.Body.Close()
	no := &refused{status: res.StatusCode}
	var said struct{ Error, Code string }
	if raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10)); json.Unmarshal(raw, &said) == nil {
		no.msg, no.code = said.Error, said.Code
	}
	return nil, no
}

// tell sends something to be done and reads what was said of it into out.
func (c *client) tell(ctx context.Context, method, at string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	res, err := c.ask(ctx, method, at, body, -1)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return fmt.Errorf("darak 서버의 답이 아닙니다: %s", c.server)
	}
	return nil
}

// at is a route about a path.
func at(route, p string) string {
	parts := strings.Split(p, "/")
	for i, v := range parts {
		parts[i] = url.PathEscape(v)
	}
	return route + strings.Join(parts, "/")
}

type me struct {
	User string          `json:"user"`
	Key  map[string]bool `json:"key"`
}

type entry struct {
	Name    string    `json:"name"`
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

func (c *client) whoami(ctx context.Context) (me, error) {
	var v me
	err := c.tell(ctx, http.MethodGet, "/api/whoami", nil, &v)
	return v, err
}

// list is what is in a folder, or the one file that p is.
func (c *client) list(ctx context.Context, p string) ([]entry, bool, error) {
	// Asked for as a folder without reading one: a file answers its bytes, and
	// only its first is wanted of those.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.server+at("/api/files/", p), nil)
	if err != nil {
		return nil, false, err
	}
	res, err := c.ask(ctx, http.MethodGet, req.URL.RequestURI(), nil, -1)
	if err != nil {
		return nil, false, err
	}
	defer res.Body.Close()
	if res.Header.Get("ETag") != "" { // a file has one, and a folder's list does not
		t, _ := http.ParseTime(res.Header.Get("Last-Modified"))
		return []entry{{Name: path.Base(p), Size: res.ContentLength, ModTime: t}}, false, nil
	}
	var v struct{ Entries []entry }
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		return nil, false, fmt.Errorf("darak 서버의 답이 아닙니다: %s", c.server)
	}
	return v.Entries, true, nil
}
