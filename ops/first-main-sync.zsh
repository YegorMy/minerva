#!/bin/zsh
# Owner's macOS runbook. Dry-run rehearses all stages on an APFS clone.
set -eu
setopt PIPE_FAIL
umask 077
self=${0:A}
project=$(git -C "${self:h}" worktree list --porcelain | sed -n '1s/^worktree //p')
bm="$project/.hive-workspace/big-memory"
src="$bm/store-big-v13.noindex"
old="$project/minerva/bin/minerva-8ac5a2c"
new="$project/minerva/bin/minerva-343496b"
config="$bm/embedding-c16.json"
usage() {
  print -r -- "Usage: ${self:t} [--dry-run | --live [--resume RUN_DIRECTORY]]"
  print 'Default: run the full backup, migration, main Claude/Codex sync and local oMLX build on an APFS clone.'
  print 'Runs detached in tmux. Inspect summary.json, steps.tsv, guard.log and worker.log in the printed directory.'
  print 'Live writes to store-big-v13.noindex. After successful source sync it deletes its schema-13 backup.'
  print 'From that checkpoint --resume retries evidence only. evidence-space.json and disk.jsonl contain disk counters.'
}
die() { print -ru2 -- "$*"; exit 1; }
schema() { /usr/bin/sqlite3 -readonly "file:$1/minerva.db?immutable=1" 'PRAGMA user_version'; }
dbinfo() { /usr/bin/sqlite3 -readonly "file:$1/minerva.db?immutable=1" 'SELECT json_object("file_bytes",p.page_count*s.page_size,"used_bytes",(p.page_count-f.freelist_count)*s.page_size,"source_blob_bytes",(SELECT coalesce(sum(size),0) FROM artifacts WHERE deleted=0)) FROM pragma_page_count p, pragma_freelist_count f, pragma_page_size s'; }
bytes() { /usr/bin/du -sk "$1" | awk '{printf "%.0f\n",$1*1024}'; }
quiet_store() {
  local d=$1 rc=0
  [[ -f "$d/minerva.db" && -f "$d/.lock" ]] || die "Store incomplete: $d"
  /usr/sbin/lsof -nP +D "$d" >"$run/open-files.log" 2>"$run/lsof.err" || rc=$?
  [[ $rc == 1 && ! -s "$run/open-files.log" && ! -s "$run/lsof.err" ]] || die "Open store or lsof error; inspect $run/open-files.log and lsof.err"
  if [[ -s "$d/minerva.db-wal" ]]; then
    [[ $mode == live && -f "$run/raw-sync.ok" ]] || die 'WAL must be empty before source work'
    [[ $(/usr/bin/sqlite3 "$d/minerva.db" 'PRAGMA wal_checkpoint(TRUNCATE)') == '0|0|0' && ! -s "$d/minerva.db-wal" ]] || die 'Could not checkpoint interrupted evidence'
  fi
}
if [[ ${1:-} == --help || ${1:-} == -h ]]; then usage; exit 0; fi
if [[ ${1:-} != --worker && ${1:-} != --pipeline ]]; then
  mode=dry-run
  if [[ ${1:-} == --live ]]; then mode=live; shift
  elif [[ ${1:-} == --dry-run ]]; then shift; fi
  if [[ ${1:-} == --resume && $mode == live && $# == 2 ]]; then
    run=${2:A}
    [[ ${run:h} == "$bm" && ${run:t} == first-main-pass.* && -f "$run/mode" && $(cat "$run/mode") == live && ! -f "$run/done" ]] || die "Expected an unfinished live run from this script"
  elif (( $# == 0 )); then
    run=$(mktemp -d "$bm/first-main-pass.XXXXXXXX"); print -r -- "$mode" >"$run/mode"
  else usage >&2; exit 2; fi
  if [[ ! -f "$run/first-main-sync.zsh" ]]; then
    /bin/cp "${self:h}/first-pass-space.py" "$run/first-pass-space.py"
    /bin/cp "$self" "$run/first-main-sync.zsh"
  fi
  session="minerva-main-${run:t:e}"
  tmux new-session -d -s "$session" /bin/zsh "$run/first-main-sync.zsh" --worker "$run" "$mode"
  print -r -- "tmux=$session mode=$mode run=$run"
  exit 0
fi
[[ $# == 3 ]] || exit 2
action=$1; run=${2:A}; mode=$3
[[ ${run:h} == "$bm" && ${run:t} == first-main-pass.* && -f "$run/mode" && $(cat "$run/mode") == "$mode" ]] || die 'Invalid run directory'
[[ $mode == live || $mode == dry-run ]] || exit 2
data="$src"
[[ $mode == live ]] || data="$run/clone.noindex"
backup="$run/backup-v13"
if [[ $action == --worker ]]; then
  exec >>"$run/worker.log" 2>&1
  rc=0
  /bin/zsh "$bm/guard.sh" "$run/guard.log" -- /bin/zsh "$self" --pipeline "$run" "$mode" || rc=$?
  # These two fixed children belong exclusively to this rehearsal.
  if [[ $mode == dry-run ]]; then /bin/rm -rf -- "$run/clone.noindex" "$run/backup-v13" "$run"/.alune-backup-*(N); fi
  print -r -- "$rc" >"$run/exit"
  (( rc == 0 )) && touch "$run/done"
  exit $rc
fi

# Each child is reaped before the guard's worker exits, including on TERM.
child=''
trap 'if [[ -n $child ]]; then kill -TERM "$child" 2>/dev/null || true; wait "$child" 2>/dev/null || true; fi; exit 143' TERM INT HUP
invoke() { "$@" & child=$!; local rc=0; wait "$child" || rc=$?; child=''; return $rc; }
step() {
  local label=$1 start=$SECONDS rc=0; shift
  print -r -- "$(date -u +%FT%TZ) $label"
  "$@" || rc=$?
  printf '%s\t%d\t%d\n' "$label" $((SECONDS-start)) $rc >>"$run/steps.tsv"
  return $rc
}
for binary in "$old" "$new"; do [[ -x "$binary" ]] || die "Missing pinned binary $binary"; done
verify_revision() { go version -m "$1" | awk -v sha="$2" 'index($0,"vcs.revision="sha){ok=1} END{exit !ok}'; }
verify_revision "$old" 8ac5a2c && verify_revision "$new" 343496b || die 'Unexpected Minerva build'
jq -e '.provider=="openai-compatible" and .base_url=="http://127.0.0.1:3999/v1" and .model=="bge-m3-mlx-fp16"' "$config" >/dev/null || die 'Expected local oMLX profile'
curl -fsS --max-time 10 'http://127.0.0.1:3999/v1/models' | jq -e --arg m "$(jq -r .model "$config")" 'any(.data[]; .id==$m)' >/dev/null || die 'Expected local embedding model is unavailable'
quiet_store "$src"
python3 "$run/first-pass-space.py" watch "$data/minerva.db" "$run/guard.log" >>"$run/disk.jsonl" &
observer=$!
trap 'kill "$observer" 2>/dev/null || true; wait "$observer" 2>/dev/null || true' EXIT
v=$(schema "$src")
if [[ -f "$run/raw-sync.ok" ]]; then
  [[ $mode == live && $v == 18 && -f "$run/backup.ok" && -f "$run/migrate.ok" && -f "$run/claude.ok" && -f "$run/codex.ok" ]] || die 'Invalid post-sync checkpoint'
elif [[ ! -f "$run/backup.ok" ]]; then
  [[ $v == 13 ]] || die "Expected schema 13 before backup, got $v"
  need=$(/usr/bin/sqlite3 -readonly "file:$src/minerva.db?immutable=1" 'SELECT (p.page_count-f.freelist_count)*s.page_size + (SELECT coalesce(sum(size),0) FROM artifacts WHERE deleted=0) FROM pragma_page_count p, pragma_freelist_count f, pragma_page_size s')
  free=$(/bin/df -k "$bm" | awk 'END{printf "%.0f",$4*1024}')
  # Keep the guard's disk floor and room for snapshot, new blobs and WAL.
  (( free >= need + (25+10)*1024**3 )) || die "Insufficient free space: $free bytes, backup estimate $need plus 35 GiB"
  print -r -- "backup_estimate_bytes=$need free_bytes=$free" 
  if [[ $mode == dry-run ]]; then
    # flock matches Minerva's writer lock. cp -c on macOS requests APFS clones.
    step clone invoke /usr/bin/perl -MFcntl=:flock -e 'open(my $l,"<",$ARGV[0]."/.lock") or die $!; flock($l,LOCK_SH|LOCK_NB) or die "store busy"; -s "$ARGV[0]/minerva.db-wal" and die "WAL nonempty"; system("/bin/cp","-cR",@ARGV)==0 or die "APFS clone failed"' "$src" "$data"
  fi
  bytes "$data" >"$run/start-bytes"; dbinfo "$data" >"$run/start-db.json"
  if [[ ! -d "$backup" ]]; then
    step backup invoke "$old" --data "$data" backup --to "$backup" >"$run/backup.log" || die 'Backup failed'
  fi
  [[ $(schema "$backup") == 13 && -s "$backup/manifest.json" ]] || die 'Incomplete schema-13 backup'
  bytes "$backup" >"$run/backup-bytes"; touch "$run/backup.ok"
else
  [[ $mode == live && $(schema "$backup") == 13 && -s "$backup/manifest.json" && $v -ge 13 && $v -le 18 ]] || die 'Cannot resume without the original schema-13 backup'
fi
if [[ ! -f "$run/migrate.ok" ]]; then
  step migrate invoke "$new" --data "$data" search --space first-pass-migration --query firstpassprobe --limit 1 >"$run/migrate.log" || die 'Migration failed'
  [[ $(schema "$data") == 18 ]] || die 'Expected schema 18'
  touch "$run/migrate.ok"
fi
sync_args=(--origin mac --space owner --main-sessions --mode manual --progress never)
for provider in claude codex; do
  [[ ! -f "$run/$provider.ok" ]] || continue
  list="$bm/sources-$provider.txt"; [[ -r "$list" ]] || die "Missing historical $provider list"
  if [[ $provider == claude ]]; then tree="$HOME/.claude/projects"; else tree="$HOME/.codex/sessions"; fi
  [[ -d "$tree" ]] || die "Missing source tree"
  mkdir -p "$run/$provider"; n=0; absent=0; start=$SECONDS
  # Old imports used basenames. Enrol original paths before the directory scan.
  while IFS= read -r input; do
    [[ -n $input ]] || continue
    (( ++n ))
    if [[ ! -f "$input" ]]; then (( ++absent )); continue; fi
    receipt="$run/$provider/$n.json"
    if [[ ! -s "$receipt" ]]; then
      invoke "$new" --data "$data" sync once --provider "$provider" --path "$input" "${sync_args[@]}" >"$receipt.tmp" || die "Historical $provider file $n failed"
      /bin/mv "$receipt.tmp" "$receipt"
    fi
  done <"$list"
  printf '%s\t%d\t0\n' "$provider-enrol" $((SECONDS-start)) >>"$run/steps.tsv"
  print -r -- "$absent" >"$run/$provider.absent"
  attempts=("$run/$provider"/tree-*.json(N)); receipt="$run/$provider/tree-$((${#attempts}+1)).json"
  run_tree() { invoke "$new" --data "$data" sync once --provider "$provider" --path "$tree" "${sync_args[@]}" >"$receipt.tmp"; }
  step "$provider-tree" run_tree || die "Directory sync failed for $provider"
  /bin/mv "$receipt.tmp" "$receipt"
  cp "$receipt" "$run/$provider-tree.json"; touch "$run/$provider.ok"
done
for provider in claude codex; do
  # The directory receipt and every individual receipt must describe a successful sync.
  receipts=("$run/$provider/"*.json)
  jq -se --arg p "$provider" 'length==1 and .[0].provider==$p and .[0].files.failed==0' "$run/$provider-tree.json" >/dev/null || die "Invalid $provider tree receipt"
  jq -s -e --arg p "$provider" --argjson n "${#receipts}" --argjson missing "$(cat "$run/$provider.absent")" '
    if length==$n and length>0 and all(.[]; .provider==$p and .files.failed==0 and
        (.status=="completed" or .status=="unchanged" or .status=="empty") and
        ((.files.deferred_large // 0)==0) and ([.created,.revised,.unchanged]|all(type=="number")))
    then {created:map(.created)|add,revised:map(.revised)|add,unchanged:map(.unchanged)|add,absent_historical_paths:$missing}
    else error("incomplete sync receipt") end' "${receipts[@]}" >"$run/$provider-totals.json" || die "Invalid $provider receipts"
done
if [[ $mode == live ]]; then
  # This persistent marker comes first: a resume can finish a partial removal.
  [[ $(schema "$data") == 18 ]] || die 'Expected schema 18 after source sync'
  if [[ ! -f "$run/raw-sync.ok" ]]; then touch "$run/raw-sync.ok"; /bin/sync; fi
  /bin/rm -rf -- "$backup" || die 'Could not release the run backup'
fi
if [[ ! -f "$run/evidence.ok" ]]; then
  invoke python3 "$run/first-pass-space.py" plan "$data/minerva.db" >"$run/evidence-space.json" || die 'Evidence preflight failed; see evidence-space.json'
  build_evidence() { invoke "$new" --data "$data" evidence build --space owner --embedding-config "$config" --progress never >"$run/evidence.json"; }
  step evidence build_evidence || die 'Evidence build failed'
  jq -e 'any(.generations[]; .kind=="vector" and .state=="ready" and .vectors>0)' "$run/evidence.json" >/dev/null || die 'No ready vector generation'
  touch "$run/evidence.ok"
fi
dbinfo "$data" >"$run/end-db.json"
jq -n --arg mode "$mode" --arg path "$backup" --argjson backup_bytes "$(cat "$run/backup-bytes")" --argjson growth "$(( $(bytes "$data") - $(cat "$run/start-bytes") ))" \
  --slurpfile c "$run/claude-totals.json" --slurpfile d "$run/codex-totals.json" --slurpfile ct "$run/claude-tree.json" --slurpfile dt "$run/codex-tree.json" --slurpfile start "$run/start-db.json" --slurpfile end "$run/end-db.json" --slurpfile v "$run/evidence.json" \
  '{mode:$mode,backup:{path:$path,bytes:$backup_bytes,released_before_evidence:($mode=="live")},store_growth_bytes:$growth,db_before:$start[0],db_after:$end[0],claude:$c[0],codex:$d[0],tree_files:{claude:$ct[0].files,codex:$dt[0].files},evidence:$v[0]}' >"$run/summary.json"
