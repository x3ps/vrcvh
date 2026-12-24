#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

report() {
    if [[ $2 == "$3" ]]; then
        printf '%s: %s (up to date)\n' "$1" "$2"
    else
        printf '%s: %s -> %s\n' "$1" "$2" "$3"
    fi
}

latest_release() {
    curl -fsS --max-time 30 "https://api.github.com/repos/$1/releases/latest" |
        jq -er '.tag_name | strings | select(length > 0)'
}

echo 'Go modules'
go list -mod=readonly -m -u all

echo 'Nix inputs'
nix flake update nixpkgs intel-darwin --output-lock-file "$tmp/flake.lock"
for name in nixpkgs intel-darwin; do
    current=$(jq -er --arg name "$name" '.nodes[$name].locked.rev' flake.lock)
    latest=$(jq -er --arg name "$name" '.nodes[$name].locked.rev' "$tmp/flake.lock")
    report "$name" "$current" "$latest"
done
current=$(jq -er '.nodes["lorebook-src"].original.ref' flake.lock)
latest=$(latest_release bobuk/lorebook)
report lorebook-src "$current" "$latest"

echo 'GitHub Actions'
# Do not silently drop an external action whose pin or version comment changed format.
sed -nE 's/^[[:space:]]*(-[[:space:]]+)?uses[[:space:]]*:[[:space:]]*//p' \
    .github/workflows/*.yml | sort -u > "$tmp/actions"
pin='^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)@[[:xdigit:]]{40}[[:space:]]+#[[:space:]]+(v[0-9]+\.[0-9]+\.[0-9]+)[[:space:]]*$'
previous=''
while IFS= read -r action; do
    [[ $action == ./* ]] && continue
    if [[ ! $action =~ $pin ]]; then
        echo "Unexpected action reference: $action" >&2
        exit 1
    fi
    repo=${BASH_REMATCH[1]}
    current=${BASH_REMATCH[2]}
    if [[ $repo != "$previous" ]]; then
        latest=$(latest_release "$repo")
        previous=$repo
    fi
    report "$repo" "$current" "$latest"
done < "$tmp/actions"
