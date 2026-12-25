package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lesomnus/roster/terminal"
)

// What a key may be given at a darak server, as the server knows it
// (internal/token).
const (
	mayRead  = "/darak.FileService/Read"
	mayWrite = "/darak.FileService/Write"
)

// kept is a sign-in, as it is remembered.
type kept struct {
	Server string `json:"server"`
	Token  string `json:"token"`
	Name   string `json:"name,omitempty"`
}

// keptAt is the file a sign-in is remembered in.
func keptAt() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "darak", "login.json"), nil
}

// remember writes a sign-in where only this person reads it. Beside it first and
// then in its place: a file that was already there keeps the mode it had, which
// may be anybody's.
func (e *env) remember(v kept) error {
	if err := os.MkdirAll(filepath.Dir(e.keep), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(e.keep), ".login-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	// On the disk before it has the name: the key it replaces is ended next, and a
	// machine that lost its power then would come back with neither.
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), e.keep)
}

func (e *env) remembered() (kept, error) {
	var v kept
	b, err := os.ReadFile(e.keep)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, fmt.Errorf("%s: 읽을 수 없습니다. 지우고 다시 로그인하세요", e.keep)
	}
	return v, nil
}

var errSignedOut = errors.New("로그인하지 않았습니다. darak-cli login <서버 주소>")

// signedIn is who we are: what the environment says, which is how a script says
// it, or else who signed in here.
//
// A server from the one and a key from the other would be a key sent to a server
// it is not for, so the environment says both or the file does.
func signedIn(e *env) (*client, error) {
	server, key := e.get("DARAK_SERVER"), e.get("DARAK_TOKEN")
	if server != "" && key != "" {
		at, err := serverOf(server)
		if err != nil {
			return nil, err
		}
		return newClient(at, key), nil
	}
	if key != "" {
		return nil, errUsage("DARAK_TOKEN 을 쓰려면 DARAK_SERVER 도 있어야 합니다")
	}
	v, err := e.remembered()
	if errors.Is(err, os.ErrNotExist) {
		return nil, errSignedOut
	}
	if err != nil {
		return nil, err
	}
	return newClient(v.Server, v.Token), nil
}

var notInName = regexp.MustCompile(`[^a-z0-9]+`)

// nameOf is a key's name made of whatever a machine is called: the service takes
// small letters, digits and single hyphens, beginning with a letter.
func nameOf(v string) string {
	v = strings.Trim(notInName.ReplaceAllString(strings.ToLower(v), "-"), "-")
	if v == "" || v[0] < 'a' {
		v = strings.TrimSuffix("cli-"+v, "-")
	}
	if len(v) > 40 {
		v = strings.TrimRight(v[:40], "-")
	}
	return v
}

// freshName is what a sign-in calls its key: the machine's name, or the one that
// was asked for, and a few letters that are this sign-in's alone. laptop-k3f7q is
// still the laptop to somebody reading their list.
//
// The letters are there because the key before this one is good until this one is
// kept, and no two of a person's keys have one name. The service says a name is
// taken only once the person has approved it, so a taken one cannot be found out
// and gone around: that would be asking them twice. `not` is the name of the key
// before it, which is the one it must not be; against any other it is one in
// thirty million.
//
// The service takes 63 letters and the web page 48; this is 46 at the most.
func freshName(v, not string) string {
	for {
		name := nameOf(v) + "-" + strings.ToLower(rand.Text()[:5])
		if name != not {
			return name
		}
	}
}

func login(ctx context.Context, e *env, args []string) error {
	var readOnly bool
	name, days := "", "90"
	rest, err := flags(args, map[string]*bool{"read-only": &readOnly}, map[string]*string{"name": &name, "days": &days})
	if err != nil {
		return err
	}
	if len(rest) > 1 {
		return errUsage("login 은 서버 주소 하나를 받습니다")
	}
	n, err := strconv.Atoi(days)
	if err != nil || n < 1 || n > 365 {
		return errUsage("-days 는 1 부터 365 까지입니다")
	}

	was, err := e.remembered()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	at := e.get("DARAK_SERVER")
	if at == "" {
		at = was.Server
	}
	if len(rest) == 1 {
		at = rest[0]
	}
	if at == "" {
		return errUsage("어느 서버인지 적어 주세요: darak-cli login https://nas.example.com")
	}
	if at, err = serverOf(at); err != nil {
		return err
	}
	if name == "" {
		host, _ := e.host()
		name = host
	}
	name = freshName(name, was.Name)

	// Where its people say yes is the server's to say, and the only thing asked of
	// it before there is a key.
	cl := newClient(at, "")
	var says struct {
		Terminal struct{ App, Account string }
	}
	if err := cl.tell(ctx, http.MethodGet, "/api/branding", nil, &says); err != nil {
		return err
	}
	if says.Terminal.Account == "" {
		return fmt.Errorf("%s 은 터미널 로그인을 지원하지 않습니다", at)
	}

	allow := []string{mayRead, mayWrite}
	if readOnly {
		allow = allow[:1]
	}
	account := terminal.Account{At: says.Terminal.Account, Http: &http.Client{Timeout: 10 * time.Second}}
	b, err := account.Begin(ctx, terminal.Asking{
		Name: name, App: says.Terminal.App, Allow: allow, DateExpired: time.Now().AddDate(0, 0, n),
	})
	if err != nil {
		return fmt.Errorf("로그인을 시작하지 못했습니다: %w", err)
	}
	fmt.Fprintf(e.err, "브라우저에서 이 주소를 열고 승인하세요:\n\n  %s\n\n코드: %s\n", b.VerificationUriComplete, b.UserCode)
	fmt.Fprintln(e.err, "열린 페이지에서 look it up 을 누르고 sign it in 을 누르면 됩니다.")
	fmt.Fprintln(e.err, "로그인부터 하라고 나오면 로그인한 뒤 위 주소를 다시 여세요. 기다리는 중…")

	key, err := account.Wait(ctx, b)
	if err != nil {
		return notApproved(err, at, name)
	}
	if err := e.remember(kept{Server: at, Token: key, Name: name}); err != nil {
		// There is a key and nowhere for it to be kept. It is ended, since nobody
		// will ever be shown it.
		_ = newClient(at, key).tell(context.WithoutCancel(ctx), http.MethodDelete, "/api/keys/this", nil, nil)
		return err
	}

	// A sign-in from here before this one is ended by it, and not left to be found
	// in a list by somebody wondering what it is. Only now: until the new key was
	// kept, saying no in the browser, or Ctrl-C here, left this machine signed in as
	// it was. One that cannot be ended is a leftover and not a sign-in that failed:
	// its name is said, for its person to end it on the web.
	if was.Token != "" && was.Server == at {
		err := newClient(at, was.Token).tell(ctx, http.MethodDelete, "/api/keys/this", nil, nil)
		if no, ok := errors.AsType[*refused](err); ok && no.status == http.StatusUnauthorized {
			err = nil // it had ended already
		}
		if err != nil {
			fmt.Fprintf(e.err, "\n이전 토큰 %s 을(를) 폐기하지 못했습니다. 웹의 '내 토큰' 에서 폐기하세요: %v\n", was.Name, err)
		}
	}

	who, err := newClient(at, key).whoami(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.err, "\n%s 로 로그인했습니다. 토큰 이름은 %s 이고 웹의 '내 토큰' 에 보입니다.\n", who.User, name)
	return nil
}

func notApproved(err error, at, name string) error {
	switch {
	case errors.Is(err, terminal.ErrDenied):
		return errors.New("승인하지 않아 로그인하지 않았습니다")
	case errors.Is(err, terminal.ErrExpired):
		return errors.New("승인 시간이 지났습니다. 다시 하세요")
	}
	if no, ok := errors.AsType[*terminal.Refused](err); ok {
		switch {
		case strings.Contains(no.Words, "more than you hold"):
			// The server is what lets somebody hold it, when they sign in there.
			return fmt.Errorf("먼저 웹에 회사 계정으로 한 번 로그인해야 합니다: %s\n로그인한 뒤 다시 하세요", at)
		case strings.Contains(no.Words, "already have a key"):
			return fmt.Errorf("%s 라는 이름의 토큰이 이미 있습니다. 다시 하면 다른 이름으로 합니다", name)
		}
	}
	return err
}

func logout(ctx context.Context, e *env, args []string) error {
	if len(args) > 0 {
		return errUsage("logout 은 인자를 받지 않습니다")
	}
	v, err := e.remembered()
	if errors.Is(err, os.ErrNotExist) {
		return errSignedOut
	}
	if err != nil {
		return err
	}
	// Ended there, and only then forgotten here: a file that is gone with its key
	// still good is a key nobody can find.
	err = newClient(v.Server, v.Token).tell(ctx, http.MethodDelete, "/api/keys/this", nil, nil)
	if no, ok := errors.AsType[*refused](err); ok && no.status == http.StatusUnauthorized {
		err = nil // it had ended already
	}
	if err != nil {
		return fmt.Errorf("토큰을 폐기하지 못해 로그아웃하지 않았습니다: %w", err)
	}
	if err := os.Remove(e.keep); err != nil {
		return err
	}
	fmt.Fprintln(e.err, "로그아웃했습니다. 토큰은 폐기했습니다.")
	return nil
}

func whoami(ctx context.Context, e *env, c *client, args []string) error {
	if len(args) > 0 {
		return errUsage("whoami 는 인자를 받지 않습니다")
	}
	v, err := c.whoami(ctx)
	if err != nil {
		return err
	}
	may := "읽기 전용"
	if v.Key["write"] {
		may = "읽기·쓰기"
	}
	fmt.Fprintf(e.out, "%s\t%s\t%s\n", v.User, c.server, may)
	return nil
}
