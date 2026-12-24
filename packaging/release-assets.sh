#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
shopt -s dotglob nullglob
bash packaging/release-tag.sh "${TAG-}" >/dev/null

# Compute the expected listing and checksums, never follow paths from a manifest.
check_dir() (
    [[ -d $1 && ! -L $1 ]]
    cd "$1"
    shift
    files=(*)
    [[ ${#files[@]} == $# ]]
    for name; do
        [[ -f $name && -s $name && ! -L $name ]]
    done
    if [[ $# == 2 ]]; then sha256sum "$1" | cmp - SHA256SUMS; fi
)

case $1 in
    extract)
        [[ $ARCH == amd64 || $ARCH == arm64 ]]
        dir=dist-linux-$ARCH
        file="vrcvh_${TAG}_linux_${ARCH}.tar.gz"
        check_dir "$dir" "$file" SHA256SUMS
        tar -tzf "$dir/$file" | cmp - <(echo vrcvh)
        mkdir -p bin
        [[ ! -e bin/vrcvh && ! -L bin/vrcvh ]]
        tar -xOzf "$dir/$file" vrcvh > bin/vrcvh
        chmod 755 bin/vrcvh
        [[ $(bin/vrcvh version) == "${TAG#v}" ]]
        ;;
    assemble)
        mkdir assets
        for target in darwin-amd64 darwin-arm64 linux-amd64 linux-arm64 windows-amd64; do
            ext=tar.gz
            if [[ $target == windows-* ]]; then ext=zip; fi
            file="vrcvh_${TAG}_${target/-/_}.$ext"
            check_dir "dist-$target" "$file" SHA256SUMS
            mv "dist-$target/$file" assets/
        done
        for arch in amd64 arm64; do
            file="vrcvh_${TAG}_linux_${arch}.AppImage"
            check_dir "appimage-$arch" "$file"
            mv "appimage-$arch/$file" assets/
        done
        cd assets
        files=(*)
        [[ ${#files[@]} == 7 ]]
        sha256sum "${files[@]}" > SHA256SUMS
        sha256sum -c SHA256SUMS
        ;;
    *) exit 1 ;;
esac
