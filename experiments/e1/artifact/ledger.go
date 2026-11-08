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
	maxLedger     = 256 << 20
)

// ErrCeiling is returned by Reserve when settled + open + new would exceed the ceiling.
var ErrCeiling = errors.New("e1 budget: ceiling would be exceeded")

// LedgerEntry is one ledger line. settle and release copy the identity fields of the
// reservation they close; ceiling_usd is set on reserve rows only ("" otherwise).
type LedgerEntry struct {
	Schema        string `json:"schema"`
	Type          string `json:"type"`
	ReservationID string `json:"reservation_id"`
	Stage         string `json:"stage"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	RunID         string `json:"run_id"`
	AttemptID     string `json:"attempt_id"`
	AmountUSD     string `json:"amount_usd"`
	CeilingUSD    string `json:"ceiling_usd"`
	At            string `json:"at"`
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
	ByProvider   map[string]ProviderTotals
	ByStage      map[string]ProviderTotals
	open         map[string]LedgerEntry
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
	f, err := os.OpenFile(l.Path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o644)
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
	t := &Totals{ByProvider: map[string]ProviderTotals{}, ByStage: map[string]ProviderTotals{}, open: map[string]LedgerEntry{}}
	seen := map[string]bool{}
	for _, ln := range lines {
		var e LedgerEntry
		if err := DecodeStrict(ln, &e); err != nil {
			return nil, err
		}
		amt, err := ParseMoney(e.AmountUSD)
		if err != nil || e.Schema != LedgerSchema || e.ReservationID == "" || e.Stage == "" || e.Provider == "" || e.Model == "" {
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
			rAmt, _ := ParseMoney(r.AmountUSD)
			delete(t.open, e.ReservationID)
			t.Open -= rAmt
			t.OpenCount--
			bump(-rAmt, 0)
			if e.Type == LedgerSettle {
				if t.Settled, err = t.Settled.Add(amt); err != nil {
					return nil, err
				}
				t.SettledCount++
				bump(0, amt)
			}
		default:
			return nil, formatErr("unknown ledger row type")
		}
	}
	return t, nil
}

func (l *Ledger) write(f *os.File, e LedgerEntry) error {
	e.Schema, e.At = LedgerSchema, l.now()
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
		if _, dup := t.open[r.ReservationID]; dup {
			return formatErr("reservation id already open")
		}
		if err := CheckCeiling(*t, r.Amount, ceiling); err != nil {
			return err
		}
		return l.write(f, LedgerEntry{Type: LedgerReserve, ReservationID: r.ReservationID, Stage: r.Stage, Provider: r.Provider,
			Model: r.Model, RunID: r.RunID, AttemptID: r.AttemptID, AmountUSD: r.Amount.String(), CeilingUSD: ceiling.String()})
	})
}

func (l *Ledger) close(typ, id string, amount Money) error {
	return l.locked(func(f *os.File, t *Totals) error {
		r, ok := t.open[id]
		if !ok {
			return formatErr("no open reservation %s", id[:min(len(id), 12)])
		}
		e := r
		e.Type, e.CeilingUSD, e.AmountUSD = typ, "", amount.String()
		return l.write(f, e)
	})
}

// Settle replaces an open reservation by its actual known cost (it may exceed the
// reservation if the bound was wrong; the truth is recorded).
func (l *Ledger) Settle(reservationID string, actual Money) error {
	return l.close(LedgerSettle, reservationID, actual)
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
