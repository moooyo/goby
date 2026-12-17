#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf 'Usage: %s [--image <locally-built Goby runtime image>]\n' "$0"
}

case "${1:-}" in
  --image) [[ $# == 2 && -n $2 ]] || { usage >&2; exit 2; }; image=$2 ;;
  -h|--help) usage; exit 0 ;;
  '') image='' ;;
  *) usage >&2; exit 2 ;;
esac

for tool in docker ffmpeg jq curl; do
  command -v "$tool" >/dev/null || { printf 'Missing %s\n' "$tool" >&2; exit 1; }
done

repo=$(cd -- "$(dirname -- "$0")/.." && pwd)
# Bind mounts must refer to this host, not a remote Docker context.
docker_local=(docker --host unix:///var/run/docker.sock)
"${docker_local[@]}" compose version >/dev/null
# This base image is shared; do not pull it as a side effect of the drill.
postgres_image=${GOBY_RECOVERY_POSTGRES_IMAGE:-postgres:17-bookworm}
"${docker_local[@]}" image inspect -- "$postgres_image" >/dev/null

umask 077
work=$(mktemp -d /tmp/goby-recovery.XXXXXX)
prefix="goby-recovery-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
source_project="${prefix}-source"
target_project="${prefix}-target"
owned_image=''
if [[ -z $image ]]; then
  image="$prefix:rehearsal"
  owned_image=$image
fi

compose() {
  local project=$1
  shift
  # Do not inherit settings or the repository's .env from another deployment.
  env -i HOME="$HOME" PATH="$PATH" "${docker_local[@]}" compose \
    --env-file "$work/$project.env" -f "$repo/deploy/oci/compose.yaml" -p "$project" "$@"
}

started=()
cleanup() {
  local result=$? project
  trap - EXIT
  trap '' INT TERM
  for project in ${started[@]+"${started[@]}"}; do
    if [[ $result != 0 ]]; then
      compose "$project" logs --no-color --tail 40 >&2 || true
    fi
    if ! compose "$project" down --volumes --remove-orphans >&2; then
      printf 'Failed to clean up project %s\n' "$project" >&2
      result=1
    fi
  done
  if [[ -n $owned_image ]] && "${docker_local[@]}" image inspect "$owned_image" >/dev/null 2>&1; then
    "${docker_local[@]}" image rm "$owned_image" >/dev/null || result=1
  fi
  rm -rf -- "$work" || result=1
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

media="$work/media"
fixture="$media/Recovery Fixture (2026)"
mkdir -p "$fixture"
chmod 0755 "$media" "$fixture"
ffmpeg -nostdin -v error -f lavfi -i 'testsrc2=s=160x96:r=24:d=2' \
  -c:v mpeg4 -threads 1 "$fixture/Recovery Fixture (2026).mp4"
ffmpeg -nostdin -v error -f lavfi -i 'color=c=blue:s=64x96' \
  -frames:v 1 -threads 1 "$fixture/poster.png"
chmod 0644 "$fixture/Recovery Fixture (2026).mp4" "$fixture/poster.png"

for project in "$source_project" "$target_project"; do
  printf '%s\n' \
    "GOBY_MEDIA_DIR=$media" "GOBY_OCI_IMAGE=$image" 'GOBY_PORT=0' \
    'GOBY_HW_BACKEND=software' "GOBY_POSTGRES_IMAGE=$postgres_image" \
    >"$work/$project.env"
done
printf '%s\n' \
  'GOBY_BOOTSTRAP_ADMIN_USER=recovery-admin' \
  'GOBY_BOOTSTRAP_ADMIN_PASSWORD=synthetic-recovery-password' \
  'GOBY_BOOTSTRAP_LIBRARY_NAME=Recovery Library' \
  'GOBY_BOOTSTRAP_LIBRARY_KIND=movie' \
  'GOBY_BOOTSTRAP_LIBRARY_PATH=/media' >>"$work/$source_project.env"

if [[ -n $owned_image ]]; then
  printf 'Building the isolated recovery image\n'
  compose "$source_project" build goby
else
  "${docker_local[@]}" image inspect "$image" >/dev/null
fi

url_for() {
  local addr
  addr=$(compose "$1" port goby 8096)
  [[ $addr =~ ^127\.0\.0\.1:[1-9][0-9]*$ ]] || return 1
  printf 'http://%s\n' "$addr"
}
http() {
  curl -q --noproxy '*' --fail --silent --show-error --max-time 10 "$@"
}
mounted() {
  local project=$1
  shift
  compose "$project" run --rm --no-deps -T --entrypoint /bin/sh goby -eu -c "$@"
}
postgres() {
  local project=$1
  shift
  compose "$project" exec -T postgres "$@"
}

printf 'Importing synthetic local media and artwork into the source instance\n'
started+=("$source_project")
compose "$source_project" up -d --no-build --pull never --wait --wait-timeout 120
base=$(url_for "$source_project")
login=$(http -H 'Content-Type: application/json' --data \
  '{"username":"recovery-admin","password":"synthetic-recovery-password","client_name":"Recovery Rehearsal"}' \
  "$base/api/v1/auth/login")
token=$(jq -er '.access_token | select(length > 0)' <<<"$login")
session_id=$(jq -er '.session_id' <<<"$login")
api() {
  http -H "Authorization: Bearer $token" "$@"
}
api -X POST "$base/admin/v1/libraries/1/scan" >/dev/null

item=''
for ((i = 0; i < 120; i++)); do
  item=$(api "$base/api/v1/libraries/1/items?limit=1" | jq -ce \
    '.items[0] | select(.poster_url | strings | startswith("/media/v1/images/"))') || true
  [[ -n $item ]] && break
  sleep 1
done
[[ -n $item ]] || { printf 'Artwork import did not finish\n' >&2; exit 1; }
item_id=$(jq -er '.id' <<<"$item")
poster_key=$(jq -er '.poster_blob_key' <<<"$item")
poster_url=$(jq -er '.poster_url' <<<"$item")
api -H 'Content-Type: application/json' --data '{"favorite":true}' \
  "$base/api/v1/items/$item_id/favorite" | jq -e '.favorite == true' >/dev/null
http "$base$poster_url" >"$work/source.png"
# Compare actual bytes instead of adding a second checksum.
cmp "$fixture/poster.png" "$work/source.png"
mv -- "$fixture/poster.png" "$work/original.png"

printf 'Replacing the entire disposable cache volume\n'
compose "$source_project" exec -T goby sh -eu -c '
  test "$(stat -c %u:%a /var/lib/goby/state/.goby-secrets.json)" = 10001:600
  test ! -e /var/cache/goby/blobs/.goby-secrets.json
  touch /var/cache/goby/rehearsal-marker
'
compose "$source_project" down
"${docker_local[@]}" volume rm "${source_project}_goby-cache" >/dev/null
compose "$source_project" up -d --no-build --pull never --wait --wait-timeout 120
base=$(url_for "$source_project")
compose "$source_project" exec -T goby test ! -e /var/cache/goby/rehearsal-marker
http "$base$poster_url" >"$work/after-cache-reset.png"
cmp "$work/original.png" "$work/after-cache-reset.png"

printf 'Saving PostgreSQL, imported originals, and signing state with Goby stopped\n'
compose "$source_project" stop goby
postgres "$source_project" pg_dump -U goby -Fc --no-owner goby >"$work/postgres.dump"
mounted "$source_project" 'tar -C /var/lib/goby/artwork -cf - .' >"$work/artwork.tar"
mounted "$source_project" 'tar -C /var/lib/goby/state -cf - .goby-secrets.json' >"$work/state.tar"

printf 'Restoring into a fresh stack with no prior cache or bootstrap credentials\n'
started+=("$target_project")
compose "$target_project" up -d --pull never --wait --wait-timeout 120 postgres
postgres "$target_project" pg_restore -U goby -d goby --exit-on-error --no-owner <"$work/postgres.dump"
mounted "$target_project" 'tar -C /var/lib/goby/artwork -xf -' <"$work/artwork.tar"
mounted "$target_project" 'tar -C /var/lib/goby/state -xf -' <"$work/state.tar"
compose "$target_project" up -d --no-build --pull never --wait --wait-timeout 120
base=$(url_for "$target_project")
api "$base/api/v1/auth/me" | jq -e --argjson session "$session_id" '.session_id == $session' >/dev/null
api "$base/api/v1/items/$item_id" | jq -e --arg key "$poster_key" \
  '.poster_blob_key == $key and .user_state.favorite == true' >/dev/null
http "$base$poster_url" >"$work/restored.png"
cmp "$work/original.png" "$work/restored.png"
printf 'Recovery passed: session, favorite, catalog reference, existing signed URL, and original artwork bytes survived.\n'
