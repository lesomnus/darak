#!/usr/bin/env bash
# Bring up darak's WEB tier only — the serving half of the split lives in the
# usersync-smb image (smbd + winbindd + usersync watch --reload-smb).
#
# This pod runs darak, and the samba pieces darak itself needs: winbindd (so
# ntlm_auth can check a password), smbpasswd (so a password can be changed), and
# pdbedit (so the SSO gate can read `status: disabled` from tdbsam). It does NOT
# run smbd and does NOT own the shared state: the SMB pod is authoritative for
# tdbsam, the group/home folders, and the smb.conf shares. This pod keeps only
# its own /etc/passwd in step with the roster, so uids resolve for file I/O.
#
# Accounts here means NSS accounts: `usersync ... --nss-only` writes /etc/passwd,
# /etc/group and memberships and leaves tdbsam, folders, ACLs and quota to the
# SMB pod. Both pods watch the same roster and converge independently; a new
# user's tdbsam account (SMB pod) and passwd entry (this pod) appear within a
# poll of each other.
set -euo pipefail

DATA_ROOT=${DARAK_ROOT:-/srv/data}
CONFIG_DIR=${DARAK_CONFIG:-/etc/darak}
STATE_DIR=${DARAK_STATE:-/var/lib/darak}
ADMIN_GROUP=${DARAK_ADMIN_GROUP:-admin}
ADMIN_GID=${DARAK_ADMIN_GID:-2000}
ADMIN_MEMBERS=${DARAK_ADMIN_MEMBERS:-}
# Optional persistent directory for the account cache (see "accounts" below).
# Unset = no cache: every start recreates the accounts. Must not be the SMB pod's
# directory — the two pods keep different account sets.
ACCOUNTS_DIR=${USERSYNC_ACCOUNTS_DIR:-}

log() { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
fatal() { printf '\033[1;31mfatal:\033[0m %s\n' "$*" >&2; }
die() {
	fatal "$*"
	exit 1
}

# Which of the two this container is, decided by who it runs as.
#
# The image's default user is unprivileged, and run that way it is the interface
# and nothing else: no roster, no winbindd, no accounts — `darak ui` over the
# build in the image. The API server is what `user: root` asks for. `ui` as the
# first argument says the same thing explicitly, and still refuses root (darak
# ui does, not this script).
UI_DIR=${DARAK_UI_DIR:-/usr/share/darak/ui}
if [[ ${1:-} == ui || $(id -u) != 0 ]]; then
	[[ ${1:-} == ui ]] && shift
	log "darak ui"
	exec /usr/local/bin/darak ui -dir "$UI_DIR" "$@"
fi

[[ -f "$CONFIG_DIR/roster.yaml" ]] || die "no roster at $CONFIG_DIR/roster.yaml — mount it"
[[ -f "$CONFIG_DIR/usersync.yaml" ]] || die "no config at $CONFIG_DIR/usersync.yaml — mount it"

# Decided here, before anything is changed. A deployment that creates accounts
# and only then discovers it has no TLS has already done work that has to be
# reasoned about; refusing first means a bad start left the system as it was.
args=(
	-root "$DATA_ROOT"
	-helper /usr/local/bin/darak-helper
	-shares "$STATE_DIR/shares.json"
	-session-epochs "$STATE_DIR/session-epochs.json"
	-activity "$STATE_DIR/activity"
	-admin-group "$ADMIN_GROUP"
)

# Anonymous (public-folder) access. When set, an unauthenticated web request is
# served as this OS account instead of refused, so the folders the roster marks
# `anonymous:` can be read (and, where the mode allows, written) without signing
# in. The account MUST exist, belong to no group, and have no SMB credential:
# the kernel then confines it to world-accessible folders and it can never mount
# over SMB. `nobody` satisfies all three on this image. Unset (the default)
# disables anonymous access entirely.
if [[ -n ${DARAK_ANONYMOUS_USER:-} ]]; then
	getent passwd "$DARAK_ANONYMOUS_USER" >/dev/null ||
		die "DARAK_ANONYMOUS_USER=$DARAK_ANONYMOUS_USER does not resolve to an account (use an existing one with no groups and no SMB, e.g. nobody)"
	args+=(-anonymous-user "$DARAK_ANONYMOUS_USER")
fi

# The interface. darak serves it at / either way, and never from this process:
# by default it starts `darak ui` over the build in the image as DARAK_UI_USER
# (65533 — not nobody, which is the usual DARAK_ANONYMOUS_USER, and darak refuses
# the two sharing a uid), and with DARAK_UI_UPSTREAM it proxies to an interface deployed on its
# own — this same image, run without `user: root`.
if [[ -n ${DARAK_UI_UPSTREAM:-} ]]; then
	args+=(-ui-upstream "$DARAK_UI_UPSTREAM")
else
	args+=(-ui-dir "$UI_DIR" -ui-user "${DARAK_UI_USER:-65533:65533}")
fi

# The live layer: permissions changed from the web, written here and merged over
# the git roster by usersync in every pod (nas-design.md ADR-1, 2026-12-12). The
# overlay path must be the one usersync.yaml's `overlay:` names; the status
# directory is where each pod's `usersync watch --status-dir` reports what it
# applied. Unset, permissions are changed in the roster only.
if [[ -n ${DARAK_LIVE_OVERLAY:-} ]]; then
	args+=(-live-overlay "$DARAK_LIVE_OVERLAY")
fi
if [[ -n ${DARAK_LIVE_STATUS:-} ]]; then
	args+=(-live-status "$DARAK_LIVE_STATUS")
fi

# The session-cookie signing key. Cookies are signed (HMAC), not stored, so more
# than one replica can verify each other's sessions — but only if they share the
# key. Without this every replica invents its own and a cookie minted on one pod
# is rejected by the next, which reads as a random logout under a load balancer.
# A file, not an env value, because argv and the environment are both readable
# through /proc; empty (a single replica) lets darak use a random per-process key.
if [[ -n ${DARAK_COOKIE_KEY_FILE:-} ]]; then
	[[ -r ${DARAK_COOKIE_KEY_FILE} ]] ||
		die "cannot read $DARAK_COOKIE_KEY_FILE — is the cookie-key secret mounted?"
	args+=(-cookie-key-file "$DARAK_COOKIE_KEY_FILE")
fi

# Who terminates TLS. The proxy is asked about first: the compose file always
# names a certificate and a key, because it has defaults for the two paths, so
# their being set says nothing about what was meant. Saying 1 here does.
if [[ ${DARAK_BEHIND_PROXY:-} == "1" ]]; then
	log "DARAK_BEHIND_PROXY=1: serving plain HTTP; DARAK_TLS_CERT and DARAK_TLS_KEY are not looked at"
	args+=(-forwarded-for) # the client's address is what that proxy says it is
	scheme=http
elif [[ -n ${DARAK_TLS_CERT:-} ]]; then
	[[ -n ${DARAK_TLS_KEY:-} ]] || die "DARAK_TLS_CERT is set but DARAK_TLS_KEY is not"
	[[ -r ${DARAK_TLS_CERT} ]] || die "cannot read $DARAK_TLS_CERT — is the TLS directory mounted?"
	[[ -r ${DARAK_TLS_KEY} ]] || die "cannot read $DARAK_TLS_KEY"
	args+=(-tls-cert "$DARAK_TLS_CERT" -tls-key "$DARAK_TLS_KEY")
	scheme=https
else
	# Session cookies are Secure, so over plain HTTP the browser never sends one
	# back: logins appear to work and nothing happens. Either terminate TLS here
	# or say explicitly that something in front does.
	die "no TLS: set DARAK_TLS_CERT and DARAK_TLS_KEY, or DARAK_BEHIND_PROXY=1 if a reverse proxy terminates it"
fi

# Where the container's health check finds the server, which only this script
# knows: the scheme was just decided, and the address is darak's own default
# unless the arguments this script passes on say otherwise. An address that
# listens on everything is reached as localhost.
addr=:8080
previous=
for arg in "$@"; do
	case $previous in -addr | --addr) addr=$arg ;; esac
	case $arg in -addr=* | --addr=*) addr=${arg#*=} ;; esac
	previous=$arg
done
health_host=${addr%:*}
case $health_host in '' | 0.0.0.0 | '[::]') health_host=localhost ;; esac
health_url="$scheme://$health_host:${addr##*:}/"

# The mark in the corner and in the tab title. Both optional; without them the
# interface uses its own glyph and calls itself "파일 서버".
if [[ -n ${DARAK_BRAND_NAME:-} ]]; then
	args+=(-brand-name "$DARAK_BRAND_NAME")
fi
if [[ -n ${DARAK_BRAND_LOGO:-} ]]; then
	[[ -r ${DARAK_BRAND_LOGO} ]] ||
		die "cannot read $DARAK_BRAND_LOGO — put the file inside DARAK_CONFIG, which is mounted at /etc/darak"
	args+=(-brand-logo "$DARAK_BRAND_LOGO")
fi

# How much darak writes to the log. Unset leaves it at its default, info.
if [[ -n ${DARAK_LOG_LEVEL:-} ]]; then
	case $DARAK_LOG_LEVEL in
	debug | info | warn | error) args+=(-log-level "$DARAK_LOG_LEVEL") ;;
	*) die "DARAK_LOG_LEVEL=$DARAK_LOG_LEVEL is not a log level — use debug, info, warn or error" ;;
	esac
fi

# Signing in with the company account. Off unless an issuer is given.
#
# It adds a way to prove WHO somebody is and nothing else: which account that is
# comes from the roster — the name in their address, and their `sub` where the
# roster declares one (lesomnus/darak#59) — and whether that account may sign in
# is still answered by tdbsam on every attempt (the gate reads it with pdbedit).
# So `status: disabled` in the roster keeps closing SMB and the web together.
#
# The client secret leaves the environment here, issuer or not: helpers are
# exec'd from the server and inherit its environment. What is kept is a shell
# variable, which nothing this script starts can see.
oidc_secret=${DARAK_OIDC_CLIENT_SECRET:-}
unset DARAK_OIDC_CLIENT_SECRET
if [[ -n ${DARAK_OIDC_ISSUER:-} ]]; then
	[[ -n ${DARAK_OIDC_CLIENT_ID:-} ]] || die "DARAK_OIDC_ISSUER is set but DARAK_OIDC_CLIENT_ID is not"
	[[ -n ${DARAK_OIDC_REDIRECT_URL:-} ]] ||
		die "DARAK_OIDC_ISSUER is set but DARAK_OIDC_REDIRECT_URL is not — it must be the address a browser actually reaches this server on, e.g. https://darak.example.com/api/sso/callback"
	# An address's local part names the account it signs in to, so only
	# addresses in domains this organisation controls may be read at all.
	[[ -n ${DARAK_OIDC_EMAIL_DOMAINS:-} ]] ||
		die "DARAK_OIDC_ISSUER is set but DARAK_OIDC_EMAIL_DOMAINS is not — an address names the account it signs in to, so say which domains are yours (e.g. example.com)"
	# A reverse proxy signing people in is gone (darak#59). Starting anyway
	# would draw a button that leads nowhere.
	[[ ${DARAK_SSO_FORWARD_AUTH:-} != "1" ]] ||
		die "DARAK_SSO_FORWARD_AUTH is gone: darak signs people in itself now. Remove it, and the proxy's route to /api/sso/forward"
	# Settings that no longer do anything, said once and otherwise ignored, so
	# that a deployment can drop them after the image rather than with it.
	for gone in DARAK_OIDC_TENANT DARAK_OIDC_PREVIOUS_ISSUER DARAK_SSO_TRUST_EMAIL; do
		[[ -z ${!gone:-} ]] || log "$gone is no longer used and is ignored (darak#59); it can be removed"
	done

	args+=(
		-oidc-issuer "$DARAK_OIDC_ISSUER"
		-oidc-client-id "$DARAK_OIDC_CLIENT_ID"
		-oidc-redirect-url "$DARAK_OIDC_REDIRECT_URL"
		-oidc-email-domains "$DARAK_OIDC_EMAIL_DOMAINS"
		-sso-logins "$STATE_DIR/sso-logins.json"
		-sso-old-pins "$STATE_DIR/identities.json"
		-identity-journal "$STATE_DIR/identity-journal.jsonl"
	)

	# What darak would refuse about the keys' settings, refused here instead: the
	# flags below are passed only with DARAK_TOKEN_ROSTER, so without it darak
	# would never hear of the rest and start with keys that do not work.
	for name in DARAK_TOKEN_ROSTER_APP DARAK_TOKEN_ROSTER_ACCOUNT DARAK_TOKEN_AUDIENCE; do
		[[ -z ${!name:-} || -n ${DARAK_TOKEN_ROSTER:-} ]] ||
			die "$name is set but DARAK_TOKEN_ROSTER is not — say where the identity service is, or remove $name"
	done
	[[ -z ${DARAK_TOKEN_AUDIENCE:-} || $DARAK_TOKEN_AUDIENCE != "$DARAK_OIDC_CLIENT_ID" ]] ||
		die "DARAK_TOKEN_AUDIENCE is the same as DARAK_OIDC_CLIENT_ID — the API needs a name of its own, e.g. https://nas.example.com/api, or an ID token would be taken for an access token"
	if [[ -n ${DARAK_TOKEN_ROSTER_APP:-} && -z ${DARAK_TOKEN_ROSTER_ACCOUNT:-} ]]; then
		die "DARAK_TOKEN_ROSTER_APP is set but DARAK_TOKEN_ROSTER_ACCOUNT is not — set both, or neither"
	elif [[ -z ${DARAK_TOKEN_ROSTER_APP:-} && -n ${DARAK_TOKEN_ROSTER_ACCOUNT:-} ]]; then
		die "DARAK_TOKEN_ROSTER_ACCOUNT is set but DARAK_TOKEN_ROSTER_APP is not — set both, or neither"
	fi

	# People's keys, checked at the identity service whose issuer this is. The
	# key file stays where it is mounted: root reads it, and the helpers, which
	# run as the users, cannot.
	if [[ -n ${DARAK_TOKEN_ROSTER:-} ]]; then
		[[ -r ${DARAK_TOKEN_ROSTER_KEY_FILE:-} ]] ||
			die "DARAK_TOKEN_ROSTER is set but DARAK_TOKEN_ROSTER_KEY_FILE cannot be read"
		args+=(
			-token-roster "$DARAK_TOKEN_ROSTER"
			-token-roster-key-file "$DARAK_TOKEN_ROSTER_KEY_FILE"
			-token-roster-tenant "${DARAK_TOKEN_ROSTER_TENANT:-}"
			-token-roster-group "${DARAK_TOKEN_ROSTER_GROUP:-}"
			-token-roster-app "${DARAK_TOKEN_ROSTER_APP:-}"
			-token-roster-account "${DARAK_TOKEN_ROSTER_ACCOUNT:-}"
			-token-audience "${DARAK_TOKEN_AUDIENCE:-}"
		)
	fi

	# The secret goes in as a FILE, never as an argument and never as an
	# environment variable. argv is world-readable through /proc. One given by
	# value is written below, once there is a state directory to write it in.
	if [[ -n $oidc_secret ]]; then
		args+=(-oidc-client-secret-file "$STATE_DIR/oidc.secret")
	elif [[ -n ${DARAK_OIDC_CLIENT_SECRET_FILE:-} ]]; then
		[[ -r ${DARAK_OIDC_CLIENT_SECRET_FILE} ]] ||
			die "cannot read $DARAK_OIDC_CLIENT_SECRET_FILE"
		args+=(-oidc-client-secret-file "$DARAK_OIDC_CLIENT_SECRET_FILE")
	fi
else
	# Signing in is what links a key's owner to an account, so without an issuer
	# none of these does anything.
	for name in DARAK_TOKEN_ROSTER DARAK_TOKEN_ROSTER_KEY_FILE DARAK_TOKEN_ROSTER_TENANT \
		DARAK_TOKEN_ROSTER_GROUP DARAK_TOKEN_ROSTER_APP DARAK_TOKEN_ROSTER_ACCOUNT DARAK_TOKEN_AUDIENCE; do
		[[ -z ${!name:-} ]] ||
			die "$name is set but DARAK_OIDC_ISSUER is not — people's keys need signing in with the company account; set the issuer, or remove $name"
	done
fi

# The roster last: a static check with no system access, so a typo in it is a
# refusal to start like the ones above, not a half-applied set of accounts.
(cd "$CONFIG_DIR" && usersync validate)

# `mode: audit` means a directory service owns the accounts; usersync refuses to
# create any. Read the mode rather than assuming this pod still makes accounts.
config=$(cd "$CONFIG_DIR" && usersync config) ||
	die "usersync config failed, so whether this pod makes the accounts is not known — see its message above, and check $CONFIG_DIR/usersync.yaml"
mode=$(sed -n 's/^mode:[[:space:]]*//p' <<<"$config" | tr -d '"' | head -1)

# --- layout -----------------------------------------------------------------
#
# The SMB pod's usersync owns the per-user and per-group folders; this pod only
# ensures the shared ROOTS exist so darak can serve straight away on a cold
# start, and it sets them to the SAME modes the SMB pod does — so the two agree
# rather than fight. State is this pod's own, and comes after the live layer so
# that it ends 0700 even where the overlay is kept inside it.
install -d -m 0755 "$DATA_ROOT" "$DATA_ROOT/teams"
install -d -m 0711 "$DATA_ROOT/homes"
if [[ -n ${DARAK_LIVE_OVERLAY:-} ]]; then
	install -d -m 0755 "$(dirname "$DARAK_LIVE_OVERLAY")"
fi
if [[ -n ${DARAK_LIVE_STATUS:-} ]]; then
	install -d -m 0755 "$DARAK_LIVE_STATUS"
fi
install -d -m 0700 "$STATE_DIR"

# Made empty and 0600 first and written second: a umask would only apply to a
# new file, and one left here with a looser mode would have kept it.
if [[ -n ${DARAK_OIDC_ISSUER:-} && -n $oidc_secret ]]; then
	install -m 0600 /dev/null "$STATE_DIR/oidc.secret"
	printf '%s' "$oidc_secret" >"$STATE_DIR/oidc.secret"
fi
unset oidc_secret

# Read by HEALTHCHECK in deploy/prod/Dockerfile, which hands it to `darak
# healthcheck` as DARAK_HEALTH_URL unless an operator has set that.
printf '%s\n' "$health_url" >/run/darak-health-url

# --- samba (client only) ----------------------------------------------------
#
# No smbd runs here, so this is a GLOBAL-ONLY smb.conf: enough for the three
# clients darak drives — ntlm_auth (through winbindd), smbpasswd, and pdbedit —
# to read the shared tdbsam standalone. No shares and no full_audit: the SMB pod
# serves the shares and writes the audit log, which darak reads off the shared
# volume via -smb-log. An operator who mounts their own smb.conf still wins.
log "samba (client config)"
install -d -m 0755 /var/lib/samba/private /var/log/samba /run/samba

if [[ ! -f /etc/samba/smb.conf ]]; then
	cat >/etc/samba/smb.conf <<-EOF
		[global]
		   workgroup = ${SMB_WORKGROUP:-WORKGROUP}
		   server string = ${SMB_SERVER_STRING:-darak}
		   security = user
		   passdb backend = tdbsam
		   map to guest = never
		   disable netbios = yes
		   log level = 1
	EOF
fi

# --- accounts (NSS only) ----------------------------------------------------

log "accounts (nss-only)"
cd "$CONFIG_DIR"

# The container's /etc/passwd is an image file, so every start used to create
# all 82 users and 27 groups from scratch — 15 s before darak could listen
# (2026-10-05). The cache puts back what usersync made last time, and apply only
# does what the roster changed. The script comes from the pinned usersync
# version; its header has the details.
# shellcheck source=/dev/null
source /usr/local/lib/usersync/accounts-cache.sh
accounts_cache_init

case "${mode:-manage}" in
audit)
	log "mode: audit — a directory owns the accounts; verifying instead of applying"
	usersync audit || echo "WARNING: the directory and the roster disagree; see above" >&2
	;;
*)
	# --nss-only: /etc/passwd, groups and memberships only. The SMB pod applies
	# the tdbsam accounts and the folders. Foreground so /etc/passwd is populated
	# before darak serves and before the operator group is added on top.
	usersync apply --nss-only
	;;
esac

# --- operator group ---------------------------------------------------------
#
# Membership in this POSIX group is what opens the operator page. It is created
# here rather than declared in roster.yaml because it is not a team. gid 2000
# sits BELOW usersync's managed window, so usersync neither creates it nor
# strips it: `usermod -G` from the nss-only reconcile preserves a below-window
# supplementary group, so the admin group survives every hot-reload. Membership
# is SET (not added to) on every start from DARAK_ADMIN_MEMBERS — derived state,
# like the accounts. Set, because the account cache brings the group back with
# its last members, and someone taken off the list must not stay an operator.
if [[ -n $ADMIN_GROUP ]]; then
	log "operator group ($ADMIN_GROUP, gid $ADMIN_GID)"
	if ! getent group "$ADMIN_GROUP" >/dev/null; then
		groupadd -g "$ADMIN_GID" "$ADMIN_GROUP" ||
			die "could not create the $ADMIN_GROUP group at gid $ADMIN_GID"
	fi
	operators=()
	# Split by read rather than by an unquoted expansion, which would also expand
	# a * in a name against the files here. It answers 1 at the end of its input.
	IFS=$' \t\n' read -r -d '' -a members <<<"${ADMIN_MEMBERS//,/ }" || true
	for u in "${members[@]}"; do
		if ! id "$u" >/dev/null 2>&1; then
			echo "WARNING: $u is in DARAK_ADMIN_MEMBERS but is not an account; skipping" >&2
			continue
		fi
		operators+=("$u")
		log "  $u is an operator"
	done
	gpasswd -M "$(
		IFS=,
		echo "${operators[*]}"
	)" "$ADMIN_GROUP" >/dev/null ||
		die "could not set the members of $ADMIN_GROUP"
	if [[ -z $ADMIN_MEMBERS ]]; then
		echo "note: DARAK_ADMIN_MEMBERS is empty, so nobody can reach the operator page" >&2
	fi
fi
save_accounts

# --- supervision ------------------------------------------------------------
#
# From here on this script is the parent of everything it starts, and the
# container lives exactly as long as all of it does. darak alone answers the
# health check, so a winbindd that died used to leave a healthy container no
# password could sign in to, and a watcher that died one that never heard of a
# new account. Neither is repaired in place: the container ends, and the restart
# policy brings the whole of it back in a state this script has been through.
declare -A helpers=() # what runs beside darak: its name, by its pid
darak_pid=
darak_status= # set once darak has ended
stopping=     # set once darak has been told to stop

# A signal to the container is one to this script, and what it is about is darak:
# the first has it finish the uploads it is in the middle of, and the second,
# which darak no longer catches, ends it where it is. Before there is a darak,
# and after, there is nothing to wait for.
#
# SIGTERM for SIGINT too. darak takes the two for the same, but bash starts what
# it puts in the background with SIGINT ignored, and the second of two would be
# ignored again.
#
# SIGQUIT is itself. It is how a Go program that is stuck is asked where: darak
# writes what every goroutine is at to the log and ends with status 2, and the
# container with it. SIGHUP is not passed on, since darak has no use for one.
#
# shellcheck disable=SC2317 # reached by the traps below, which shellcheck does not follow
on_signal() { # what darak is to be sent
	[[ -z $darak_status ]] || exit "$darak_status"
	[[ -n $darak_pid ]] || exit 143
	stopping=1
	kill -s "$1" "$darak_pid" 2>/dev/null || true
}
trap 'on_signal TERM' TERM INT
trap 'on_signal QUIT' QUIT

# Wait for any one of these pids to end: which it was in `ended`, and how in
# `status`. `wait` is what this has to be blocked in, since bash runs a trap
# between commands and `wait` is the one it cuts short for it -- which is why
# this goes round again when nothing ended.
#
# Asked first of each, because `wait -n` does not answer for one that a signal
# killed while this script was at something else: it says there is no such job,
# or waits for the others. `wait` for that pid by itself still knows.
next_ended() {
	local pid
	while :; do
		for pid in "$@"; do
			kill -0 "$pid" 2>/dev/null && continue
			ended=$pid status=0
			wait "$pid" || status=$?
			return 0
		done
		ended='' status=0
		wait -n -p ended "$@" || status=$?
		[[ -z ${ended:-} ]] || return 0
	done
}

# Asked to end and given a moment to: winbindd has databases open on the samba
# volume. One that does not is ended with the container, by the kernel, and this
# has to fit with darak's 30 s in what a stop is given.
stop_helpers() {
	kill -s TERM "${!helpers[@]}" 2>/dev/null || true
	for _ in $(seq 50); do
		# True while any of them is there.
		kill -0 "${!helpers[@]}" 2>/dev/null || return 0
		sleep 0.1
	done
}

# --- winbind (for ntlm_auth) ------------------------------------------------
#
# ntlm_auth is a winbind client even on a standalone server, so a password login
# fails as a helper error without winbindd. smbd is NOT started — the SMB pod
# serves. Wait for winbindd here, where a not-ready is one clear line, instead of
# at the first login.
#
# In the foreground (-F), so that it stays the child this script started. As a
# daemon it forks itself away, and nobody would be told when it ends. Its log is
# the same file either way.
log "winbindd"
winbindd -F &
helpers[$!]=winbindd
for _ in $(seq 100); do
	wbinfo -p >/dev/null 2>&1 && break
	kill -0 "${!helpers[@]}" 2>/dev/null || break
	sleep 0.2
done
wbinfo -p >/dev/null 2>&1 || die "winbindd did not become ready; web logins would all fail"

# --- hot-reload (nss-only) --------------------------------------------------
#
# Keep /etc/passwd in step with the roster without a restart: a restart takes the
# web down until this script is through again and cuts off a long upload, and
# with no DARAK_COOKIE_KEY_FILE it also logs everyone out, because the key that
# signs the sessions is then made anew. `usersync watch --nss-only`
# re-applies the NSS accounts on every roster change (the SMB pod's own watch
# reconciles tdbsam and the folders). In `audit` mode usersync must not apply and
# watch refuses it, so the watcher is only started in manage mode.
#
# A roster that does not load does not end it: it says so and keeps the last good
# one. What does is `mode:` changing under it, and then the restart that follows
# is what it means to have.
#
# In a session of its own, like darak below: on a terminal (`docker run -it`) a
# Ctrl-C goes to the whole process group as well as here, and only this script is
# to decide who stops and in what order. winbindd leaves the group by itself.
if [[ ${mode:-manage} != audit ]]; then
	watch_args=(--nss-only)
	# Report what this pod applied, so a live change can be shown as landed here.
	if [[ -n ${DARAK_LIVE_STATUS:-} ]]; then
		watch_args+=(--status-dir "$DARAK_LIVE_STATUS" --status-name "${DARAK_LIVE_STATUS_NAME:-darak}")
	fi
	setsid usersync watch "${watch_args[@]}" &
	helpers[$!]="usersync watch"
	log "nss hot-reload watcher (pid $!)"
	# Its loop is not one of the helpers: without it the next start is slower, and
	# that is all.
	accounts_cache_follow
else
	log "nss hot-reload watcher off (mode=audit)"
fi

# --- go ---------------------------------------------------------------------

log "darak"
setsid /usr/local/bin/darak "${args[@]}" "$@" &
darak_pid=$!

failed=
next_ended "$darak_pid" "${!helpers[@]}"
if [[ $ended != "$darak_pid" ]]; then
	# One that ends while darak is already stopping is no news.
	if [[ -z $stopping ]]; then
		failed=1
		fatal "${helpers[$ended]} ended with status $status; stopping darak and ending the container, for its restart policy to start it again"
		stopping=1
		kill -s TERM "$darak_pid" 2>/dev/null || true
	fi
	next_ended "$darak_pid"
fi
# Failed whatever darak says of its own end: 0 is how a container says it was
# meant to stop, and `restart: on-failure` believes it.
darak_status=${failed:-$status}
log "darak ended with status $status"
stop_helpers
exit "$darak_status"
