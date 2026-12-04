#!/usr/bin/env bash
set -euo pipefail

version="${1:?version required}"
bundle="${2:?bundle path required}"

if command -v sha256sum >/dev/null; then
  sha="$(sha256sum "$bundle" | cut -d' ' -f1)"
else
  sha="$(shasum -a 256 "$bundle" | cut -d' ' -f1)"
fi

jq --arg version "$version" --arg sha "$sha" '
  .version = $version
  | .packages[0].version = $version
  | .packages[0].fileSha256 = $sha
  | .packages[0].identifier = "https://github.com/ouracli/oura/releases/download/v\($version)/oura_\($version).mcpb"
' server.json
