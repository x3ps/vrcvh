#!/usr/bin/env bash
set -euo pipefail

[[ $# == 2 ]] || { echo 'Usage: test-appimage.sh FILE TAG' >&2; exit 1; }
file=$1
tag=$2
bash packaging/release-tag.sh "$tag" >/dev/null
[[ $file == "bin/appimage/vrcvh_${tag}_linux_$(go env GOHOSTARCH).AppImage" && -f $file && ! -L $file && -x $file ]]
checksum=$(sha256sum bin/vrcvh)
base=ubuntu:22.04@sha256:f8094bc50f643efc04935a4bc01e4050c7e117cfaefc6653c8215aa876f7762f
private=$(mktemp -d)
trap 'rm -rf "$private"' EXIT

# A clean Docker config also prevents automatic injection of client proxy settings.
host=$(docker context inspect --format '{{.Endpoints.docker.Host}}')
docker --config "$private" --host "$host" run --rm -i --user 10001:10001 --network none --read-only \
    --cap-drop ALL --security-opt no-new-privileges \
    --tmpfs /tmp:rw,exec,nosuid,nodev,size=2g,mode=1777 \
    -v "$PWD/$file:/release/VRCVH test.AppImage:ro,Z" \
    "$base" /usr/bin/env -i PATH=/usr/bin:/bin /bin/sh -eu -s -- "${tag#v}" "${checksum%% *}" <<'SMOKE' | jq -e '
    ["ffmpeg", "ffprobe", "deno", "yt-dlp", "libx264", "libwebp", "aac", "yt-dlp EJS"] as $required |
    if all(.[]; .ok == true) and ($required - map(.name) == []) then . else error(tostring) end
' >&2
umask 077
work=$(mktemp -d /tmp/vrcvh.XXXXXXXX)
export HOME="$work/home" TMPDIR="$work/tmp"
mkdir "$HOME" "$TMPDIR" "$work/cwd"
cd "$work/cwd"
image='/release/VRCVH test.AppImage'
config='state dir/config.toml'
run() {
    PATH=/nonexistent "$image" --appimage-extract-and-run "$@"
}
run init --config "$config" >&2
test -s "$PWD/$config"
VRCVH_TOKEN="$(printf '%064d' 1)" run doctor --config "$config" --json
if run service install --user --config "$PWD/$config" >service.log 2>&1; then
    echo 'Installed a service from a temporary AppImage path' >&2
    exit 1
fi
cat service.log >&2
grep -q -- '--appimage-extract' service.log
test ! -e "$HOME/.config/systemd/user/vrcvh.service"

mkdir permanent
(cd permanent && "$image" --appimage-extract >&2)
root=$PWD/permanent/squashfs-root
test "$(PATH=/nonexistent "$root/AppRun" version)" = "$1"
test "$(PATH=/nonexistent "$root/AppRun" --version)" = "vrcvh version $1"
if PATH=/nonexistent "$root/AppRun" init --config "$config" >&2; then
    echo 'Repeated init overwrote configuration' >&2
    exit 1
fi
printf '%s  %s\n' "$2" "$root/usr/bin/vrcvh" | sha256sum -c - >&2
share=$root/usr/share
test -s "$share/vrcvh/ca-bundle.crt"
for file in AppImage-runtime Deno.md yt-dlp/LICENSE yt-dlp/THIRD_PARTY_LICENSES.txt cacert; do
    test -s "$share/licenses/$file"
done
sources=$share/doc/vrcvh/sources
test -s "$sources/nixpkgs-revision"
test -s "$sources/appimage.nix"
for component in ffmpeg x264 libwebp dav1d zlib musl; do
    dir=$sources/$component
    test -s "$dir/source.tar" || test -s "$dir/source.tar.gz"
    test -s "$dir/build.json"
    test -s "$dir/recipe.nix"
    test -n "$(find "$share/licenses/$component" -type f -size +0c -print -quit)"
done

tools=$root/usr/bin/tools
"$tools/ffmpeg" -v error -f lavfi -i color=size=64x64:duration=0.25 \
    -f lavfi -i anullsrc=r=44100:cl=stereo -t 0.25 -c:v libx264 -c:a aac test.mp4 >&2
codecs=$("$tools/ffprobe" -v error -show_entries stream=codec_name -of csv=p=0 test.mp4)
test "$codecs" = "$(printf 'h264\naac')"
"$tools/ffmpeg" -v error -i test.mp4 -frames:v 1 -c:v libwebp thumb.webp >&2
test -s thumb.webp
SMOKE

# This runtime requires a setuid fusermount, even when /dev/fuse is writable.
if [[ $EUID != 0 ]] && grep -q '^NoNewPrivs:[[:space:]]*1$' /proc/self/status; then
    echo 'Skipping mounted AppImage: NoNewPrivs blocks setuid fusermount' >&2
elif [[ -r /dev/fuse && -w /dev/fuse ]] && { command -v fusermount3 || command -v fusermount; } >/dev/null; then
    version=$(env -i PATH="$PATH" HOME="$private" TMPDIR="$private" "$file" version)
    [[ $version == "${tag#v}" ]]
else
    echo 'Skipping mounted AppImage: FUSE unavailable' >&2
fi
