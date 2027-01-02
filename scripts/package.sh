#!/bin/sh
# Lever release packaging (POSIX sh).
#
# Usage:
#   scripts/package.sh <version> [output-dir] [platform]
#   scripts/package.sh v0.41                 # both packages into ./dist
#   scripts/package.sh v0.41 /tmp/out linux  # one package, for testing
#
# Produces lever-windows-<version>.zip and/or lever-linux-<version>.zip,
# each with a single top-level Lever/ folder containing the full source
# tree plus ONLY that platform's binary.
#
# Hard exclusions (never ship): data/ (setup-code, state.db, logs),
# frontend-src/node_modules/, screenshots*/, .git/, .gocache/, .gopath/,
# workspace/, config.toml, .env files, *.log, *.zip, the other
# platform's binary, docs/fixes/ and docs/reviews/ (process records),
# tests/ and test files (*_test.go, *.test.*). After staging, the script asserts none of these
# slipped in and aborts (deleting the partial zip) if any did. It then
# lists the finished zip and re-checks the entry list the same way.
# LEVER_EXCLUDE_HANDOVER=1 additionally drops HANDOVER.md (personal
# infrastructure notes; GitHub release packages must not contain it,
# local delivery packages keep it).
set -eu

VERSION="${1:-}"
OUTDIR="${2:-}"
PLATFORM="${3:-all}"

case "$VERSION" in
  v[0-9]*.[0-9]*|v[0-9]*.[0-9]*.[0-9]*) ;;
  *) echo "usage: $0 <version like v0.41> [output-dir] [all|windows|linux]" >&2; exit 2 ;;
esac
case "$PLATFORM" in
  all|windows|linux) ;;
  *) echo "platform must be all, windows or linux" >&2; exit 2 ;;
esac

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
[ -n "$OUTDIR" ] || OUTDIR="$ROOT/dist"
mkdir -p "$OUTDIR"
OUTDIR=$(CDPATH= cd -- "$OUTDIR" && pwd)

# Anti-stale-binary guard (v0.40 lesson: a repackage shipped old
# binaries because nobody recompiled). When a Go toolchain is
# available, ALWAYS rebuild the requested platform binaries from
# current source; otherwise refuse to package a binary older than
# the newest Go source / embedded frontend / prompt file.
# LEVER_SKIP_BUILD=1 opts out of rebuilding but not the stale check.
GO_BIN=""
for cand in "$(command -v go 2>/dev/null || true)" "$HOME/workspace/tools/go/bin/go"; do
  if [ -n "$cand" ] && [ -x "$cand" ]; then GO_BIN="$cand"; break; fi
done
build_one() {
  # build_one <goos> <output>
  echo "Rebuilding $2 from current source ($GO_BIN)..."
  ( cd "$ROOT" && GOOS="$1" GOARCH=amd64 CGO_ENABLED=0 "$GO_BIN" build -trimpath -ldflags="-s -w" -o "$2" ./cmd/agent )
}
if [ "${LEVER_SKIP_BUILD:-}" != "1" ] && [ -n "$GO_BIN" ]; then
  if [ "$PLATFORM" = "all" ] || [ "$PLATFORM" = "windows" ]; then build_one windows lever-windows.exe; fi
  if [ "$PLATFORM" = "all" ] || [ "$PLATFORM" = "linux" ]; then build_one linux lever-linux; fi
else
  newest=$(find "$ROOT/internal" "$ROOT/cmd" "$ROOT/server" "$ROOT/prompt" "$ROOT/frontend/dist" "$ROOT/skills" -type f \( -name '*.go' -o -name '*.md' -o -name '*.js' -o -name '*.css' -o -name '*.html' \) -newer "$ROOT/lever-linux" -print 2>/dev/null | head -1)
  for p in windows linux; do
    if [ "$PLATFORM" = "all" ] || [ "$PLATFORM" = "$p" ]; then
      if [ "$p" = "windows" ]; then bin="lever-windows.exe"; else bin="lever-linux"; fi
      if [ -f "$ROOT/$bin" ]; then
        stale=$(find "$ROOT/internal" "$ROOT/cmd" "$ROOT/server" "$ROOT/prompt" "$ROOT/frontend/dist" "$ROOT/skills" -type f \( -name '*.go' -o -name '*.md' -o -name '*.js' -o -name '*.css' -o -name '*.html' \) -newer "$ROOT/$bin" -print 2>/dev/null | head -1)
        if [ -n "$stale" ]; then
          echo "ERROR: $bin is older than source ($stale); rebuild first (stale-binary guard)" >&2
          exit 1
        fi
      fi
    fi
  done
fi

# Fail before doing any work if a required binary is missing.
for p in windows linux; do
  if [ "$PLATFORM" = "all" ] || [ "$PLATFORM" = "$p" ]; then
    if [ "$p" = "windows" ]; then bin="lever-windows.exe"; else bin="lever-linux"; fi
    if [ ! -f "$ROOT/$bin" ]; then
      echo "ERROR: $ROOT/$bin not found; build it first" >&2
      exit 1
    fi
  fi
done

STAGE=$(mktemp -d "${TMPDIR:-/tmp}/lever-package.XXXXXX")
trap 'rm -rf "$STAGE"' EXIT INT TERM

# assert_clean <staged-Lever-dir> <target-binary> <other-binary>
assert_clean() {
  dir="$1"; target="$2"; other="$3"
  fail=0
  if [ ! -f "$dir/$target" ]; then
    echo "ASSERT FAIL: target binary $target missing from package" >&2; fail=1
  fi
  if [ -e "$dir/$other" ]; then
    echo "ASSERT FAIL: other-platform binary $other present" >&2; fail=1
  fi
  # Forbidden paths anywhere in the staged tree.
  bad=$(find "$dir" \( \
      -name node_modules -o -name 'screenshots*' -o -name .git \
      -o -name .gocache -o -name .gopath -o -name workspace \
      -o -name setup-code.txt -o -name 'state.db*' -o -name config.toml \
      -o -name .env -o -name '*.log' -o -name '*.zip' \
      -o -name '*_test.go' -o -name '*.test.*' \
    \) -print)
  # data/ is forbidden at the package root (runtime secrets live there).
  if [ -e "$dir/data" ]; then bad="$bad
$dir/data"; fi
  # Process records and tests never ship.
  for d in docs/fixes docs/reviews tests; do
    if [ -e "$dir/$d" ]; then bad="$bad
$dir/$d"; fi
  done
  if [ "${LEVER_EXCLUDE_HANDOVER:-}" = "1" ] && [ -e "$dir/HANDOVER.md" ]; then
    bad="$bad
$dir/HANDOVER.md"
  fi
  if [ -n "$bad" ]; then
    echo "ASSERT FAIL: forbidden files in package:" >&2
    echo "$bad" >&2
    fail=1
  fi
  [ "$fail" -eq 0 ] || exit 1
}

package_one() {
  platform="$1"
  if [ "$platform" = "windows" ]; then
    target="lever-windows.exe"; other="lever-linux"
  else
    target="lever-linux"; other="lever-windows.exe"
  fi
  zipname="lever-$platform-$VERSION.zip"
  zipfile="$OUTDIR/$zipname"
  work="$STAGE/$platform"
  mkdir -p "$work/Lever"

  # Copy the source tree with the exclusion list coded in.
  ( cd "$ROOT" && tar cf - \
      --exclude='./data' --exclude='./data/*' \
      --exclude='./frontend-src/node_modules' \
      --exclude='./frontend-src/node_modules/*' \
      --exclude='./screenshots*' --exclude='./screenshots*/*' \
      --exclude='./docs/screenshots*' --exclude='./docs/screenshots*/*' \
      --exclude='./docs/fixes' --exclude='./docs/fixes/*' \
      --exclude='./docs/reviews' --exclude='./docs/reviews/*' \
      --exclude='./tests' --exclude='./tests/*' \
      --exclude='*_test.go' --exclude='*.test.*' \
      --exclude='./.git' --exclude='./.git/*' \
      --exclude='./.gocache' --exclude='./.gocache/*' \
      --exclude='./.gopath' --exclude='./.gopath/*' \
      --exclude='./workspace' --exclude='./workspace/*' \
      --exclude='./dist' --exclude='./dist/*' \
      --exclude='./dist-packages' --exclude='./dist-packages/*' \
      --exclude='./tmp' --exclude='./tmp/*' \
      --exclude='./config.toml' \
      --exclude='./.env' --exclude='*/.env' \
      --exclude='*.log' --exclude='*.zip' \
      --exclude="./$other" \
      . ) | ( cd "$work/Lever" && tar xf - )
  if [ "${LEVER_EXCLUDE_HANDOVER:-}" = "1" ]; then
    rm -f "$work/Lever/HANDOVER.md"
  fi

  assert_clean "$work/Lever" "$target" "$other"

  rm -f "$zipfile"
  if command -v zip >/dev/null 2>&1; then
    ( cd "$work" && zip -qr "$zipfile" Lever )
  elif command -v python3 >/dev/null 2>&1; then
    python3 - "$work" "$zipfile" <<'PYEOF'
import os, sys, zipfile
work, zipfile_path = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(zipfile_path, "w", zipfile.ZIP_DEFLATED) as z:
    for dirpath, dirnames, filenames in os.walk(os.path.join(work, "Lever")):
        dirnames.sort()
        for name in sorted(filenames):
            full = os.path.join(dirpath, name)
            z.write(full, os.path.relpath(full, work))
PYEOF
  else
    echo "ERROR: need zip or python3 to create the archive" >&2
    exit 1
  fi

  # List the finished zip and re-assert on the entry list itself.
  if command -v unzip >/dev/null 2>&1; then
    listing=$(unzip -Z1 "$zipfile")
  else
    listing=$(python3 -c 'import sys,zipfile; print("\n".join(zipfile.ZipFile(sys.argv[1]).namelist()))' "$zipfile")
  fi
  count=$(printf '%s\n' "$listing" | grep -c .)
  bad=$(printf '%s\n' "$listing" | grep -E \
    '(^|/)(node_modules|screenshots[^/]*|\.git|\.gocache|\.gopath|workspace)/|(^|/)(setup-code\.txt|state\.db[^/]*|config\.toml|\.env)$|\.(log|zip)$|_test\.go$|\.test\.[^/]*$|^Lever/(data|tests)/|^Lever/docs/(fixes|reviews)/|^Lever/'"$other"'$' \
    || true)
  if [ -n "$bad" ]; then
    echo "ASSERT FAIL: forbidden entries in $zipname:" >&2
    echo "$bad" >&2
    rm -f "$zipfile"
    exit 1
  fi
  if ! printf '%s\n' "$listing" | grep -qx "Lever/$target"; then
    echo "ASSERT FAIL: Lever/$target not in $zipname" >&2
    rm -f "$zipfile"
    exit 1
  fi
  if printf '%s\n' "$listing" | grep -qv '^Lever/'; then
    echo "ASSERT FAIL: entries outside top-level Lever/ in $zipname" >&2
    rm -f "$zipfile"
    exit 1
  fi

  size=$(wc -c < "$zipfile" | tr -d ' ')
  echo "OK $zipname: $count entries, $size bytes, top-level Lever/, binary Lever/$target"
  if [ "${VERBOSE:-}" = "1" ]; then
    printf '%s\n' "$listing"
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$zipfile"
  fi
}

if [ "$PLATFORM" = "all" ] || [ "$PLATFORM" = "windows" ]; then
  package_one windows
fi
if [ "$PLATFORM" = "all" ] || [ "$PLATFORM" = "linux" ]; then
  package_one linux
fi
echo "Done: packages in $OUTDIR"
