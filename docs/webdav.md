# WebDAV

`https://<서버>/dav/` 에서 파일을 WebDAV 로도 쓸 수 있다. rclone 이나 각 언어의 WebDAV 라이브러리를 그대로 붙이기 위한 것이다.

**드라이브로 연결하는 용도가 아니다.** 잠금(LOCK)이 없다. 탐색기나 Finder 에 붙이는 것은 SMB 로 한다.

같은 파일을 여는 다른 길일 뿐이다. 무엇이 보이고 무엇이 거절되는지는 [`/api/files`](http-api.md) 와 같고, 지운 것은 휴지통으로 간다.

## 로그인

사용자 이름은 아무거나, **비밀번호 자리에 토큰**(웹의 **내 토큰**에서 만든 `rt_…`)을 넣는다. `Authorization: Bearer …` 도 된다.

NAS 비밀번호는 받지 않는다. 도구마다 비밀번호 사본이 생기고, 하나만 끊을 방법이 없다. 웹의 로그인 세션도 쓰지 않는다.

## rclone

```sh
rclone config create nas webdav url=https://nas.example.com/dav vendor=other user=me pass="$(rclone obscure "$TOKEN")"

rclone lsf nas:teams/design
rclone copy ./out nas:teams/design/out
rclone sync nas:teams/design/data ./data
```

- 서버 안에서 복사할 때는 `--disable copy` 를 붙인다. 서버에 복사 기능이 없어서, 없으면 그 복사는 실패한다. 붙이면 이 컴퓨터를 거쳐 복사한다.
- 올린 파일의 수정 시각은 올린 때가 된다. `sync` 는 크기로 비교하므로, 크기가 같은데 내용이 바뀐 파일은 건너뛴다. 빠짐없이 보내려면 `--ignore-times` 를 붙인다(모든 파일을 다시 보낸다).

## 라이브러리

| | 확인한 것 |
|---|---|
| Python | `webdavclient3` 3.14.7 |
| JavaScript | `webdav` 5.12.0 |
| Go | `github.com/studio-b12/gowebdav` v0.13.0 |

```python
from webdav3.client import Client

c = Client({"webdav_hostname": "https://nas.example.com/dav/", "webdav_login": "me", "webdav_password": token})
c.upload_sync(remote_path="teams/design/a.txt", local_path="a.txt")
```

## 있는 것

| 메서드 | 다른 점 |
|---|---|
| `OPTIONS` | 로그인 없이 답한다. `DAV:` 헤더는 없다 — 일부만 있으므로 어느 등급이라고 말하지 않는다 |
| `PROPFIND` | `Depth: 0` 과 `1` 만. 없거나 `infinity` 면 403 `propfind-finite-depth` |
| `GET`·`HEAD` | Range 와 ETag 가 된다 |
| `PUT` | 다 받은 뒤에 한 번에 바꾼다. 새 파일은 201, 있던 파일은 204 이고 옛것은 휴지통으로 간다. 저장한 판의 `ETag` 를 돌려준다. `If-Match` 를 보내면 그 판일 때만 바꾸고 아니면 412 다([http-api §4.4](http-api.md)). 심볼릭 링크에 쓰면 링크가 일반 파일로 바뀌고 링크는 휴지통으로 가며, 가리키던 파일은 그대로다. `If` 헤더는 보지 않는다. `Content-Range` 는 400 |
| `MKCOL` | 부모가 없으면 409, 이미 있으면 405 |
| `MOVE` | 대상이 이미 있으면 `Overwrite` 와 상관없이 412. 다른 팀이나 다른 사람의 폴더로는 403 |
| `DELETE` | 휴지통으로. 휴지통(`.trash`) 바로 안의 것은 완전히 지우고, 폴더면 안에 있는 것까지 지운다. 도중에 끊기면 다시 보내 이어서 지운다. 일부를 못 지웠을 때 207 이 아니라 403 이나 409 하나로 답한다([§4.3](http-api.md)) |

없는 것은 `LOCK`, `UNLOCK`, `PROPPATCH`, `COPY` 이고 405 다.

맨 위에는 `homes/` 와 `teams/` 가 있다. 다른 사람의 홈은 열리지 않으니 자기 폴더는 `homes/<계정>/` 으로 바로 간다.

## 운영

- 개인 키를 받는 서버(`-token-roster`)에만 있고, 없으면 404 다.
- 앞단 프록시가 `PROPFIND`·`MKCOL`·`MOVE` 를 통과시켜야 한다. Traefik 은 그대로 된다.
