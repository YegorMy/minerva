#!/bin/bash
set -euo pipefail
umask 077

usage() {
    cat <<'HELP'
Usage: install/install.sh [--dry-run] [--prefix DIR] [--data DIR]
       [--label org.minerva.standalone.NAME] [--port PORT] [--no-start]
       [--import-claude] [--import-codex] [--write-instructions]
       [--binary FILE] [--owner-arg ARG]...

Build Minerva, check local oMLX, and install a per-user launch agent.
Defaults: ~/.local/share/minerva, PREFIX/store, org.minerva.standalone.owner,
oMLX on 127.0.0.1:8000. Use absolute paths. --no-start prepares files only.
--dry-run prints the plan without writes, network requests or service changes.
Each import flag reads all main sessions of that client at startup and on polls.
--write-instructions appends the printed snippet once to each client's instructions.
--binary FILE installs a copy of that executable instead of running go build.
--owner-arg ARG appends one extra argument to the owner command (repeatable).
For model downloads, MCP registration and the Claude compact hook see INSTALL.md.
HELP
}
die() { echo "minerva install: $*" >&2; exit 1; }

prefix="$HOME/.local/share/minerva"
data=''
label=org.minerva.standalone.owner
port=8000
dry=0 start=1 instructions=0 import_claude=0 import_codex=0
binary_src=''
extra=()
while (($#)); do
    case "$1" in
        --help|-h) usage; exit 0 ;;
        --dry-run) dry=1 ;;
        --no-start) start=0 ;;
        --import-claude) import_claude=1 ;;
        --import-codex) import_codex=1 ;;
        --write-instructions) instructions=1 ;;
        --prefix|--data|--port|--label|--binary)
            [[ -n ${2:-} && $2 != --* ]] || die "missing value for $1"
            case "$1" in
                --prefix) prefix=$2 ;; --data) data=$2 ;;
                --port) port=$2 ;; --label) label=$2 ;;
                --binary) binary_src=$2 ;;
            esac
            shift ;;
        --owner-arg)
            (($# >= 2)) || die "missing value for $1"
            extra+=("$2")
            shift ;;
        *) die "unknown option: $1 (see --help)" ;;
    esac
    shift
done

data=${data:-"$prefix/store"}
[[ $prefix == /* && $data == /* ]] || die 'prefix and data must be absolute paths'
[[ -z $binary_src || $binary_src == /* ]] || die '--binary must be an absolute path'
[[ $label =~ ^org\.minerva\.standalone\.[A-Za-z0-9_-]+$ ]] || die 'use a label in org.minerva.standalone.NAME'
if ! [[ $port =~ ^[1-9][0-9]{0,4}$ ]] || ((port > 65535)); then die 'port must be 1–65535'; fi
module=$(cd "$(dirname "$0")/.." && pwd -P)
binary="$prefix/bin/minerva"
plist="$HOME/Library/LaunchAgents/$label.plist"
base="http://127.0.0.1:$port"
claude_dir=${CLAUDE_CONFIG_DIR:-"$HOME/.claude"}
codex_dir=${CODEX_HOME:-"$HOME/.codex"}
snippet='## Working with Minerva
When earlier decisions or commitments matter, call search and verify the quote with source_around. Use source_search for literal wording. Find the area with context_find, then read memory_memo for global and area pins. Check task_list for open work. Use memory_note with a citation for decisions or assignee=self for a task you take. Keep the receipt when retrying a write.'

zone=$(readlink /etc/localtime) || die 'cannot read the system time zone'
[[ $zone == */zoneinfo/* ]] || die 'expected an IANA zone in /etc/localtime'
zone=${zone##*/zoneinfo/}
owner_args=("$binary" --data "$data" owner --time-zone "$zone" --embedding-config "$prefix/embedding.json" --rerank-config "$prefix/rerank.json")
if ((import_claude || import_codex)); then owner_args+=(--space personal --origin local); fi
if ((import_claude)); then owner_args+=(--claude-root "$claude_dir/projects"); fi
if ((import_codex)); then owner_args+=(--codex-root "$codex_dir/sessions"); fi
if ((${#extra[@]})); then owner_args+=("${extra[@]}"); fi

if [[ -n $binary_src ]]; then built="Copy $binary_src to $binary"; else built="Build $binary"; fi
echo "Check oMLX 0.7.2 and both models on $base. $built."
echo "Install $plist (start=$start). Owner arguments:"
printf ' %q' "${owner_args[@]}"; printf '\n'
for client in claude codex; do
    case $client in
        claude) command=(claude mcp add --scope user --transport stdio minerva --) ;;
        codex) command=(codex mcp add minerva --) ;;
    esac
    printf '%q ' "${command[@]}" "$binary" --data "$data" mcp --stdio --space personal --agent "$client"; printf '\n'
done
printf 'Agent instructions (append=%d):\n%s\n' "$instructions" "$snippet"
if ((dry)); then exit 0; fi

[[ $(uname -sm) == 'Darwin arm64' ]] || die 'requires macOS on Apple Silicon'
if [[ -z $binary_src ]]; then
    command -v go >/dev/null || die 'install Go 1.26+ (see INSTALL.md)'
    go_version=$(GOTOOLCHAIN=local go env GOVERSION)
    if ! [[ $go_version =~ ^go([0-9]+)\.([0-9]+) ]] || ((BASH_REMATCH[1] == 1 && BASH_REMATCH[2] < 26)); then
        die 'install Go 1.26+ (see INSTALL.md)'
    fi
else
    [[ -f $binary_src ]] || die "missing $binary_src"
fi
command -v jq >/dev/null || die 'install jq (see INSTALL.md)'
if ((import_claude)); then [[ -d $claude_dir/projects ]] || die "missing $claude_dir/projects"; fi
if ((import_codex)); then [[ -d $codex_dir/sessions ]] || die "missing $codex_dir/sessions"; fi
embed="$module/testdata/embedding/bge-m3-omlx.example.json"
rerank="$module/testdata/rerank/bge-reranker-omlx.example.json"
get() { curl --noproxy '*' -fsS --max-time 10 "$base/$1"; }
get openapi.json | jq -e '.info.version == "0.7.2" and .info.title == "oMLX API"' >/dev/null ||
    die "expected oMLX 0.7.2 on $base (see INSTALL.md)"
get v1/models | jq -e --arg em "$(jq -r .model "$embed")" --arg rr "$(jq -r .model "$rerank")" \
    'any(.data[]; .id == $em) and any(.data[]; .id == $rr)' >/dev/null || die 'install both pinned models (see INSTALL.md)'

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
if [[ -n $binary_src ]]; then
    cp "$binary_src" "$stage/minerva"
else
    (cd "$module" && go build -o "$stage/minerva" ./cmd/minerva)
fi
jq --arg url "$base/v1" '.base_url = $url' "$embed" > "$stage/embedding.json"
jq --arg url "$base/v1" '.base_url = $url | .candidates_per_route = 20' "$rerank" > "$stage/rerank.json"
/usr/bin/python3 - "$stage/owner.plist" "$label" "$prefix/owner.log" "${owner_args[@]}" <<'PY'
import plistlib, sys
path, label, log, *args = sys.argv[1:]
with open(path, "wb") as f:
    plistlib.dump(dict(Label=label, ProgramArguments=args, RunAtLoad=True,
                       KeepAlive=True, StandardErrorPath=log, StandardOutPath=log), f)
PY

domain="gui/$(id -u)"
loaded=0
if ((start)) && launchctl print "$domain/$label" >/dev/null 2>&1; then loaded=1; fi
socket_for_store() {
    /usr/bin/python3 -c 'import os,sys; s=os.stat(sys.argv[1]); print(f"/tmp/minerva-{os.getuid()}/{s.st_dev:x}-{s.st_ino:x}.sock")' "$data"
}
ready_code() {
    curl --noproxy '*' -s --max-time 1 --unix-socket "$1" -o /dev/null -w '%{http_code}' http://localhost/ready
}
if ((start && !loaded)) && [[ -d $data ]] && [[ $(ready_code "$(socket_for_store)") == 204 ]]; then
    die 'another owner already serves this store; if it is yours, keep this --data, stop that owner and repeat (or restart it with the --embedding-config and --rerank-config of this installation); for a separate memory use another --data'
fi
sources=(minerva embedding.json rerank.json owner.plist)
targets=("$binary" "$prefix/embedding.json" "$prefix/rerank.json" "$plist")
if ((loaded)) && [[ ! -f $plist ]]; then die "label $label is already in use; select another --label"; fi
for i in "${!targets[@]}"; do
    target=${targets[i]}
    if [[ -e $target ]] && ! cmp -s "$stage/${sources[i]}" "$target"; then
        if ((loaded)); then die "configuration changed; run launchctl bootout $domain/$label before reinstalling"; fi
        if ((!start)); then die "--no-start preserves existing files: $target differs"; fi
    fi
done
mkdir -p "$prefix/bin" "$data" "$(dirname "$plist")"
for i in "${!targets[@]}"; do
    mode=600
    if [[ ${sources[i]} == minerva ]]; then mode=700; fi
    if ! cmp -s "$stage/${sources[i]}" "${targets[i]}"; then
        install -S -m "$mode" "$stage/${sources[i]}" "${targets[i]}"
    fi
done

if ((start)); then
    if ((!loaded)); then launchctl bootstrap "$domain" "$plist"; fi
    socket=$(socket_for_store)
    ready=''
    for ((i=0; i<30; i++)); do
        ready=$(ready_code "$socket") || true
        [[ $ready == 204 ]] && break
        sleep 1
    done
    [[ $ready == 204 ]] || die "owner did not become ready; inspect $prefix/owner.log"
    echo 'Owner ready (204).'
fi
if ((instructions)); then
    for target in "$claude_dir/CLAUDE.md" "$codex_dir/AGENTS.md"; do
        mkdir -p "$(dirname "$target")"
        if ! grep -Fqx '## Working with Minerva' "$target" 2>/dev/null; then
            printf '\n%s\n' "$snippet" >> "$target"
        fi
    done
fi
