// Package pilot holds the typed design checkpoint of the LongMemEval pilot harness
// (PILOT-DESIGN.md): cells, row keys, completeness, the lme-pilot/1 manifest, the LME request
// wrapper identities and the Haiku judge records. It contains types and trivial validation
// only: no runtime, no model call, no file IO. It reuses and never changes the frozen E1 packages.
package pilot

import (
	"errors"
	"fmt"
	"sort"
)

// Representation is how a case's history reaches the answerer.
type Representation string

// The three representations. Raw has no extractor; A and B are the two E1 extraction formats.
const (
	Raw Representation = "raw"
	A   Representation = "A"
	B   Representation = "B"
)

// Pilot geometry (pinned; changing it needs a new manifest version).
const (
	PilotCases   = 50 // 44 answerable + 6 abstention, from longmemeval.SamplePlan
	CellCount    = 5  // raw + {A,B} x {Luna,Terra}
	MainReplicas = 1  // replicate r0 only; more replicates are a later, separately budgeted decision
)

// CellKey is the identity of one execution row. ExtractorProfile is empty exactly for Raw
// (a raw baseline never gets a fictitious extraction model).
type CellKey struct {
	Case             string         `json:"case"`
	Representation   Representation `json:"representation"`
	ExtractorProfile string         `json:"extractor_profile,omitempty"`
	Replicate        int            `json:"replicate"`
}

// String is the canonical, unambiguous text form used for sorting and error messages.
func (k CellKey) String() string {
	return fmt.Sprintf("%s|%s|%s|r%d", k.Case, k.Representation, k.ExtractorProfile, k.Replicate)
}

// Validate checks the representation/extractor coupling and trivial ranges.
func (k CellKey) Validate() error {
	if k.Case == "" {
		return errors.New("cell key: empty case")
	}
	if k.Replicate < 0 {
		return errors.New("cell key: negative replicate")
	}
	switch k.Representation {
	case Raw:
		if k.ExtractorProfile != "" {
			return errors.New("cell key: raw must not name an extractor profile")
		}
	case A, B:
		if k.ExtractorProfile == "" {
			return fmt.Errorf("cell key: representation %s needs an extractor profile", k.Representation)
		}
	default:
		return fmt.Errorf("cell key: unknown representation %q", k.Representation)
	}
	return nil
}

// Cell is one of the five comparison cells (a CellKey without case and replicate).
type Cell struct {
	Representation   Representation `json:"representation"`
	ExtractorProfile string         `json:"extractor_profile,omitempty"`
}

// Key returns the row key of this cell for a case and replicate.
func (c Cell) Key(caseID string, replicate int) CellKey {
	return CellKey{Case: caseID, Representation: c.Representation, ExtractorProfile: c.ExtractorProfile, Replicate: replicate}
}

// RowState is the explicit state of one expected row at a stage (answer or judgment).
// Nothing is ever dropped: a row that is not Ok stays in the report with its state.
type RowState string

// Row states. Missing is computed (expected but absent from the journal); the others are
// recorded by the executor. BudgetStopped is "never started because a stage budget stop
// fired"; it is never replaced by another question.
const (
	StateOk            RowState = "ok"
	StateFailed        RowState = "failed"
	StateUnknown       RowState = "unknown" // outcome unknown (e.g. crash mid-call); cost stays reserved
	StateUnrun         RowState = "unrun"   // scheduled, no terminal attempt
	StateBudgetStopped RowState = "budget_stopped"
	StateMissing       RowState = "missing" // expected key with no row at all
	// StateUnparsed is a judgment whose response stayed unparsable after all protocol attempts.
	// The row is present (not missing) and counts 0 in correct/all-scheduled; it is never "no".
	StateUnparsed RowState = "unparsed"
)

// Valid reports whether s is a known state.
func (s RowState) Valid() bool {
	switch s {
	case StateOk, StateFailed, StateUnknown, StateUnrun, StateBudgetStopped, StateMissing, StateUnparsed:
		return true
	}
	return false
}

// Row is the minimal view of a journal row needed for completeness.
type Row struct {
	Key   CellKey  `json:"key"`
	State RowState `json:"state"`
}

// ExpectedKeys enumerates the exact expected row set: every cell x every case x replicates
// 0..replicates-1, sorted by CellKey.String. Cases and cells must be non-empty and unique.
func ExpectedKeys(cases []string, cells []Cell, replicates int) ([]CellKey, error) {
	if len(cases) == 0 || len(cells) == 0 || replicates < 1 {
		return nil, errors.New("expected keys: need cases, cells and at least one replicate")
	}
	seenCase := map[string]bool{}
	for _, c := range cases {
		if c == "" || seenCase[c] {
			return nil, fmt.Errorf("expected keys: empty or duplicate case %q", c)
		}
		seenCase[c] = true
	}
	seenCell := map[Cell]bool{}
	var out []CellKey
	for _, c := range cells {
		if seenCell[c] {
			return nil, fmt.Errorf("expected keys: duplicate cell %s/%s", c.Representation, c.ExtractorProfile)
		}
		seenCell[c] = true
		for _, id := range cases {
			for r := 0; r < replicates; r++ {
				k := c.Key(id, r)
				if err := k.Validate(); err != nil {
					return nil, err
				}
				out = append(out, k)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

// Completeness is the result of checking observed rows against the exact expected set.
type Completeness struct {
	Expected int              `json:"expected"`
	ByState  map[RowState]int `json:"by_state"` // includes StateMissing for absent keys
	Missing  []CellKey        `json:"missing,omitempty"`
	Present  bool             `json:"all_present"` // no key missing (presence, independent of success)
	Complete bool             `json:"complete"`    // every expected key present AND ok
}

// CheckCompleteness compares rows with the expected key set. A duplicate key or a key outside
// the expected set (foreign case, wrong cell, extra replicate) is an error: the wrapper
// refuses the whole input. Absent keys are reported as StateMissing, not hidden.
// The same function is used for answers (before judging) and for judgments (before scoring).
func CheckCompleteness(expected []CellKey, rows []Row) (Completeness, error) {
	want := make(map[CellKey]bool, len(expected))
	for _, k := range expected {
		if want[k] {
			return Completeness{}, fmt.Errorf("duplicate expected key %s", k)
		}
		want[k] = true
	}
	seen := make(map[CellKey]RowState, len(rows))
	for _, r := range rows {
		if !want[r.Key] {
			return Completeness{}, fmt.Errorf("foreign row %s", r.Key)
		}
		if _, dup := seen[r.Key]; dup {
			return Completeness{}, fmt.Errorf("duplicate row %s", r.Key)
		}
		if !r.State.Valid() || r.State == StateMissing {
			return Completeness{}, fmt.Errorf("row %s has invalid state %q", r.Key, r.State)
		}
		seen[r.Key] = r.State
	}
	c := Completeness{Expected: len(expected), ByState: map[RowState]int{}}
	for _, k := range expected {
		st, ok := seen[k]
		if !ok {
			st = StateMissing
			c.Missing = append(c.Missing, k)
		}
		c.ByState[st]++
	}
	c.Present = len(c.Missing) == 0
	c.Complete = c.ByState[StateOk] == c.Expected
	return c, nil
}
