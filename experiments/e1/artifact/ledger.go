package artifact

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"syscall"
	"time"
)

// Ledger constants.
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

// ErrCeiling is returned by Reserve when settled + open + new would exceed the ceiling.
var ErrCeiling = errors.New("e1 budget: ceiling would be exceeded")

// ErrBoundBreach is returned by Settle when the actual cost exceeded its reservation (the
// worst-case bound was wrong; the truth is still recorded) and by Reserve while any breach
// exists: admission stops until a human reviews the ledger, so the ceiling is never claimed
// to hold after its bounds failed.
var ErrBoundBreach = errors.New("e1 budget: a settled cost exceeded its reservation")

// ErrCallCap is returned by StartSubscriptionCall when the stage's call cap is reached.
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

// Reservation is the request to hold budget before dispatch.
type Reservation struct {
	ReservationID string
	Stage         string
	Provider      string
	Model         string
	RunID         string
	AttemptID     string
	Amount        Money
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

// Ledger is a shared append-only JSONL budget ledger. Every operation opens the file, takes
// an exclusive flock, replays, appends one fsynced line and releases, so concurrent
// goroutines and processes cannot overspend.
type Ledger struct {
	Path string
	Now  func() time.Time // default time.Now
}

// OpenLedger returns a handle; the file is created on first use.
func OpenLedger(path string) *Ledger { return &Ledger{Path: path} }

func (l *Ledger) now() string {
	n := time.Now
	if l.Now != nil {
		n = l.Now
	}
	return n().UTC().Format(time.RFC3339)
}

func (l *Ledger) locked(fn func(f *os.File, t *Totals) error) error {
	f, err := os.OpenFile(l.Path, os.O_RDWR|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, FileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	raw, err := io.ReadAll(io.NewSectionReader(f, 0, maxLedger))
	if err != nil {
		return err
	}
	lines, torn, err := SplitLines(raw)
	if err != nil {
		return err
	}
	if len(torn) > 0 {
		// A torn tail was never acknowledged (dispatch only follows a completed Reserve),
		// so dropping it is safe; a lost settle just leaves its reservation open.
		if err := f.Truncate(int64(len(raw) - len(torn))); err != nil {
			return err
		}
	}
	t, err := replayLedger(lines)
	if err != nil {
		return err
	}
	return fn(f, t)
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

func (l *Ledger) write(f *os.File, e LedgerEntry) error {
	e.Schema, e.At = LedgerSchema, l.now()
	if e.Billing == "" {
		e.Billing = BillingMetered
	}
	line, err := JSONLine(e)
	if err != nil {
		return err
	}
	if _, err := f.Write(line); err != nil {
		return err
	}
	return f.Sync()
}

// Reserve atomically checks the ceiling against the whole shared ledger and appends the
// reserve row. It returns ErrCeiling (wrapped) when the new amount does not fit.
func (l *Ledger) Reserve(r Reservation, ceiling Money) error {
	if r.ReservationID == "" || r.Stage == "" || r.Provider == "" || r.Model == "" || r.Amount < 0 {
		return formatErr("bad reservation")
	}
	return l.locked(func(f *os.File, t *Totals) error {
		if t.ids[r.ReservationID] {
			return formatErr("reservation id already used")
		}
		if t.BreachCount > 0 {
			return ErrBoundBreach
		}
		if err := CheckCeiling(*t, r.Amount, ceiling); err != nil {
			return err
		}
		return l.write(f, LedgerEntry{Type: LedgerReserve, ReservationID: r.ReservationID, Stage: r.Stage, Provider: r.Provider,
			Model: r.Model, RunID: r.RunID, AttemptID: r.AttemptID, AmountUSD: strp(r.Amount.String()), CeilingUSD: ceiling.String()})
	})
}

// ReserveStage is Reserve with an additional per-stage cap, checked atomically under the same
// lock: settled + open of r.Stage (unknown outcomes keep their reservation) + new <= stageCap,
// and the global ceiling as in Reserve. A refusal wraps ErrCeiling. Opt-in for callers that
// split one ledger into capped stages; Reserve itself is unchanged.
func (l *Ledger) ReserveStage(r Reservation, ceiling, stageCap Money) error {
	if r.ReservationID == "" || r.Stage == "" || r.Provider == "" || r.Model == "" || r.Amount < 0 || stageCap <= 0 {
		return formatErr("bad reservation")
	}
	return l.locked(func(f *os.File, t *Totals) error {
		if t.ids[r.ReservationID] {
			return formatErr("reservation id already used")
		}
		if t.BreachCount > 0 {
			return ErrBoundBreach
		}
		if err := CheckCeiling(*t, r.Amount, ceiling); err != nil {
			return err
		}
		st := t.ByStage[r.Stage]
		used, err := st.Settled.Add(st.Open)
		if err == nil {
			used, err = used.Add(r.Amount)
		}
		if err != nil {
			return err
		}
		if used > stageCap {
			return fmt.Errorf("%w: stage %s committed %s + new %s > cap %s USD", ErrCeiling, r.Stage, (used - r.Amount).String(), r.Amount, stageCap)
		}
		return l.write(f, LedgerEntry{Type: LedgerReserve, ReservationID: r.ReservationID, Stage: r.Stage, Provider: r.Provider,
			Model: r.Model, RunID: r.RunID, AttemptID: r.AttemptID, AmountUSD: strp(r.Amount.String()), CeilingUSD: ceiling.String()})
	})
}

func strp(s string) *string { return &s }

// StartSubscriptionCall records one subscription-billed call before dispatch. It reserves no
// USD and is outside the USD ceiling. maxCallsPerStage > 0 caps the number of calls recorded
// for the stage (ErrCallCap when reached).
func (l *Ledger) StartSubscriptionCall(r Reservation, maxCallsPerStage int) error {
	if r.ReservationID == "" || r.Stage == "" || r.Provider == "" || r.Model == "" {
		return formatErr("bad subscription call")
	}
	return l.locked(func(f *os.File, t *Totals) error {
		if t.ids[r.ReservationID] {
			return formatErr("reservation id already used")
		}
		if t.SubscriptionStage[r.Stage].Calls >= maxCallsPerStage && maxCallsPerStage > 0 {
			return fmt.Errorf("%w: stage %s", ErrCallCap, r.Stage)
		}
		return l.write(f, LedgerEntry{Type: LedgerSubCall, Billing: BillingSubscription, ReservationID: r.ReservationID, Stage: r.Stage,
			Provider: r.Provider, Model: r.Model, RunID: r.RunID, AttemptID: r.AttemptID})
	})
}

// SubscriptionUsage is what is known after a subscription call; nil means unknown.
type SubscriptionUsage struct {
	InputTokens, OutputTokens *int64
	CLIEquivalentUSD          *Money // informational API-equivalent estimate reported by the CLI
}

// FinishSubscriptionCall records the (partly unknown) usage of a started call, once.
func (l *Ledger) FinishSubscriptionCall(reservationID string, u SubscriptionUsage) error {
	return l.locked(func(f *os.File, t *Totals) error {
		if !t.subOpen[reservationID] {
			return formatErr("no open subscription call")
		}
		c, err := t.subCall(f, reservationID)
		if err != nil {
			return err
		}
		c.Type, c.InputTokens, c.OutputTokens = LedgerSubUsage, u.InputTokens, u.OutputTokens
		if u.CLIEquivalentUSD != nil {
			c.CLIReportedUSDEquivalent = strp(u.CLIEquivalentUSD.String())
		}
		return l.write(f, c)
	})
}

// subCall finds the call row for an id (re-reading the file under the lock).
func (t *Totals) subCall(f *os.File, id string) (LedgerEntry, error) {
	raw, err := io.ReadAll(io.NewSectionReader(f, 0, maxLedger))
	if err != nil {
		return LedgerEntry{}, err
	}
	lines, _, _ := SplitLines(raw)
	for _, ln := range lines {
		var e LedgerEntry
		if DecodeStrict(ln, &e) == nil && e.Type == LedgerSubCall && e.ReservationID == id {
			return e, nil
		}
	}
	return LedgerEntry{}, formatErr("subscription call not found")
}

func (l *Ledger) close(typ, id string, amount Money) error {
	return l.locked(func(f *os.File, t *Totals) error {
		r, ok := t.open[id]
		if !ok {
			return formatErr("no open reservation %s", id[:min(len(id), 12)])
		}
		e := r
		e.Type, e.CeilingUSD, e.AmountUSD = typ, "", strp(amount.String())
		return l.write(f, e)
	})
}

// Settle replaces an open reservation by its actual known cost. If it exceeds the
// reservation the truth is recorded and ErrBoundBreach is returned; later Reserve calls fail.
func (l *Ledger) Settle(reservationID string, actual Money) error {
	var breach bool
	err := l.locked(func(f *os.File, t *Totals) error {
		r, ok := t.open[reservationID]
		if !ok {
			return formatErr("no open reservation")
		}
		if reserved, err := ParseMoney(*r.AmountUSD); err == nil && actual > reserved {
			breach = true
		}
		e := r
		e.Type, e.CeilingUSD, e.AmountUSD = LedgerSettle, "", strp(actual.String())
		return l.write(f, e)
	})
	if err == nil && breach {
		return ErrBoundBreach
	}
	return err
}

// Release drops an open reservation after a confirmed zero spend (no provider request was
// made). Unknown outcomes must not be released.
func (l *Ledger) Release(reservationID string) error { return l.close(LedgerRelease, reservationID, 0) }

// Totals replays the ledger (under the lock, so it is consistent).
func (l *Ledger) Totals() (Totals, error) {
	var out Totals
	err := l.locked(func(_ *os.File, t *Totals) error { out = *t; return nil })
	return out, err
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
