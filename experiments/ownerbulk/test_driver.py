"""Local scheduler proof: fake CLI only, no provider, store or funding writes."""
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import unittest


DRIVER = Path(__file__).with_name("corpus-driver.sh")
FAKE = r'''#!/usr/bin/env python3
import json,os,pathlib,sys
r=pathlib.Path(os.environ['BIG_MEMORY_DIR']);a=sys.argv[1:]
if '--help' in a:print('synthetic extract queue help');sys.exit()
def arg(k):return a[a.index(k)+1]
def put(p,v):p.write_text(json.dumps(v))
def out(v):print(json.dumps(v))
db=r/'fake.json';d=json.loads(db.read_text());mode=d['mode']
def save():put(db,d)
if 'batch' not in a:
 with (r/'status_jobs.jsonl').open('a') as f:f.write(json.dumps([arg('--job'),pathlib.Path(arg('--report')).name])+'\n')
 remaining=1 if mode=='no_work_remaining' else (0 if d['submits']>=2 else 2)
 report={'counts':{'by_class':{'not_started':remaining},'items':{'accepted':20,'rejected':0}},'ledger':{'open_reserve_pico':100 if remaining else 0}}
 if remaining==0:report['counts']['by_class']={} # native reports omit zero classes
 if 'queue' in a:
  report={'kind':'extract-queue/1','quality_checked':False,'eligible_windows':remaining,'ledger':{'open_reserved_pico':100 if remaining else 0}}
  if mode=='bad_queue':report={'report_version':1,'eligible_windows':0}
 if '--report' in a:put(pathlib.Path(arg('--report')),report)
 else:out(report)
 sys.exit()
phase=a[a.index('batch')+1];p=pathlib.Path(arg('--batch-dir'));s=p.name
with (r/'events.jsonl').open('a') as f:f.write(json.dumps([phase,s])+'\n')
if phase=='prepare':
 n=int(s.split('-')[-1])
 with (r/'prepare_args.jsonl').open('a') as f:f.write(json.dumps([arg('--ledger'),arg('--max-usd'),s])+'\n')
 if mode=='lease':
  out({'error':{'reason':'lease_lost'}});sys.exit(4)
 if n>3 or (mode=='budget' and n==3 and not d.get('freed')):
  reason='no_work' if mode.startswith('no_work') else 'budget_exhausted'
  d['blocked']=True;save();out({'error':{'reason':reason}});sys.exit(4)
 job='job-topup' if arg('--ledger')=='big-p2-night-b' else 'job-test'
 p.mkdir(exist_ok=True);put(p/'PLAN.json',{'JobID':job})
 put(p/'STATE.json',{'Remote':None,'Collected':False})
 out({'JobID':job,'Requests':2});sys.exit()
st=json.loads((p/'STATE.json').read_text())
if phase=='submit':
 d['submits']+=1;save();st['Remote']={'id':'batch-'+s,'status':'in_progress'}
 put(p/'STATE.json',st);out({'JobID':'job-test'});sys.exit()
if phase=='poll':
 if mode=='fetch' and not d.get('retried'):
  d['retried']=True;save();out({'error':{'code':'batch_fetch_retryable'}});sys.exit(1)
 ready=(d.get('blocked') if mode=='no_work' else d['submits']>=2) or (mode=='budget' and d.get('blocked')) or (mode=='pilot' and s=='docs-001')
 out({'Status':'completed' if ready else 'in_progress'});sys.exit()
if phase=='collect':
 st['Collected']=True;put(p/'STATE.json',st);d['freed']=True;save()
 out({'Status':'collected'});sys.exit()
sys.exit(2)
'''


class DriverTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        (self.root / "shards/docs-001").mkdir(parents=True)
        (self.root / "plans/docs").mkdir(parents=True)
        (self.root / "plans/docs/extract-config.json").write_text("{}")
        (self.root / "ready").touch()
        self.pilot = self.root / "shards/docs-001"
        (self.pilot / "PLAN.json").write_text('{"JobID":"job-test"}')
        (self.pilot / "STATE.json").write_text(
            '{"Remote":{"id":"pilot"},"Collected":false}'
        )
        # Explicit approval is supplied by the test operator; the real gate has
        # its existing exact source/profile checks and is not replaced in use.
        (self.root / "approved-probe-gate.py").write_text("print('synthetic approval')")
        self.exe = self.root / "fake-minerva"
        self.exe.write_text(FAKE)
        self.exe.chmod(0o700)

    def run_driver(self, mode="normal", restart=False, topup=False, approved=True):
        if not restart:
            (self.root / "fake.json").write_text(json.dumps({"mode": mode, "submits": 0}))
        env = dict(os.environ, BIG_MEMORY_DIR=str(self.root),
                   MINERVA_BATCH_BIN=str(self.exe), POLL_SECONDS="0",
                   FETCH_RETRY_SECONDS="0", READY_SECONDS="0")
        return subprocess.run(["zsh", str(DRIVER), *(["--topup"] if topup else []), "docs", "synthetic", "ready",
                               "docs-001", *(["explicit-approved-probe"] if approved else [])], env=env,
                              capture_output=True, text=True, timeout=30)

    def events(self):
        p = self.root / "events.jsonl"
        return [json.loads(s) for s in p.read_text().splitlines()] if p.exists() else []

    def assert_finished(self, result):
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.root / "docs.p2done").exists())
        self.assertFalse((self.root / "writer.mutex").exists())
        self.assertFalse((self.root / "pause").exists())
        self.assertFalse((self.root / "controller-docs.mutex").exists())
        for n in range(1, 4):
            st = json.loads((self.root / f"shards/docs-{n:03d}/STATE.json").read_text())
            self.assertTrue(st["Collected"])

    def test_submits_overlap_and_restart_does_not_resubmit(self):
        self.assert_finished(self.run_driver())
        events = self.events()
        first_collect = next(i for i, e in enumerate(events) if e[0] == "collect")
        self.assertLess(events.index(["submit", "docs-003"]), first_collect)
        submits = [e for e in events if e[0] == "submit"]
        self.assertEqual(submits, [["submit", "docs-002"], ["submit", "docs-003"]])
        self.assert_finished(self.run_driver(restart=True))
        self.assertEqual([e for e in self.events() if e[0] == "submit"], submits)

    def test_budget_exhausted_collects_and_then_submits_more(self):
        self.assert_finished(self.run_driver("budget"))
        events = self.events()
        self.assertLess(events.index(["collect", "docs-002"]),
                        events.index(["submit", "docs-003"]))

    def test_fetch_retry_never_repeats_submission(self):
        self.assert_finished(self.run_driver("fetch"))
        self.assertEqual(sum(e[0] == "submit" for e in self.events()), 2)

    def test_no_work_drains_pending_batches_before_done(self):
        self.assert_finished(self.run_driver("no_work"))
        events = self.events()
        first_collect = next(i for i, e in enumerate(events) if e[0] == "collect")
        self.assertLess(events.index(["prepare", "docs-004"]), first_collect)
        self.assertEqual(sum(e[0] == "submit" for e in events), 2)

    def test_no_work_with_remaining_windows_stops(self):
        result = self.run_driver("no_work_remaining")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.root / "docs.p2done").exists())
        self.assertEqual(self.events().count(["prepare", "docs-004"]), 1)

    def test_lease_lost_stops_without_retry_or_submit(self):
        result = self.run_driver("lease")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.events(), [["prepare", "docs-002"]])
        self.assertFalse((self.root / "docs.p2done").exists())
        self.assertFalse((self.root / "writer.mutex").exists())
        self.assertFalse((self.root / "pause").exists())

    def test_topup_prepares_only_b_and_collects_a_under_its_own_job(self):
        result = self.run_driver(topup=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.root / "docs-b.p2done").exists())
        self.assertFalse((self.root / "docs.p2done").exists())
        events = self.events()
        self.assertNotIn(["submit", "docs-001"], events)
        self.assertIn(["collect", "docs-001"], events)
        args = [json.loads(s) for s in (self.root / "prepare_args.jsonl").read_text().splitlines()]
        self.assertTrue(all(a[:2] == ["big-p2-night-b", "40"] and a[2].startswith("docs-b-") for a in args))
        jobs = [json.loads(s) for s in (self.root / "status_jobs.jsonl").read_text().splitlines()]
        self.assertIn(["job-test", "docs-001.queue.json"], jobs)
        self.assertTrue(all(j[0] == "job-topup" for j in jobs if j[1].startswith("docs-b-")))
        submits = [e for e in events if e[0] == "submit"]
        self.assertEqual(self.run_driver(restart=True, topup=True).returncode, 0)
        self.assertEqual([e for e in self.events() if e[0] == "submit"], submits)

    def test_topup_refuses_unresolved_old_shard_before_new_dispatch(self):
        (self.pilot / "STATE.json").write_text('{"Remote":null,"SubmitIntent":true}')
        result = self.run_driver(topup=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.events(), [])
        self.assertFalse((self.root / "docs-b.p2done").exists())

    def test_full_reports_remain_at_pilot_and_final_only(self):
        self.assert_finished(self.run_driver("pilot", approved=False))
        jobs = [json.loads(s) for s in (self.root / "status_jobs.jsonl").read_text().splitlines()]
        self.assertEqual([j[1] for j in jobs if j[1].endswith(".status.json")],
                         ["docs-001.status.json", "docs-final.status.json"])
        self.assertTrue(any(j[1].endswith(".queue.json") for j in jobs))

    def test_malformed_queue_never_means_no_work(self):
        result = self.run_driver("bad_queue")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.root / "docs.p2done").exists())

    def test_old_native_stops_before_any_paid_submission(self):
        self.exe.write_text('#!/bin/sh\nexit 2\n')
        result = self.run_driver()
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.events(), [])
        self.assertFalse((self.root / "controller-docs.mutex").exists())

    def test_unknown_existing_submit_stops_without_dispatch(self):
        (self.pilot / "STATE.json").write_text('{"Remote":null,"SubmitIntent":true}')
        result = self.run_driver()
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.events(), [])
        self.assertFalse((self.root / "docs.p2done").exists())

    def test_existing_controller_lock_refuses_second_driver(self):
        lock = self.root / "controller-docs.mutex"
        lock.mkdir()
        result = self.run_driver()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(lock.exists())
        self.assertEqual(self.events(), [])
        self.assertFalse((self.root / "docs.p2done").exists())

    def test_help_has_no_side_effects(self):
        for flag in ("-h", "--help"):
            result = subprocess.run(["zsh", str(DRIVER), flag], cwd=self.root,
                                    capture_output=True, text=True, check=True)
            self.assertIn("PRIVATE/COST", result.stdout)
            self.assertEqual(result.stderr, "")
        self.assertFalse((self.root / "driver-docs.log").exists())


    def test_dry_run_counts_unknown_reserve_without_dispatch(self):
        store = self.root / "store-big"
        store.mkdir()
        with sqlite3.connect(store / "minerva.db") as db:
            db.executescript("""
                CREATE TABLE extraction_ledgers(ledger_id TEXT,max_metered_pico INTEGER);
                INSERT INTO extraction_ledgers VALUES('big-p2-night',40000000000000);
                CREATE TABLE extraction_ledger(ledger_id TEXT,d_metered_pico INTEGER,d_open_pico INTEGER,d_unknown_pico INTEGER);
                INSERT INTO extraction_ledger VALUES('big-p2-night',1000000000000,8000000000000,2000000000000);
            """)
        result = subprocess.run(["zsh", str(DRIVER), "--dry-run", "docs", "synthetic",
                                 "ready", "docs-001"], capture_output=True, text=True,
                                env=dict(os.environ, BIG_MEMORY_DIR=str(self.root)), check=True)
        report = json.loads(result.stdout)
        self.assertEqual(report["available_usd"], "29")
        self.assertEqual(report["unknown_reserve_usd"], "2")
        self.assertEqual(report["pending_shards"], ["docs-001"])
        self.assertEqual(self.events(), [])
        self.assertFalse((self.root / "writer.mutex").exists())
        self.assertFalse((self.root / "driver-docs.log").exists())

        topup = subprocess.run(["zsh", str(DRIVER), "--dry-run", "--topup", "docs", "synthetic",
                                "ready", "docs-001"], capture_output=True, text=True,
                               env=dict(os.environ, BIG_MEMORY_DIR=str(self.root)), check=True)
        planned = json.loads(topup.stdout)
        self.assertEqual(planned["available_usd"], "40")
        self.assertEqual(planned["old_ledger_exposure_usd"], "11")
        self.assertFalse(planned["ledger_exists"])
        self.assertIsNone(planned["job_id"])
        self.assertEqual(self.events(), [])


if __name__ == "__main__":
    unittest.main()
