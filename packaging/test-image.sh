#!/usr/bin/env bash
set -euo pipefail
set +x
bash packaging/release-tag.sh "${TAG-}" >/dev/null
[[ $(go env GOHOSTOS)/$(go env GOHOSTARCH) == "linux/$ARCH" ]]

archive=$(make -s image-archive)
image=vrcvh:local
previous=$(docker image ls --no-trunc --format '{{.ID}}' "$image")
tmp=$(mktemp -d)
project=vrcvh-test-$(cat /proc/sys/kernel/random/uuid)
compose=(docker compose -p "$project" -f packaging/compose.yaml)
cleanup() {
    if [[ -n ${started-} ]]; then "${compose[@]}" down -v; fi
    if [[ -n ${container-} ]]; then docker rm "$container" >/dev/null; fi
    if [[ -n ${volume-} ]]; then docker volume rm "$volume" >/dev/null; fi
    if [[ -n $previous ]]; then docker image tag "$previous" "$image"; fi
    rm -rf "$tmp"
}
trap cleanup EXIT
if [[ ${GITHUB_ACTIONS-} == true ]]; then
    if (exec 3<>/dev/tcp/127.0.0.1/17654) 2>/dev/null; then
        echo 'Port 17654 already in use; refusing to run host-network Compose' >&2
        exit 1
    fi
else
    # Never join a developer's host network or contact a running local service.
    printf 'services:\n  vrcvh:\n    network_mode: none\n' > "$tmp/isolated.yaml"
    compose+=(-f "$tmp/isolated.yaml")
fi

docker load < "$archive"
docker image inspect "$image" > "$tmp/image.json"
jq -e --arg arch "$ARCH" '.[0] | .Os == "linux" and .Architecture == $arch and
    .Config.User == "10001:10001" and (.RootFS.Layers | length | . > 0 and . <= 10)' "$tmp/image.json"
container=$(docker create "$image")
docker cp -L "$container:/bin/vrcvh" "$tmp/vrcvh"
cmp bin/vrcvh "$tmp/vrcvh"
run=(docker run --rm --network none --read-only --cap-drop ALL --tmpfs /tmp:mode=1777)
[[ $("${run[@]}" "$image" version) == "${TAG#v}" ]]
VRCVH_TOKEN=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
export VRCVH_TOKEN
mounts=()
for path in /var/lib/vrcvh /var/cache/vrcvh /var/tmp/vrcvh /run/vrcvh-key; do
    mounts+=(--tmpfs "$path:uid=10001,gid=10001,mode=0700")
done
"${run[@]}" "${mounts[@]}" -e VRCVH_TOKEN "$image" doctor --config /etc/vrcvh/config.toml --json |
    jq -e 'if length > 0 and all(.[]; .ok) then true else error(tostring) end'

volume=$(docker volume create)
media() {
    local tool=$1
    shift
    "${run[@]}" -v "$volume:/var/tmp/vrcvh" -w /var/tmp/vrcvh --entrypoint "$tool" "$image" -v error "$@"
}
media ffmpeg -f lavfi -i color=size=64x64:duration=0.25 -f lavfi -i anullsrc=r=44100:cl=stereo \
    -t 0.25 -c:v libx264 -c:a aac test.mp4
[[ $(media ffprobe -show_entries stream=codec_name -of csv=p=0 test.mp4) == $'h264\naac' ]]
media ffmpeg -i test.mp4 -frames:v 1 -c:v libwebp thumb.webp
[[ $(media ffprobe -show_entries stream=codec_name -of csv=p=0 thumb.webp) == webp ]]

# The rootless daemon's host network can differ from the caller's loopback.
request() {
    "${compose[@]}" exec -T vrcvh curl --max-time 5 -sS "$@"
}
ready() {
    "${compose[@]}" up --wait --wait-timeout 90
    [[ $(request -f http://127.0.0.1:17654/healthz) == ready ]]
    local status=http://127.0.0.1:17654/api/v1/status response
    [[ $(request -o /dev/null -w '%{http_code}' "$status") == 401 ]]
    response=$(printf 'Authorization: Bearer %s\n' "$VRCVH_TOKEN" | request -H @- -w '\n%{http_code}' "$status")
    [[ ${response##*$'\n'} == 200 ]]
    jq -e '.ready == true' <<<"${response%$'\n'*}"
}
key_digest() {
    docker cp "$("${compose[@]}" ps -q vrcvh):/run/vrcvh-key/master.key" - | tar -xO | sha256sum
}
started=1
ready
[[ $(docker volume ls -q --filter "label=com.docker.compose.project=$project" | wc -l) == 4 ]]
key=$(key_digest)
"${compose[@]}" restart vrcvh
ready
[[ $(key_digest) == "$key" ]]

skopeo copy "docker-archive:$archive" "dir:$tmp/converted"
skopeo inspect --config "dir:$tmp/converted" | jq -e --arg arch "$ARCH" --slurpfile image "$tmp/image.json" '
    .os == "linux" and .architecture == $arch and .config.User == "10001:10001" and
    .rootfs.diff_ids == $image[0][0].RootFS.Layers'
cp "$archive" "bin/image-$ARCH.tar.gz"
jq -r '.[0] | "Docker \(.Architecture): \(.RootFS.Layers|length) layers, \(.Size) bytes"' "$tmp/image.json" | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
