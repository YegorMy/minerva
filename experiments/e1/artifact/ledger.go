package artifact

import (
	"errors"
	"fmt"
	"sort"
)

// Historical JSONL ledger constants and read-only replay. Runtime uses WorkDB.
const (
	LedgerSchema  = "e1-budget-ledger/1"
	LedgerReserve = "reserve"
	LedgerSettle  = "settle"
	LedgerRelease = "release"
	// Subscription rows: no USD, never part of the USD ceiling. money stays unknown.
	LedgerSubCall  = "subscription_call"
	LedgerSubUsage = "subscription_usage"

	BillingMetered      = "metered"
	BillingSubscription = "subscription"
	maxLedger           = 256 << 20
)

// ErrCeiling means settled + open + new would exceed the local ceiling.
var ErrCeiling = errors.New("e1 budget: ceiling would be exceeded")

// ErrBoundBreach is returned by Settle when the actual cost exceeded its reservation (the
// worst-case bound was wrong; the truth is still recorded) and by Reserve while any breach
// exists: admission stops until a human reviews the ledger, so the ceiling is never claimed
// to hold after its bounds failed.
var ErrBoundBreach = errors.New("e1 budget: a settled cost exceeded its reservation")

// ErrCallCap means the local subscription call cap is reached.
var ErrCallCap = errors.New("e1 budget: subscription call cap reached")

// LedgerEntry is one ledger line. settle and release copy the identity fields of the
// reservation they close; ceiling_usd is set on reserve rows only ("" otherwise).
type LedgerEntry struct {
	Schema        string  `json:"schema"`
	Type          string  `json:"type"`
	ReservationID string  `json:"reservation_id"`
	Stage         string  `json:"stage"`
	Provider      string  `json:"provider"`
	Model         string  `json:"model"`
	RunID         string  `json:"run_id"`
	AttemptID     string  `json:"attempt_id"`
	Billing       string  `json:"billing"`
	AmountUSD     *string `json:"amount_usd"` // null on subscription rows: money is unknown, not zero
	CeilingUSD    string  `json:"ceiling_usd"`
	// Subscription usage (subscription_usage rows only; null = unknown).
	InputTokens              *int64  `json:"input_tokens"`
	OutputTokens             *int64  `json:"output_tokens"`
	CLIReportedUSDEquivalent *string `json:"cli_reported_usd_equivalent"` // informational, never summed into USD totals
	At                       string  `json:"at"`
}

// ReservationID derives the id of an attempt's reservation.
func ReservationID(runID, attemptID string) (string, error) {
	return HashArray("e1-reservation/1", runID, attemptID)
}

// Totals is the replayed ledger. Open reservations include both in-flight attempts and
// attempts whose outcome stayed unknown: an unknown outcome keeps its reservation.
type Totals struct {
	Settled      Money
	Open         Money
	OpenCount    int
	SettledCount int
	BreachCount  int   // settles above their reservation
	BreachExcess Money // total excess over the reservations
	ByProvider   map[string]ProviderTotals
	ByStage      map[string]ProviderTotals
	// Subscription usage, reported separately from USD.
	Subscription      SubTotals
	SubscriptionStage map[string]SubTotals
	open              map[string]LedgerEntry
	ids               map[string]bool // every reservation/call id ever used
	subOpen           map[string]bool // subscription calls whose usage is still unknown
}

// SubTotals counts subscription calls; token and equivalent-USD subtotals cover only the
// calls that reported them, UnknownCalls counts the rest.
type SubTotals struct {
	Calls                     int
	InputTokens               int64
	OutputTokens              int64
	TokenUnknownCalls         int
	CLIEquivalentKnown        Money
	CLIEquivalentUnknownCalls int
}

// ProviderTotals are per-key subtotals.
type ProviderTotals struct{ Settled, Open Money }

// Committed is Settled + Open.
func (t Totals) Committed() (Money, error) { return t.Settled.Add(t.Open) }

// CheckCeiling is the pure admission rule: settled_known + open_reservations (including
// unknown-kept ones) + new <= ceiling.
func CheckCeiling(t Totals, newAmount, ceiling Money) error {
	c, err := t.Committed()
	if err == nil {
		c, err = c.Add(newAmount)
	}
	if err != nil {
		return err
	}
	if c > ceiling {
		return fmt.Errorf("%w: committed %s + new %s > ceiling %s USD", ErrCeiling, (c - newAmount).String(), newAmount, ceiling)
	}
	return nil
}

func replayLedger(lines [][]byte) (*Totals, error) {
	t := &Totals{ByProvider: map[string]ProviderTotals{}, ByStage: map[string]ProviderTotals{}, open: map[string]LedgerEntry{},
		SubscriptionStage: map[string]SubTotals{}, subOpen: map[string]bool{}}
	subEntries := map[string]LedgerEntry{}

	seen := map[string]bool{}
	t.ids = seen
	for _, ln := range lines {
		var e LedgerEntry
		if err := DecodeStrict(ln, &e); err != nil {
			return nil, err
		}
		if e.Schema != LedgerSchema || e.ReservationID == "" || e.Stage == "" || e.Provider == "" || e.Model == "" {
			return nil, formatErr("bad ledger row")
		}
		if e.Billing == BillingSubscription {
			if err := t.replaySub(e, seen, subEntries); err != nil {
				return nil, err
			}
			continue
		}
		var amt Money
		var err error
		if e.Billing != BillingMetered || e.AmountUSD == nil || e.InputTokens != nil || e.OutputTokens != nil || e.CLIReportedUSDEquivalent != nil {
			return nil, formatErr("bad metered ledger row")
		}
		if amt, err = ParseMoney(*e.AmountUSD); err != nil {
			return nil, formatErr("bad ledger row")
		}
		bump := func(open, settled Money) {
			for _, m := range []struct {
				mp  map[string]ProviderTotals
				key string
			}{{t.ByProvider, e.Provider}, {t.ByStage, e.Stage}} {
				v := m.mp[m.key]
				v.Open += open
				v.Settled += settled
				m.mp[m.key] = v
			}
		}
		switch e.Type {
		case LedgerReserve:
			if seen[e.ReservationID] {
				return nil, formatErr("duplicate reservation id")
			}
			seen[e.ReservationID] = true
			t.open[e.ReservationID] = e
			if t.Open, err = t.Open.Add(amt); err != nil {
				return nil, err
			}
			t.OpenCount++
			bump(amt, 0)
		case LedgerSettle, LedgerRelease:
			r, ok := t.open[e.ReservationID]
			if !ok {
				return nil, formatErr("%s of a missing or closed reservation", e.Type)
			}
			rAmt, _ := ParseMoney(*r.AmountUSD)
			delete(t.open, e.ReservationID)
			t.Open -= rAmt
			t.OpenCount--
			bump(-rAmt, 0)
			if e.Type == LedgerSettle {
				if t.Settled, err = t.Settled.Add(amt); err != nil {
					return nil, err
				}
				t.SettledCount++
				if amt > rAmt {
					t.BreachCount++
					t.BreachExcess += amt - rAmt
				}
				bump(0, amt)
			}
		default:
			return nil, formatErr("unknown ledger row type")
		}
	}
	return t, nil
}

func (t *Totals) replaySub(e LedgerEntry, seen map[string]bool, calls map[string]LedgerEntry) error {
	if e.AmountUSD != nil || e.CeilingUSD != "" {
		return formatErr("subscription row must not carry USD")
	}
	st := t.SubscriptionStage[e.Stage]
	switch e.Type {
	case LedgerSubCall:
		if seen[e.ReservationID] || e.InputTokens != nil || e.OutputTokens != nil || e.CLIReportedUSDEquivalent != nil {
			return formatErr("bad subscription call row")
		}
		seen[e.ReservationID] = true
		calls[e.ReservationID] = e
		t.subOpen[e.ReservationID] = true
		for _, s := range []*SubTotals{&t.Subscription, &st} {
			s.Calls++
			s.TokenUnknownCalls++
			s.CLIEquivalentUnknownCalls++
		}
	case LedgerSubUsage:
		c, ok := calls[e.ReservationID]
		if !ok || !t.subOpen[e.ReservationID] || c.Stage != e.Stage {
			return formatErr("subscription usage without an open call")
		}
		delete(t.subOpen, e.ReservationID)
		var eq Money
		if e.CLIReportedUSDEquivalent != nil {
			var err error
			if eq, err = ParseMoney(*e.CLIReportedUSDEquivalent); err != nil {
				return err
			}
		}
		for _, s := range []*SubTotals{&t.Subscription, &st} {
			if e.InputTokens != nil && e.OutputTokens != nil && *e.InputTokens >= 0 && *e.OutputTokens >= 0 {
				s.TokenUnknownCalls--
				s.InputTokens += *e.InputTokens
				s.OutputTokens += *e.OutputTokens
			}
			if e.CLIReportedUSDEquivalent != nil {
				s.CLIEquivalentUnknownCalls--
				s.CLIEquivalentKnown += eq
			}
		}
	default:
		return formatErr("bad subscription row type")
	}
	t.SubscriptionStage[e.Stage] = st
	return nil
}

// OpenReservations lists open reservation ids, sorted.
func (t Totals) OpenReservations() []string {
	ids := make([]string, 0, len(t.open))
	for id := range t.open {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// UsedID reports whether a reservation or subscription call id was ever recorded (open or closed).
func (t Totals) UsedID(id string) bool { return t.ids[id] }

// ReplayLedgerBytes replays complete ledger lines held in memory (a torn tail is ignored) and
// returns their totals without touching any file. It lets a caller verify a historical prefix.
func ReplayLedgerBytes(raw []byte) (Totals, error) {
	lines, _, err := SplitLines(raw)
	if err != nil {
		return Totals{}, err
	}
	t, err := replayLedger(lines)
	if err != nil {
		return Totals{}, err
	}
	return *t, nil
}
