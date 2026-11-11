package arm

// TerminalOutcome is the typed end of a parent logical task. All values stay in the
// scheduled denominator.
type TerminalOutcome string

// Terminal outcomes.
const (
	OutcomeFinal         TerminalOutcome = "final"
	OutcomeStepLimit     TerminalOutcome = "step_limit"
	OutcomeBudgetBlocked TerminalOutcome = "budget_blocked"
	OutcomeFailed        TerminalOutcome = "failed"
	OutcomeUnknown       TerminalOutcome = "unknown"
	OutcomeProtocolError TerminalOutcome = "protocol_error"
	OutcomeToolRefused   TerminalOutcome = "tool_refused"
	OutcomeDrift         TerminalOutcome = "drift"
)

// Valid reports whether o is a known outcome.
func (o TerminalOutcome) Valid() bool {
	switch o {
	case OutcomeFinal, OutcomeStepLimit, OutcomeBudgetBlocked, OutcomeFailed,
		OutcomeUnknown, OutcomeProtocolError, OutcomeToolRefused, OutcomeDrift:
		return true
	}
	return false
}

// ArmEmittable reports whether an arm may return o in a Stop. Effects-derived outcomes
// (budget, failure, unknown, drift, refusal) are executor-only; OutcomeFinal is
// produced by Final, not Stop.
func (o TerminalOutcome) ArmEmittable() bool {
	return o == OutcomeStepLimit || o == OutcomeProtocolError
}

// ToolCode is the typed status of a tool result.
type ToolCode string

// Tool result codes.
const (
	ToolOK          ToolCode = "ok"
	ToolNoHit       ToolCode = "no_hit"
	ToolTruncated   ToolCode = "truncated"
	ToolRefused     ToolCode = "refused"
	ToolRouteFailed ToolCode = "route_failed"
)

// Valid reports whether c is a known code.
func (c ToolCode) Valid() bool {
	switch c {
	case ToolOK, ToolNoHit, ToolTruncated, ToolRefused, ToolRouteFailed:
		return true
	}
	return false
}
