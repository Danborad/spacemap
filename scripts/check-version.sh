#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

version="$(tr -d '\r' < VERSION)"
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "Invalid VERSION: $version" >&2
    exit 1
fi
if [[ "${GITHUB_REF:-}" == refs/tags/* && "$GITHUB_REF" != "refs/tags/v$version" ]]; then
    echo "Tag $GITHUB_REF does not match VERSION ($version)" >&2
    exit 1
fi
if ! grep -Fxq "const DefaultVersion = \"$version\"" internal/config/config.go ||
   ! grep -Fq ">v$version</span>" web/index.html ||
   grep -E '\.(css|js)\?v=' web/index.html | grep -Fv "?v=$version\""; then
    echo "Backend or frontend version does not match VERSION ($version)" >&2
    exit 1
fi
echo "$version"
