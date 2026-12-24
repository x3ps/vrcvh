#!/usr/bin/env bash
set -euo pipefail

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

expect() {
    local channel=$1 status=0
    shift
    bash packaging/release-tag.sh "$@" >"$tmp/out" 2>"$tmp/err" || status=$?
    if [[ $channel == invalid ]]; then
        [[ $status == 1 && ! -s $tmp/out && $(<"$tmp/err") == 'invalid release tag' ]] && return
    else
        [[ $status == 0 && ! -s $tmp/err && $(<"$tmp/out") == "$channel" ]] && return
    fi
    printf 'Expected %s for arguments: %q\n' "$channel" "$*" >&2
    exit 1
}

expect stable v1.2.3
expect stable v0.0.0
expect prerelease v1.2.3-rc.1
expect prerelease v0.0.1-alpha.1
expect prerelease v1.2.3-beta
expect prerelease v1.2.3-0.01a.a-b
printf -v suffix '%0121d' 0
expect prerelease "v1.2.3-${suffix//0/a}"
expect invalid "v1.2.3-${suffix//0/a}a"
expect invalid
expect invalid v1.2.3 v2.0.0
for tag in '' v1.2 v01.2.3 v1.02.3 v1.2.03 v1.2.3-01 v1.2.3-rc.01 v1.2.3-x..y \
    v1.2.3+build v1.2.3/evil v1.2.3- v1.2.3-x. v1.2.3-β; do
    expect invalid "$tag"
done
