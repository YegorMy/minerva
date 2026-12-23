package answer

import (
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
)

// ProductionRequest is the largest request the harness may send for the profile.
func ProductionRequest(p runner.Profile) runner.Request {
	return runner.Request{TaskID: "production-limits", AttemptID: "production-limits", Instructions: instructions, Input: "x", Schema: SchemaBytes(),
		Limits: runner.Limits{MaxInputBytes: MaxInputBytes, MaxOutputBytes: MaxOutputBytes, MaxOutputTokens: MaxOutputTokens}}
}

func parseReserve(reserve []byte) (*pricetable.Table, error) {
	t, err := pricetable.Parse(reserve)
	if err != nil {
		return nil, ident.Fail(ident.CodeLedgerSchema, "answer reserve table")
	}
	return t, nil
}

// ReserveFor validates the AnswerReserve price-table/1 for the profile against the production
// limits and returns the per-call reserve. The entry must apply to a 64 KiB input plus
// framing and 16000 output tokens, and the fixed reserve may not be below the worst-case cost
// the table's own rates give for those limits (counting a byte as a token, an upper bound).
// It never returns 0 and never works around applicability.
func ReserveFor(reserve []byte, p runner.Profile) (int64, error) {
	t, err := parseReserve(reserve)
	if err != nil {
		return 0, err
	}
	req := ProductionRequest(p)
	req.Limits.MaxInputBytes = MaxInputBytes + FramingBytes
	pico, err := t.Reserve(p, req)
	if err != nil || pico <= 0 {
		return 0, ident.Fail(ident.CodeBudget, "answer reserve does not cover the production limits")
	}
	in, out, zero := int64(MaxInputBytes+FramingBytes), int64(MaxOutputTokens), int64(0)
	worst, ok := t.Cost(p, runner.Usage{InputTokens: &in, OutputTokens: &out, CacheReadTokens: &zero, CacheWriteTokens: &zero})
	if !ok {
		return 0, ident.Fail(ident.CodeBudget, "worst-case cost of the answer reserve cannot be computed")
	}
	if pico < worst {
		return 0, ident.Fail(ident.CodeBudget, "answer reserve is below the worst-case cost")
	}
	return pico, nil
}
