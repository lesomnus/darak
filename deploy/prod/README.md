# 배포

```sh
cd deploy/prod
cp .env.example .env && $EDITOR .env
mkdir -p config secrets tls
# config/roster.yaml, config/usersync.yaml, secrets/seed.secret, tls/*.pem
docker compose up -d --build
```

전체 근거는 [nas-design.md ADR-9](../../nas-design.md)에 있습니다. 여기서는 운영에 필요한 것만 적습니다.

---

## usersync 버전 고정

usersync는 아직 태그된 릴리즈가 없어서 **커밋 해시**로 고정합니다. 고정하는 곳은
[`Dockerfile`](Dockerfile)의 `ARG USERSYNC_PIN` **한 줄뿐**이고, 그 위의 주석에 그
커밋이 무엇을 담고 있는지 적혀 있습니다. 올릴 때는 그 줄을 고치세요. 릴리즈 태그가 생기면
태그로 바꾸는 편이 낫습니다 — 해시는 브랜치가 움직여도 유효하지만, 무엇이 들어있는지는
말해주지 않습니다.

다른 버전을 한 번 시험해 볼 때만 `.env`나 셸에 `USERSYNC_VERSION`(커밋 해시나 태그)을 주고
`docker compose build`를 합니다. 없거나 비어 있으면 Dockerfile의 고정 버전입니다. 이 값을
남겨 두면 CI가 시험한 것과 다른 usersync가 이미지에 들어가고, Dockerfile의 고정을 올려도
따라가지 않습니다.

### 베이스 이미지와 CI의 액션

이것들도 태그가 아니라 내용으로 고정합니다. Dockerfile의 `FROM`은 `이미지:태그@sha256:…`이고,
`.github/workflows`의 `uses:`는 커밋 해시에 릴리즈를 주석으로 답니다. 태그는 게시한 쪽이 언제든
옮길 수 있는데, 이미지를 올리고 서명하는 작업이 그 태그를 그대로 실행하기 때문입니다. 다이제스트는
플랫폼 하나의 것이 아니라 **인덱스**의 것이어야 합니다 — CI는 amd64로, arm64 장비에서는 arm64로
빌드합니다(`docker buildx imagetools inspect <이미지:태그>`의 맨 위 `Digest`). 손으로 올릴 필요는
없습니다. Renovate가 새 릴리즈와 다이제스트를 PR로 올리고, 그 PR을 검토해서 병합하는 것이 고정을
옮기는 방법입니다. `FROM`의 Debian 보안 갱신도 그 PR로 들어옵니다.

---

## 무엇이 유지되고, 무엇이 유지되지 않는가

| | |
|---|---|
| `DARAK_DATA` → `/srv/data` | 파일. 실제 데이터셋(bind), docker 볼륨이 아닙니다 |
| `samba` 볼륨 → `/var/lib/samba` | tdbsam. **비밀번호는 roster에서 재생성할 수 없습니다** |
| `state` 볼륨 → `/var/lib/darak` | 공유 링크 토큰, 활동 기록, 닫힌 세션 기록, SSO 로그인 기록과 이력 |
| `DARAK_CONFIG` → `/etc/darak` (ro) | roster.yaml, usersync.yaml — **입력**이지 상태가 아닙니다 |
| **`/etc/passwd`** | **유지되지 않습니다.** 부팅마다 roster에서 재구성됩니다 |

마지막이 이 배포의 핵심이고, 설명은 [ADR-9](../../nas-design.md)에 있습니다. 요점만 말하면: 데이터는 소유자를 **번호로** 알고, roster가 그 번호를 고정하므로, 이름을 붙이는 기록은 언제든 다시 만들 수 있습니다.

직접 확인하려면 컨테이너를 통째로 지우고 다시 올린 뒤 아무 파일이나 `stat` 해보세요. 소유자가 그대로입니다.

## 프로세스 하나가 죽으면

컨테이너 안에는 darak 말고도 둘이 더 돕니다. `winbindd`가 없으면 비밀번호 로그인이 전부 실패하고, `usersync watch`가 없으면 새 계정이 웹에 나타나지 않습니다. 셋 다 entrypoint의 자식이고, **하나라도 끝나면 컨테이너가 끝납니다.** 헬스체크는 darak에게만 묻기 때문에 나머지 둘이 죽은 것을 알지 못합니다.

- 다시 띄우는 것은 **재시작 정책**입니다. 이 compose 파일의 `restart: unless-stopped`가 그것이고, `docker run`으로 직접 띄운다면 `--restart unless-stopped`를 주어야 합니다. 없으면 멈춘 채로 있습니다.
- 무엇이 끝났는지는 로그에 한 줄로 남습니다. 이때 종료 코드는 1이고, darak이 스스로 끝났을 때는 darak의 것입니다.

  ```
  fatal: winbindd ended with status 137; stopping darak and ending the container, for its restart policy to start it again
  ```

- 그때도 darak은 받고 있던 업로드를 30초까지 마저 받고 끝납니다.
- 재시작은 처음 기동과 같은 순서를 밟습니다. 그 사이 `roster.yaml`이 잘못 고쳐져 있었다면 기동이 거부됩니다. `usersync watch`는 잘못된 roster 때문에 끝나지는 않지만(마지막으로 읽힌 것을 유지합니다), `usersync.yaml`의 `mode`가 `manage`에서 바뀌면 끝나고, 컨테이너가 새 mode로 다시 뜹니다.

`docker stop`은 darak에게 전달됩니다. 받고 있던 업로드를 30초까지 기다리고, 한 번 더 신호를 보내면(`docker kill -s TERM`) 바로 끝납니다.

darak이 멈춘 듯 대답하지 않을 때는 `docker kill -s QUIT`입니다. 모든 고루틴이 어디에 있는지를 로그에 쓰고 종료 코드 2로 끝나며, 컨테이너도 그렇게 끝나고 재시작 정책이 다시 띄웁니다. 그 로그가 원인을 찾을 자료입니다.

## 이름과 로고

상단 바 왼쪽과 로그인 화면, 그리고 브라우저 탭 제목에 들어갑니다. 둘 다 선택이고, 아무것도 주지 않으면 기본 글리프에 `파일 서버`입니다.

```
DARAK_BRAND_NAME=다락 연구소
DARAK_BRAND_LOGO=/etc/darak/logo.svg
```

- 로고 파일은 **컨테이너가 볼 수 있는 경로**여야 합니다. `DARAK_CONFIG`가 `/etc/darak`로 마운트되므로 거기에 두고 그 경로로 부르는 것이 가장 간단합니다.
- 확장자로 형식을 정합니다: `.svg .png .jpg .jpeg .webp .gif .avif .ico`. 다른 것은 **기동 실패**입니다. 없는 파일, 빈 파일, 1 MiB 초과도 마찬가지입니다 — 구석에 깨진 이미지가 뜬 채로 일주일이 지나는 것보다 낫습니다.
- **시작할 때 한 번 읽어 메모리에 둡니다.** 파일을 바꿨으면 재시작해야 반영됩니다.
- **테마를 따라가지 않습니다.** `<img>`로 그리므로 페이지의 CSS 바깥에 있고, `currentColor`도 `data-theme`도 보지 못합니다. 밝은 배경과 어두운 배경 양쪽에서 읽히는 색을 쓰거나, 로고 안에서 `@media (prefers-color-scheme: dark)`를 직접 처리하는 SVG를 쓰세요(이 경우 페이지의 테마 스위치가 아니라 **OS 설정**을 따라갑니다).
- 이름은 로고 옆에 **HTML 텍스트**로 그려집니다. 좁은 화면에서는 숨고, 길면 줄임표가 붙습니다. 그래서 글자가 박힌 이미지보다 글리프 + `DARAK_BRAND_NAME` 쪽이 대개 낫습니다.

두 라우트 다 **세션이 없습니다**(`GET /api/branding`, `GET /api/branding/logo`). 로그인하기 전 화면에 걸리는 것이라 그럴 수밖에 없고, 노출되는 것은 조직 이름과 그림 하나입니다.

## 회사 계정으로 로그인 (SSO)

선택입니다. `DARAK_OIDC_ISSUER`가 비어 있으면 버튼도 없고 `/api/sso/login`과 `/api/sso/callback`은 404이며(`/api/sso/notice`는 언제나 200이고, 이때는 늘 빈 답 `{"kind":""}`입니다), 지금까지처럼 모두 비밀번호로 들어옵니다.

```
DARAK_OIDC_ISSUER=https://sso.example.com
DARAK_OIDC_CLIENT_ID=...
DARAK_OIDC_REDIRECT_URL=https://darak.example.com/api/sso/callback
DARAK_OIDC_EMAIL_DOMAINS=example.com
DARAK_OIDC_CLIENT_SECRET_FILE=/run/secrets/oidc_client_secret
```

`DARAK_OIDC_EMAIL_DOMAINS`는 **필수**이고, 없으면 기동을 거부합니다. 주소가 계정을 정하므로, 이 조직이 관리하지 않는 도메인의 주소는 읽지도 않아야 합니다.

### 켜도 바뀌지 않는 것

**퇴사 처리는 여전히 `roster.yaml` 한 줄입니다.** IdP는 "이 사람이 누구인가"만 답하고, 그 계정이 지금 로그인해도 되는지는 **매 로그인마다 tdbsam에** 묻습니다. `status: disabled` → `usersync apply` → tdbsam `D` 플래그 → SMB·비밀번호·SSO가 동시에 닫힙니다. IdP를 잠글 필요도 없고, IdP만 잠가서 절반만 닫히는 상태도 만들 수 없습니다.

**비밀번호 경로는 그대로 있습니다.** SSO는 추가 경로입니다. IdP 계정이 없는 사람도, IdP가 죽어 있는 동안에도 들어올 수 있습니다.

**SMB는 아무것도 바뀌지 않습니다.** SMB 인증에는 OIDC 토큰이 들어갈 자리가 없습니다. 그래서 **이 기능은 서버를 인터넷에 노출해도 된다는 뜻이 아닙니다** — SMB 경로는 여전히 비밀번호 하나입니다.

### 어느 계정인가

계정은 roster가 정합니다(lesomnus/darak#59).

1. **이름.** IdP가 확인한 주소(허용 도메인이고 `email_verified`가 거짓이 아닌 것)의 `@` 앞부분이 계정 이름입니다. 그 계정이 있으면 들어옵니다. 없으면 "관리자에게 요청해 주세요"가 나오고, 아무것도 기록되지 않습니다 — darak은 계정을 만들지 않습니다.
2. **사람.** roster의 사용자 항목에 `sso_subject`(그 사람의 IdP `sub`)가 있으면 **이름과 번호가 둘 다** 맞아야 들어옵니다.

```yaml
users:
  - { name: alice, uid: 3001, sso_subject: 01a08b1a-3bb3-8fbb-9102-f4c0ebcc253c }
```

번호는 운영 페이지의 **회사 계정(SSO)** 패널에서 그 사람의 최근 로그인을 보고 옮겨 적습니다. roster(git)에서만 바꿀 수 있고 live layer로는 바꿀 수 없습니다. 이 키를 쓰려면 웹과 SMB 양쪽의 usersync가 그것을 알아야 합니다(usersync#44 이후).

주소들이 서로 다른 두 계정을 가리키면 고르지 않고 거부합니다. roster를 읽을 수 없으면 로그인을 거부합니다("잠시 후 다시") — 번호가 적혔는지 모르는 채로 들여보내지 않습니다.

SSO 설정은 웹에서 바꿀 수 없고, 그럴 라우트도 없습니다. 관리 페이지에서 발급자를 바꿀 수 있으면 그 페이지가 곧 자기 자신에게 계정을 발급하는 경로가 됩니다.

#### 번호를 적지 않은 계정의 위험

**그 주소를 가진 사람이면 누구나 들어옵니다.** 회사가 퇴사자의 주소를 나중에 다른 사람에게 주면, roster의 그 계정이 살아 있는 동안 새 사람이 그 계정으로 들어옵니다. 이것은 막지 않고 운영으로 다룹니다.

- 퇴사 때 `status: disabled`. 지금도 하는 절차이고, SMB·비밀번호·SSO가 함께 닫힙니다.
- 주소를 다시 줄 때는 새 사람에게 새 계정 이름을 주거나, 계정에 `sso_subject`를 적습니다.
- **IdP에서 사람이 자기 `upn`이나 `preferred_username`을 바꿀 수 없어야 합니다.** darak은 `email`과 함께 이 둘도 주소로 읽으므로, 바꿀 수 있으면 허용 도메인의 남의 주소를 적어 넣고 그 사람의 계정으로 들어올 수 있습니다. IdP가 `email_verified: false`라고 말하는 로그인에서는 셋 다 읽지 않지만, `true`이거나 아무 말이 없으면 읽습니다. 켜기 전에 IdP 설정에서 확인하세요. 확인할 수 없으면 계정마다 `sso_subject`를 적으세요 — 번호까지 맞아야 하므로 주소를 바꿔도 들어올 수 없습니다.
- IdP에서 남의 주소를 바꿀 수 있는 사람은 그 이름의 계정으로 들어올 수 있습니다. IdP를 믿는다는 전제와 같습니다.

다른 사람이 같은 계정에 로그인하면 로그(`a different person signed in to an account with the company account`)와 `identity-journal.jsonl`에 남습니다.

### 멀티테넌트 발급자는 쓸 수 없습니다

`/common`, `/organizations`, `/consumers` 발급자는 기동을 거부합니다. 그 발급자들은 **아무 디렉터리의 토큰이나 정상 검증**하며, 각 테넌트가 자기 사용자에게 붙인 주소를 그대로 주장합니다. 테넌트 id가 들어간 발급자(`.../<tenant-id>/v2.0`)는 `iss` 검사가 디렉터리를 고정합니다.

### 발급자 바꾸기

계정이 주소의 이름으로 정해지므로, 발급자를 바꿔도 이름만 적힌 계정은 그대로 이어집니다. `sso_subject`를 적은 계정은 새 발급자의 번호로 고쳐야 합니다 — `sub`는 발급자마다 다릅니다. 개인 키는 각자 새 발급자로 웹에 한 번 로그인한 뒤부터 다시 됩니다.

### 시크릿

`DARAK_OIDC_CLIENT_SECRET_FILE`로 경로를 주거나, 값만 있다면 `DARAK_OIDC_CLIENT_SECRET`에 넣으면 entrypoint가 상태 디렉터리에 0600으로 쓰고 변수를 지웁니다. 값으로 주면 컨테이너 설정에는 남으므로 `docker inspect`를 할 수 있는 사람은 읽습니다.

경로는 **컨테이너 안의 경로**이고, 이 compose 파일은 `/run/secrets`에 아무것도 마운트하지 않습니다. `DARAK_OIDC_CLIENT_SECRET_FILE`, `DARAK_TOKEN_ROSTER_KEY_FILE`, `DARAK_COOKIE_KEY_FILE`을 쓰려면 그 파일을 직접 마운트해야 합니다. `docker-compose.yaml` 옆에 `docker-compose.override.yaml`을 두면 compose가 함께 읽습니다. 쓰는 것만 적으세요 — 호스트에 없는 경로를 적으면 docker가 그 이름의 빈 디렉터리를 만듭니다.

```yaml
services:
  darak:
    volumes:
      - ./secrets/oidc_client_secret:/run/secrets/oidc_client_secret:ro
      - ./secrets/roster-key:/run/secrets/roster-key:ro
```

**명령줄 인자로는 절대 들어가지 않고, 환경변수로 남지도 않습니다.** argv는 `/proc`으로 누구나 읽고, 헬퍼 프로세스는 서버에서 exec되어 환경을 물려받으므로 — 환경에 남겨두면 이 서버가 권한으로 갈라놓으려는 바로 그 사용자들이 자기 헬퍼의 `/proc/self/environ`으로 읽을 수 있습니다. 값으로 준 비밀은 컨테이너의 1번 프로세스인 entrypoint의 `/proc/1/environ`에는 남고, 그것은 root만 읽습니다.

### 이전 버전에서 올릴 때

예전에는 첫 SSO 로그인 때 `sub`를 계정에 고정하고(`identities.json`), 맞지 않으면 승인 대기로 보냈습니다. 이제 그 파일은 `sso-logins.json`이 아직 없을 때 **한 번 읽어** 지금 발급자에서의 `sub`만 가져옵니다(배포 뒤에도 키가 끊기지 않게). 고치지도 지우지도 않으므로, 이전 이미지로 되돌리면 그대로 다시 쓰입니다. 승인 대기열(`identity-requests.json`)은 읽지 않습니다.

더는 쓰지 않는 설정입니다.

| 설정 | 이제 |
|---|---|
| `DARAK_SSO_FORWARD_AUTH=1` | 기동을 거부합니다. 프록시의 `/api/sso/forward` 라우트도 지웁니다 |
| `DARAK_OIDC_TENANT` | 무시합니다. 멀티테넌트 발급자는 아예 거부합니다 |
| `DARAK_OIDC_PREVIOUS_ISSUER` | 무시합니다. 이 이미지로 바꾼 뒤에 발급자 클라이언트의 `identities` scope도 빼도 됩니다 |
| `DARAK_SSO_TRUST_EMAIL` | 무시합니다. 기본 동작이 되었습니다 |

### 개인 키 — 비밀번호 없이 스크립트에서

사람이 신원 서비스([lesomnus/roster](https://github.com/lesomnus/roster))에서 만든 키로 파일 API를 쓸 수 있게 합니다. darak은 키를 만들지도 보관하지도 않습니다. SSO 발급자가 그 서비스의 것이어야 합니다 — 로그인이 키의 주인을 계정에 연결합니다. 그래서 `DARAK_OIDC_ISSUER` 없이 `DARAK_TOKEN_*`를 주면 기동을 거부합니다.

```
DARAK_TOKEN_ROSTER=http://roster:8081                 # server.http. allow_web 이 켜져 있어야 합니다
DARAK_TOKEN_ROSTER_KEY_FILE=/run/secrets/roster-key   # 이 서버가 거기서 쓰는 키. 마운트는 위의 "시크릿"
DARAK_TOKEN_ROSTER_TENANT=acme
DARAK_TOKEN_ROSTER_GROUP=nas-people                   # 로그인한 사람을 넣을 그룹
DARAK_TOKEN_ROSTER_APP=nas                            # 그쪽에서 이 서버의 이름
DARAK_TOKEN_ROSTER_ACCOUNT=https://account.example.com   # 그쪽의 계정 앱. account.terminal 이 켜져 있어야 합니다
```

`DARAK_TOKEN_AUDIENCE=https://nas.example.com/api` 를 더하면 **사내 앱이 로그인한 사람의 권한으로** 파일을 씁니다. 값은 발급자에서 이 API 를 부르는 이름이고 **URL 형식**이어야 합니다 — Hydra 는 `urn:…` 끼리 구분하지 못해서, 어느 앱이 이 API 를 쓸 수 있는지를 로그인 앱의 검사에만 기대게 됩니다. 앱 쪽에서 할 일은 [`docs/apps.md`](../../docs/apps.md).

키가 있으면 `/dav/` 로 WebDAV 도 됩니다(rclone 등, [`docs/webdav.md`](../../docs/webdav.md)). 프록시가 `PROPFIND`·`MKCOL`·`MOVE` 를 막지 않아야 합니다.

`DARAK_TOKEN_ROSTER_APP`·`DARAK_TOKEN_ROSTER_ACCOUNT` 를 주면 웹에 **내 토큰** 메뉴가 생깁니다. 이름·권한·기한을 고르고 계정 앱에서 본인이 승인하면 키가 한 번 보입니다. 이 서버가 계정 앱의 공개 주소에 닿아야 합니다. 주지 않으면 사람이 계정 앱에서 직접 만듭니다.

그쪽에서 한 번 해 둘 것:

```sh
roster --as admin app install --tenant acme --administer <관리자> \
  --allow /payday.TokenService/Introspect,/roster.HolderService/Reaches,/roster.HolderService/Get \
  --serves '/darak.*/*' nas
roster --as admin role add @acme/nas-files '{"app":"@acme/nas","methods":["/darak.FileService/Read","/darak.FileService/Write"]}'
roster --as admin group add @acme/nas-people '{"app":"@acme/nas"}'
roster --as admin binding add '{"role":"@acme/nas-files","group":"@acme/nas-people"}'
roster --as admin control key add --narrowed nas      # DARAK_TOKEN_ROSTER_KEY_FILE 에
```

키는 **본인이 가진 만큼만** 만들 수 있으므로 그룹이 필요합니다. darak은 회사 계정으로 로그인한 사람을 그 그룹에 넣습니다. 파일 권한을 주는 것이 아닙니다 — 키로도 본인이 열 수 있는 것만 열립니다.

서비스가 멈추면 키만 안 되고, 로그인한 세션·비밀번호·SMB는 그대로입니다. 무엇이 열리고 어떤 코드로 답하는지는 [`docs/http-api.md` §2.6](../../docs/http-api.md).

### 백업

`sso-logins.json`은 계정마다 마지막으로 SSO로 로그인한 사람의 기록이고, 키가 어느 계정의 것인지 찾는 데 쓰입니다. 잃으면 각자 웹에 한 번 다시 로그인할 때까지 **키만** 안 되고, 로그인·파일·SMB는 영향이 없습니다. `identity-journal.jsonl`은 누가 언제 어느 계정에 처음 로그인했는지의 기록입니다.

## 운영 페이지

`admin` POSIX 그룹에 속한 사용자만 웹에서 **관리** 버튼을 보고 `/api/admin/*`를 쓸 수 있습니다.
`.env`에서 지정합니다:

```
DARAK_ADMIN_MEMBERS=skim,jlee
```

- **비워두면 아무도 못 씁니다.** 그게 기본값입니다.
- 이름은 `roster.yaml`에 선언된 계정이어야 합니다. 그룹은 usersync가 각 사용자의 보조 그룹을
  세팅한 **뒤에** 적용되므로 재조정에 지워지지 않습니다.
- 멤버십은 **요청마다** 다시 확인합니다. `gpasswd -d`로 빼면 즉시 잃습니다 — 세션이 12시간이라
  로그인 시점에 판정해 두면 권한을 뺏은 뒤에도 하루가 남기 때문입니다.
- `DARAK_ADMIN_GID`(기본 2000)는 **첫 기동 전에만** 바꾸세요. 이 gid는 파일에 남지는 않지만,
  번호가 움직이면 그 안에 있던 사람들을 더 이상 가리키지 않습니다.

| | |
|---|---|
| 조회 | 사용자·팀, uid/gid, SMB 상태, 디스크 용량, 사용자별 사용량, `usersync audit` 결과 |
| 변경 | SMB 계정 잠금/해제, 비밀번호 재설정, 초기 비밀번호 조회 (계정 정보는 tdbsam만 바뀌고, 잠금과 재설정은 그 계정의 웹 세션도 닫습니다), **모든 팀의 구성원** |
| **불가** | 계정 생성·삭제, uid 변경, `status` 변경, 소유자 지정 — `roster.yaml`을 고쳐 커밋하고 재시작하세요 |

### 비밀번호

신규 사용자에게 넘길 **초기 비밀번호는 사용자 목록에서 바로 확인**할 수 있습니다(`초기 비밀번호` 버튼). 노드에 들어가 `usersync passwd`를 칠 필요가 없습니다.

그 값은 저장된 것을 읽는 것이 아니라 **시드 + 계정명으로 다시 계산**한 것입니다. 그래서:

- **본인이 바꾼 뒤에는 알 수 없습니다.** 버튼은 "변경됨"만 표시합니다.
- 화면에 값이 떴다면 **실제로 통하는 값입니다** — 내보내기 전에 `ntlm_auth`로 검증합니다. `usersync passwd`를 직접 치면 이미 바뀐 계정에도 옛 값을 그대로 출력하므로, 이쪽이 노드에서 치는 것보다 정확합니다.
- 조회는 **호출할 때마다 로그에 남습니다**(누가, 누구의 것을).

> **지금 비밀번호를 보는 방법은 없습니다.** tdbsam에는 NT 해시만 있고 되돌릴 수 없습니다 — root라도, 어떤 라우트를 추가하더라도 마찬가지입니다. 잊어버린 사람에게는 재설정이 유일한 답입니다.

비밀번호 재설정은 **잊어버린 사람을 위한 것**입니다. 평소에는 각자 ☰ 메뉴 → **비밀번호 변경**으로 직접 바꿉니다(지금 비밀번호를 요구하고, 그 사람의 다른 웹 세션을 닫습니다). 관리자든 본인이든 바뀌는 곳은 tdbsam 하나이므로 SMB 비밀번호가 같이 바뀝니다. 관리자가 재설정하면 그 계정으로 열려 있던 웹 세션이 모두 닫히므로, 비밀번호가 샜을 때도 재설정이면 됩니다(관리자가 자기 것을 재설정했을 때는 그 화면만 남습니다).

## 팀 소유자

관리자와는 **다른 축**입니다. roster에서 팀별로 지정하고, 그 사람은 **자기 팀의 구성원 추가·제외만**
할 수 있습니다. 운영 페이지의 나머지는 못 봅니다.

```yaml
groups:
  - name: team-a
    gid: 10001
    owners: [skim]      # POSIX: /etc/gshadow 관리자 필드에 반영됨
```

관리자라고 자동으로 소유자가 되지는 않습니다. 어떤 팀을 실제로 운영하는 관리자는 다른 사람과
똑같이 `owners`에 적으세요 — 그러지 않으면 "이 팀은 누가 책임지나"에 답할 수 없습니다.

소유자가 웹에서 구성원을 바꾸면 `roster.yaml`이 아니라 **live 레이어**(`DARAK_LIVE_OVERLAY`)에
기록되고, usersync가 몇 초 안에 roster 위에 덮어써 적용합니다. git에 선언된 구성원도 웹에서
뺄 수 있고(회수), 관리자는 소유자·읽기 그룹을 바꾸고 계정을 즉시 정지할 수 있습니다.
계정 생성·uid는 여전히 roster에서만 합니다. 근거는 [ADR-1 개정(2026-12-12)](../../nas-design.md).

live 레이어를 쓰려면 세 곳이 같은 경로를 가리켜야 합니다:

| | |
| --- | --- |
| `usersync.yaml` | `overlay: /var/lib/darak-live/roster.live.json` |
| `.env` | `DARAK_LIVE_OVERLAY=/var/lib/darak-live/roster.live.json`, `DARAK_LIVE_STATUS=/var/lib/darak-live/status` |
| SMB 쪽 `usersync watch` | `--status-dir /var/lib/darak-live/status --status-name <이름>` |

**`live` 볼륨은 백업 대상입니다.** 웹에서 준 권한과 정지는 거기에만 있습니다 — 잃어도 계정과
파일 소유는 그대로지만, 그 권한이 사라지고 정지가 풀립니다.

사용자별 사용량은 백그라운드에서 잽니다(`-usage-interval`, 기본 30분). ZFS면 `zfs userspace`가
즉답하고, 아니면 트리를 한 번 순회합니다. 페이지는 마지막 측정값을 잰 시각과 함께 보여줍니다.

---

## 반드시 확인할 것

**userns-remap이 꺼져 있어야 합니다.** 켜져 있으면 컨테이너의 uid 3001이 디스크에서는 다른 번호가 되고, 이 서버가 쓰는 모든 파일이 roster가 이름 붙이지 않은 번호의 소유가 됩니다. **아무것도 그 시점에 실패하지 않습니다** — 몇 달 뒤 "내 파일이 안 열린다"로 나타납니다.

darak이 기동 시 `/proc/self/uid_map`을 읽어 **거부**하므로 사고로 이 상태가 되지는 않습니다. 확인하려면:

```sh
grep userns-remap /etc/docker/daemon.json    # 없어야 정상
docker compose exec darak cat /proc/self/uid_map   # "0 0 4294967295"
```

**TLS가 필요합니다.** 세션 쿠키가 `Secure`라서 평문 HTTP에서는 브라우저가 되돌려 보내지 않습니다 — 로그인이 성공한 것처럼 보이고 아무 일도 일어나지 않습니다. `DARAK_TLS_CERT`/`DARAK_TLS_KEY`를 주거나, 앞단이 종단한다면 `DARAK_BEHIND_PROXY=1`을 명시하세요. 둘 다 없으면 기동을 거부합니다. `DARAK_BEHIND_PROXY=1`이 먼저입니다 — 이 값이 있으면 평문 HTTP로 뜨고 인증서와 키는 보지 않으므로, 두 경로는 그대로 두어도 됩니다.

**헬스체크 주소는 정하지 않아도 됩니다.** 컨테이너의 헬스체크(`Dockerfile`의 `HEALTHCHECK`)가 다음 순서로 주소를 고릅니다.

1. `DARAK_HEALTH_URL` — 비어 있으면 없는 것으로 봅니다
2. `/run/darak-health-url` — entrypoint가 HTTP인지 HTTPS인지 정한 뒤 적어 둔 주소
3. `http://localhost:8080/`

**로그 수준은 `DARAK_LOG_LEVEL`입니다.** `debug`·`info`·`warn`·`error` 중 하나이고 기본은 `info`입니다. 다른 값이면 기동을 거부합니다. `debug`는 통하지 않는 키를 왜 거절했는지(만료, 발급자가 알리지 않은 알고리즘, 다른 API의 토큰 등)를 더 적습니다. 원인을 찾을 때만 켜세요 — 틀린 키는 누구나 얼마든지 보낼 수 있어 로그가 그것으로 찹니다. `warn`·`error`로 올리면 비밀번호를 바꾸거나 초기 비밀번호를 본 기록도 빠집니다.

**시드 파일은 호스트에서 `0600`으로 두세요.** 읽기 전용으로 마운트되므로 컨테이너가 고칠 수 없고, usersync가 기동할 때마다 경고합니다.

```sh
chmod 600 secrets/seed.secret
```

## 리버스 프록시 뒤에 둘 때

darak은 **경로 하나를 통째로** 받아야 합니다. 세 종류가 한 포트에 있고, 셋 다 같은 곳으로 가야 합니다:

| 경로 | 무엇 |
| --- | --- |
| `/api/…` | API 전부 — 로그인, 파일, 공유, 운영, 팀 |
| `/s/…` | 공유 링크. **로그인하지 않은 사람이 여는 곳**이라 인증을 앞단에서 걸면 안 됩니다 |
| 그 외 | 브라우저 인터페이스. 알 수 없는 경로는 `index.html`을 돌려주므로 `/homes/alice` 같은 깊은 링크가 새로고침에도 살아 있습니다 |

```nginx
server {
    listen 443 ssl;
    server_name files.example.com;
    ssl_certificate     /etc/ssl/files.pem;
    ssl_certificate_key /etc/ssl/files.key;

    # 업로드는 통짜 파일입니다. 기본값은 1MB이고, 버퍼링을 켜두면 nginx가
    # 파일 전체를 디스크에 받아쓴 뒤에야 darak에 넘깁니다.
    client_max_body_size 0;
    proxy_request_buffering off;

    location / {
        proxy_pass http://127.0.0.1:8080;
        # $host가 아니라 $http_host입니다. $host는 포트를 버리고, 공유 링크는
        # 요청의 Host로 만들어지므로 표준 포트가 아닌 곳에 두면 열리지 않는
        # 주소가 발급됩니다.
        proxy_set_header Host              $http_host;
        # 이게 없으면 공유 링크가 http://로 발급됩니다.
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_http_version 1.1;
    }
}
```

그리고 `.env`에 `DARAK_BEHIND_PROXY=1`을 주세요. TLS 설정은 지우지 않아도 됩니다. 세션 쿠키는 프록시 뒤에서도 `Secure`로 남습니다 — 브라우저와 프록시 사이가 HTTPS이므로 그게 맞습니다.

**프록시가 `Host`를 바꾼다면 `-trusted-origin`이 필요할 수 있습니다.** darak은 다른 출처의 페이지가 시킨 변경을 403으로 거절합니다. 요즘 브라우저는 출처가 같은지를 직접 알려 주지만(`Sec-Fetch-Site`), 2023년 이전 브라우저와 평문 HTTP로 연 브라우저는 알려 주지 않아서 `Origin`을 `Host`와 비교합니다. 프록시가 `Host`를 바꾸면 둘이 달라져, 그 브라우저에서는 로그인부터 403이 됩니다. 위 설정처럼 `$http_host`를 넘기면 필요 없고, 공유 링크 주소도 `Host`로 만들어지므로 그쪽이 먼저입니다. 넘길 수 없을 때만 사람들이 여는 주소를 줍니다. 값은 `scheme://host[:port]`이고 경로와 끝의 `/`는 없어야 하며, 여러 번 줄 수 있습니다. 적은 출처의 페이지는 로그인한 사람으로 무엇이든 바꿀 수 있으므로 **다른 서비스의 주소는 적지 마세요.**

`.env`에 없는 플래그는 컨테이너의 인자로 줍니다. 이미지가 만든 인자 뒤에 그대로 붙습니다. `docker-compose.override.yaml`에:

```yaml
services:
  darak:
    command: ["-trusted-origin=https://files.example.com"]
```

**HSTS는 꺼져 있고, 켜려면 `-hsts=24h`처럼 기간을 줍니다**(위와 같이 `command`에). 브라우저가 그동안 이 호스트를 HTTPS로만 엽니다.

> **켜기 전에 인증서 갱신이 자동인지 확인하세요.** 켠 뒤에 인증서가 만료되거나 사설 인증서로 바뀌면 브라우저가 경고를 넘어가게 해 주지 않아서, 고칠 때까지 아무도 웹을 열 수 없습니다. 플래그를 지워도 풀리지 않습니다 — 각 브라우저가 마지막으로 받은 기간이 지나야 잊습니다. 짧게 시작해서 늘리세요. 포트를 가리지 않으므로 같은 호스트 이름의 다른 포트에서 평문 HTTP로 도는 서비스도 그 브라우저에서 열리지 않습니다. 다른 호스트에는 영향이 없습니다(`includeSubDomains`와 `preload`는 보내지 않습니다).

앞단 프록시가 이미 이 헤더를 붙인다면 켜지 마세요. 두 번 나갑니다.

**`DARAK_BEHIND_PROXY=1`이면 `X-Forwarded-For`의 마지막 항목을 클라이언트 주소로 믿습니다.** 비밀번호를 여러 번 틀린 곳을 이 주소로 가려 기다리게 합니다([http-api.md §2.5](../../docs/http-api.md#25-세션)). 그래서 두 가지가 필요합니다.

- 프록시가 클라이언트 주소를 그 헤더에 덧붙이거나 헤더를 통째로 덮어써야 합니다. 위 설정의 `$proxy_add_x_forwarded_for`가 덧붙이는 것입니다.
- **프록시 말고는 darak의 포트에 닿을 수 없어야 합니다.** 직접 닿을 수 있으면 아무 주소나 적어 제한을 피할 수 있습니다.

프록시가 darak에 **HTTPS로** 붙는다면 이 변수를 쓰지 않으므로, darak에 `-forwarded-for` 플래그를 직접 주세요(compose라면 위처럼 `command:`에). 주지 않으면 모든 사람이 프록시의 주소 하나로 보입니다. 한 사람이 어떤 계정의 비밀번호를 여러 번 틀리면 모두가 그 계정으로 로그인할 때 기다려야 합니다.

**서브패스에는 마운트할 수 없습니다.** `https://example.com/darak/` 같은 배치는 지금 동작하지 않습니다: 인터페이스가 `/api/…`를 절대 경로로 부르고, 번들도 `/assets/…`를 절대 경로로 참조합니다. 하위 도메인이나 전용 호스트를 쓰세요. 서브패스가 필요해지면 Vite의 `base`와 `api.ts`의 URL 조립을 함께 고쳐야 하는 일이지, 프록시 설정으로 해결되지 않습니다.

> 위 설정은 실제로 nginx를 앞에 세워 확인했습니다: 로그인 쿠키 왕복, `/homes/alice`·`/admin` 깊은 링크,
> 3MB 업로드, 그리고 발급된 공유 링크를 **로그아웃 상태로** 열어 3,000,000바이트를 받는 것까지.
> `$http_host` 주의사항은 그 과정에서 실제로 밟은 것입니다 — `$host`로 두면 `https://localhost/s/…`가
> 발급되어 아무 데도 닿지 않습니다.

## 계정 관리

`config/roster.yaml`을 편집하고 재시작하면 됩니다. 부팅 순서는 `usersync validate` → `plan` → `apply`이고, roster에 문제가 있으면 **아무것도 바꾸지 않고 기동을 중단**합니다.

재시작 없이 적용하려면:

```sh
docker compose exec darak sh -c 'cd /etc/darak && usersync plan'
docker compose exec darak sh -c 'cd /etc/darak && usersync apply && usersync shares --write && smbcontrol smbd reload-config'
```

> `/etc/darak`는 **읽기 전용**입니다. darak은 roster를 고치지 않습니다 — 웹의 권한 변경은 live
> 레이어로 갑니다. 그 디렉터리는 계속 버전관리하에 두세요. 이력이 곧 계정의 기록입니다.

**은퇴자는 지우지 말고 `status: disabled` 또는 `reserved`로 남기세요.** 지우면 uid 예약이 풀리고, 볼륨에는 그 번호로 된 파일이 남아 있습니다. 여기서는 그게 사고입니다.

## 백업

`DARAK_DATA`와 `samba` 볼륨 둘 다입니다. 데이터만 백업하면 복구 후 아무도 로그인할 수 없습니다.

호스트에서 백업할 때는 **이름이 아니라 번호로** 복사해야 합니다 — 호스트에는 그 계정들이 없습니다:

```sh
rsync -aHAX --numeric-ids /srv/data/ /backup/darak/
```

`--numeric-ids`가 없으면 rsync가 이름으로 매핑하려 하고, 호스트에 없는 이름은 조용히 다른 소유자가 됩니다.

**휴지통은 백업이 아닙니다.** 랜섬웨어는 휴지통도 지웁니다.

## AD 전환 시

`secrets.tdb`가 `/var/lib/samba`에 들어가므로 볼륨은 그대로 두면 됩니다. `net ads join`은 컨테이너 안에서 하고, 조인 상태는 그 볼륨에 남습니다. 절차는 usersync의 `identity-roadmap.md`.

## 이 구성이 하지 않는 것

- **SMB 감사 로그를 스스로 만드는 것** — 웹에서 한 일은 활동 기록에 바로 남지만, SMB에서 한 일은 SMB 쪽 smbd가 `full_audit`으로 쓴 로그를 darak이 `-smb-log`(기본 `/var/log/samba/audit.log`)에서 읽어 같은 기록에 남깁니다. 이 compose 파일은 그 로그를 마운트하지 않으므로 직접 이어 주어야 합니다. 그 로그로 알 수 없는 것은 [`docs/http-api.md` §6](../../docs/http-api.md)에 있습니다
- **정리 cron** — 30일 경과 휴지통, 고아 임시 파일 정리가 아직 없습니다
- **썸네일** — 없습니다. 있게 되면 비특권 seccomp 워커로 분리해야 합니다
- **SMB 휴지통** — [의도적으로](../../nas-design.md) 제공하지 않습니다
