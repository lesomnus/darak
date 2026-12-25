#!/usr/bin/env bash
# Run the integration tests in a throwaway container.
#
# They assert the one property nothing else can: that the kernel refuses one user
# access to another's files because of who the helper process is running as. That
# needs real uids, real groups and real modes — so it needs root, and root on a
# developer's machine is the wrong place to create accounts and chown /srv.
#
# The image is built from a tar on stdin, so this works when the docker daemon is
# a sidecar and cannot see the local filesystem.
#
# One test mounts a directory, which an ordinary container may not do, and is
# skipped. DARAK_TEST_MOUNTS=1 runs it as well, in a container of its own that is
# given CAP_SYS_ADMIN and no AppArmor profile.
set -euo pipefail

cd "$(dirname "$0")/.."

tag="${1:-darak-test}"

echo "==> building $tag"
# ./dist, the repo-root build output; the interface is not needed here.
tar -c --exclude=.git --exclude=node_modules --exclude=./dist . | docker build -q -f Dockerfile.test -t "$tag" -

echo "==> running"
docker run --rm "$tag"

if [ "${DARAK_TEST_MOUNTS:-}" != 1 ]; then
	echo "==> TestARemovalStopsAtAMount was skipped; DARAK_TEST_MOUNTS=1 runs it, with CAP_SYS_ADMIN"
	exit 0
fi
echo "==> running what mounts"
out="$(docker run --rm --cap-add SYS_ADMIN --security-opt apparmor=unconfined "$tag" \
	go test -tags integration -count 1 -v -run '^TestARemovalStopsAtAMount$' ./internal/integration/ 2>&1)" || {
	echo "$out"
	exit 1
}
echo "$out"
# A skip is a success to `go test`, and here it is what was asked not to happen.
grep -q '^--- PASS: TestARemovalStopsAtAMount' <<<"$out" || {
	echo "==> it was skipped all the same: this docker does not allow the mount" >&2
	exit 1
}
