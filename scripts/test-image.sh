#!/usr/bin/env bash
# Image-level s6 and credential-separation checks. Requires Docker; manual only.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
image="signpost:s6-test-$$"
container="signpost-s6-test-$$"
apply_container="signpost-s6-apply-test-$$"
cleanup() {
	docker rm -f "$container" "$apply_container" >/dev/null 2>&1 || true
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
docker logs "$container" 2>&1 | grep -q 'signpost-gc: collector started (dry-run, interval 24h)'

docker exec "$container" test -r /var/lib/signpost-gc
docker exec "$container" su-exec signpost-gc test -w /var/lib/signpost-gc

# Apply mode is opt-in and must be visible in the service log. The missing
# sync configuration makes this pass fail before any external request.
docker run -d --name "$apply_container" \
	-e GC_APPLY=true \
	-e GHCR_PAT=test-token \
	"$image" >/dev/null
apply_ready=false
for _ in $(seq 1 90); do
	if docker logs "$apply_container" 2>&1 | grep -q 'signpost-gc: collector started (apply, interval 24h)'; then
		apply_ready=true
		break
	fi
	sleep 1
done
if [ "$apply_ready" != true ]; then
	docker logs "$apply_container" >&2
	exit 1
fi

echo "image s6 and credential-separation checks passed"
