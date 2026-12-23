#!/usr/bin/env bash
# Build the macOS arm64 release archive and SHA256SUMS into OUT_DIR.
# OUT_DIR must be an absolute path outside the repository: a file inside the
# worktree makes the build version carry +dirty.
set -euo pipefail

if [[ $# -ne 1 || "$1" != /* ]]; then
  echo "usage: install/package.sh ABSOLUTE_OUT_DIR" >&2
  exit 2
fi
out="$1"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export CGO_ENABLED=0 GOOS=darwin GOARCH=arm64

mkdir -p "$out"
stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT

go -C "$root" build -trimpath -o "$stage/minerva" ./cmd/minerva
install -m 644 "$root/LICENSE" "$stage/LICENSE"

# Homebrew keeps the Go LICENSE one level above GOROOT (libexec); setup-go keeps it inside.
goroot="$(go -C "$root" env GOROOT)"
go_license="$goroot/LICENSE"
if [[ ! -f "$go_license" ]]; then go_license="$(dirname "$goroot")/LICENSE"; fi
mkdir -p "$stage/licenses/go"
install -m 644 "$go_license" "$stage/licenses/go/LICENSE"

# Every module linked into the binary. Mode 644: module cache files are read-only.
modules="$(go -C "$root" list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}{{"\t"}}{{.Dir}}{{"\n"}}{{end}}{{end}}' ./cmd/minerva | sort -u)"
while IFS=$'\t' read -r module dir; do
  files=()
  for f in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
    if [[ -f "$f" ]]; then files+=("$f"); fi
  done
  if [[ ${#files[@]} -eq 0 ]]; then
    echo "no license file in module $module" >&2
    exit 1
  fi
  mkdir -p "$stage/licenses/$module"
  install -m 644 "${files[@]}" "$stage/licenses/$module/"
done <<< "$modules"

archive="minerva-darwin-arm64.tar.gz"
tar -czf "$out/$archive" -C "$stage" minerva LICENSE licenses
(cd "$out" && shasum -a 256 "$archive" > SHA256SUMS)
