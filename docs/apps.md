# 앱에서 파일 쓰기

앱이 NAS 의 파일을 읽고 쓰는 방법은 둘이고, **누가 시킨 일인가**로 고른다.

| | 쓰는 것 | 예 |
|---|---|---|
| 지금 로그인해 있는 사람이 시킨 일 | **액세스 토큰** — 발급자가 그 앱에 준 것 | 웹 앱의 "NAS 에서 열기" |
| 사람이 자리에 없을 때 도는 일 | **개인 키** — 그 사람이 만들어 앱에 맡긴 것 | 밤마다 도는 백업 스크립트 |

어느 쪽이든 **그 사람으로** 실행된다. 그 사람이 못 여는 파일은 앱도 못 열고, 앱이 만든 파일의 주인은 그 사람이다. 앱이 자기 자신으로 쓰는 길은 없다.

## 액세스 토큰

서버에 `-token-audience` 가 있을 때 된다. 아래에서 그 값은 `https://nas.example.com/api` 다.

**1. 발급자에 앱을 등록할 때 허락을 받는다.** 어느 앱이 무엇을 할 수 있는지는 이 등록이 정하고, NAS 에는 앱 목록이 없다.

```json
{
  "client_id": "reports",
  "scope": "openid darak:read darak:write",
  "audience": ["https://nas.example.com/api"],
  "authorization_code_grant_access_token_lifespan": "5m0s"
}
```

| scope | 할 수 있는 일 |
|---|---|
| `darak:read` | 목록, 받기, 찾기 |
| `darak:write` | 올리기, 폴더 만들기, 이름 바꾸기, 옮기기, 지우기, 휴지통에서 복원하기 |

필요한 것만 적는다. 읽기만 하는 앱은 `darak:read` 만.

**2. 로그인시킬 때 함께 요청한다.** 사람이 이미 로그인해 있으면 화면 없이 된다.

```
GET <발급자>/oauth2/auth?response_type=code&client_id=reports
    &scope=openid darak:read
    &audience=https://nas.example.com/api
    &redirect_uri=…&state=…
```

**3. 받은 `access_token` 을 붙여 부른다.** `id_token` 이 아니다.

```
curl -H "Authorization: Bearer $ACCESS_TOKEN" https://nas.example.com/api/files/teams/design/a.txt
```

부를 수 있는 것은 [`http-api.md` §2.6](http-api.md) 의 표와 [WebDAV](webdav.md) 다.

### 알아 둘 것

- **토큰은 API 마다 하나씩 받는다.** 둘 이상의 API 를 위한 토큰은 거절한다(401). 그것을 받은 다른 API 가 그대로 여기에 쓸 수 있기 때문이다.
- **ID 토큰은 거절한다.** 모든 앱이 자기 사용자의 ID 토큰을 가지고 있으므로, 받으면 아무 앱이나 그 사람이 된다.
- **사람이 NAS 웹에 회사 계정으로 한 번은 로그인했어야 한다.** 아니면 403 이고, 그때 계정이 연결된다. 앱은 NAS 로 가는 링크를 보여 주면 된다.
- 토큰은 몇 분 만에 끝난다. 확인은 요청이 올 때 하므로 **오래 걸리는 전송은 도중에 끊기지 않는다.** 401 이면 새로 받아 다시 부른다.
- 사람이 정지되거나 모든 곳에서 로그아웃하면 그 전에 받은 토큰은 늦어도 30 초 안에 막힌다.
- 토큰은 앱의 서버에만 둔다. 로그에 남기지 않는다.
- 활동 기록에는 사람과 함께 `client_id` 가 남는다.

| 답 | 뜻 | 할 일 |
|---|---|---|
| 401 | 끝났거나, 이 API 를 위한 토큰이 아니다 | 새로 받는다 |
| 403 `insufficient_scope` | 그 scope 를 받지 않았거나, 사람에게 그 권한이 없다 | 등록과 요청한 scope 를 본다 |
| 403 | 연결된 계정이 없거나, 그 파일을 열 수 없는 사람이다 | 본문의 이유를 보여 준다 |
| 503 | 지금 확인할 수 없다 | 잠시 뒤 다시. 토큰은 버리지 않는다 |

### API 의 이름은 URL 로

`audience` 는 `https://…` 여야 하고, `urn:…` 을 주면 서버가 뜨지 않는다. Hydra 는 앱이 요청한 audience 를 등록된 것과 **URL 로 비교한다**: scheme, host, path. `urn:` 에는 host 도 path 도 없어서 Hydra 에게는 모든 `urn:` 이 같다(v26.2.0).

**사람이 로그인해서 받는 토큰은 그래도 안전하다.** roster 의 로그인 앱이 이름을 글자 그대로 비교해서, 등록되지 않은 audience 를 `invalid_target` 으로 거절한다. URL 로 적는 것은 그 검사 하나에만 기대지 않기 위해서다. 로그인 앱을 거치지 않는 토큰(앱이 자기 자신으로 받는 client credentials)도 URL 이면 Hydra 가 직접 막는다.

## 개인 키

사람이 NAS 웹의 **내 토큰**에서 만들어 앱에 맡긴다. 이름, 읽기 전용인지, 기한을 그 사람이 정하고 언제든 폐기한다. 쓰는 법은 같다(`Authorization: Bearer rt_…`).

앱이 대신 만들어 달라고 할 수는 없다. 키는 그 사람을 대신하므로 만드는 것은 본인이다.
