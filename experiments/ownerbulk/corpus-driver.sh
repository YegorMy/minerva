#!/bin/zsh
# One local operator; existing native ledger/allocation, no retries of model generation.
set -u
if [[ ${1:-} == --help || ${1:-} == -h ]]; then
  print -r -- 'Usage: corpus-driver.sh [--dry-run] PROVIDER ORIGIN READY_FILE [PILOT_SHARD] [APPROVED_PROBE]
--dry-run prints read-only ledger/queue/probe metadata, without credentials, calls or writes.
One local driver per corpus, guarded by controller-PROVIDER.mutex (no takeover). Uses existing big-memory funding and native $40 cap.
Submits full shards without waiting for earlier batches; polls/collects ready shards
on each pass and while the shared budget is full. Pending pilots remain in the queue.
APPROVED_PROBE explicitly selects a reviewed sync10 snapshot matching the pilot.
Without it, the original Batch pilot must finish and pass its technical gate.
PRIVATE/COST: live execution uploads source to OpenAI and reserves native money.
Unknown submissions and lease errors stop; no_work drains only when no windows remain.
Only typed fetch errors retry. No paid generation retries.
Env: BIG_MEMORY_DIR, MINERVA_BATCH_BIN, MINERVA_PLAN_BIN; MINERVA_PLAN_MODE=lab
adds owner plan for the new planner binary (default legacy). POLL_SECONDS=600,
READY_SECONDS=30, FETCH_RETRY_SECONDS=15. JSON stays in private shard files;
progress is driver-PROVIDER.log. --help/-h do no IO or network calls.'
  exit 0
fi
DRY_RUN=0
if [[ ${1:-} == --dry-run ]]; then DRY_RUN=1; shift; fi
THIS_DIR=${0:A:h}
[[ $# -ge 3 && $# -le 5 ]] || { print -u2 -- 'Run --help for required arguments'; exit 2; }
umask 077
cd /path/to/aluna
PROV=$1; ORIG=$2; READY=$3; PILOT=${4:-$1-001}; APPROVED_PROBE=${5:-}; PUMP_COLLECTED=0
BM=${BIG_MEMORY_DIR:-$PWD/.hive-workspace/big-memory}; D=$BM/store-big
M=${MINERVA_BATCH_BIN:-$BM/bin/minerva-fetch}; PLANNER=${MINERVA_PLAN_BIN:-$BM/bin/minerva-owner-plan}
PRICE=$BM/runner/price-batch.json; CFG=$BM/plans/$PROV/extract-config.json; SCOPE=$BM/plans/$PROV/scope.txt
if [[ $DRY_RUN -eq 1 ]]; then
 exec python3 "$THIS_DIR/preflight.py" "$BM" "$PROV" "$READY" "$PILOT" "$APPROVED_PROBE"
fi
LOG=$BM/driver-$PROV.log; JOB=; LOCKED=0
PLANNER_ARGS=()
[[ ${MINERVA_PLAN_MODE:-legacy} == lab ]] && PLANNER_ARGS=(owner plan)
log(){ print -r -- "$(TZ=Europe/Moscow date +%H:%M) $*" >> "$LOG" }
field(){ python3 -c 'import json,sys
try:
 v=json.load(open(sys.argv[1]))
 for k in sys.argv[2].split("."): v=v[k]
 print(v if v is not None else "")
except Exception: print("")' "$1" "$2" }
lock(){ until mkdir "$BM/writer.mutex" 2>/dev/null; do sleep 5; done; LOCKED=1; touch "$BM/pause"
 while pgrep -f -- "--data ($D|${D#$PWD/}) import|[m]inerva-hivedocs[^ ]* --roots" >/dev/null; do sleep 5; done }
unlock(){ if [ $LOCKED -eq 1 ]; then rm -f "$BM/pause"; rmdir "$BM/writer.mutex"; LOCKED=0; fi }
CORPUS_LOCK=$BM/controller-$PROV.mutex
mkdir "$CORPUS_LOCK" 2>/dev/null || { print -u2 -- "Cannot own $PROV controller; inspect existing $CORPUS_LOCK (no takeover)"; exit 2; }
trap 'unlock; rmdir "$CORPUS_LOCK"' EXIT
trap 'exit 130' INT TERM
status_report(){ local report_file=$1 rc
 lock; "$M" --data "$D" extract status --space owner --job "$JOB" --report "$report_file" >/dev/null 2>&1; rc=$?; unlock
 [ $rc -eq 0 ] || [ $rc -eq 3 ] }
remaining_work(){ python3 -c 'import json,sys
print(json.load(open(sys.argv[1]))["counts"]["by_class"].get("not_started",0))' "$1" 2>/dev/null }
fetch(){ local phase=$1 s=$2 rc delay=${FETCH_RETRY_SECONDS:-15} dest=$BM/shards/$2.$1.json
 while true; do
  [ "$phase" = collect ] && lock
  "$M" --data "$D" extract batch "$phase" --batch-dir "$BM/shards/$s" --config "$CFG" --price-table "$PRICE" --allow-hosted > "$dest" 2>> "$BM/shards/$s.$phase.err"; rc=$?
  unlock
  [ $rc -eq 0 ] && return 0
  if [ "$(field "$dest" error.code)" != batch_fetch_retryable ]; then log "STOP $s $phase rc=$rc code=$(field "$dest" error.code)"; return 1; fi
  log "$s $phase temporary fetch failure; retry same shard in ${delay}s"
  sleep "$delay"; delay=$((delay*2)); [ $delay -gt 600 ] && delay=600
 done }
finish_shard(){ local s=$1 st
 while true; do
  fetch poll "$s" || return 1
  st=$(field "$BM/shards/$s.poll.json" Status); log "$s poll $st"
  case "$st" in completed|failed|expired|cancelled|collected) break;; validating|in_progress|finalizing|cancelling) sleep "${POLL_SECONDS:-600}";; *) log "STOP unknown remote status"; return 1;; esac
 done
 fetch collect "$s" || return 1
 status_report "$BM/shards/$s.status.json" || { log "STOP status failed"; return 1; }
 log "$s collected" }
# Local state is the queue. No extra cursor can lose a submitted shard on restart.
pending_shards(){ python3 - "$BM/shards" "$PROV" <<'PYPENDING'
import json,pathlib,sys
try:
 for p in sorted(pathlib.Path(sys.argv[1]).glob(sys.argv[2]+'-[0-9][0-9][0-9]/STATE.json')):
  state=json.load(p.open())
  if not state.get('Collected') and state.get('Remote',{}):
   print(p.parent.name)
except Exception:
 print('invalid local Batch state',file=sys.stderr);sys.exit(1)
PYPENDING
}
pump_ready(){ local pending s st
 PUMP_COLLECTED=0
 pending=$(pending_shards) || { log "STOP cannot read local Batch queue"; return 1; }
 for s in "${(@f)pending}"; do
  [[ -n "$s" ]] || continue
  fetch poll "$s" || return 1
  st=$(field "$BM/shards/$s.poll.json" Status); log "$s poll $st"
  case "$st" in
   completed|failed|expired|cancelled|collected)
    fetch collect "$s" || return 1
    status_report "$BM/shards/$s.status.json" || return 1
    PUMP_COLLECTED=$((PUMP_COLLECTED+1)); log "$s collected";;
   validating|in_progress|finalizing|cancelling) ;;
   *) log "STOP $s unknown remote status"; return 1;;
  esac
 done
}
drain_queue(){ local pending
 while true; do
  pending=$(pending_shards) || return 1
  [[ -n "$pending" ]] || return 0
  pump_ready || return 1
  [[ $PUMP_COLLECTED -gt 0 ]] || sleep "${POLL_SECONDS:-600}"
 done
}

prepared_job(){ python3 - "$D" "$BM/plans/$PROV/PLAN.json" <<'PYJOB'
import json,sqlite3,sys
try:
 cfg=json.load(open(sys.argv[2]))['extraction_config_id']
 c=sqlite3.connect('file:'+sys.argv[1]+'/minerva.db?mode=ro',uri=True)
 r=c.execute("SELECT id FROM extraction_jobs WHERE space_id='owner' AND ledger_id='big-p2-night' AND config_id=? ORDER BY created_at DESC LIMIT 1",(cfg,)).fetchone()
 print(r[0] if r else '')
except Exception: print('')
PYJOB
}
submit_shard(){ local s=$1 maxreq=$2 rc args=() st reason remaining
 [ -n "$JOB" ] && args=(--job "$JOB")
 if [ -f "$BM/shards/$s/STATE.json" ]; then
  # Never resubmit an admitted or uncertain shard on restart.
  st=$(field "$BM/shards/$s/STATE.json" Remote.id)
  [ -n "$st" ] || { log "STOP $s existing shard needs explicit submit reconciliation"; return 1; }
  JOB=$(field "$BM/shards/$s/PLAN.json" JobID); log "$s resume existing remote $st"; return 0
 fi
 while true; do
  lock
  "$M" --data "$D" extract batch prepare --space owner --scope-file "$SCOPE" --config "$CFG" --ledger big-p2-night --max-usd 40 --price-table "$PRICE" --batch-dir "$BM/shards/$s" --queued-input-tokens 100000000 --batch-max-requests "$maxreq" "${args[@]}" > "$BM/shards/$s.prepare.json" 2> "$BM/shards/$s.prepare.err"; rc=$?
  if [ $rc -eq 0 ] && [ "$(field "$BM/shards/$s.prepare.json" Requests)" -gt 0 ]; then break; fi
  unlock
  reason=$(field "$BM/shards/$s.prepare.json" error.reason)
  if [[ "$reason" = no_work ]]; then
   [[ -n "$JOB" ]] || { log "STOP $s no_work before a pilot job was prepared"; return 1; }
   status_report "$BM/shards/$s.prepare-status.json" || return 1
   remaining=$(remaining_work "$BM/shards/$s.prepare-status.json") || return 1
   [[ "$remaining" = 0 ]] || { log "STOP $s no_work with not_started=$remaining"; return 1; }
   return 10
  fi
  if [[ "$reason" != budget_exhausted ]]; then log "STOP $s prepare rc=$rc reason=$reason"; return 1; fi
  if [ -z "$JOB" ]; then JOB=$(prepared_job); args=(--job "$JOB"); fi
  [ -n "$JOB" ] || { log "STOP cannot identify prepared job"; return 1; }
  pump_ready || return 1
  [[ $PUMP_COLLECTED -eq 0 ]] || continue
  status_report "$BM/shards/$s.prepare-status.json" || return 1
  remaining=$(remaining_work "$BM/shards/$s.prepare-status.json") || return 1
  if [ "$remaining" -eq 0 ]; then return 10; fi
  local open=$(field "$BM/shards/$s.prepare-status.json" ledger.open_reserve_pico)
  if [ "${open:-0}" -eq 0 ]; then log "STOP cap exhausted; $remaining windows not started"; return 4; fi
  log "$s waiting for existing shared reservations; $remaining windows remain"
  [[ $PUMP_COLLECTED -gt 0 ]] || sleep "${POLL_SECONDS:-600}"
 done
 JOB=$(field "$BM/shards/$s.prepare.json" JobID)
 "$M" --data "$D" extract batch submit --batch-dir "$BM/shards/$s" --config "$CFG" --price-table "$PRICE" --allow-hosted > "$BM/shards/$s.submit.json" 2> "$BM/shards/$s.submit.err"; rc=$?
 unlock; log "$s submit rc=$rc job=$JOB"; return $rc }
gate(){ python3 - "$1" <<'PY'
import json,sys
try: c=json.load(open(sys.argv[1]))['counts']['items']
except Exception: sys.exit(1)
a=c.get('accepted',0);r=c.get('rejected',0);n=a+r
print(f'accepted={a} rejected={r} reject_rate={r/n if n else 1:.3f}')
sys.exit(0 if n and a and r/n<=.30 else 1)
PY
}
log "start $PROV/$ORIG parallel Batch v3 (native cap40)"
while [ ! -e "$BM/$READY" ]; do sleep "${READY_SECONDS:-30}"; done
if [ ! -f "$CFG" ]; then
 lock; "$PLANNER" "${PLANNER_ARGS[@]}" --data "$D" --runner-config "$BM/runner/runner-luna-high-batch.json" --price-table "$PRICE" --prompt "$BM/p2-big.md" --framing none --provider "$PROV" --origin "$ORIG" --out "$BM/plans/$PROV" > "$BM/plans/$PROV.stdout.json" 2> "$BM/plans/$PROV.err"; rc=$?; unlock
 [ $rc -eq 0 ] || { log "STOP plan failed"; exit 1; }
fi
submit_shard "$PILOT" 32 || exit $?
if [ -n "$APPROVED_PROBE" ]; then
 g=$(python3 "$BM/approved-probe-gate.py" "$APPROVED_PROBE" "$BM/shards/$PILOT/PLAN.json") || { log "STOP approved probe mismatch"; exit 2; }
 log "$g; queue full shards, preserve pending $PILOT"
else
 finish_shard "$PILOT" || exit 1
 g=$(gate "$BM/shards/$PILOT.status.json"); rc=$?; log "PILOT GATE rc=$rc $g"
 [ $rc -eq 0 ] || exit 2
fi
n=2
while true; do
 s=$PROV-$(printf %03d $n)
 submit_shard "$s" 2000; rc=$?
 [ $rc -eq 10 ] && break
 [ $rc -eq 0 ] || exit $rc
 pump_ready || exit 1
 n=$((n+1))
done
drain_queue || exit 1
status_report "$BM/shards/$PROV-final.status.json" || exit 1
log "DONE $PROV $(gate "$BM/shards/$PROV-final.status.json") (coverage holes remain in native report)"
touch "$BM/$PROV.p2done"
