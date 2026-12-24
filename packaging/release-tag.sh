#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C

invalid() {
    echo 'invalid release tag' >&2
    exit 1
}

[[ $# == 1 ]] || invalid
tag=$1
number='(0|[1-9][0-9]*)'
identifier="($number|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)"
release="^v$number[.]$number[.]$number(-$identifier([.]$identifier)*)?$"
[[ ${#tag} -le 128 && $tag =~ $release ]] || invalid
if [[ $tag == *-* ]]; then
    echo prerelease
else
    echo stable
fi
