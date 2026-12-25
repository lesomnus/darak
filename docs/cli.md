# 터미널에서 — darak-cli

비밀번호 없이 터미널에서 NAS 파일을 다룬다.

```sh
go install github.com/lesomnus/darak/cmd/darak-cli@latest

darak-cli login https://nas.example.com
darak-cli ls me
darak-cli put report.pdf teams/design/
darak-cli get teams/design/report.pdf
```

`me` 는 NAS 의 내 폴더(`homes/<계정>`)다.

## 로그인

`login` 은 주소와 코드를 보여 주고 기다린다. 브라우저에서 그 주소를 열어 코드를 확인하고 승인하면 끝난다. 브라우저는 다른 컴퓨터의 것이어도 된다.

승인하면 만들어지는 것은 **내 토큰** 하나다. 웹의 **내 토큰** 목록에 `laptop-k3f7q` 처럼 이 컴퓨터의 이름으로 보이고, 거기서도 폐기할 수 있다. 뒤의 다섯 글자는 로그인할 때마다 다르다.

| | |
|---|---|
| `-read-only` | 읽기만 하는 토큰으로 |
| `-days 30` | 30 일짜리로 (기본 90, 최대 365) |
| `-name build-server` | 목록에 보일 이름. 여기에도 다섯 글자가 붙는다 |

`logout` 은 파일을 지우기만 하지 않고 **토큰을 폐기한다.**

같은 서버에 다시 로그인하면 앞의 토큰은 폐기된다. **새 토큰을 저장한 뒤에** 폐기하므로, 승인하지 않거나 시간이 지나거나 Ctrl-C 로 그만두면 로그인은 하기 전 그대로다. 앞의 토큰을 폐기하지 못하면 그 이름을 알려 주고, 새 로그인은 그대로 된다. 남은 것은 웹의 **내 토큰**에서 폐기한다.

토큰은 이 사용자만 읽을 수 있는 파일에 있다: Linux `~/.config/darak/login.json`, macOS `~/Library/Application Support/darak/login.json`.

처음이라면 웹에 회사 계정으로 한 번 로그인해야 한다. 그래야 NAS 계정이 연결된다. 안 했으면 `login` 이 그렇게 말한다.

## 명령

| | |
|---|---|
| `ls [-l] [경로]` | 목록 |
| `get [-f] <경로> [파일]` | 받기. 이미 있는 파일은 `-f` 가 있어야 덮어쓴다. 파일 자리에 `-` 를 쓰면 화면으로 |
| `put <파일> <경로>` | 올리기. 경로가 폴더면 그 안에. 파일 자리에 `-` 를 쓰면 표준 입력에서. 같은 이름이 있으면 바꾸고, 옛것은 휴지통으로 간다 |
| `mv <경로> <경로>` | 이름을 바꾸거나 옮긴다. 이미 있는 이름으로는 안 된다 |
| `mkdir <경로>` | 폴더 만들기 |
| `rm <경로>...` | 휴지통으로 |
| `whoami` | 누구로, 어디에, 무엇까지 |

폴더째 올리고 받는 것은 rclone 이 잘한다([`webdav.md`](webdav.md)).

## 스크립트에서

웹의 **내 토큰**에서 만든 토큰을 환경 변수로 준다. 둘 다 있어야 한다.

```sh
export DARAK_SERVER=https://nas.example.com
export DARAK_TOKEN=…            # 비밀 저장소에서
darak-cli put - teams/design/nightly.log < nightly.log
```

토큰을 명령줄 인자로는 받지 않는다. 셸 기록과 프로세스 목록에 남는다.

실패하면 0 이 아닌 값으로 끝난다: 잘못 썼으면 2, 나머지는 1.
