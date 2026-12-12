# Local test image: the server, its helper, the built interface, and the Samba
# pieces both paths need.
#
# Build context is the repository root, so that web/ is in it: the interface is
# built in its own stage and served by `darak ui`, not compiled into the binary.
FROM golang:1.27-trixie AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/darak ./cmd/darak \
	&& CGO_ENABLED=0 go build -trimpath -o /out/darak-helper ./cmd/darak-helper

# usersync owns the accounts here exactly as it does in production. Pinned to a
# commit so the image is reproducible, and so a local stack and a prod stack can
# be put on the same version deliberately rather than by accident.
#
# The live layer (config/usersync.yaml `overlay:`) needs usersync#36. Until it
# is merged, build with --build-arg USERSYNC_VERSION=<its commit>; then move
# this default to it.
FROM golang:1.27-trixie AS usersync
ARG USERSYNC_VERSION=1f662f4a8588c78282008e85b52b0cba807bc8c5
RUN CGO_ENABLED=0 go install -trimpath github.com/lesomnus/usersync@${USERSYNC_VERSION}

# The interface, as in deploy/prod.
FROM node:26-bookworm-slim AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci
COPY web/ ./
RUN npm run build

FROM debian:trixie-slim

# samba      — smbd, so the SMB path is real and not just described
# winbind    — ntlm_auth, which the web path uses to check passwords; it is a
#              winbind client even on a standalone server, so winbindd must run
# smbclient  — for poking at the share from inside the container
RUN apt-get update -qq \
	&& DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
		samba samba-common-bin winbind smbclient ca-certificates curl \
		passwd \
	&& rm -rf /var/lib/apt/lists/* \
	# Debian's samba package ships an /etc/samba/smb.conf with [homes],
	# [printers] and [print$] already in it. The entrypoint seeds its own global
	# section only when the file is ABSENT, so leaving this here meant the seeded
	# section never landed, print shares were exposed on a file server, and a
	# SECOND [homes] sat above the one usersync generates -- with Samba merging
	# the two by last-wins per parameter. Removing it makes "seed once" mean what
	# it says. An operator who mounts their own smb.conf still wins.
	&& rm -f /etc/samba/smb.conf

COPY --from=build /out/darak /out/darak-helper /usr/local/bin/
COPY --from=usersync /go/bin/usersync /usr/local/bin/usersync
COPY --from=web --chown=0:0 /src/web/dist /usr/share/darak/ui
COPY deploy/local/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod 0755 /usr/local/bin/entrypoint.sh /usr/local/bin/darak /usr/local/bin/darak-helper /usr/local/bin/usersync

EXPOSE 8080 445

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
