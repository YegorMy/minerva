package report

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
)

// A standalone synthetic run is a run directory that holds the synthetic scope of a real judge
// and no answer plan (judge synthetic creates it). It has its own small report and an explicit
// settlement; nothing here needs an answer plan or touches the G3 ledger.

// IsStandaloneSynthetic says whether runDir really is a standalone synthetic run: the answer plan
// is absent (as absence, not as any other error) and the run.db holds the synthetic scope and no
// other scope. A run.db with other scopes whose plan is missing is a damaged mixed run: it is not
// routed here, so the ordinary report refuses it instead of hiding those scopes.
func IsStandaloneSynthetic(runDir string) bool {
	_, ok := standaloneScope(runDir)
	return ok
}

// syntheticScopes are the known synthetic scopes: the legacy round and the temporal-v3 round. A
// consistency test runs the real judge synthetic path for each round against this list.
var syntheticScopes = []string{judge.SyntheticScope, "g3-cal-judge-synth-r2"}

func isSyntheticScope(s string) bool {
	for _, k := range syntheticScopes {
		if s == k {
			return true
		}
	}
	return false
}

// standaloneScope is the one known synthetic scope of a standalone synthetic run directory.
func standaloneScope(runDir string) (string, bool) {
	if _, err := os.Lstat(filepath.Join(runDir, "PLAN.json")); !errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return "", false
	}
	defer d.Close()
	scopes, err := d.Scopes()
	if err != nil || len(scopes) != 1 || !isSyntheticScope(scopes[0]) {
		return "", false
	}
	return scopes[0], true
}

// requireOnlySynthetic returns the one synthetic scope of the run.db; two synthetic scopes or any
// foreign scope is an error, never a synthetic report.
func requireOnlySynthetic(d *rundb.DB) (string, error) {
	scopes, err := d.Scopes()
	if err != nil {
		return "", err
	}
	if len(scopes) != 1 || !isSyntheticScope(scopes[0]) {
		return "", ident.Fail(ident.CodeScopeMismatch, "the run.db holds scopes besides the one synthetic scope")
	}
	return scopes[0], nil
}

// SyntheticReport is the budget state of a standalone synthetic run.
type SyntheticReport struct {
	Scopes      []ScopeAccount     `json:"scopes"`
	Attribution *rundb.Attribution `json:"attribution,omitempty"`
}

// LoadSyntheticReport reads the synthetic scope; read-only, no model, key or network.
func LoadSyntheticReport(runDir string) (SyntheticReport, error) {
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return SyntheticReport{}, err
	}
	defer d.Close()
	scope, err := requireOnlySynthetic(d)
	if err != nil {
		return SyntheticReport{}, err
	}
	sa, err := scopeAccount(d, scope)
	if err != nil {
		return SyntheticReport{}, err
	}
	at, err := attributionOf([]ScopeAccount{sa})
	return SyntheticReport{Scopes: []ScopeAccount{sa}, Attribution: at}, err
}

// SettleSynthetic closes the allocation of the synthetic scope under the run lease and writes one
// settlement line to the Anthropic ledger recorded in the scope, bound to the sha of the report
// body returns after the close. It is idempotent and never automatic: an amendment may still
// need the allocation. anthropicLedger, when given, must equal the recorded path (else
// rundb.ErrFundingMismatch, nothing closed). Unknown reserves stay held.
func SettleSynthetic(runDir, anthropicLedger string, now time.Time, body func() ([]byte, error)) (rundb.SettleResult, error) {
	d, err := rundb.Open(runDir)
	if err != nil {
		return rundb.SettleResult{}, err
	}
	defer d.Close()
	scope, err := requireOnlySynthetic(d)
	if err != nil {
		return rundb.SettleResult{}, err
	}
	row, err := d.Run(scope)
	if err != nil {
		return rundb.SettleResult{}, ident.Fail(ident.CodeUsage, "no synthetic scope in this run directory")
	}
	if row.Funding.Source != rundb.FundingAnthropic {
		return rundb.SettleResult{}, ident.Fail(ident.CodeBudget, "the synthetic scope is not funded from the anthropic ledger")
	}
	if anthropicLedger != "" && anthropicLedger != row.Funding.LedgerPath {
		return rundb.SettleResult{}, rundb.ErrFundingMismatch
	}
	const owner = "g3-settle"
	if err := d.Lease(scope, owner, 5*time.Minute, now); err != nil {
		return rundb.SettleResult{}, err
	}
	defer d.Unlease(scope, owner)
	r, err := d.Settle(scope, now)
	if err != nil {
		return rundb.SettleResult{}, err
	}
	b, err := body()
	if err != nil {
		return rundb.SettleResult{}, err
	}
	return r, rundb.SettleAllocation(r, r.Funding, string(ident.HashBytes(b)), now)
}
