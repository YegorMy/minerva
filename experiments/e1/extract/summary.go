package extract

import (
	"encoding/json"
	"strconv"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/runner"
)

// ProviderSummary is per-provider accounting. Known USD is a lower bound when UnknownCost > 0.
type ProviderSummary struct {
	Attempts          int    `json:"attempts"`
	KnownUSD          string `json:"known_usd"`
	UnknownCost       int    `json:"unknown_cost_attempts"`
	SubscriptionCalls int    `json:"subscription_calls"`
}

// Summary describes a run directory. It carries counts and hashes only, never record text.
type Summary struct {
	Budget              *artifact.WorkTotals       `json:"budget,omitempty"`
	RunID               string                     `json:"run_id"`
	ScheduledTasks      int                        `json:"scheduled_tasks"`
	AcceptedTasks       int                        `json:"accepted_tasks"`
	Attempts            int                        `json:"attempts_started"`
	Dangling            int                        `json:"dangling_attempts"`
	TornTail            bool                       `json:"torn_journal_tail"`
	ByStatus            map[string]int             `json:"by_status"`
	ByErrorCode         map[string]int             `json:"by_error_code"`
	ByErrorHTTPStatus   map[string]int             `json:"by_error_code_http_status"` // "code/status", status "none" when absent
	Admitted            int                        `json:"admitted"`
	RejectedByReason    map[string]int             `json:"rejected_by_reason"`
	Flagged             int                        `json:"flagged"`
	BundleErrors        int                        `json:"accepted_bundle_errors"`
	InputTokens         runner.Subtotal            `json:"input_tokens"`
	OutputTokens        runner.Subtotal            `json:"output_tokens"`
	CacheReadTokens     runner.Subtotal            `json:"cache_read_tokens"`
	ReasoningTokens     runner.Subtotal            `json:"reasoning_tokens"`
	Providers           map[string]ProviderSummary `json:"providers"`
	TotalKnownUSD       string                     `json:"total_known_usd"`
	AccountingErrors    int                        `json:"accounting_errors"`
	RetryBackoffs       int                        `json:"retry_backoffs"`
	NonRetryOverrides   int                        `json:"nonretryable_overrides"`
	TotalUnknownCostAtt int                        `json:"total_unknown_cost_attempts"`
}

// Summarize reads a run directory (read-only; a torn journal tail is reported, not repaired).
func Summarize(runDir string) (*Summary, error) {
	run, err := artifact.ReadRun(runDir)
	if err != nil {
		return nil, err
	}
	st, err := artifact.ReadJournal(runDir)
	if err != nil {
		return nil, err
	}
	s := &Summary{RunID: run.RunID, ByStatus: map[string]int{}, ByErrorCode: map[string]int{}, ByErrorHTTPStatus: map[string]int{},
		RejectedByReason: map[string]int{}, Providers: map[string]ProviderSummary{}, TornTail: st.Torn != nil}
	if run.FinancialProtocol == artifact.FinancialProtocol {
		s.Budget, err = artifact.ReadWorkTotals(runDir)
		if err != nil {
			return nil, err
		}
	}

	for _, e := range run.Schedule {
		s.ScheduledTasks += len(e.ReplicateIDs)
	}
	if raw, err := artifact.ReadInside(runDir, artifact.DiagName, 256<<20); err == nil {
		lines, _, _ := artifact.SplitLines(raw)
		for _, l := range lines {
			var h struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(l, &h) != nil {
				continue
			}
			switch h.Type {
			case "accounting_error":
				s.AccountingErrors++
			case "retry_backoff":
				s.RetryBackoffs++
			case "retry_nonretryable_override":
				s.NonRetryOverrides++
			}
		}
	}
	var agg runner.Aggregate
	total := artifact.Money(0)
	known := map[string]artifact.Money{}
	for _, id := range st.Order {
		t := st.Tasks[id]
		s.Attempts += len(t.Started)
		if t.Accepted != "" {
			s.AcceptedTasks++
		}
		for _, a := range t.Started {
			f, done := t.Finished[a.AttemptID]
			if !done {
				s.Dangling++
				continue
			}
			s.ByStatus[string(f.Status)]++
			if f.ErrorCode != "" {
				s.ByErrorCode[f.ErrorCode]++
				hs := "none"
				if f.HTTPStatus != nil {
					hs = strconv.Itoa(*f.HTTPStatus)
				}
				s.ByErrorHTTPStatus[f.ErrorCode+"/"+hs]++
			}
			_ = agg.Add(f.RunnerUsage)
			p := s.Providers[f.Provider]
			p.Attempts++
			switch {
			case f.Cost.UnknownReason != nil && *f.Cost.UnknownReason == "subscription_billing":
				p.SubscriptionCalls++
			default:
				if m, ok := f.Cost.Known(); ok {
					known[f.Provider] += m
					total += m
				} else {
					p.UnknownCost++
					s.TotalUnknownCostAtt++
				}
			}
			s.Providers[f.Provider] = p
			if f.Status == runner.StatusOK {
				s.Admitted += f.Result.Admitted
				s.Flagged += f.Result.Flagged
				for _, r := range f.Result.Rejected {
					s.RejectedByReason[r.ReasonCode]++
				}
				if t.Accepted == f.AttemptID {
					if _, err := artifact.LoadAttemptBundle(runDir, a, f); err != nil {
						s.BundleErrors++
					}
				}
			}
		}
	}
	for k, p := range s.Providers {
		p.KnownUSD = known[k].String()
		s.Providers[k] = p
	}
	s.TotalKnownUSD = total.String()
	s.InputTokens, s.OutputTokens, s.CacheReadTokens, s.ReasoningTokens = agg.InputTokens, agg.OutputTokens, agg.CacheReadTokens, agg.ReasoningTokens
	return s, nil
}
