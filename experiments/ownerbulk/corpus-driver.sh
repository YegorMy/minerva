#!/bin/zsh
# One local operator; existing native ledger/allocation, no retries of model generation.
set -u
if [[ ${1:-} == --help || ${1:-} == -h ]]; then
  print -r -- 'Usage: corpus-driver.sh [--dry-run] [--topup] PROVIDER ORIGIN READY_FILE [PILOT_SHARD] [APPROVED_PROBE]
--dry-run prints read-only ledger/queue/probe metadata, without credentials, calls or writes.
--topup uses a NEW big-p2-night-b ledger ($40) and PROVIDER-b-NNN shards after the existing
pilot approval; no pilot is submitted again. Allocate p2-night-b funding first. The old
controller must stop at an idle boundary; this controller drains both old and new shards.
Default: existing big-p2-night ledger ($40). Together the two ledgers cap P2 at $80.
One local driver per corpus, guarded by controller-PROVIDER.mutex (no takeover).
Submits full shards without waiting for earlier batches; polls/collects ready shards
on each pass and while the shared budget is full. Pending pilots remain in the queue.
APPROVED_PROBE explicitly selects a reviewed sync10 snapshot matching the pilot.
Without it, the original Batch pilot must finish and pass its technical gate.
PRIVATE/COST: live execution uploads source to OpenAI and reserves native money.
Unknown submissions and lease errors stop; no_work drains only when no windows remain.
Only typed fetch errors retry. No paid generation retries.
Requires a native binary supporting extract queue. Operational queue/budget reads follow
collect and budget waits; full extract status remains at pilot gates and completion.
Env: BIG_MEMORY_DIR, MINERVA_BATCH_BIN, MINERVA_PLAN_BIN; MINERVA_PLAN_MODE=lab
adds owner plan for the new planner binary (default legacy). POLL_SECONDS=600,
READY_SECONDS=30, FETCH_RETRY_SECONDS=15. JSON stays in private shard files;
progress is driver-PROVIDER.log. --help/-h do no IO or network calls.'
  exit 0
fi
DRY_RUN=0; TOPUP=0
while [[ ${1:-} == --dry-run || ${1:-} == --topup ]]; do
 [[ "$1" = --dry-run ]] && DRY_RUN=1
 [[ "$1" = --topup ]] && TOPUP=1
 shift
done
THIS_DIR=${0:A:h}
[[ $# -ge 3 && $# -le 5 ]] || { print -u2 -- 'Run --help for required arguments'; exit 2; }
umask 077
cd "$THIS_DIR/../../.."
PROV=$1; ORIG=$2; READY=$3; PILOT=${4:-$1-001}; APPROVED_PROBE=${5:-}; PUMP_COLLECTED=0
BM=${BIG_MEMORY_DIR:-$PWD/.hive-workspace/big-memory}; D=$BM/store-big
M=${MINERVA_BATCH_BIN:-$BM/bin/minerva-fetch}; PLANNER=${MINERVA_PLAN_BIN:-$BM/bin/minerva-owner-plan}
PRICE=$BM/runner/price-batch.json; CFG=$BM/plans/$PROV/extract-config.json; SCOPE=$BM/plans/$PROV/scope.txt
LEDGER=big-p2-night; PREFIX=$PROV
[[ $TOPUP -eq 0 ]] || { LEDGER=big-p2-night-b; PREFIX=$PROV-b; }
if [[ $DRY_RUN -eq 1 ]]; then
 DRY_ARGS=()
 [[ $TOPUP -eq 0 ]] || DRY_ARGS=(--topup)
 exec python3 "$THIS_DIR/preflight.py" "${DRY_ARGS[@]}" "$BM" "$PROV" "$READY" "$PILOT" "$APPROVED_PROBE"
fi
"$M" extract queue --help >/dev/null 2>&1 || { print -u2 -- 'Native binary must support extract queue before this driver can submit work'; exit 2; }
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
job_report(){ local verb=$1 report_file=$2 report_job=${3-$JOB} rc
 [[ -n "$report_job" ]] || { log "STOP $verb missing shard job"; return 1; }
 lock; "$M" --data "$D" extract "$verb" --space owner --job "$report_job" --report "$report_file" >/dev/null 2>&1; rc=$?; unlock
 [[ $rc -eq 0 || ( "$verb" = status && $rc -eq 3 ) ]] }
status_report(){ job_report status "$@"; }
queue_report(){ job_report queue "$@"; }
remaining_work(){ python3 -c 'import json,sys
v=json.load(open(sys.argv[1]));n=v["eligible_windows"]
if v["kind"]!="extract-queue/1" or type(n) is not int or n<0:sys.exit(1)
print(n)' "$1" 2>/dev/null }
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
 status_report "$BM/shards/$s.status.json" "$(field "$BM/shards/$s/PLAN.json" JobID)" || { log "STOP status failed"; return 1; }
 log "$s collected" }
# Local state is the queue. No extra cursor can lose a submitted shard on restart.
pending_shards(){ python3 - "$BM/shards" "$PROV" <<'PYPENDING'
import json,pathlib,re,sys
try:
 for p in sorted(pathlib.Path(sys.argv[1]).glob(sys.argv[2]+'-*/STATE.json')):
  if not re.fullmatch(re.escape(sys.argv[2])+r'(?:-b)?-\d{3}',p.parent.name):continue
  state=json.load(p.open())
  if not (state.get('Remote') or {}).get('id'):
   raise ValueError('existing shard needs submit reconciliation')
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
    queue_report "$BM/shards/$s.queue.json" "$(field "$BM/shards/$s/PLAN.json" JobID)" || return 1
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

prepared_job(){ python3 - "$D" "$BM/plans/$PROV/PLAN.json" "$LEDGER" <<'PYJOB'
import json,sqlite3,sys
try:
 cfg=json.load(open(sys.argv[2]))['extraction_config_id']
 c=sqlite3.connect('file:'+sys.argv[1]+'/minerva.db?mode=ro',uri=True)
 r=c.execute("SELECT id FROM extraction_jobs WHERE space_id='owner' AND ledger_id=? AND config_id=? ORDER BY created_at DESC LIMIT 1",(sys.argv[3],cfg)).fetchone()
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
  "$M" --data "$D" extract batch prepare --space owner --scope-file "$SCOPE" --config "$CFG" --ledger "$LEDGER" --max-usd 40 --price-table "$PRICE" --batch-dir "$BM/shards/$s" --queued-input-tokens 100000000 --batch-max-requests "$maxreq" "${args[@]}" > "$BM/shards/$s.prepare.json" 2> "$BM/shards/$s.prepare.err"; rc=$?
  if [ $rc -eq 0 ] && [ "$(field "$BM/shards/$s.prepare.json" Requests)" -gt 0 ]; then break; fi
  unlock
  reason=$(field "$BM/shards/$s.prepare.json" error.reason)
  if [[ "$reason" = no_work ]]; then
   if [[ -z "$JOB" && $TOPUP -eq 1 ]]; then JOB=$(prepared_job); args=(--job "$JOB"); fi
   [[ -n "$JOB" ]] || { log "STOP $s no_work before a pilot job was prepared"; return 1; }
   queue_report "$BM/shards/$s.prepare-queue.json" || return 1
   remaining=$(remaining_work "$BM/shards/$s.prepare-queue.json") || return 1
   [[ "$remaining" = 0 ]] || { log "STOP $s no_work with eligible=$remaining"; return 1; }
   return 10
  fi
  if [[ "$reason" != budget_exhausted ]]; then log "STOP $s prepare rc=$rc reason=$reason"; return 1; fi
  if [ -z "$JOB" ]; then JOB=$(prepared_job); args=(--job "$JOB"); fi
  [ -n "$JOB" ] || { log "STOP cannot identify prepared job"; return 1; }
  pump_ready || return 1
  [[ $PUMP_COLLECTED -eq 0 ]] || continue
  queue_report "$BM/shards/$s.prepare-queue.json" || return 1
  remaining=$(remaining_work "$BM/shards/$s.prepare-queue.json") || return 1
  if [ "$remaining" -eq 0 ]; then return 10; fi
  local open=$(field "$BM/shards/$s.prepare-queue.json" ledger.open_reserved_pico)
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
log "start $PROV/$ORIG parallel Batch v3 (ledger=$LEDGER cap40)"
while [ ! -e "$BM/$READY" ]; do sleep "${READY_SECONDS:-30}"; done
if [ ! -f "$CFG" ]; then
 lock; "$PLANNER" "${PLANNER_ARGS[@]}" --data "$D" --runner-config "$BM/runner/runner-luna-high-batch.json" --price-table "$PRICE" --prompt "$BM/p2-big.md" --framing none --provider "$PROV" --origin "$ORIG" --out "$BM/plans/$PROV" > "$BM/plans/$PROV.stdout.json" 2> "$BM/plans/$PROV.err"; rc=$?; unlock
 [ $rc -eq 0 ] || { log "STOP plan failed"; exit 1; }
fi
if [[ $TOPUP -eq 0 ]]; then
 submit_shard "$PILOT" 32 || exit $?
elif [[ -z "$APPROVED_PROBE" ]]; then
 log 'STOP topup requires the existing pilot approval'; exit 2
fi
if [ -n "$APPROVED_PROBE" ]; then
 g=$(python3 "$BM/approved-probe-gate.py" "$APPROVED_PROBE" "$BM/shards/$PILOT/PLAN.json") || { log "STOP approved probe mismatch"; exit 2; }
 log "$g; queue full shards, preserve pending $PILOT"
else
 finish_shard "$PILOT" || exit 1
 g=$(gate "$BM/shards/$PILOT.status.json"); rc=$?; log "PILOT GATE rc=$rc $g"
 [ $rc -eq 0 ] || exit 2
fi
pending_shards >/dev/null || { log 'STOP unresolved local shard before dispatch'; exit 1; }
n=2
[[ $TOPUP -eq 0 ]] || n=1
while true; do
 s=$PREFIX-$(printf %03d $n)
 submit_shard "$s" 2000; rc=$?
 [ $rc -eq 10 ] && break
 [ $rc -eq 0 ] || exit $rc
 pump_ready || exit 1
 n=$((n+1))
done
drain_queue || exit 1
status_report "$BM/shards/$PREFIX-final.status.json" || exit 1
log "DONE $PREFIX $(gate "$BM/shards/$PREFIX-final.status.json") (coverage holes remain in native report)"
touch "$BM/$PREFIX.p2done"
