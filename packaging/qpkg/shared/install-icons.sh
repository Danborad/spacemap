#!/bin/sh
# QDK icon names in the persistent package directory and the desktop cache.
set -eu
root=$(dirname "$0")
dest=${1:?missing desktop icon directory}
umask 022
mkdir -p "$dest"
for suffix in "" _80 _gray; do
    src="$root/.qpkg_icon${suffix}.gif"
    target="$dest/SpaceMap${suffix}.gif"
    [ -s "$src" ] || exit 1
    if [ -f "$target" ] && [ ! -L "$target" ] && cmp -s "$src" "$target"; then
        chmod 0644 "$target"
        continue
    fi
    # Replace the directory entry, never write through a placeholder symlink.
    tmp=$(mktemp "$dest/.SpaceMap.XXXXXX")
    trap 'rm -f "$tmp"' EXIT
    cp "$src" "$tmp"
    chmod 0644 "$tmp"
    mv -f "$tmp" "$target"
    trap - EXIT
done
