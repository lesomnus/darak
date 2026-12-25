// Command darak-cli is the files of a darak server from a terminal.
//
//	darak-cli login https://nas.example.com
//	darak-cli ls teams/design
//	darak-cli put report.pdf teams/design/
//
// It is a client of the same routes the page uses and knows nothing the page does
// not: which folder somebody may open is the server's to say, and the server's
// kernel's. What it adds is signing in without a password. It asks for a key at
// the account app the server names, the person says yes there in a browser, and
// the key is theirs: it is in their list on the web, and `logout` ends it.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

const usage = `쓰는 법: darak-cli <명령> [인자]

  login [주소]           브라우저에서 승인하고 로그인합니다
      -name <이름>         토큰의 이름 (기본: 이 컴퓨터의 이름). 뒤에 로그인마다 다른 글자가 붙습니다
      -read-only           읽기만 할 수 있게
      -days <일>           유효 기간 (기본 90, 최대 365)
  logout                 토큰을 폐기하고 지웁니다
  whoami                 누구로 로그인했는지

  ls [경로]              목록 (-l 크기와 시각까지)
  get <경로> [파일]      받기. 파일 자리에 - 를 쓰면 화면으로 (-f 덮어쓰기)
  put <파일> <경로>      올리기. 파일 자리에 - 를 쓰면 표준 입력에서
  mv <경로> <경로>       이름을 바꾸거나 옮깁니다
  mkdir <경로>           폴더를 만듭니다
  rm <경로>...           휴지통으로 보냅니다

경로는 teams/<팀>/… 또는 me/… 입니다. me 는 내 폴더(homes/<내 계정>)입니다.

스크립트에서는 로그인 대신 환경 변수로 줄 수 있습니다:
  DARAK_SERVER   서버 주소
  DARAK_TOKEN    토큰. 명령줄 인자로는 받지 않습니다 — 셸 기록과 프로세스 목록에 남습니다
`

// env is what a command is given of the world, so that a test can be one.
type env struct {
	in       io.Reader
	out, err io.Writer
	get      func(string) string
	// keep is where a sign-in is remembered.
	keep string
	host func() (string, error)
}

type command struct {
	run func(context.Context, *env, []string) error
	// signed is whether it needs somebody signed in, which is then done for it.
	signed func(context.Context, *env, *client, []string) error
}

var commands = map[string]command{
	"login":  {run: login},
	"logout": {run: logout},
	"whoami": {signed: whoami},
	"ls":     {signed: ls},
	"get":    {signed: get},
	"put":    {signed: put},
	"mv":     {signed: mv},
	"mkdir":  {signed: mkdir},
	"rm":     {signed: rm},
}

// errUsage is a command used wrongly; what it says is how.
type errUsage string

func (e errUsage) Error() string { return string(e) }

func run(ctx context.Context, e *env, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(e.out, usage)
		return nil
	}
	c, ok := commands[args[0]]
	if !ok {
		return errUsage("그런 명령은 없습니다: " + args[0])
	}
	if c.run != nil {
		return c.run(ctx, e, args[1:])
	}
	cl, err := signedIn(e)
	if err != nil {
		return err
	}
	return c.signed(ctx, e, cl, args[1:])
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	keep, err := keptAt()
	if err == nil {
		err = run(ctx, &env{in: os.Stdin, out: os.Stdout, err: os.Stderr, get: os.Getenv, keep: keep, host: os.Hostname}, os.Args[1:])
	}
	if err == nil {
		return
	}
	if ctx.Err() != nil {
		os.Exit(130)
	}
	fmt.Fprintln(os.Stderr, "darak-cli:", err)
	var u errUsage
	if errors.As(err, &u) {
		fmt.Fprintln(os.Stderr, "쓰는 법은 darak-cli help")
		os.Exit(2)
	}
	os.Exit(1)
}

// flags reads the flags a command has, wherever they are among its arguments. A
// value's name is in `values`. What begins with a dash and is no flag is refused
// rather than taken for a path: `rm -f x` must not go on to remove `x`.
func flags(args []string, bools map[string]*bool, values map[string]*string) ([]string, error) {
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(rest, args[i+1:]...), nil
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			rest = append(rest, a)
			continue
		}
		name, value, inline := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if b, ok := bools[name]; ok && !inline {
			*b = true
			continue
		}
		v, ok := values[name]
		if !ok {
			return nil, errUsage("그런 옵션은 없습니다: " + a)
		}
		if !inline {
			if i++; i >= len(args) {
				return nil, errUsage(a + " 뒤에 값이 없습니다")
			}
			value = args[i]
		}
		*v = value
	}
	return rest, nil
}
