#!/usr/bin/env bash
set -euo pipefail

bash packaging/release-tag.sh "${TAG-}" >/dev/null
arch=$(go env GOHOSTARCH)
case "$(go env GOHOSTOS)/$arch" in
    linux/amd64) cpu=x86_64 ;;
    linux/arm64) cpu=aarch64 ;;
    *) echo 'AppImage requires a native Linux amd64 or arm64 host' >&2; exit 1 ;;
esac
[[ ${ARCH-$arch} == "$arch" ]] || { echo "Expected ARCH=$arch" >&2; exit 1; }
[[ -f bin/vrcvh && -x bin/vrcvh ]] || { echo 'Expected executable bin/vrcvh' >&2; exit 1; }
info=$(go version -m bin/vrcvh)
grep -Fxq $'\tbuild\tGOOS=linux' <<<"$info"
grep -Fxq $'\tbuild\tGOARCH='"$arch" <<<"$info"
version=$(bin/vrcvh version)
[[ $version == "${TAG#v}" ]] || { echo "bin/vrcvh version does not match $TAG" >&2; exit 1; }

link=(--no-link)
if [[ -n ${APPIMAGE_ROOT-} ]]; then link=(--out-link "$APPIMAGE_ROOT"); fi
inputs=$(nix build "${link[@]}" --print-out-paths --impure --file packaging/appimage.nix)
tmp=$(mktemp -d "$PWD/bin/.appimage.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT
appdir=$tmp/AppDir
cp -a "$inputs/AppDir" "$appdir"
find "$appdir" -type d -exec chmod u+w {} +
chmod u+w "$appdir/vrcvh.desktop"
install -m755 bin/vrcvh "$appdir/usr/bin/vrcvh"
mkdir -m700 "$tmp/runtime"
name="vrcvh_${TAG}_linux_${arch}.AppImage"
ARCH=$cpu VERSION=$version TMPDIR="$tmp/runtime" "$inputs/appimagetool" \
    --appimage-extract-and-run --runtime-file "$inputs/runtime" --comp zstd \
    --no-appstream "$appdir" "$tmp/$name" >&2
[[ -s $tmp/$name && -x $tmp/$name ]]
mkdir -p bin/appimage
mv -T "$tmp/$name" "bin/appimage/$name"
printf '%s\n' "bin/appimage/$name"
