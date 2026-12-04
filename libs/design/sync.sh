#!/usr/bin/env bash
# Copies the shared front-end code into every app that uses it. An app's Docker build
# context is its own directory, so it cannot read libs/ from there: it keeps copies.
#
#   libs/design/graphite.css      ->  <app>/frontend/src/graphite.css
#   libs/guide/*.ts               ->  <app>/frontend/src/guide/*.ts
#
# Only the TypeScript sources of libs/guide are copied. Its tests (*.test.ts), tsconfig and
# README stay in libs/guide. A source file that is removed or renamed in libs/guide is removed
# from the apps too, so a copy never outlives its source.
#
#   libs/design/sync.sh           write the copies
#   libs/design/sync.sh --check   fail if a copy differs, is missing or is extra (what CI runs)
set -euo pipefail
shopt -s nullglob

root=$(cd "$(dirname "$0")/../.." && pwd)
css="$root/libs/design/graphite.css"
guide="$root/libs/guide"
apps=(demos/launchpad demos/pims demos/automated-api-diagnosis demos/lightning-inventory)

# The files of libs/guide an app gets: every .ts except the tests.
guide_files=()
for f in "$guide"/*.ts; do
  case "$f" in *.test.ts) continue ;; esac
  guide_files+=("$f")
done
if [ "${#guide_files[@]}" -eq 0 ]; then
  echo "libs/guide has no .ts sources" >&2
  exit 1
fi

check=false
if [ "${1:-}" = "--check" ]; then check=true; fi

status=0
for app in "${apps[@]}"; do
  dest="$root/$app/frontend/src/graphite.css"
  gdir="$root/$app/frontend/src/guide"
  if $check; then
    if ! cmp -s "$css" "$dest"; then
      echo "$app/frontend/src/graphite.css differs from libs/design/graphite.css: run libs/design/sync.sh" >&2
      status=1
    fi
    for f in "${guide_files[@]}"; do
      if ! cmp -s "$f" "$gdir/$(basename "$f")"; then
        echo "$app/frontend/src/guide/$(basename "$f") differs from libs/guide/$(basename "$f"): run libs/design/sync.sh" >&2
        status=1
      fi
    done
    for f in "$gdir"/*.ts; do
      src="$guide/$(basename "$f")"
      case "$f" in *.test.ts) src="" ;; esac
      if [ -z "$src" ] || [ ! -f "$src" ]; then
        echo "$app/frontend/src/guide/$(basename "$f") has no source in libs/guide: run libs/design/sync.sh" >&2
        status=1
      fi
    done
  else
    cp "$css" "$dest"
    echo "wrote $app/frontend/src/graphite.css"
    mkdir -p "$gdir"
    for f in "$gdir"/*.ts; do rm -f "$f"; done
    cp "${guide_files[@]}" "$gdir/"
    echo "wrote $app/frontend/src/guide/ (${#guide_files[@]} files)"
  fi
done
exit $status
