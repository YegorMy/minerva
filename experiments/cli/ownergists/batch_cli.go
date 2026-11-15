package ownergists

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"

	"aluna/minerva/model"
	"aluna/minerva/money"
)

const batchUsage = `Batch (full owner-selected store; separate from the store-b sync bench):
  minerva-lab owner gists --phase batch-prepare --data STORE --run-dir NEW --parent-jobs parents.json --runner-config batch.json --price-table batch-prices.json --cap-usd 73.83
  minerva-lab owner gists --phase batch-shard --run-dir DIR --shard wave001
  minerva-lab owner gists --phase batch-submit --run-dir DIR --shard wave001 --allow-hosted
  minerva-lab owner gists --phase batch-collect --run-dir DIR --shard wave001 --allow-hosted
  minerva-lab owner gists --phase batch-apply --run-dir DIR
  minerva-lab owner gists --phase batch-status --run-dir DIR
  minerva-lab owner gists --phase batch-index --run-dir DIR --embedding-config FILE
batch-prepare is offline: no credentials, requests or reserves. Parent manifest example:
{"Jobs":["xjob_..."],"Windows":22006,"Conversations":13722,"Beliefs":221498}.
Jobs pin authorized configs; complete installed current windows under those configs
define membership, including windows split across jobs. Expected counts must match;
no stale/oversized source is silently skipped. PLAN.json is a thin header; groups,
results, create intent and the sole money ledger live in private run.db.
Use provider openai-batch, native schema, gpt-6-luna high, max_output_tokens16000
and an explicit Batch price/reserve table; sync fingerprints/prices are refused.
batch-shard freezes up to16MiB/50000 requests and the current free-cap reserve bound.
Reusing a shard name never selects more groups. batch-submit requires --allow-hosted:
it sends pinned source/facts to OpenAI, queues reserves atomically, and saves create
intent before HTTP. Lost Create reply: resume by Find, never blind paid resend.
batch-collect polls once, downloads complete files privately, and books results once;
network failures are resumable, unknown/missing outcomes keep holds, terminal status
alone never refunds them. No automatic model retries or wait loop. Further explicit
shards may require multiple24h completion windows. The single cap covers all shards.
batch-apply makes local inferred notes with checked evidence/current premises and
idempotent RequestIDs; it has no global2min deadline and replays saved results.
batch-index separately rebuilds the mixed belief index using loopback only.
Output: metadata/counts/money JSON; REPORT.json plus streamed private NODES.jsonl
after apply. Source, model replies and secrets never appear in stdout/errors.
All run files contain private data: dir0700/files0600. Errors are nonzero; help
--help/-h succeeds before opening files, reading credentials or making requests.`

func executeBatch(ctx context.Context, phase, dir, data, parents, rp, price, capUSD, shard, embedding string, hosted bool, out io.Writer) error {
	if phase == "batch-prepare" {
		paths := []*string{&data, &parents, &rp, &price}
		for _, path := range paths {
			if *path == "" {
				return model.ErrInvalid
			}
			abs, err := filepath.Abs(*path)
			if err != nil {
				return err
			}
			*path = abs
		}
		capPico, err := money.ParseUSD(capUSD, false)
		if err != nil || capPico <= 0 {
			return model.ErrInvalid
		}
		p, err := prepareBatch(ctx, data, dir, parents, rp, price, capPico)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(p.estimate())
	}
	if (phase == "batch-submit" || phase == "batch-collect") && !hosted {
		return model.ErrDenied
	}
	p, err := loadBatchPlan(dir)
	if err != nil {
		return err
	}
	switch phase {
	case "batch-shard":
		s, err := p.prepareShard(ctx, dir, shard)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(s)
	case "batch-submit", "batch-collect":
		client, err := batchClient(p.RunnerFile, true)
		if err != nil {
			return err
		}
		var s gistShard
		if phase == "batch-submit" {
			s, err = p.submit(ctx, dir, shard, client)
		} else {
			s, err = p.collect(ctx, dir, shard, client)
		}
		// Metadata remains useful for an uncertain Create; a failure never implies
		// that no provider work exists or that its reservation was released.
		if e := json.NewEncoder(out).Encode(s); e != nil {
			return e
		}
		return err
	case "batch-apply":
		r, err := p.applyBatch(ctx, dir)
		if r.States != nil {
			if e := json.NewEncoder(out).Encode(r); e != nil {
				return e
			}
		}
		return err
	case "batch-status":
		r, err := p.status(dir)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(r)
	case "batch-index":
		if embedding == "" {
			return model.ErrInvalid
		}
		r, err := (plan{Data: p.Data}).index(ctx, embedding)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(r)
	default:
		return model.ErrInvalid
	}
}
