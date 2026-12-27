# Production image: darak (the WEB tier), its helper, the built interface,
# usersync, and the Samba
# CLIENTS darak drives — winbindd + ntlm_auth (login), smbpasswd (password
# change), pdbedit (the SSO gate reading `status: disabled`). It does NOT run
# smbd: the SMB server is a separate image (ghcr.io/lesomnus/usersync-smb, in the
# usersync repo) with its own `usersync watch --reload-smb` loop, so a darak or
# UI release redeploys only this pod and never bounces file serving.
#
# The two pods share one POSIX tree and one account database on the same node:
# this pod keeps only its own /etc/passwd in step (usersync --nss-only), the SMB
# pod owns tdbsam, the folders, and the smb.conf shares (nas-design.md ADR-9).
#
# Build context is the repository root.

# A commit on usersync's main, not a tag — because usersync has not published a
# tag yet, and @latest would resolve to whatever main is at build time rather
# than a reviewed point. This pin carries `usersync watch`, --nss-only (which
# deploy/prod/entrypoint.sh depends on), and `all: <profile>` cohorts, whose
# resolved membership internal/admin/teams.go now reads out of `usersync roster`.
#
# It also carries the reader views, and for this image that is not optional. A
# reader group is a read-only mount, mounts belong to a mount namespace, and the
# SMB pod cannot make this pod's — so --nss-only keeps that one action and the
# entrypoint's `usersync apply --nss-only` is what puts the views here. An older
# pin builds an image whose readers can see nothing over the web, while the SMB
# pod serves them normally: a split nothing else in the deployment would explain.
#
# It also carries deploy/accounts-cache.sh, which the entrypoint sources so a
# restart restores the accounts instead of recreating them (copied out below).
#
# It also carries `views` in `usersync roster` (usersync#15), which
# internal/admin/views.go routes readers by, and the stricter view handling of
# the same change: apply --nss-only here only takes down read-only id-mapped
# mounts, and only takes empty directories it made itself.
#
# It also carries paths.views (usersync#22): with it set, apply --nss-only mounts
# this pod's views at <views>/<reader>/<team> as well, and roster's views point
# there — which is where internal/admin/views.go then routes readers.
#
# Replace this with a tag the moment usersync publishes one.
# Includes the compatible log SDK, slog bridge and pretty exporter update
# from usersync#21; keep the web and SMB tiers on the same usersync source.
# dc12db8 adds read_all (usersync#25; roster's readers/views come resolved, so
# routing needs no change here), reloads usersync.yaml in `watch` and sweeps
# leftover view mountpoints (usersync#24).
# 49bc8de drops the legacy view location and moves `roster` to schema 2
# (usersync#27), which internal/admin accepts; it also carries the otel warning
# fix (#26).
# 379b864 adds the live overlay (usersync#36): `overlay:` in usersync.yaml,
# `roster --annotated`, `watch --status-dir`, and closing narrowed SMB sessions.
# darak's live layer (#49) needs it on this tier too — the web pod's watch must
# read the same overlay key the SMB pod does.
# 9140f29 adds roster `shares` (usersync#35): a subdirectory lent read-write to
# another team, mounted in both tiers — this one included, so darak can serve
# it. The roster key is strict, so this tier has to know it before a roster
# that uses it lands.
# b659740 adds `create: true` on a share (usersync#39) and retries blocked
# shares every minute — same reason: the key has to be known here first.
# 35fa718 adds users[].sso_subject (usersync#44), which `usersync roster` prints
# and internal/admin/ledger.go reads: whose an account is, where the roster says
# (darak#59). The key is strict, so it has to be known here first as well.
# 8202142 adds groups[].folders (usersync#54): a subfolder of an open team
# folder that another group owns, which internal/admin/folders.go reads to give
# each one its own trash (darak#94). Same reason again: this pod has to know the
# key before a roster uses it. It also stops an anonymous SMB share forcing its
# group on everyone connected (usersync#55), which is the file server's side.
#
# To build with another one, pass USERSYNC_VERSION rather than editing this: it
# is an argument of its own so that passing it EMPTY, which is what a blank line
# in deploy/prod/.env does, still means this pin and not "no version at all".
ARG USERSYNC_PIN=8202142ae6692270fdbd470185992b84b1ba5f00

# The images below are pinned the same way, to what their tag was when somebody
# last looked: a tag is moved by whoever publishes it. The digest is that of the
# index, which has every platform's image under it, and not of any one of them.
# Renovate moves both halves (renovate.json).
FROM golang:1.27-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/darak ./cmd/darak \
	&& CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/darak-helper ./cmd/darak-helper

# The tests, as a build stage, so CI gates on the same layers the image is made
# of rather than on a separate checkout that could differ.
#
# `internal/lint` runs here too: it is the check that the server never resolves
# a path itself, and it is a plain Go test precisely so it cannot be skipped by
# forgetting a step in a pipeline.
FROM build AS test
RUN --mount=type=cache,target=/root/.cache/go-build \
	go vet ./... && go test ./...

# usersync owns the accounts. It is a separate repository, pinned above so an
# image is reproducible.
FROM golang:1.27-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS usersync
ARG USERSYNC_PIN
ARG USERSYNC_VERSION
RUN CGO_ENABLED=0 go install -trimpath \
	github.com/lesomnus/usersync@${USERSYNC_VERSION:-$USERSYNC_PIN} \
	|| { \
		echo; \
		echo "Could not fetch usersync@${USERSYNC_VERSION:-$USERSYNC_PIN}."; \
		echo; \
		echo "  A branch name will not work: go install refuses a version string"; \
		echo "  containing a slash. Use a tag, or a commit hash:"; \
		echo "    --build-arg USERSYNC_VERSION=\$(git rev-parse HEAD)   # in a usersync checkout"; \
		echo; \
		echo "  If this said the module declares a different path, the ref predates"; \
		echo "  the module rename — usersync's default branch is still the template."; \
		echo; \
		exit 1; \
	} >&2
# The account cache script, from the SAME module version the binary was built
# from — so the two cannot drift apart. go install leaves the source in the
# module cache; nothing is fetched twice.
RUN cp "$(go env GOMODCACHE)"/github.com/lesomnus/usersync@*/deploy/accounts-cache.sh /accounts-cache.sh

# The interface. Built here and not committed: Node is a dependency of the
# IMAGE, not of `go build`, and the Go binary does not contain the result —
# `darak ui` serves it from /usr/share/darak/ui as an unprivileged process.
#
# Debian rather than Alpine for the reason deploy/dev gives: esbuild and rollup
# ship separate glibc and musl binaries, and the lockfile is resolved on glibc.
FROM node:26-bookworm-slim@sha256:91800df00693b328158b9ed5ed77eb28d63afdba500fed37789eed57dc17e214 AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci
COPY web/ ./
RUN npm run build

FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS app

# darak runs no smbd, only the samba CLIENTS it drives:
# samba-common-bin — smbpasswd (password change) and smbcontrol
# winbind        — ntlm_auth + winbindd, the web password check (a winbind client
#                  even standalone), and the domain client when an on-prem AD arrives
# samba          — kept ONLY for pdbedit, the one binary that reads tdbsam account
#                  flags for the SSO gate's `status: disabled` check; smbd ships in
#                  it too but is never started
# acl, attr      — POSIX ACLs and xattrs on the data volume
# zfsutils-linux — the `zfs` CLI, for darak's per-uid usage accounting. Userspace
#                  tools only, NOT the kernel module: they talk to the HOST's
#                  already-loaded module over a mounted /dev/zfs, so trixie's 2.3.x
#                  tools drive the host's 2.4.x kernel (the safe direction). darak
#                  treats zfs as best-effort (falls back to du), so a missing
#                  /dev/zfs degrades rather than breaks.
#
# ZFS is under the CDDL, so Debian ships zfsutils-linux in `contrib`, not `main`
# — trixie-slim enables only `main`, so `contrib` is added to the deb822 sources
# first (the classic sources.list branch is a fallback for other bases).
RUN ( [ -f /etc/apt/sources.list.d/debian.sources ] \
		&& sed -i '/^Components:/ s/$/ contrib/' /etc/apt/sources.list.d/debian.sources \
		|| sed -i 's/ main$/ main contrib/' /etc/apt/sources.list ) \
	&& apt-get update -qq \
	&& DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
		samba samba-common-bin winbind acl attr ca-certificates tzdata zfsutils-linux \
	&& rm -rf /var/lib/apt/lists/* \
	# Debian's samba package ships an /etc/samba/smb.conf with [homes],
	# [printers] and [print$] already in it. The entrypoint seeds its own global
	# section only when the file is ABSENT, so removing this makes "seed once"
	# mean what it says. An operator who mounts their own smb.conf still wins.
	&& rm -f /etc/samba/smb.conf

COPY --from=build /out/darak /out/darak-helper /usr/local/bin/
COPY --from=usersync /go/bin/usersync /usr/local/bin/usersync
COPY --from=usersync /accounts-cache.sh /usr/local/lib/usersync/accounts-cache.sh
# Owned by root and readable by all: the interface process reads it as nobody,
# and nothing that serves it may write to it.
COPY --from=web --chown=0:0 /src/web/dist /usr/share/darak/ui
COPY deploy/prod/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod 0755 /usr/local/bin/darak /usr/local/bin/darak-helper \
	/usr/local/bin/usersync /usr/local/bin/entrypoint.sh

# 8080 either way: the API server (with the interface behind it) or, run alone,
# the interface. The SMB pod (usersync-smb) owns 445.
EXPOSE 8080

# What to ask, in order: DARAK_HEALTH_URL if it is set and not empty, else the
# address the entrypoint started the API server on, http or https, which it left
# in /run. The interface run alone leaves no file, and an empty variable is
# darak's own default, http://localhost:8080/.
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
	CMD DARAK_HEALTH_URL="${DARAK_HEALTH_URL:-$(cat /run/darak-health-url 2>/dev/null)}" exec /usr/local/bin/darak healthcheck

# Unprivileged by default, so that running the image with nothing said serves
# the interface and nothing else (`darak ui`). The API server needs root to
# start helpers as each user, and has to be ASKED for with `user: root` — the
# entrypoint decides which of the two this is by that alone.
USER 65534:65534

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
