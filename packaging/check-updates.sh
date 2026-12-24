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

echo 'AppImage tools'
for pair in runtimeTag:AppImage/type2-runtime toolTag:AppImage/appimagetool ytTag:yt-dlp/yt-dlp denoTag:denoland/deno; do
    key=${pair%%:*}
    repo=${pair#*:}
    current=$(sed -nE "s/^  $key = \"([^\"]+)\";$/\\1/p" packaging/appimage.nix)
    [[ -n $current && $current != *$'\n'* ]] || { echo "Expected one $key" >&2; exit 1; }
    if [[ $repo == AppImage/* ]]; then
        # Both upstreams mark their moving "continuous" build as latest.
        pattern='^[0-9]{8}$'
        if [[ $key == toolTag ]]; then pattern='^[0-9]+[.][0-9]+[.][0-9]+$'; fi
        latest=$(curl -fsS --max-time 30 "https://api.github.com/repos/$repo/releases?per_page=100" |
            jq -er --arg pattern "$pattern" '.[] | select(.draft == false and .prerelease == false) | .tag_name | select(test($pattern))' |
            sort -V | tail -n 1)
    else
        latest=$(latest_release "$repo")
    fi
    report "$repo" "$current" "$latest"
done

echo 'GitHub Actions'
# Do not silently drop an external action whose pin or version comment changed format.
sed -nE 's/^[[:space:]]*(-[[:space:]]+)?uses[[:space:]]*:[[:space:]]*//p' \
    .github/workflows/*.yml | sort -u > "$tmp/actions"
pin='^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)(/[A-Za-z0-9_.-]+)*@[[:xdigit:]]{40}[[:space:]]+#[[:space:]]+(v[0-9]+\.[0-9]+\.[0-9]+)[[:space:]]*$'
declare -A pins
while IFS= read -r action; do
    [[ $action == ./* ]] && continue
    if [[ ! $action =~ $pin ]]; then
        echo "Unexpected action reference: $action" >&2
        exit 1
    fi
    repo=${BASH_REMATCH[1]}
    current=${BASH_REMATCH[3]}
    if [[ -v pins[$repo] ]]; then
        [[ ${pins[$repo]} == "$current" ]] || { echo "Conflicting versions for $repo" >&2; exit 1; }
        continue
    fi
    pins[$repo]=$current
    latest=$(latest_release "$repo")
    report "$repo" "$current" "$latest"
done < "$tmp/actions"
