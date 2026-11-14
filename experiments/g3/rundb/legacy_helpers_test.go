package rundb_test

import (
	"time"

	"aluna/minerva/experiments/evalkit/rundb"
)

// sealAt seals a legacy (G3) allocation into the ledger at path with the given total.
func sealAt(path string, a rundb.Allocation, total int64, now time.Time) (string, error) {
	a.Funding = rundb.Funding{LedgerPath: path, TotalCapPico: total}
	return rundb.SealAllocation(a, now)
}

// settleAt settles a legacy (G3) allocation in the ledger at path.
func settleAt(path string, s rundb.SettleResult, reportSHA string, now time.Time) error {
	return rundb.SettleAllocation(s, rundb.ResolvedFunding{Source: rundb.FundingG3OpenAI, LedgerPath: path}, reportSHA, now)
}
