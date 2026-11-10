package report

import (
	"time"

	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/experiments/g3/rundb"
)

// Settle closes the allocation of every scope in the run.db (answer, and judge when it exists)
// under the run lease, then writes one settlement line per allocation to the aggregate ledger
// through the strict writer, bound to the sha of the report that body returns after the close.
// It is idempotent. After it, Run refuses new calls; late results can still be reconciled and
// unknown reserves stay held. A run in progress holds the lease: Settle then refuses.
func Settle(runDir, ledgerPath string, now time.Time, body func() ([]byte, error)) ([]rundb.SettleResult, error) {
	if ledgerPath == "" {
		return nil, ident.Fail(ident.CodeBudget, "settlement needs the aggregate ledger")
	}
	plan, err := answer.LoadPlan(runDir)
	if err != nil {
		return nil, err
	}
	d, err := rundb.Open(runDir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	scopes := []string{plan.Budget.Scope}
	if _, err := d.Run(judge.BudgetScope); err == nil {
		scopes = append(scopes, judge.BudgetScope)
	}
	const owner = "g3-settle"
	if err := d.Lease(scopes[0], owner, 5*time.Minute, now); err != nil {
		return nil, err
	}
	defer d.Unlease(scopes[0], owner)
	var results []rundb.SettleResult
	for _, s := range scopes {
		r, err := d.Settle(s, now)
		if err != nil {
			return nil, err
		}
		results = append(results, r)
	}
	b, err := body()
	if err != nil {
		return nil, err
	}
	sha := string(ident.HashBytes(b))
	for _, r := range results {
		if err := rundb.SettleAllocation(r, rundb.ResolvedFunding{Source: rundb.FundingG3OpenAI, LedgerPath: ledgerPath}, sha, now); err != nil {
			return nil, err
		}
	}
	return results, nil
}
