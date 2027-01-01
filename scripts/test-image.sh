#!/usr/bin/env bash
# Image-level s6 and credential-separation checks. Requires Docker; manual only.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
image="signpost:s6-test-$$"
container="signpost-s6-test-$$"
cleanup() {
	docker rm -f "$container" >/dev/null 2>&1 || true
	docker image rm -f "$image" >/dev/null 2>&1 || true
}
trap cleanup EXIT

docker build -t "$image" "$root" >/dev/null
docker run -d --name "$container" \
	-e GHCR_PAT=test-token \
	-e GHCR_USERNAME=test-user \
	-e ALIYUN_ACCESS_KEY_ID=test-key \
	-e ALIYUN_ACCESS_KEY_SECRET=test-secret \
	-e MAXMIND_ACCOUNT_ID=test-account \
	-e MAXMIND_LICENSE_KEY=test-license \
	"$image" >/dev/null

ready=false
for _ in $(seq 1 90); do
	if docker exec "$container" sh -c 'ps -o args | grep -q "[s]6-supervise signpost-gc" && [ -f /run/signpost-gc/env ]'; then
		ready=true
		break
	fi
	sleep 1
done
if [ "$ready" != true ]; then
	docker logs "$container" >&2
	exit 1
fi

processes="$(docker exec "$container" ps -o pid,ppid,user,args)"
grep -q 's6-supervise signpost-gc' <<<"$processes"
grep -q 's6-supervise signpostd' <<<"$processes"
grep -q 's6-supervise syncd' <<<"$processes"
grep -q 's6-supervise geoipupdate' <<<"$processes"

[ "$(docker exec "$container" stat -c '%a %U %G' /run/signpost-gc/env)" = "600 signpost-gc signpost-gc" ]
[ "$(docker exec "$container" stat -c '%a %U %G' /var/lib/signpost-gc)" = "700 signpost-gc signpost-gc" ]
if docker exec "$container" su-exec signpost cat /run/signpost-gc/env >/dev/null 2>&1; then
	echo "signpostd's user can read the GC credential file" >&2
	exit 1
fi
if docker exec "$container" sh -c 'tr "\0" "\n" </proc/1/environ | grep -E "^(GHCR_PAT|GHCR_USERNAME|ALIYUN_ACCESS_KEY_ID|ALIYUN_ACCESS_KEY_SECRET|MAXMIND_ACCOUNT_ID|MAXMIND_LICENSE_KEY)="'; then
	echo "credentials leaked into the s6 supervisor environment" >&2
	exit 1
fi
if docker exec "$container" grep -q -- '--apply' /etc/s6/signpost-gc/run; then
	echo "the managed collector must remain dry-run" >&2
	exit 1
fi

docker exec "$container" test -r /var/lib/signpost-gc
docker exec "$container" su-exec signpost-gc test -w /var/lib/signpost-gc

echo "image s6 and credential-separation checks passed"
