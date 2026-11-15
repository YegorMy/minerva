package ownergists

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/model"
	"aluna/minerva/runner"
)

const pilotCap int64 = 100_000_000_000 // $0.10 diagnostic allocation, separate from the fresh B build.

// preparePilot selects at most twenty failed groups, alternating window counts.
// It reads only the parent plan and run DB, never allocates or contacts a model.
func preparePilot(ctx context.Context, parentDir, runDir, data string) (plan, error) {
	p, err := loadPlan(parentDir)
	if err != nil {
		return p, err
	}
	if p.RetryOf != "" || filepath.Base(data) != "store-b" {
		return p, model.ErrInvalid
	}
	target, err := filepath.EvalSymlinks(data)
	if err != nil {
		return p, err
	}
	original, err := filepath.EvalSymlinks(p.Data)
	if err != nil {
		return p, err
	}
	if target == original {
		return p, model.ErrDenied
	}
	if info, e := os.Stat(target); e != nil || !info.IsDir() {
		return p, model.ErrInvalid
	}
	p.Data = target
	db, err := sql.Open("sqlite", "file:"+filepath.Join(parentDir, "run.db")+"?mode=ro")
	if err != nil {
		return p, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT t.task_id FROM task t JOIN attempt a ON a.task_id=t.task_id WHERE t.budget_scope=? AND t.state='protocol_error' AND (a.error_code='invalid_gist_support' OR a.error_code LIKE 'gist_%')`, p.scope())
	if err != nil {
		return p, err
	}
	failed := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return p, err
		}
		failed[id] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return p, err
	}
	buckets := [3][]group{}
	for i, g := range p.Groups {
		g.Order = i + 1
		if failed[g.ID] {
			n := len(g.Works)
			if n < 1 || n > 3 {
				return p, model.ErrInvalid
			}
			buckets[n-1] = append(buckets[n-1], g)
		}
	}
	selected := []group{}
	for i := 0; len(selected) < 20; i++ {
		added := false
		for _, groups := range buckets {
			if i < len(groups) && len(selected) < 20 {
				selected = append(selected, groups[i])
				added = true
			}
		}
		if !added {
			break
		}
	}
	if len(selected) == 0 || len(failed) < len(selected) {
		return p, model.ErrInvalid
	}
	p.RetryOf, p.ParentInvalid, p.CapPico = p.ID, len(failed), pilotCap
	p.ID = ident.SHA256("")
	for i := range selected {
		selected[i].Prompt, selected[i].Resolver = instructions, quoteResolverVersion
		if len(selected[i].Input)+len(instructions)+len(schema)+4096 > limits.MaxInputBytes {
			return p, model.ErrInvalid
		}
		selected[i].Fingerprint, err = runner.Fingerprint(selected[i].request(), p.Profile)
		if err != nil {
			return p, err
		}
	}
	p.Groups = selected
	p.Windows, p.Singletons, p.FactsOmitted, p.WireBytes, p.EstimatedPico = 0, 0, 0, 0, 0
	prices, err := readPrices(p.PriceFile)
	if err != nil {
		return p, err
	}
	for _, g := range p.Groups {
		p.Windows += len(g.Works)
		if len(g.Works) == 1 {
			p.Singletons++
		}
		p.FactsOmitted += g.FactsOmitted
		p.WireBytes += len(g.Input)
		in, out, zero := int64((len(g.Input)+len(instructions)+len(schema)+4096+3)/4), int64(2000), int64(0)
		cost, ok := prices.Cost(p.Profile, runner.Usage{InputTokens: &in, OutputTokens: &out, CacheReadTokens: &zero, CacheWriteTokens: &zero, CacheWrite1hTokens: &zero})
		if !ok {
			return p, model.ErrInvalid
		}
		p.EstimatedPico += cost
	}
	return savePlan(p, runDir)
}
