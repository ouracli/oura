#!/usr/bin/env bash
set -euo pipefail

version="${1:?version required}"
dist="${2:-dist}"
stage="$dist/mcpb"
bundle="oura_${version}.mcpb"

built() {
  local matches=("$dist"/$1)
  [ -f "${matches[0]}" ] || { echo "no build output matches $dist/$1" >&2; exit 1; }
  echo "${matches[0]}"
}

rm -rf "$stage" "$dist/$bundle"
mkdir -p "$stage/server"

install -m 0755 "$(built 'oura-universal_darwin_all/oura')" "$stage/server/oura"
install -m 0755 "$(built 'oura_linux_amd64*/oura')" "$stage/server/oura-linux-amd64"
install -m 0755 "$(built 'oura_linux_arm64*/oura')" "$stage/server/oura-linux-arm64"
install -m 0755 "$(built 'oura_windows_amd64*/oura.exe')" "$stage/server/oura.exe"
install -m 0755 mcpb/launch-linux.sh "$stage/server/oura-linux"
install -m 0644 LICENSE "$stage/LICENSE"
jq --arg version "$version" '.version = $version' mcpb/manifest.json > "$stage/manifest.json"

(cd "$stage" && zip -q -X -r "../$bundle" .)
rm -rf "$stage"
echo "built $dist/$bundle" >&2
