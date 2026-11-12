package devrun

import (
	"errors"
	"math"

	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
)

type StageEstimate struct {
	Calls           int    `json:"calls"`
	EstimatedUSD    string `json:"estimated_usd"`
	ReserveUpperUSD string `json:"reserve_upper_usd"`
	CapUSD          string `json:"cap_usd"`
}

type Estimate struct {
	ParentPlanID                                                 string `json:",omitempty"`
	InheritedLMEUSD                                              string `json:",omitempty"`
	InheritedJudgeUSD                                            string `json:",omitempty"`
	PlanID                                                       string `json:"plan_id"`
	Cases, ContextBytes                                          int
	Assumptions                                                  string                   `json:"assumptions"`
	Stages                                                       map[string]StageEstimate `json:"stages"`
	LMERemainingUSD, AnthropicRemainingUSD                       string
	P2CaseCapsUSD                                                []string `json:"p2_case_caps_usd"`
	P2CaseWindows                                                []int    `json:"p2_case_windows"`
	EvalCases, EvalCells, EvalAnswerCallsPerCase                 int
	EvalLMEEstimateUSD, EvalJudgeEstimateUSD                     string
	EvalAffordableCases                                          int
	DevLMEEstimateUSD, DevJudgeEstimateUSD, RequiredLMECreditUSD string
	EvalAffordableAfterDevEstimate                               int
}

func estimatedCost(t *pricetable.Table, p runner.Profile, input, output int) (int64, error) {
	in, out, zero := int64(input), int64(output), int64(0)
	v, ok := t.Cost(p, runner.Usage{InputTokens: &in, OutputTokens: &out, CacheReadTokens: &zero, CacheWriteTokens: &zero, CacheWrite1hTokens: &zero})
	if !ok {
		return 0, errors.New("LME dev: price table cannot estimate this profile")
	}
	return v, nil
}

func (p *Plan) judgeLimits() runner.Limits {
	return runner.Limits{MaxInputBytes: 131072, MaxOutputBytes: 32768, MaxOutputTokens: p.judgeProfile.MaxOutputTokens}
}

// Estimate uses no-model wire counts and explicit token heuristics, not measured usage.
// Reserves use the price tables' actual admission bounds, including Anthropic's hard bound.
func (p *Plan) Estimate() (Estimate, error) {
	if p.parent != nil {
		return p.estimateFollowup()
	}
	e := Estimate{PlanID: string(p.ID), Cases: len(p.cases), ContextBytes: ContextBytes, Stages: map[string]StageEstimate{}, Assumptions: "heuristic, not a measured sample: 4 UTF-8 bytes/token; no cache discount; output tokens P2=2000, answer=512, judge=256; static=1 attempt; judge reserve includes 3 protocol attempts; eval agents each up to 6 decisions (14 answer calls/case total); excludes dev spend and local index compute", EvalCases: p.Config.EvalN, EvalCells: 4, EvalAnswerCallsPerCase: 14}
	lmeSpent, err := rundb.CommittedPico(p.Config.LMELedger)
	if err != nil {
		return e, err
	}
	judgeSpent, err := rundb.CommittedPico(p.Config.AnthropicLedger)
	if err != nil {
		return e, err
	}
	lmeLeft, judgeLeft := max(int64(0), p.lmeTotal-lmeSpent), max(int64(0), rundb.AnthropicTotalCapPico-judgeSpent)
	e.LMERemainingUSD, e.AnthropicRemainingUSD = rundb.USD(lmeLeft), rundb.USD(judgeLeft)
	p2Reserve, err := p.price.Reserve(p.profile, runner.Request{Limits: p2Limits})
	if err != nil {
		return e, err
	}
	answerReserve, err := p.price.Reserve(p.profile, runner.Request{Limits: answerLimits})
	if err != nil {
		return e, err
	}
	judgeReserve, err := p.judgePrice.AnthropicReserve(p.judgeProfile, runner.Request{Limits: p.judgeLimits()})
	if err != nil {
		return e, err
	}
	var windows, wireBytes int
	for _, c := range p.cases {
		windows += c.Windows
		wireBytes += c.WireBytes
		e.P2CaseCapsUSD = append(e.P2CaseCapsUSD, rundb.USD(c.P2Cap))
		e.P2CaseWindows = append(e.P2CaseWindows, c.Windows)
	}
	p2One, err := estimatedCost(p.price, p.profile, (wireBytes/windows+len(p.template.Instructions)+len(p.template.Schema)+4096+3)/4, 2000)
	if err != nil {
		return e, err
	}
	answerOne, err := estimatedCost(p.price, p.profile, (ContextBytes+8192)/4, 512)
	if err != nil {
		return e, err
	}
	judgeOne, err := estimatedCost(p.judgePrice, p.judgeProfile, 2048, 256)
	if err != nil {
		return e, err
	}
	for _, s := range []struct {
		name               string
		calls              int
		cost, reserve, cap int64
	}{{"p2", windows, p2One, p2Reserve, p.p2Cap}, {"raw", len(p.cases), answerOne, answerReserve, p.rawCap}, {"c20_evraw", len(p.cases), answerOne, answerReserve, p.hybridCap}, {"judge", 2 * len(p.cases), judgeOne, 3 * judgeReserve, p.judgeCap}} {
		if s.reserve > math.MaxInt64/int64(s.calls) {
			return e, errors.New("LME dev: estimate overflow")
		}
		e.Stages[s.name] = StageEstimate{s.calls, rundb.USD(int64(s.calls) * s.cost), rundb.USD(int64(s.calls) * s.reserve), rundb.USD(s.cap)}
	}
	lmePerCase := (int64(windows)*p2One+int64(len(p.cases))-1)/int64(len(p.cases)) + 14*answerOne
	judgePerCase := 4 * judgeOne
	devLME := int64(windows)*p2One + 2*int64(len(p.cases))*answerOne
	devJudge := 2 * int64(len(p.cases)) * judgeOne
	e.DevLMEEstimateUSD, e.DevJudgeEstimateUSD = rundb.USD(devLME), rundb.USD(devJudge)
	e.RequiredLMECreditUSD = rundb.USD(devLME + int64(e.EvalCases)*lmePerCase)
	e.EvalLMEEstimateUSD, e.EvalJudgeEstimateUSD = rundb.USD(int64(e.EvalCases)*lmePerCase), rundb.USD(int64(e.EvalCases)*judgePerCase)
	if lmePerCase > 0 && judgePerCase > 0 {
		e.EvalAffordableCases = min(e.EvalCases, int(lmeLeft/lmePerCase), int(judgeLeft/judgePerCase))
		e.EvalAffordableAfterDevEstimate = min(e.EvalCases, int(max(int64(0), lmeLeft-devLME)/lmePerCase), int(max(int64(0), judgeLeft-devJudge)/judgePerCase))
	}
	return e, nil
}
