# HTTP API

> 라우트 전체가 여기 있다. [README](../README.md) 에는 길잡이가 될 몇 개만 있다. 여기는 스펙 — 요청/응답 형태, 상태 코드, 그리고 **코드가 실제로 하는 일**이다.
>
> 이 문서의 모든 형태는 핸들러의 `json:"..."` 태그와 테스트에서 확인했고, 애매한 것은 실행 중인 스택에 직접 요청해서 확인했다. 확인하지 못한 것은 그렇게 적었다.

---

## 1. 형태

- **JSON over HTTP.** `/api/` 는 WebDAV 가 아니다. 디렉터리 목록은 그냥 그 경로에 `GET` 하면 JSON 으로 온다. WebDAV 는 같은 파일을 두고 `/dav/` 에 따로 있다(§2.6).
- **인증은 세션 쿠키, 그리고 파일 라우트에 한해 개인 키.** 쿠키는 `darak_session`, `HttpOnly`, `Path=/`, `SameSite=Lax`, 그리고 배포가 그렇게 설정했으면 `Secure`. 키는 `Authorization: Bearer rt_…` 다(§2.6). Basic 은 `/dav/` 만 받고, 비밀번호 자리에 키를 넣는다.
- **다른 출처의 페이지가 시킨 변경은 403 이다.** `GET`·`HEAD`·`OPTIONS` 가 아닌 모든 요청에서, 라우트에 닿기 전에 본다. 로그인·로그아웃·공유 링크의 암호 폼과 방문자의 요청도 같다. CSRF 토큰은 없다.
  - `Sec-Fetch-Site` 가 있으면 `same-origin` 과 `none` 만 받는다. `same-site` 도 거절한다 — 같은 상위 도메인의 다른 호스트이고, 쿠키의 `SameSite=Lax` 가 막지 못하는 것이 이것이다. 없으면 `Origin` 의 호스트가 `Host` 와 같아야 한다. 둘 다 없으면(curl, CLI) 받는다.
  - **키가 답하는 요청은 보지 않는다**(§2.6). `Bearer` 를 읽는 라우트에 `Bearer` 가 온 것과 `/dav/` 전부다. 그 밖의 `Authorization` 은 쿠키로 답할 요청이므로 검사한다. `-token-roster` 가 없으면 `Bearer` 도 그렇다. 로그인·로그아웃·`/s/` 는 키를 읽지 않으므로 `Bearer` 가 있어도 검사한다.
  - `-trusted-origin` 에 적은 출처는 받는다. `Host` 를 바꾸는 프록시 뒤에서만 필요하다([배포 문서](../deploy/prod/README.md#리버스-프록시-뒤에-둘-때)).
  - 답은 `{"error", "code": "cross-origin"}` 이고, `/s/` 에서는 평문이다. 권한이 없다는 403(§2.2)에는 `code` 가 없다.
  - **막지 못하는 것:** `Sec-Fetch-Site` 도 `Origin` 도 보내지 않는 브라우저에는 `SameSite=Lax` 뿐이다. `Origin` 만 보내는 브라우저(2023 년 이전 것, 또는 평문 HTTP 로 연 것)에서는 호스트만 비교하므로 같은 호스트의 `http://` 페이지를 구별하지 못한다. 이 서버의 페이지 안에서 도는 스크립트는 같은 출처다. 읽기는 검사하지 않는다.
- **경로는 절대 경로로 고정.** `/api/…` 를 하드코딩하므로 서브패스 마운트가 안 된다([배포 문서](../deploy/prod/README.md) 참고).
- **본문은 30 초 안에 다 와야 한다.** 업로드(`PUT /api/files/…`, `PUT /dav/…`)가 아닌 모든 요청이 그렇다. 본문을 쓰지 않는 라우트도, 401 이나 404 로 끝날 요청도 같다. 늦으면 라우트에 닿지 않고 **408** 이며 연결을 닫는다.
  - 업로드는 서버가 받기로 한 뒤에는 기한이 없다. 받지 않기로 한 업로드(401·403 등)는 그 답을 주고, 남은 본문을 30 초까지만 기다렸다가 연결을 닫는다.
  - 업로드가 아닌 본문은 **256 KiB** 까지만 읽는다. 넘으면 연결을 닫고, 답은 라우트가 정한다. 본문을 읽는 라우트는 자기 400 을, 읽지 않는 라우트는 평소의 답을 준다. 인터페이스로 넘어가는 요청은 **502** 다.

네 가지 접두어가 한 포트에 있다.

| 접두어 | 인증 | 무엇 |
|---|---|---|
| `/api/…` | 세션 쿠키 | API 전부 |
| `/dav/…` | 개인 키 | WebDAV |
| `/s/…` | **없음** — URL 이 곧 자격증명 | 공유 링크의 공개 측 |
| 그 외 | 없음 | 브라우저 인터페이스 (SPA) |

---

## 2. 모든 라우트에 걸리는 것

### 2.1 에러 봉투

```json
{ "error": "사람이 읽을 문장" }
```

`Content-Type: application/json; charset=utf-8`. **단, 예외가 둘 있다** — 아래 §2.3 과 `/s/` 계열은 `net/http` 의 평문 `404 page not found\n` 를 그대로 쓴다. 파서를 짤 때 JSON 을 가정하면 안 된다.

### 2.2 커널 errno → 상태 코드

파일 계열 전부가 이 표를 공유한다 (`server.go:380`).

| errno | 코드 | 본문 |
|---|---|---|
| `ENOENT`, `ENOTDIR` | 404 | `not found` |
| `EACCES`, `EPERM` | 403 | `not permitted` |
| `EROFS` | 403 | `read-only: this folder can be read but not changed` — reader 의 읽기 전용 뷰 |
| `EEXIST` | 409 | `already exists` |
| `ENOTEMPTY` | 409 | `directory is not empty` |
| `EISDIR` | 400 | `is a directory` |
| `EXDEV` | 400 | `path is outside the served tree` |
| `ENOSPC`, `EDQUOT` | 507 | `out of space` |
| `ENAMETOOLONG` | 400 | `name too long` |
| `EINVAL` | 400 | `that cannot be done with this path` — 끝이 `/` 라 이름이 없거나, 폴더를 자기 자신 안으로 옮길 때 |
| `EOPNOTSUPP` | 400 | `not supported for this kind of file` — FIFO·장치·소켓 |
| (`*http.MaxBytesError`) | 413 | `larger than the <한도> bytes an upload may be` — errno 가 아니라 `-max-upload` 한도다(§4.4) |
| 그 외 / `*vfs.Errno` 가 아님 | 500 | `internal error` |

**`EACCES` 는 403 이지 404 가 아니다.** 볼 수 없는 파일을 없는 척하는 것은 "누가 무엇을 알아도 되는가" 에 대한 **두 번째 규칙을 발명하는 것**이다. 커널의 판정을 숫자로 옮길 뿐 덮어쓰지 않는다. 존재를 숨기는 곳은 이 API 에 정확히 두 군데뿐이고(§5.1 의 revoke, §6 의 운영 표면), 둘 다 그렇게 하는 이유가 따로 있다.

### 2.3 등록되지 않은 메서드는 405 가 아니다 ⚠

SPA 가 `/` 에 catch-all 로 걸려 있어서, **매칭되는 라우트가 없는 요청은 인터페이스 핸들러로 떨어진다.**

```
POST    /api/files/homes/alice   ->  200  text/html   (index.html)
PATCH   /api/files/homes/alice   ->  200  text/html
OPTIONS /api/files/homes/alice   ->  200  text/html
GET     /api/dirs/homes/alice    ->  200  text/html
```

**로그인하지 않아도 그렇다.** 실행 중인 스택에서 확인했다.

클라이언트 입장에서 이게 왜 나쁜가: 메서드를 틀리면 **200 과 HTML 을 받는다.** 오타가 성공처럼 보인다. `405` 나 `Allow` 헤더에 기대면 안 되고, 응답이 JSON 인지 확인해야 한다.

> 이건 계약이라기보다 결함에 가깝다. `/api/` 에 catch-all 을 하나 등록해 404 로 끊는 것이 맞다 — [§9](#9-알려진-문제) 참고.

### 2.4 경로 피연산자

`/api/files/`·`/api/dirs/`·`/api/shares/` 뒤는 **`TrimPrefix` 한 원본 문자열**이다. 정규화하지 않는다.

- 리터럴 `..` 는 그 전에 mux 가 정리해 **307 리다이렉트**로 답한다.
- 퍼센트 인코딩된 `%2e%2e` 는 그대로 커널까지 가고 `RESOLVE_BENEATH` 가 거부한다 → 400 `path is outside the served tree`.
- 문자열 검사는 어디에도 없다. 경로의 의미는 커널이 정한다([ADR-4](../nas-design.md)).

### 2.5 세션

| | |
|---|---|
| 쿠키 이름 | `darak_session` |
| 수명 | `-session-ttl`, 기본 12시간 |
| 저장 | **서버에 없다.** 쿠키가 서명된 토큰이다. `-cookie-key-file` 을 주면 재시작해도 유효하고, 없으면 프로세스마다 새 키라서 재시작하면 전부 무효 |
| 재로그인 | 기존 세션을 **무효화하지 않는다.** 새 토큰이 발급되고 옛 토큰도 만료되거나 로그아웃할 때까지 유효 |
| 레이트 리밋 | **없음.** 로그인 시도 제한·잠금·지연 전부 없다 |

세션이 닫혔다는 사실은 `-session-epochs` 파일에 적고, 요청마다 쿠키를 거기에 비춰 본다. 적는 것은 두 가지다.

- **한 계정의 세션 전부** — 사용자마다 "이 시각 전에 발급된 쿠키는 무효". 비밀번호 변경·재설정, 계정 잠금, 정지가 이것을 쓴다.
- **세션 하나** — 로그아웃한 쿠키(§3). 쿠키 값이 아니라 해시를, 그 쿠키의 만료 시각과 함께 적는다. 만료가 지난 항목은 다음에 파일을 쓸 때 지운다.

로그아웃한 세션은 **4096개**까지 적는다. 로그인과 로그아웃을 되풀이하는 것만으로 파일이 끝없이 커지지 않게 하기 위해서다. 가득 차면 로그아웃은 그 세션 하나 대신 **그 계정의 세션을 전부** 닫는다. 만료된 항목이 빠지면 다시 하나씩 닫는다.

파일은 복제본들이 함께 쓴다. 빈 값을 주면 메모리에만 적는다 — 그 프로세스에서만 통하므로 복제본이 하나일 때만 쓸 수 있고, 재시작하면 잊는다.

로그아웃 항목은 이름이 `ended:` 로 시작한다. 이것을 모르는 이전 버전도 파일을 그대로 읽고, 고쳐 쓸 때 항목을 남겨 둔다. 다만 **로그아웃한 쿠키를 거절하지는 않는다** — 버전이 섞여 있는 동안에는 이전 버전의 복제본에서 만료까지 통한다.

**이 파일을 읽을 수 없는 동안에는 세션이 실린 요청에 503 으로 답하고, 쿠키는 그대로 둔다.** 누구의 세션이 닫혔는지 모르는데 받아 주면 닫힌 세션이 다시 열리고, 쿠키를 지우면 멀쩡한 세션까지 끝나기 때문이다. 방문자도 받는 라우트에서도 익명으로 넘어가지 않고 503 이다. 위조되거나 만료된 쿠키는 파일 없이도 알 수 있으므로 평소와 같이 답하고, 쿠키가 없는 요청은 영향이 없다. **새 세션도 내주지 않는다** — `POST /api/login` 은 비밀번호를 확인하지 않고 503 으로, SSO 콜백은 안내로 끝난다. 내줘 봐야 다음 요청이 503 이기 때문이다. 로그에 한 번 ERROR 로 남고, 깨진 파일을 덮어쓰지도 않는다. 파일을 고치거나 지우면 풀리고, 가지고 있던 쿠키가 다시 통한다. 지우면 어떤 세션을 닫았는지 잊는다(그 세션들도 자기 만료 시각에는 끝난다).

`authed` 가 붙은 라우트의 401 은 두 가지다. 쿠키가 없으면 `not signed in`, 있는데 안 풀리면 `session expired` + 쿠키 삭제 `Set-Cookie`. **후자는 애초에 존재한 적 없는 토큰에도 나온다** — 메시지로 "유효했던 적이 있는지" 를 알 수 없다.

### 2.6 개인 키 — 세션 대신

`-token-roster` 가 있을 때만 있다. 없으면 `Authorization` 헤더는 읽지 않는다.

```
curl -H "Authorization: Bearer $TOKEN" https://darak.example.com/api/files/teams/design/a.txt
```

키는 darak 이 만들지 않는다. 사람이 신원 서비스([lesomnus/roster](https://github.com/lesomnus/roster) — roster.yaml 이 아니다)에서 만들고, 거기서 무엇을 할 수 있는지와 언제 끝나는지를 정하고, 거기서 끝낸다. 요청은 **그 키의 주인으로** 실행되고, 파일은 여전히 커널이 정한다.

**키로 열리는 라우트는 이것뿐이다.** 나머지는 쿠키가 같이 있어도 401 이다.

| 키에 필요한 것 | 라우트 |
|---|---|
| 읽기 (`/darak.FileService/Read`) | `GET /api/files/` · `GET /api/search/` · `GET /api/whoami` |
| 쓰기 (`/darak.FileService/Write`) | `PUT`·`DELETE /api/files/` · `POST /api/dirs/` · `POST /api/rename/` · `POST /api/move/` |

`GET /api/whoami` 는 키로 물으면 `"key": {"read": bool, "write": bool}` 를 더해 답한다.

| 코드 | 언제 |
|---|---|
| **401** | 없는 키, 끝난 키, 다른 앱의 키, **빈 키**, 이 API 를 위한 것이 아닌 토큰. `WWW-Authenticate: Bearer … error="invalid_token"` |
| **403** | 키의 주인에게 연결된 계정이 없다(웹에 회사 계정으로 한 번 로그인하면 연결된다) · 명부가 그 계정에 다른 사람의 번호(`sso_subject`)를 적었다 · 계정이 정지됐다 · 키에 쓰기가 없다(`error="insufficient_scope"`) |
| **503** | 키나 계정을 **확인할 수 없다.** 키가 틀린 것이 아니다 — 새로 만들지 말고 잠시 뒤에 다시 한다 |

- **키가 오면 키만 본다.** 틀린 키가 옆의 세션이나 익명 계정으로 넘어가지 않는다. `Bearer ` 뒤가 빈 것도 키가 온 것이다 — 변수가 빈 스크립트에 공개 폴더 목록을 성공처럼 돌려주지 않는다.
- **끝낸 키는 늦어도 30 초 안에 멈춘다.** 답을 그만큼 기억한다. 웹에서 계정을 정지하면 바로 막힌다.
- 신원 서비스가 멈추면 키만 안 된다. 세션·비밀번호 로그인·SMB 는 그대로다.
- 활동 기록에는 사람과 함께 **어느 키였는지**(비밀이 아닌 이름)가 남는다.

#### 사내 앱의 액세스 토큰

`-token-audience` 가 있으면, 사람이 로그인해 있는 앱이 발급자에게서 받은 **액세스 토큰**도 같은 자리에 쓴다. 열리는 라우트와 거절하는 코드는 키와 같고, 읽기와 쓰기는 scope `darak:read`·`darak:write` 가 정한다. `GET /api/whoami` 는 `"app": "<client_id>"` 를 더해 답한다. 앱 쪽에서 할 일은 [`apps.md`](apps.md).

#### WebDAV

같은 파일이 `/dav/` 에 WebDAV 로도 있다. [`webdav.md`](webdav.md).

#### 내 키 — `/api/keys`

`-token-roster-account` 가 있을 때만 있고(`GET /api/branding` 의 `keys`), 없으면 404 다. 터미널이 로그인할 곳은 같은 답의 `terminal: {"app","account"}` 에 있다. **전부 세션을 요구한다.** 키로 키를 만들거나 끊을 수 없다.

| | |
|---|---|
| `GET /api/keys` | `{"linked", "keys": [{"id","name","read","write","created","expires"?,"used"?,"ended"}]}`. `linked` 가 거짓이면 회사 계정으로 로그인한 적이 없는 계정이다 |
| `POST /api/keys` | `{"name","write","days"}` → **201** `{"id","approve","code","expires"}`. 아직 키는 없다. 본인이 `approve` 에서 승인해야 만들어진다 |
| `POST /api/keys/asked/<id>` | 승인을 기다린다. 25 초 안에 답이 없으면 **202**, 다시 부른다. 승인되면 **200** `{"key"}` — **한 번뿐이다** |
| `DELETE /api/keys/asked/<id>` | 그만둔다 |
| `DELETE /api/keys/<id>` | 끊는다. 이 서버에서는 바로 막힌다 |
| `DELETE /api/keys/this` | **키로** 부르는 유일한 것. 그 키 자신을 끊는다. 터미널의 로그아웃이다 |
| `GET`·`DELETE /api/admin/users/<사용자>/keys[/<id>]` | 관리자가 남의 키를 보고 끊는다 |

실패는 `{"error","code"}` 로 답한다. `code`: `unlinked` · `name` · `days` · `taken` · `waiting` · `unavailable` · `denied` · `lapsed` · `somebody-else` · `refused` · `none`.

- **승인한 사람이 요청한 사람이 아니면 키를 주지 않고 끊는다**(`somebody-else`). 답하기 전에 끊으며, 그때 끊지 못하면 답한 뒤 한 번 더 시도한다. 승인 주소는 링크라서 남에게 보낼 수 있고, 그대로 주면 남의 키를 받게 된다.
- **만들어졌지만 아무도 받아 가지 않은 키도 끊는다.** 창을 닫은 뒤에 승인하면 그렇게 된다.
- 이름은 그 사람의 모든 앱을 통틀어 하나다. 다른 앱의 키와 겹치면 승인한 뒤에야 `refused` 로 알 수 있다.

### 2.7 보안 헤더

**모든 응답**에 붙는다 — JSON, 파일, 공유 링크, 오류, 리다이렉트, 인터페이스까지. 각각 한 번씩이다.

| 헤더 | 값 | 왜 |
|---|---|---|
| `X-Content-Type-Options` | `nosniff` | 사용자의 파일을 브라우저가 내용으로 짐작해 실행하지 않는다 |
| `Referrer-Policy` | `same-origin` | 주소에 팀·폴더 이름과 공유 토큰이 들어 있다 |
| `Content-Security-Policy` | `frame-ancestors 'none'` | 다른 페이지가 이 서버의 화면을 프레임에 넣을 수 없다 |
| `X-Frame-Options` | `DENY` | 위와 같다. `frame-ancestors` 를 모르는 브라우저용이다 |

`GET /api/branding/logo` 만 `Content-Security-Policy` 가 더 길고(§3.5), 거기에도 `frame-ancestors 'none'` 이 있다.

**`Strict-Transport-Security` 는 기본으로 보내지 않는다.** `-hsts <기간>`(예: `24h`)을 주면 위의 헤더와 같이 모든 응답에 `max-age=<초>` 로 붙는다. 0 이 기본이고 끈 것이다. 1 초보다 짧거나 음수면 기동을 거부한다.

- 서버가 HTTPS 로 열린다고 볼 때만 보낸다 — 직접 TLS 를 하거나(`-tls-cert`), `-secure-cookies` 가 켜져 있을 때(기본)다. 둘 다 아니면 `-hsts` 를 줘도 보내지 않는다.
- `includeSubDomains` 와 `preload` 는 없다. 다른 호스트에 인증서가 있는지 이 서버는 모른다.
- 켜면 인증서가 만료됐을 때 **브라우저가 경고를 넘어가는 것도 막는다.** 기본이 아닌 이유다. 켜기 전에 [배포 문서](../deploy/prod/README.md#리버스-프록시-뒤에-둘-때)를 본다.

---

## 3. 인증

| | |
|---|---|
| `POST /api/login` | 인증 없음 |
| `POST /api/logout` | **인증 없음** |
| `GET /api/whoami` | 세션 |
| `GET /api/public` | 세션. **익명 계정이 설정돼 있으면 인증 없음** |
| `POST /api/password` | 세션 **+ 지금 비밀번호** |
| `GET /api/password/initial` | 세션 |
| `GET /api/sso/login` | 인증 없음 |
| `GET /api/sso/callback` | 인증 없음 |
| `GET /api/sso/notice` | 인증 없음 |

### POST /api/login

요청 본문 `{"user": string, "password": string}`, 64 KiB 상한.

성공 **200** `{"user": "..."}` + `Set-Cookie`.

| 코드 | 언제 |
|---|---|
| 400 | JSON 파싱 실패, 빈 본문, 64 KiB 초과 → `malformed request`. **본문 초과는 413 이 아니다** |
| 401 | 자격증명 불일치 → `invalid username or password` |
| 503 | 세션을 확인할 수 없는 동안(§2.5) → `cannot check the session right now; …`. 비밀번호는 확인하지 않는다 |
| 503 | `ntlm_auth` 를 돌릴 수 없음 → `cannot verify credentials right now`. 401 과 구분하는 것이 요점이다 — "틀렸다" 와 "물어볼 수 없다" 는 다르다 |
| 500 | 세션 생성 실패(엔트로피) → `could not start a session` |

> 응답의 `user` 는 **요청 본문이 보낸 문자열을 그대로 되돌려준다.** 정규화하지 않는다. 실제 배포에서는 `auth.NTLM` 이 `^[a-z_][a-z0-9_.-]{0,31}$` 로 거르므로 문제가 되지 않지만, 이 라우트 자체의 성질은 아니다.

### POST /api/logout

쿠키에 실려 온 **세션 하나를 서버에서 끝내고**(§2.5) 브라우저의 쿠키를 지운다. 그 쿠키의 사본은 어느 복제본에서도 401 이다. 같은 사용자의 다른 세션은 살아 있다 — 기록이 가득 찼을 때만 예외로 함께 닫힌다(§2.5).

성공 **204**. **`authed` 가 붙어 있지 않다.** 끝낼 세션이 없어도 — 쿠키가 없어도, 모르는 토큰이어도, 이미 끝났거나 만료됐어도 — 204 이고 아무것도 기록하지 않는다. 익명 방문자와 개인 키로 온 요청도 그렇다.

| 코드 | 언제 |
|---|---|
| 503 | 기록을 읽거나 쓸 수 없어 세션을 끝내지 못했다 → `{"error", "code": "session-open"}`. **브라우저의 쿠키는 지운다.** 그래서 같은 요청을 다시 보낼 수는 없고, 쿠키의 사본이 있다면 만료까지 통한다 |

> 인증 게이트가 없으므로 `darak_session` 값을 실어 보내는 요청은 무엇이든 그 세션을 끝낸다. 다른 출처의 페이지가 시킨 것은 쿠키의 `SameSite=Lax` 와 출처 검사(§1)가 막는다.

### GET /api/whoami

성공 **200** `{"user": string, "anonymous": bool}`. `anonymous` 는 세션 없이 익명 계정으로 답했다는 뜻이고, 그때 `user` 는 그 계정이다. 키로 물으면 `key` 나 `app` 이 더 붙는다(§2.6).

신원은 **세션이나 키에서만** 온다 — `?user=`, `X-User` 는 무시된다. 키를 받지 않는 배포에서는 `Authorization` 도 그렇다(테스트가 고정하고 있다).

### GET /api/public

**로그인하지 않고 부를 수 있다** — 배포에 익명 계정(`-anonymous-user`)이 설정돼 있을 때다. 로그인한 사용자도 같은 답을 받는다. 개인 키는 받지 않는다(§2.6).

성공 **200** `{"folders": [{"name": string, "description"?: string, "write": bool}]}`. roster 에서 `anonymous: read|write` 인 팀 폴더이고 이름순이다. 폴더는 `teams/<name>` 이고, `write` 는 누구나 쓸 수도 있다는 뜻이다. 없으면 빈 배열이다. 공개하지 않은 팀은 나오지 않는다. 이 답은 목록일 뿐이고, 들어갈 수 있는지는 여전히 커널이 정한다.

| 코드 | 언제 |
|---|---|
| 401 | 세션이 없고 익명 계정도 설정돼 있지 않음, 또는 키로 부름 |
| 404 | 관리 기능이 없는 배포(roster 를 읽을 수 없다) → `not available` |
| 503 | roster 를 읽지 못함 → `could not read the roster: …` |

### POST /api/password

요청 본문 `{"current": string, "new": string}`. 성공 **200** `{"sessions_closed": bool}`.

**세션이 있어도 지금 비밀번호를 요구한다.** 세션은 12시간짜리 bearer 토큰이고, 그것 하나가 새면 계정을 주인에게서 빼앗을 수 있게 되기 때문이다. 이 검사가 "쿠키를 가진 누군가"와 "계정 주인"을 가른다.

| 코드 | 언제 |
|---|---|
| 400 | 8자 미만, 256바이트 초과, 줄바꿈·NUL 포함, 또는 지금 것과 동일 |
| 401 | 지금 비밀번호 불일치. **정지된 계정도 여기로 온다** — `ntlm_auth`가 거부하므로, 로그인할 수 없는 사람은 비밀번호도 바꿀 수 없다 |
| 503 | 자격증명 저장소를 물을 수 없거나 `smbpasswd`가 실패 |
| 404 | `-smbpasswd`로 저장소에 닿을 수 없는 배포 |

바뀌는 곳은 **tdbsam 하나**이므로 SMB 비밀번호가 같이 바뀐다. 둘은 애초에 다른 것이 아니다([ADR-2](../nas-design.md#adr-2-인증은-tdbsam-하나-sso-미채택)).

성공하면 **같은 사용자의 다른 세션이 전부 닫힌다**(요청을 보낸 세션만 남는다). `sessions_closed`는 그것이 됐는지다. 몇 개였는지는 알 수 없다 — 서버에 세션 목록이 없다. `false`면 **비밀번호는 바뀌었지만 다른 세션은 만료까지 살아 있다**(기록을 쓰지 못한 것이고, 로그에 ERROR로 남는다). 비밀번호가 샜다고 판단해 바꾸는 사람에게 필요한 유일한 수단이고, SMB 쪽에는 닫을 세션이 없다 — 거기는 다음 접속에 새 비밀번호를 요구받는다.

규칙은 길이 하나뿐이고 복잡도 정책은 없다. 기호와 숫자를 요구하는 규칙은 사람을 뻔한 패턴과 포스트잇으로 몰고, 이 배포의 실질적 방어는 다른 곳에 있다(인터넷 미노출, 한 줄로 닫히는 계정).

> **레이트 리밋이 없다.** 로그인과 같다. 다만 `POST /api/password` 는 이미 세션 뒤에 있어서, 여기를 두드릴 수 있는 사람은 이미 들어와 있는 사람이다.

### GET /api/password/initial

**비밀번호를 평문으로 내보내는 라우트다.** 부른 사람 **자신의** 초기 비밀번호를, 아직 바꾸지 않았을 때만 준다. 회사 계정으로 웹에 들어왔지만 SMB 비밀번호를 받은 적이 없는 사람을 위한 것이다. 남의 것은 관리자 라우트(§6)로만 볼 수 있다.

**세션만 있으면 된다.** `POST /api/password` 와 달리 지금 비밀번호를 묻지 않는다. 따라서 초기 비밀번호를 바꾸지 않은 사람의 세션이 새면 비밀번호도 같이 샌다.

성공 **200**, `Cache-Control: no-store`.

- 아직 초기 비밀번호면 `{"still_initial": true, "password": string}`
- 이미 바꿨으면 `{"still_initial": false}`. **값은 없다**

값은 관리자 라우트와 같이 다시 계산하고, 내보내기 전에 `ntlm_auth` 로 검증한다. 호출은 매번 로그에 INFO 로 남는다.

| 코드 | 언제 |
|---|---|
| 401 | 세션 없음, 또는 키로 부름 |
| 404 | 관리 기능이 없는 배포. 평문이다 |
| 503 | 계산하지 못했거나(roster 에 없는 계정 포함) 검증하지 못함. 값은 나가지 않는다 |

### 3.1 SSO — 세션을 얻는 두 번째 방법

`-oidc-issuer` 가 비어 있으면 `login` 과 `callback` 은 **404** 다. `notice` 는 설정을 보지 않고 언제나 **200** 이며, 전할 것이 없으면 `{"kind": ""}` 다. 켜져 있어도 하는 일은 **이름 하나를 정하는 것**까지이고, 그 뒤는 `POST /api/login` 과 완전히 같은 코드다 — 같은 세션 저장소, 같은 쿠키, 같은 TTL.

#### GET /api/sso/login

**302** 로 IdP에 보낸다. `?return=` 로 돌아올 곳을 지정할 수 있으나 **이 서버의 경로만** 받는다(절대 URL, `//` 로 시작하는 것, 브라우저가 그렇게 읽는 것 — `\` 나 탭·개행이 든 것 — 은 `/` 로 바뀐다). 2048 바이트를 넘는 것도 `/` 로 바뀐다. 세션을 손에 쥐고 도착하는 리다이렉트는 오픈 리다이렉터로서 값이 특히 크다.

`darak_sso` 쿠키에는 **불투명한 id 하나만** 담긴다. state·nonce·PKCE 검증자는 서버가 들고 있으므로 위조된 쿠키는 대조할 대상 자체가 없다. 쿠키는 `Path=/api/sso/`, `HttpOnly`, `SameSite=Lax` — `Strict` 면 IdP가 돌려보내는 최상위 GET에서 쿠키가 빠져 모든 로그인이 실패한다.

IdP에 닿을 수 없으면 리다이렉트 대신 **아래의 안내 흐름**을 탄다. IdP가 연결은 받고 답하지 않아도 10 초 안에 그렇게 된다.

진행 중인 로그인은 15 분, 최대 **4096 개**까지 들고 있는다(안내는 5 분, 4096 개). 가득 차면 새 요청을 거절하지 않고 **가장 오래된 것을 버린다.** 거절하면 15 분마다 4096 번의 요청만으로 모두의 로그인을 막을 수 있기 때문이다. 버려진 로그인은 만료된 것과 같은 안내를 받는다.

#### GET /api/sso/callback

성공하면 `Set-Cookie` + **303** 으로 `return` 으로 보낸다. 그 외에는 어떤 경우에도 세션을 발급하지 않고 **303** 으로 `/?sso=<id>` 에 보낸다.

IdP가 코드를 `invalid_grant` 로 거절하면(틀렸거나 만료됐거나 이미 쓴 코드, PKCE 불일치) "로그인을 확인하지 못했습니다" 다. 그 밖의 실패는 전부 "연결할 수 없습니다, 비밀번호로" 다. 닿지 못한 것과 5xx 뿐 아니라 `invalid_client`·`unauthorized_client`·429, 이유를 말하지 않는 4xx 도 그렇다 — 코드가 아니라 이 서버의 설정이나 그때의 사정을 거절한 것이고, 누가 해도 실패한다. 로그의 `sso sign-in failed` 에 어느 쪽인지와 IdP가 준 코드가 남는다.

검증 순서와 각각이 막는 것:

| 검사 | 없으면 |
|---|---|
| 서명 · `iss` · `aud` · `exp` | (라이브러리) |
| `nonce` | 다른 곳에서 얻은 토큰을 이 콜백에 붙여넣을 수 있다 |
| 멀티테넌트 발급자(`/common` 등)는 기동 거부 | **다른 테넌트나 개인 계정이 원하는 주소를 주장하는 토큰이 정상 검증된다.** 주소로 계정을 정하는 것 자체가 무의미해진다 |
| `email_verified` 가 `false` 면 `email`·`upn`·`preferred_username` 을 **모두** 버린다 | 본인이 적어 넣기만 한 주소가 계정을 지목한다. 말하지 않는 발급자(Entra)는 거부로 읽지 않는다 |
| **전제 — 서버가 검사하지 못한다:** 발급자가 사람이 자기 `upn`·`preferred_username` 을 바꾸지 못하게 한다 | 허용 도메인의 남의 주소를 적어 넣은 사람이 그 이름의 계정으로 들어온다. `email_verified` 는 `email` 에 대한 말이라, `true` 이거나 없으면 이 둘은 그대로 읽는다. roster 의 `sso_subject` 가 있는 계정은 `sub` 도 맞아야 하므로 이 전제에 기대지 않는다 |
| 도메인 허용 목록(필수) | 이 조직이 관리하지 않는 도메인의 주소가 같은 이름의 계정을 지목한다 |

통과하면 계정을 이렇게 정한다(darak#59).

1. **이름** — 주소의 `@` 앞부분이 이름인 계정이 있으면 그 계정. 주소들이 서로 다른 두 계정을 가리키면 고르지 않고 거부한다
2. **사람** — roster 의 그 계정에 `sso_subject` 가 있으면 토큰의 `sub` 가 그것과 같아야 한다. **이름과 번호 둘 다**다. 번호만으로는 아무 계정도 열리지 않는다
3. **없음** — "관리자에게 요청" 안내. 아무것도 기록하지 않고, darak 은 계정을 만들지 않는다

roster 를 읽을 수 없으면 거부한다(잠시 후 다시). 번호가 적혔는지 모르는 채로 들여보내지 않는다.

이름만 적힌 계정은 **그 주소를 가진 사람이면 누구나** 들어온다. 회사가 주소를 다른 사람에게 다시 주면 새 사람이 그 계정으로 들어온다 — 막지 않고 운영으로 다룬다(퇴사 때 `status: disabled`, 다시 주는 주소에는 새 계정 이름이나 `sso_subject`). 다른 `sub` 가 같은 계정에 로그인하면 WARN 로그와 journal 에 남는다.

세션을 확인할 수 없는 동안(§2.5)에는 세션을 내주지 않고 안내로 끝난다.

로그인하면 계정마다 **마지막으로 로그인한 `sub`** 를 기록한다. 키(§2.6)는 `sub` 만 말하므로 이 기록으로 계정을 찾는다. 기록에 실패하면 로그인도 실패한다.

이름이 정해져도 **계정 게이트**가 남아 있다: NSS 해석과 tdbsam `D` 플래그를 매 로그인마다 확인한다. `roster.yaml` 의 `status: disabled` 한 줄이 SMB·비밀번호·SSO를 함께 닫는 것이 이 검사다. 게이트가 거부한 이유(계정 없음 / 정지됨)는 **로그에만** 남고 응답에는 나오지 않는다 — 남의 계정에 대한 사실이고, 물어본 브라우저가 그 계정의 것이라는 증거는 아직 없다.

#### GET /api/sso/notice

**200** `{"kind": "" | "unknown" | "error", "message": string, "address": string}`. `unknown` 은 이 서버에 그 사람의 계정이 없다는 뜻이다(오류가 아니다). `Cache-Control: no-store`.

**일회용**이다. 두 번째 읽기는 `{"kind": ""}` 다. 메시지를 쿼리 파라미터에 실어 보내지 않는 이유는, 그러면 **공격자가 고른 문장을 이 서버가 비밀번호 입력 화면에 렌더**하게 되기 때문이다.



## 3.5 브랜딩 — 세션 없음

| | |
|---|---|
| `GET /api/branding` | **인증 없음** |
| `GET /api/branding/logo` | **인증 없음** |

로그인 화면에도 로고가 걸리기 때문에 세션 뒤에 둘 수 없다. 노출하는 것은 이 서버를 운영하는 조직의 이름과 그림 하나이고, 그건 호스트명이 이미 말하고 있다.

### GET /api/branding

**200** `{"name": string, "logo": bool, "sso": bool, "keys": bool, "terminal"?: {"app": string, "account": string}}`. `Cache-Control: no-cache`.

`sso` 는 제공자가 **설정되어 있는지**이지 **닿는지**가 아니다. IdP가 죽었을 때 버튼을 감추면 플래그가 안 먹은 것처럼 보이고, 버튼을 눌러 나오는 안내가 부재보다 훨씬 많은 것을 말해준다.

`keys` 는 자기 키를 다루는 화면(`/api/keys`)이 있는지, `terminal` 은 터미널이 로그인할 곳이다(§2.6). `terminal` 은 설정되지 않았으면 없다.

`name` 은 `-brand-name` 이고 비어 있을 수 없다 — 설정하지 않으면 `파일 서버` 다. `logo` 는 `/api/branding/logo` 에 내놓을 것이 있는지다. 먼저 물어보고 나서 `<img>` 를 거는 이유는, 기본 설치에서 모든 페이지 구석에 깨진 이미지 아이콘이 뜨지 않게 하기 위해서다.

### GET /api/branding/logo

로고가 있으면 **200** + 그 바이트, 없으면 **404**.

| 헤더 | 값 |
|---|---|
| `Content-Type` | 확장자에서 정한다. `.svg .png .jpg .jpeg .webp .gif .avif .ico` 만 허용 |
| `ETag` / `Last-Modified` | 조건부 GET 을 받는다 (`304`) |
| `Cache-Control` | `public, max-age=3600, must-revalidate` |
| `X-Content-Type-Options` | `nosniff` |
| `Content-Security-Policy` | `default-src 'none'; style-src 'unsafe-inline'; sandbox; frame-ancestors 'none'` |

CSP 가 붙어 있는 이유는 SVG 다. `<img>` 로 그릴 때는 SVG 안의 스크립트가 돌지 않지만, 이 URL 로 **직접 들어가면** 브라우저가 문서로 렌더한다. 운영자가 고른 파일이므로 적대적 업로드를 막는 장치는 아니고, 부주의한 SVG 하나가 이 오리진의 스크립트가 되는 것을 막는 장치다.

파일은 **시작할 때 한 번** 읽어 메모리에 둔다. 요청마다 읽지 않는다 — 이 프로세스는 root 이고 요청 시점에는 어떤 경로도 스스로 해석하지 않는다는 것이 설계의 뼈대이기 때문이다([`internal/lint`](../internal/lint/serverfs_test.go) 가 강제한다). 상한은 1 MiB 이고, 없는 파일·빈 파일·모르는 확장자·초과 크기는 전부 **기동 실패**다. 로고를 바꾸려면 재시작해야 한다.

---

## 4. 파일과 디렉터리

| | |
|---|---|
| `GET /api/files/<path>` | 디렉터리면 JSON 목록, 파일이면 내용 |
| `PUT /api/files/<path>` | 업로드 |
| `DELETE /api/files/<path>` | **휴지통으로 이동** (§4.3) |
| `POST /api/dirs/<path>` | mkdir (재귀 아님) |
| `POST /api/rename/<path>` | `{"name": string}` → 204. 같은 폴더 안에서 이름만 바꾼다 |
| `POST /api/move/<path>` | `{"dir": string}` → 204. 이름은 그대로 두고 그 폴더로 옮긴다. 이미 있는 이름은 409 |
| `GET /api/search/<path>?q=` | 아래를 훑어 이름이 맞는 것을 스트리밍 (§4.5) |

전부 세션이나 개인 키(§2.6)를 요구한다. **권한 검사는 이 계층에 없다** — 요청은 그 사용자로 실행되고 커널이 판정한다.

### 4.1 GET — 디렉터리

```json
{
  "path": "homes/alice/",
  "entries": [
    { "name": "f.txt", "dir": false, "size": 10,
      "mod_time": "2026-08-08T18:22:57.274291428Z", "mode": "0600" }
  ]
}
```

- `entries` 는 **항상 배열**이다. 비어 있으면 `[]`, 절대 `null` 이 아니다.
- `mode` 는 `mode&0o7777` 의 네 자리 8진수 **문자열** — `"0600"`, `"2770"`.
- `path` 는 받은 피연산자를 **그대로** 되돌려준다(끝의 `/` 포함).
- `.upload-*` (업로드 중인 임시 파일)는 **무조건 숨긴다.** `.trash` 와 그 내용은 **보인다** — 그게 되돌리는 방법이다.
- 페이지네이션·커서가 **없다.** 큰 디렉터리는 하나의 큰 JSON 이다.
- `domain` 은 이 디렉터리가 속한 **권한 도메인** — 휴지통이 있는 곳이다. 대개 첫 두 세그먼트(`homes/<user>`, `teams/<team>`)지만 **공유 폴더 안에서는 공유 폴더 자체**다. 경로만으로는 알 수 없으므로 서버가 알려준다. 도메인 밖(`teams`, `homes`)이면 없다.
- `share` 는 **디렉터리가 공유의 한쪽 끝일 때만** 붙는다 — 팀이 다른 팀에 내준 폴더, 또는 다른 팀 폴더가 마운트된 자리:

  ```json
  { "name": "proj", "dir": true, …,
    "share": { "owner": "design", "with": ["ops"], "until": "2027-04-01T00:00:00+09:00" } }
  ```

  `owner` 는 폴더를 가진 팀, `with` 는 반대편(내준 쪽에서는 받는 팀들, 마운트 자리에서는 `owner`), `until` 은 **끝나는 시각**(마지막 날 다음 날 00:00; 없으면 무기한)이다. roster 에서 읽은 **표시용**이고, 접근은 마운트가 준다.

> **`mode` 가 빈 문자열이면 "모름" 이지 0 이 아니다.** 헬퍼의 엔트리별 stat 이 실패하면 그 행은 조용히 열화된다 — `size` 0, `mode` `""`, `mod_time` `"0001-01-01T00:00:00Z"`.

### 4.2 GET — 파일

원본 바이트. `http.ServeContent` 에 위임하므로 **Range(206) / If-None-Match(304) / If-Modified-Since / 416 / 412** 가 전부 동작한다.

핸들러가 붙이는 헤더: `ETag: "<ino>-<size>-<mtime>"` (전부 16진수), `X-Content-Type-Options: nosniff`, `Content-Disposition: attachment; filename*=UTF-8''…`. `ETag` 와 `Last-Modified` 는 경로가 아니라 **실제로 연 파일**의 것이다 — 그 사이에 파일이 교체되어도 보낸 내용과 어긋나지 않는다.

### 4.3 DELETE 는 삭제가 아니다 ⚠

부모 디렉터리가 **그 권한 도메인의 휴지통**(`<domain>/.trash`)인 경우를 빼면, 엔트리는 **이름이 바뀔 뿐이다**:

```
<domain>/.trash/<UTC yyyy-mm-ddTHH-MM-SS>_<basename>
```

여전히 공간을 차지하고, `GET` 으로 목록에 뜨고 내려받을 수 있으며, SMB 에도 보인다. **`<domain>/.trash` 바로 안의 것을 다시 `DELETE` 해야 진짜 지워진다.**

이름만 `.trash` 인 다른 폴더(`teams/x/sub/.trash`)는 휴지통이 아니다. 그 안의 것을 지우면 여느 삭제처럼 `<domain>/.trash` 로 간다. 휴지통 안의 하위 폴더에 있는 파일도 바로 지워지지 않고 휴지통 맨 위로 옮겨진다. 공유 폴더의 도메인은 공유 폴더 자체이므로(§4.1) 거기서는 공유 폴더의 `.trash` 가 휴지통이다.

디렉터리도 204 로 통째로 휴지통에 들어간다 — 재귀 플래그도 확인도 없다. 그런데 **일단 휴지통에 들어간 디렉터리는 이 API 로 지울 수 없다.** unlink 경로가 `AT_REMOVEDIR` 를 넘기지 않아서 영원히 400 `is a directory` 다.

휴지통 이름은 **1초 해상도**라서 같은 basename 을 1초 안에 두 번 지우면 이름이 겹칩니다. `Remove` 는 `RENAME_NOREPLACE` 로 옮기고 겹치면 접미사를 붙여 다시 시도하므로 **두 사본이 모두 남습니다** — `…_report.pdf` 와 `…_report.pdf-pqgqx7foj5gzklfg`. 마지막 되돌리기 수단이 조용히 한 판본을 먹는 것은 이 설계가 last-write-wins 를 받아들이는 근거 자체를 무너뜨리므로, 테스트로 고정되어 있습니다(`TestTrashDoesNotOverwriteAnEarlierDeletion`).

> `RENAME_NOREPLACE` 를 모르는 파일시스템에서는 삭제를 **거부**합니다. 평범한 rename 으로 물러서면 그게 바로 막으려던 조용한 덮어쓰기이고, 하필 그런 배포가 알아채기 가장 어렵습니다.

### 4.4 PUT 이 하는 일

메서드+경로만 봐서는 예상하기 어려운 것들:

1. **이전 판을 남긴다.** rename 전에 옛 inode 를 `<domain>/.trash/` 로 하드링크한다. 덮어쓰기는 **블록을 반환하지 않는다.**
2. `.trash` 가 없으면 만든다(홈은 0700, 팀은 2770 setgid).
3. 대상의 부모 디렉터리에 `.upload-<16자 base32>` 임시 파일을 만들고 rename 한다. 이 API 목록에는 안 보이지만 **SMB 에는 보인다.** 업로드가 실패하거나 연결이 끊기면 지우고, 크래시하면 남는다.
4. **mode 는 호출자가 정할 수 없다** — 경로가 정한다. 홈 아래 0600, 팀 아래 0660.
5. 결과는 **새 inode** 이므로 이전 `ETag` 는 무효가 된다.

조건부 쓰기가 **없다.** `If-Match` 를 보지 않는다. 동시 PUT 은 last-write-wins 이고, 진 쪽의 판은 휴지통에 남는다([ADR-6](../nas-design.md)).

성공은 **204, 본문 없음.** 크기도 ETag 도 돌려주지 않는다.

**본문이 `-max-upload`(기본 64 GiB)를 넘으면 413** 이다. `Content-Length` 가 이미 넘으면 아무것도 만들기 전에 거절하고, chunked 처럼 길이를 말하지 않는 본문은 한도에 닿은 순간 끊는다. **받는 도중에 디스크나 쿼터가 차면 507** `out of space` 다. 어느 쪽이든 원래 파일은 그대로이고 임시 파일은 지운다.

### 4.5 GET /api/search/&lt;path&gt; — 스트리밍 검색

`<path>` **아래를** 훑어 이름이 맞는 것을 흘려보냅니다. 질의는 `?q=`.

```
GET /api/search/homes/alice?q=예산
```

응답은 **NDJSON** — 한 줄에 JSON 하나, `application/x-ndjson`, `Transfer-Encoding: chunked`, `Cache-Control: no-store`.

```json
{"path":"기획/2026/예산안 최종.xlsx","name":"예산안 최종.xlsx","dir":false,"score":1198.9,"pos":[0,1]}
{"done":true,"visited":20,"matches":1,"truncated":false}
```

| 필드 | |
|---|---|
| `path` | **검색한 디렉터리 기준 상대 경로.** 디스크에 있는 바이트 그대로다 — 이걸로 다시 요청할 수 있어야 하므로 정규화하지 않는다 |
| `name` | 엔트리 이름을 **NFC** 로 정규화한 것. 화면에 그리는 문자열이고 `pos` 가 가리키는 대상 |
| `pos` | 매치된 글자 위치. **UTF-16 코드 유닛** 기준(`name` 이 JS 문자열로 그려지므로) |
| `score` | 높을수록 좋다. 절대값에 의미는 없고 같은 질의 안에서만 비교 가능하다 |

**마지막 줄이 계약의 일부입니다.** `done` 이 없으면 연결이 끊긴 것과 다 훑은 것을 구별할 수 없습니다.

| | |
|---|---|
| `visited` | 살펴본 엔트리 수 |
| `matches` | 보낸 줄 수 |
| `truncated` | **한도에 걸려 중단했다.** 이게 참인데 결과가 비었다면 "없다"가 아니라 "못 찾았다"다 |
| `error` | 200 을 이미 보낸 뒤에 실패했을 때만. 상태 코드로는 말할 수 없어서 여기에 있다 |

한도는 전부 서버가 정하고 협상 대상이 아닙니다.

| | |
|---|---|
| 깊이 | 8단계 |
| 방문 | 20,000개. **결과가 아니라 방문 기준** — 아무것도 못 찾는 질의가 제일 오래 걷는다 |
| 결과 | 1,000건 |
| 시간 | 2초 |
| 배치 | 64건 또는 120ms 마다 flush |

**1–2글자 질의는 연속 일치만** 인정합니다. 한 글자는 부분수열로 트리 전체와 맞아서, 점수 문턱보다 예측 가능한 규칙이 낫습니다.

**휴지통(`.trash`)과 업로드 중이던 임시 파일은 건너뜁니다.** 읽을 수 없는 디렉터리는 조용히 지나갑니다 — `teams/` 아래에는 소속되지 않은 팀이 있고, 그건 오류가 아니라 정상입니다.

| 코드 | 언제 |
|---|---|
| 400 | 경로 없음, `q` 없음/공백, `<path>` 가 디렉터리가 아님 |
| 403 · 404 | 시작 지점에 대한 커널 판정. **스트림이 시작되기 전에** 판정하므로 상태 코드로 나온다 |

> 클라이언트가 연결을 끊으면 걷기도 멈춥니다. 다음 글자를 치면 이전 검색이 즉시 죽는다는 뜻입니다.

### 4.6 /api/mode/&lt;path&gt; — 권한 조회·변경

**GET** → **200** `{"mode":"0640","dir":false,"acl":true}`. `acl`은 이 파일에 mode 비트 외의 **POSIX ACL이 걸려 있는지**다 — 목록에 없는 정보이고(mode 비트에 안 담김), 권한 변경 대화상자가 정확히 경고하기 위해 헬퍼의 fd로 `fgetxattr(system.posix_acl_access)`를 읽는다. 없거나 파일시스템이 ACL을 지원하지 않으면 `false`.

**POST** 본문 `{"mode": "0640"}` → **204**.

**8진수 문자열이다.** JSON 숫자로 `640`을 보내면 10진수 640 = 8진수 1200이 되어 setuid가 붙은, 아무도 요청하지 않은 mode가 된다.

허용 여부는 **커널이 정한다.** `chmod(2)`는 파일 소유자에게만 성공하고 헬퍼는 세션 사용자로 돌므로, 여기에 소유권 검사는 없다 — 있으면 이미 답이 나온 질문에 대한 두 번째이자 더 약한 의견이 된다.

**예외가 하나 있고, 그것은 권한 판정이 아니다:** 팀 폴더인 **디렉터리**에서 setgid를 빼는 요청은 **409**로 거부한다. 커널은 허용하지만, 그렇게 하면 이미 있는 파일은 멀쩡한 채 **이후에 만들어지는 파일만** 팀 그룹을 못 받아 팀원이 못 열게 된다. 아무것도 그 시점에 실패하지 않고 두 사건은 몇 주 떨어져 있다. 의도적으로 빼려면 SMB나 셸에서 하면 된다.

**심볼릭 링크는 400** 이다. 링크에는 자기 mode 가 없고, `chmod(2)` 는 링크가 가리키는 다른 파일을 바꾼다.

> ⚠️ **ACL이 걸린 파일에 chmod를 하면 ACL이 조용히 무력화될 수 있다.** 그룹 비트에 대한 chmod는 ACL의 `mask` 엔트리를 다시 계산하고, mask는 명명된 모든 엔트리의 상한이다. 실측(karina, ZFS posixacl) 결과 `chmod 600`은 `group:team-a-ro:r--`를 `#effective:---`로 만든다 — 엔트리는 남아 있고 접근만 사라진다. GET의 `acl` 필드가 이 경우 `true`이고, 대화상자는 그때만 경고를 띄운다.

### 4.7 POST /api/dirs — 재귀가 아니다

정확히 **한 개**를 만든다. 중간 부모가 없으면 404 다. `mkdir -p` 가 아니다.

mode 는 경로가 정한다 — 홈 0700, 팀 02770(setgid). 본문은 **읽지도 않는다**(JSON 을 보내도 무시하고 204).

### 4.8 이 그룹의 오류 특이점

| 상황 | 답 | 비고 |
|---|---|---|
| 피연산자가 빔 (`/api/files/`) | 400 `no path` | |
| 권한 도메인 밖 (PUT, POST dirs) | 400 | Go 에러 원문이 새어나온다: `vfs: "stray.txt" is not inside a permission domain` |
| 권한 도메인 밖 (**DELETE**) | **403** `not inside somebody's folder or a team's` | 같은 상황인데 답이 다르다. `handleDelete` 는 자체 도메인 검사 없이 `vfs` 의 거부를 옮긴다 |
| 끝에 `/` (PUT/DELETE/POST dirs/POST move) | 400 `that cannot be done with this path` | 마지막 이름이 비어 헬퍼가 `EINVAL` 로 답한다. 예전엔 500 이었다 |
| 폴더를 자기 자신 안으로 이동 (POST move) | 400 | 경로를 어떻게 적었든(`a//b`, 끝의 `/`) 같다. WebDAV `MOVE` 는 403 |
| 파일도 디렉터리도 아닌 것(FIFO·장치·소켓) 열기 | 400 `not supported for this kind of file` | 헬퍼의 `EOPNOTSUPP` |
| 권한 도메인을 넘는 이동·이름 바꾸기 (공유 폴더 경계 포함) | 409 | 다른 접근 권한으로 파일을 옮기지 않는다. 예전엔 500 이었다 |
| 공유 폴더(양쪽 끝)나 그것을 담은 폴더의 삭제·이동·이름 바꾸기 | 409 | 공유는 roster 에서 끝낸다 |

권한 도메인 밖의 두 줄이 서로 다른 것은 **의도된 계약이 아니라 코드의 현재 동작**이다.

---

## 5. 공유 링크

### 5.1 내부 (세션 필요)

| | |
|---|---|
| `POST /api/shares` | 발급 |
| `GET /api/shares` | 내 링크 목록 |
| `DELETE /api/shares/<token>` | 폐기 |

**POST** 본문 `{"path": string, "password": string, "ttl_hours": int}`.
`password` 가 비면 암호 없는 링크. `ttl_hours` 는 `<=0` 이면 기본 7일, **30일을 넘으면 조용히 30일로 깎인다** — 범위 초과는 에러가 아니다.

성공 **200**(201 아님):

```json
{ "token": "...", "url": "https://host/s/...", "path": "...",
  "name": "basename", "created": "...", "expires": "...", "protected": false }
```

`url` 은 **요청의 `Host` 와 `X-Forwarded-Proto` 로 만든다** — 프록시 설정이 여기에 직결된다([배포 문서](../deploy/prod/README.md)). `X-Forwarded-Proto` 는 `http`·`https` 만 받고(목록이면 첫 값), 다른 값은 없는 것으로 본다.

| 코드 | 언제 |
|---|---|
| 501 | 공유 기능이 꺼짐 → `sharing is not enabled` |
| 400 | 대상이 디렉터리 → `a link can only point at a file` |
| 403/404 | 발급자가 그 파일을 읽을 수 없음. **여기서는 403 을 정직하게 준다** |

> 발급자가 읽을 수 없는 것은 링크로 만들 수 없다 — stat 후 실제로 열어보고 바로 닫는 것이 그 확인이다.

**GET** 은 `{"links": [...]}`. 만료된 것은 걸러지고, 최신순이며, 남의 것은 **조용히 없다**(에러가 아니라 누락). 공유 기능이 꺼져 있어도 **501 이 아니라 200 `{"links":[]}`** 를 준다 — 링크가 없는 사용자와 구분되지 않는다.

**DELETE** 는 성공 204. 실패는 **전부 404 `no such link`** — 없는 토큰, 만료, 이미 폐기, **남의 링크**, 빈 토큰이 전부 같은 답이다. 여기가 존재를 숨기는 두 곳 중 하나다. 토큰이 존재하는지, 누구 것인지 탐침할 수 없게 하는 것이 목적이다. **관리자 우회는 없다** — 남의 링크는 관리자도 못 지운다.

두 번째 DELETE 는 204 가 아니라 404 다(멱등하지 않다).

### 5.2 공개 측 (`/s/<token>`) — 세션 없음

**`GET /s/<token>`**

- 암호 없는 링크, 또는 유효한 해제 쿠키: **200 + 원본 바이트.** Range/조건부 요청 전부 동작.
- 암호 걸린 링크에 해제 쿠키가 없으면: **200**(401 이 아니다) + 해제 폼 HTML.
- 실패는 전부 **평문** `404 page not found` — 기능 꺼짐, 없는 토큰, 만료, 폐기, 파일 삭제됨, 소유자가 권한을 잃음이 **바이트 단위로 동일**하다. 이 라우트는 `writeFSError` 를 거치지 않으므로 **403 을 절대 주지 않는다** — `/api/files/` 의 규약과 정반대다.

**`POST /s/<token>`** 은 `application/x-www-form-urlencoded` 의 `password` 필드다(JSON 아님, 쿼리 파라미터 아님).

- 암호 맞음 → **303** + `Set-Cookie: darak_unlock_<token>`(`Path=/s/<token>`, 링크 만료와 함께 만료).
- 암호 틀림 → **401** + 폼 HTML.
- 폼이 64 KiB 를 넘음 → **400** 평문 `bad request`.

암호 비교는 상수 시간이다. 하지만 **시도 횟수 제한이 없다** — 토큰에 대한 암호 추측은 무제한이다.

> **암호 없는 링크에 POST 하면 파일이 내려온다.** `Protected()` 가 false 면 리다이렉트 블록을 통째로 건너뛰고 본문 스트리밍으로 떨어진다. 링크를 탐침하려고 POST 하면 다운로드하게 된다.

> **만료된 토큰에 GET 하면 파괴적이다.** `Resolve` 가 만료 항목을 메모리 맵에서 지운 뒤 `ErrNotFound` 를 돌려준다. 이 삭제는 디스크에 저장되지 않으므로, **인증 없는 GET 이 메모리와 파일을 조용히 어긋나게 만든다.**

> 해제 쿠키의 HMAC 키는 **프로세스마다 새로 생성**된다. 재시작하면 모든 해제 쿠키가 무효가 되고 암호를 다시 묻는다.

---

## 6. 운영 표면 (`/api/admin/…`)

`GET /api/admin/whoami` 만 **모든 로그인 사용자**가 쓸 수 있다 — `{"admin": bool, "group": string}`. 나머지는 전부 `admin` POSIX 그룹이 필요하다.

| | |
|---|---|
| `GET /api/admin/users` | 계정 인벤토리 |
| `GET /api/admin/disk` | 용량 + uid별 사용량 |
| `GET /api/admin/audit` | roster 대조 |
| `GET /api/admin/activity` | 활동 기록 |
| `GET /api/admin/users/<user>/initial-password` | 시드 파생 초기 비밀번호 |
| `POST /api/admin/users/<user>/smb` | `{"enabled": bool}` → 204 |
| `POST /api/admin/users/<user>/password` | `{"password": string}` → 204 |
| `POST /api/admin/users/<user>/suspend` | `{"suspended": bool, "reason"?: string}` → 200 `{"generation"}` — live 레이어 (§7.1) |
| `GET /api/admin/live` | live 레이어, 파드별 반영 상태, effective roster (§7.1) |
| `GET /api/admin/identities` | `{"issuer", "accounts": [{"account","status","declared"?,"login"?:{"subject","since","last",…}}]}` — roster 가 사람을 정한 계정과 누가 로그인한 계정 |
| `GET /api/admin/identities/journal` | 누가 언제 어느 계정에 처음 로그인했는지 (`?limit=`, 최대 1000) |
| `DELETE /api/admin/identities/<account>` | 로그인 기록 삭제 → 204, 없으면 404 |

`initial-password`는 **200** `{"still_initial": bool, "password"?: string}` 이고 `Cache-Control: no-store` 다.

값은 저장된 것을 읽는 것이 아니라 `usersync passwd`가 **시드 + 계정명으로 다시 계산**한 것이다. 그래서 초기 비밀번호만 알 수 있다 — **지금 비밀번호를 볼 수 있는 라우트는 없고, 만들 수도 없다.** tdbsam이 갖고 있는 것은 NT 해시이며 되돌릴 수 없다.

usersync는 사용자가 바꾼 뒤에도 같은 값을 계속 출력하므로, 이 라우트는 **내보내기 전에 `ntlm_auth`로 검증한다.** 아직 유효하면 값과 함께 `still_initial: true`, 이미 바뀌었으면 **값 없이** `false`다. 검증 자체를 못 하면 **503**이고 값은 나가지 않는다 — 확인되지 않은 값은 이미 틀렸을 수 있는 값이다.

호출은 매번 `by`(누가)와 `user`(누구의)와 함께 **WARN으로 로그에 남는다.** 이 페이지에서 유일하게 "들어갈 방법을 건네주는" 동작이기 때문이다.

`identities` 계열은 **SSO가 꺼져 있으면 404** 다(관리자에게도). roster 를 읽을 수 없으면 목록은 **503** 이다.

기록을 지우면 그 사람의 **키만** 그 계정에 닿지 않게 된다(다시 로그인할 때까지). **세션은 닫히지 않고 SMB 접근도 그대로다.** 퇴사 처리가 아니다. 지금 막으려면 `suspend`(§7.1), 영구히는 `roster.yaml` 의 `status: disabled` 다.

**자격 없는 호출자는 403 이 아니라 평문 404 를 받는다.** 운영 API 가 이 경로에 존재한다는 사실 자체를 확인해주지 않는다 — 그래서 아무도 자격이 없는 배포와 구분되지 않는다.

`activity` 의 쿼리 파라미터: `user`(정확히 일치), `path`(부분 문자열), `action`(`create|write|delete|rename|mkdir`), `days`, `limit`. **숫자가 아니거나 0 이하면 에러가 아니라 조용히 무시된다.** `limit` 은 없으면 500, 최대 5000 이고 `days` 는 최대 3650 이다. 넘는 값은 거절하지 않고 상한으로 깎는다. 그보다 먼저 `-activity-keep`(기본 30일)이 지난 기록은 지워져 있다.

`smb` 를 자기 계정에 대해 `false` 로 하면 **409** `refusing to disable your own account`.

`password` 와 `smb` 의 `false` 는 tdbsam 을 바꾼 뒤 **그 계정의 웹 세션을 모두 닫는다.** 이미 발급된 쿠키는 tdbsam 에 다시 묻지 않으므로, 닫지 않으면 만료까지 통한다. 잠금은 정지(§7.1)와 같이 그 계정의 헬퍼도 끝내고 개인 키도 바로 거부한다. 자기 비밀번호를 재설정한 관리자에게는 새 쿠키를 `Set-Cookie` 로 준다 — 그 화면만 남고 자기의 다른 세션은 닫힌다. `true`(해제)는 닫힌 세션을 되살리지 않는다.

`503` 은 세 종류가 섞여 있다. 관리자 그룹 확인 자체를 못 한 경우, `smbpasswd`/`usersync` 가 실패한 경우, 그리고 **작업은 됐는데 웹 세션을 닫지 못한 경우**다. 둘째는 하위 명령의 에러 원문이 그대로 실려 나온다. 셋째에만 `"code": "sessions-open"` 이 붙고, 같은 요청을 다시 보내는 것이 재시도다.

> **`smb` 키가 없다는 것은 두 가지 뜻이다.** 구조체 주석은 "Samba 에 물어볼 수 없었음" 만을 뜻한다고 적고 있지만, 코드는 **pdbedit 이 정상 응답했는데 그 이름의 레코드가 없는 경우에도** `nil` 로 둔다(`internal/admin/users.go:150`). 앞의 경우에만 `warnings` 가 붙으므로, 경고 유무로도 완전히 구분되지 않는다. [§9](#9-알려진-문제) 참고.

---

## 7. 팀

| | |
|---|---|
| `GET /api/teams` | 팀·소유자·구성원·선택 가능한 사용자, 팀이 주고받는 공유(`shares`) |
| `GET /api/teams/whoami` | `{"teams": [내가 소유한 팀]}` |
| `POST /api/teams/<team>/members` | `{"user": string, "member": bool}` → 200 `{"generation"}` |
| `POST /api/teams/apply` | `{"changes": [{"team","user","member"}]}` → 200 `{"generation"}` — 한 번에, 최대 256 |
| `POST /api/teams/grants` | `{"grants": [{"team","field","name","on"}], "reason"?}` → 200 `{"generation"}` — 관리자만 |
| `GET /api/teams/status?generation=N` | SSE — 파드마다 N 을 적용했는지. 관리자 또는 팀 소유자만 |

앞의 둘은 **모든 로그인 사용자**가 쓸 수 있다. 대부분에게 `whoami` 의 답은 빈 배열이다.

`POST` 는 **그 팀의 소유자이거나 `admin` 그룹**이어야 한다. 아니면 **평문 404** — 운영 표면과 같은 이유로 존재를 확인해주지 않는다. 반면 대상 사용자가 roster 에 없으면 JSON `{"error":"no such managed account"}` 로 404 다. 같은 상태 코드에 본문 형태가 다르다.

`member` 는 `*bool` 이라 **반드시 있어야 한다.** 없거나 `null` 이면 400.

이 호출들은 roster 를 편집하지 **않는다.** live 레이어에 쓴다(§7.1).

`GET /api/teams` 의 각 팀에는 `readers`, `all`, 그리고 live 레이어가 바꾼 것이 있으면 `live: {"members"|"owners"|"readers": {"added"?, "removed"?}}` 가 붙는다. `members`·`owners`·`readers` 는 이미 **effective**(git + live)이고, `live` 는 그중 어느 것이 웹에서 왔는지, git 에 있지만 회수된 것이 누구인지를 말한다.

`shares` 는 팀이 **어느 쪽 끝이든** 걸린 공유다: `{"team", "path", "to", "at", "until"?, "expired"?}`. `team/path` 가 원본, `to/at` 이 마운트 자리(둘 다 `teams/` 기준). 만료됐지만 roster 에 남은 것은 `expired: true` 로 같이 온다 — 지워도 된다는 표시다. **읽기 전용**이다: 공유는 기동 때 마운트로 만들어지므로 roster 에서 선언·해제한다.

### 7.1 live 레이어

권한(구성원·소유자·읽기 그룹)과 계정 정지는 `roster.yaml`(git) 위에 덮어쓰는 **live 레이어**(`-live-overlay`)에 기록되고, 각 파드의 usersync 가 몇 초 안에 합쳐 적용한다([nas-design ADR-1 개정 2026-12-12](../nas-design.md)). live 가 **git 을 이긴다** — git 에 있는 구성원도 회수된다. 단 계정 상태는 **좁히는 쪽만**: 정지는 되고, git 에서 정지된 계정을 여기서 되살리는 것은 **409** 다. 계정·그룹·uid 는 git 에서만.

각 변경은 live 레이어가 가장 적게 들고 있도록 기록된다:

| 요청 | live 레이어 |
|---|---|
| git 이 준 사람을 뺀다 | `remove` 항목 (회수) |
| 회수된 사람을 다시 넣는다 | 그 항목을 지운다 (git 으로 복귀) |
| git 에 없는 사람을 넣는다 | `add` 항목 |
| live 로 넣은 사람을 뺀다 | 그 항목을 지운다 |
| 이미 그런 상태 | 아무것도 쓰지 않는다 (같은 generation) |

`grants` 의 `field` 는 `members`·`owners`·`readers`. 소유자는 **자기 팀의 `members`** 만, 나머지는 관리자만 — 아니면 404. `all` 그룹의 구성원, 자기 자신을 읽는 그룹, 없는 그룹은 **400**. 한 건이라도 거부되면 전체가 거부된다.

무엇을 기록할지는 방금 읽은 roster 를 보고 정한다. 그 사이 다른 변경이 끼어들면 다시 읽어 최대 3 번까지 시도하고, 그래도 어긋나면 아무것도 쓰지 않고 **409** 다 — 다시 요청하면 된다.

`GET /api/teams/status` 는 **관리자이거나 팀을 하나 이상 소유한 사용자**만 읽는다. 파드 이름과 오류, 세션이 닫힌 계정의 이름이 그대로 실리기 때문이다. 그 밖의 사용자에게는 **평문 404**, 권한을 확인할 수 없으면 **503** 이다. 확인은 스트림을 열 때 한 번 한다.

응답의 `generation` 을 `GET /api/teams/status?generation=N` 으로 따라간다. 이벤트마다 `{"stage", "generation", "pods": [{"name","generation","ok","error"?,"closed_sessions"?}]}` 가 오고, `stage` 가 `pending` 이 아니게 되면 스트림이 끝난다:

| `stage` | 뜻 |
|---|---|
| `applied` | 보고하는 모든 파드가 N 이상을 성공적으로 적용했다 |
| `failed` | N 이상에서 실패를 보고한 파드가 있다 |
| `unknown` | 보고하는 파드가 없다(`-live-status` 없음) — 기록은 됐지만 확인할 수 없다 |
| `pending` | 기다리는 중. 2 분이 지나면 이 상태로 스트림이 끝난다 |

이 서버가 그 자리에서 하는 것: 권한이 줄어든 사용자의 **헬퍼를 끝내고**(그룹을 기동 시점에 고정하므로), 정지된 계정의 **웹 세션을 모두 닫는다**. SMB 세션은 SMB 파드의 usersync 가 닫고 `closed_sessions` 로 보고한다.

정지는 기록했는데 웹 세션을 닫지 못했으면 **503** `{"error", "code": "sessions-open"}` 이다. 정지는 그대로 반영되지만 그 계정의 쿠키는 만료까지 통한다. 같은 요청을 다시 보내는 것이 재시도다.

`GET /api/admin/live` 는 `{"enabled", "generation", "source": {"roster_sha256","overlay_generation","issues"}, "pods", "overlay", "effective", "effective_error"?}` — `effective` 는 `usersync roster --annotated` 의 출력 그대로다. live 레이어가 없으면 쓰기 라우트는 모두 **409** 다.

---

## 8. 이 API 가 하지 않는 것

- **복사가 없다.**
- **조건부 쓰기가 없다.** `If-Match` 를 PUT 이 보지 않는다.
- **일괄 연산이 없다.** 파일 하나에 요청 하나다.
- **목록 페이지네이션이 없다.**
- **내용 검색이 없다.** `GET /api/search/`(§4.5)는 **이름만** 봅니다. 파일을 열지 않습니다.
- **검색 색인이 없다.** 매 요청이 실제로 걷습니다. 그래서 한도가 있고, 그래서 결과가 최신입니다 — 방금 올린 파일도 찾힙니다.
- **즐겨찾기·최근 목록을 저장하지 않는다.** 인터페이스가 localStorage 에 넣는다. 사용자별 설정을 담을 라우트도 저장소도 없어서, 그 목록은 브라우저를 옮기면 따라가지 않는다.
- **계정 생성·삭제·uid 변경이 없다.** roster.yaml 의 몫이다([ADR-8](../nas-design.md)).
- **SSO 자동 등록이 없다.** 맞는 계정이 없는 신원은 안내만 받고, 요청으로 기록되지도 않는다. 어느 계정인지는 roster 가 정한다(§3.1).
- **계정을 만들지 않는다.** 계정은 roster(git)에만 선언된다. live 레이어도 권한만 바꾼다.
- **레이트 리밋이 없다.** 로그인에도, 공유 링크 암호에도. 진행 중인 SSO 로그인과 그 안내만 예외적으로 개수 상한과 만료가 있다(§3.1) — 인증 없이 누구나 키울 수 있는 저장소이기 때문이다.
- **CSRF 토큰이 없다.** 대신 변경 요청이 어느 출처의 페이지에서 왔는지 본다. 무엇을 막고 무엇을 못 막는지는 §1.

---

## 9. 알려진 문제

문서화하면서 확인된 것들이고, 계약이 아니라 고쳐야 할 것으로 본다.

1. **등록되지 않은 메서드가 200 + HTML 을 준다**(§2.3). `/api/` 에 catch-all 을 등록해 404 로 끊어야 한다. 지금은 클라이언트의 메서드 오타가 성공처럼 보인다.
2. **`smb` 키의 부재가 두 가지를 뜻한다**(§6). `internal/admin/users.go:150` 이 "물어볼 수 없었음" 과 "계정이 없음" 을 같은 `nil` 로 만든다. 구조체 주석은 전자만 뜻한다고 적고 있어 코드와 어긋난다. 관리 페이지는 이 값을 "확인 불가" 로 렌더하므로, **Samba 계정이 없는 관리 대상 사용자가 "확인 불가" 로 보인다.**
3. **같은 상황에 다른 코드**(§4.8). 권한 도메인 밖은 PUT 에서 400, DELETE 에서 403 이다.

