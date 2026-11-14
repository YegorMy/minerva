package report

import (
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/judge"
)

// Settle closes the allocation of every scope in the run.db (answer, and judge when it exists)
// under the run lease, then writes one settlement line per allocation to the aggregate ledger
// through the strict writer, bound to the sha of the report that body returns after the close.
// It is idempotent. After it, Run refuses new calls; late results can still be reconciled and
// unknown reserves stay held. A run in progress holds the lease: Settle then refuses.
func Settle(runDir, ledgerPath string, now time.Time, body func() ([]byte, error)) ([]rundb.SettleResult, error) {
	return SettleFunded(runDir, ledgerPath, "", now, body)
}

// SettleFunded is Settle for a run whose judge is funded from the Anthropic ledger. Each
// allocation is settled in the one ledger recorded in its scope: the G3 ledger for the answer
// scope, the recorded Anthropic ledger for an Anthropic-funded scope. anthropicLedger, when
// given, must equal the recorded path (else rundb.ErrFundingMismatch, nothing written);
// it never selects a ledger.
func SettleFunded(runDir, ledgerPath, anthropicLedger string, now time.Time, body func() ([]byte, error)) ([]rundb.SettleResult, error) {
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
	for _, js := range []string{judge.BudgetScope, judge.EvalScope, judge.ReferenceScope, judge.SyntheticScope} {
		if _, err := d.Run(js); err == nil {
			scopes = append(scopes, js)
		}
	}
	if anthropicLedger != "" { // a wrong ledger is refused before anything is closed
		for _, sc := range scopes {
			if row, err := d.Run(sc); err == nil && row.Funding.Source == rundb.FundingAnthropic && row.Funding.LedgerPath != anthropicLedger {
				return nil, rundb.ErrFundingMismatch
			}
		}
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
	// every funding is checked before the first line is written
	fundings := make([]rundb.ResolvedFunding, len(results))
	for i, r := range results {
		fundings[i] = rundb.ResolvedFunding{Source: rundb.FundingG3OpenAI, LedgerPath: ledgerPath}
		if r.Funding.IsAnthropic() {
			fundings[i] = r.Funding
			if anthropicLedger != "" && anthropicLedger != r.Funding.LedgerPath {
				return nil, rundb.ErrFundingMismatch
			}
		}
	}
	for i, r := range results {
		if err := rundb.SettleAllocation(r, fundings[i], sha, now); err != nil {
			return nil, err
		}
	}
	return results, nil
}
