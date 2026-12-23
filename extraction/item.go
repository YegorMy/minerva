// Package extraction holds the pure, storage-free parts of belief extraction (RFC-014 P2.0):
// the model output contract, schema, validation, quote resolution, time normalization,
// mapping to belief writes, and replacement planning. It imports model and runner only.
package extraction

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// OutputSchemaVersion is the enum value of schema_version.
const OutputSchemaVersion = "extraction-output/1"

// Limits of the output contract. The schema counts runes; the byte limits protect Belief.
const (
	MaxItems          = 40
	MaxLocalIDRunes   = 16
	MaxStatementRunes = 1200
	MaxStatementBytes = 4800
	MaxLangRunes      = 16
	MaxScopeNoteRunes = 200
	MaxEvidenceItems  = 8
	MaxAliasRunes     = 160
	MaxQuoteRunes     = 200
	MaxQuoteBytes     = 800
	MaxOffsetDays     = 3660
	dateLen           = len("2006-01-02")
)

// ExtractionOutput is the whole model answer for one window.
type ExtractionOutput struct {
	SchemaVersion string           `json:"schema_version"`
	Items         []ExtractionItem `json:"items"`
}

// ExtractionItem is one belief the model proposes. The model never sets IDs, status, author,
// request ids, valid_until, confidence, entity ids or time precision.
type ExtractionItem struct {
	LocalID        string         `json:"local_id"`
	Statement      string         `json:"statement"`
	Lang           *string        `json:"lang"`
	Basis          string         `json:"basis"`
	RecordKind     string         `json:"record_kind"`
	Actor          string         `json:"actor"`
	Scope          ItemScope      `json:"scope"`
	OccurredAt     ItemTime       `json:"occurred_at"`
	ValidFrom      ItemTime       `json:"valid_from"`
	Evidence       []ItemEvidence `json:"evidence"`
	SupersedesHint *string        `json:"supersedes_hint"`
}

// ItemScope is global or unknown; entity ids are never emitted by the model.
type ItemScope struct {
	Kind string  `json:"kind"` // global|unknown
	Note *string `json:"note"`
}

// ItemTime is a flat time statement; valid combinations are checked by the validator.
type ItemTime struct {
	Kind       string  `json:"kind"` // unknown|message_time|stated_date|anchor_offset_days
	Anchor     *string `json:"anchor"`
	Date       *string `json:"date"`
	OffsetDays *int64  `json:"offset_days"`
}

// ItemEvidence is an alias of a window slice and an exact quote from it.
type ItemEvidence struct {
	Alias string `json:"alias"`
	Quote string `json:"quote"`
}

// Time kinds.
const (
	TimeUnknown          = "unknown"
	TimeMessage          = "message_time"
	TimeStatedDate       = "stated_date"
	TimeAnchorOffsetDays = "anchor_offset_days"
)

var (
	bases       = []string{string(model.BasisReported), string(model.BasisObserved), string(model.BasisInferred)}
	recordKinds = []string{model.RecordFact, model.RecordPreference, model.RecordDecision, model.RecordInstruction, model.RecordCommitment,
		model.RecordPlan, model.RecordEvent, model.RecordAdvice, model.RecordNote}
	actors     = []string{"user", "assistant", "other"}
	scopeKinds = []string{"global", "unknown"}
	timeKinds  = []string{TimeUnknown, TimeMessage, TimeStatedDate, TimeAnchorOffsetDays}
)

func in(s string, set []string) bool {
	for _, v := range set {
		if v == s {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// schema

func strT(minL, maxL int) map[string]any {
	m := map[string]any{"type": "string", "maxLength": maxL}
	if minL > 0 {
		m["minLength"] = minL
	}
	return m
}

func nullable(t string, minL, maxL int) map[string]any {
	m := map[string]any{"type": []any{t, "null"}}
	if maxL > 0 {
		m["maxLength"] = maxL
	}
	if minL > 0 {
		m["minLength"] = minL
	}
	return m
}

func enum(vals []string) map[string]any {
	a := make([]any, len(vals))
	for i, v := range vals {
		a[i] = v
	}
	return map[string]any{"type": "string", "enum": a}
}

func object(props map[string]any, order ...string) map[string]any {
	req := make([]any, len(order))
	for i, k := range order {
		req[i] = k
	}
	return map[string]any{"type": "object", "properties": props, "required": req, "additionalProperties": false}
}

func timeSchema() map[string]any {
	return object(map[string]any{
		"kind":        enum(timeKinds),
		"anchor":      nullable("string", 1, MaxAliasRunes),
		"date":        nullable("string", dateLen, dateLen),
		"offset_days": map[string]any{"type": []any{"integer", "null"}},
	}, "kind", "anchor", "date", "offset_days")
}

// OutputSchema is the strict JSON schema of ExtractionOutput in the runner subset: type,
// properties, required, additionalProperties:false, items, enum, minItems/maxItems,
// minLength/maxLength. Every field is required; unions are flat objects or ["T","null"].
// Rules the subset cannot express (unique ids, |offset_days| <= 3660, combinations) live in
// ExtractionOutput.Validate.
func OutputSchema() []byte {
	item := object(map[string]any{
		"local_id":    strT(1, MaxLocalIDRunes),
		"statement":   strT(1, MaxStatementRunes),
		"lang":        nullable("string", 0, MaxLangRunes),
		"basis":       enum(bases),
		"record_kind": enum(recordKinds),
		"actor":       enum(actors),
		"scope": object(map[string]any{
			"kind": enum(scopeKinds),
			"note": nullable("string", 1, MaxScopeNoteRunes),
		}, "kind", "note"),
		"occurred_at": timeSchema(),
		"valid_from":  timeSchema(),
		"evidence": map[string]any{"type": "array", "minItems": 1, "maxItems": MaxEvidenceItems,
			"items": object(map[string]any{"alias": strT(1, MaxAliasRunes), "quote": strT(1, MaxQuoteRunes)}, "alias", "quote")},
		"supersedes_hint": nullable("string", 1, MaxLocalIDRunes),
	}, "local_id", "statement", "lang", "basis", "record_kind", "actor", "scope", "occurred_at", "valid_from", "evidence", "supersedes_hint")
	root := object(map[string]any{
		"schema_version": map[string]any{"type": "string", "enum": []any{OutputSchemaVersion}},
		"items":          map[string]any{"type": "array", "maxItems": MaxItems, "items": item},
	}, "schema_version", "items")
	b, err := json.Marshal(root) // map keys are sorted: deterministic
	if err != nil {
		panic("extraction: schema: " + err.Error())
	}
	return b
}

// CompileOutputSchema compiles OutputSchema with the runner.
func CompileOutputSchema() (*runner.Schema, error) { return runner.CompileSchema(OutputSchema()) }

// OutputError is a failure that makes the whole output unusable (zero writes for the window).
type OutputError struct {
	Reason model.ReasonCode // schema_invalid
	Cause  model.ReasonCode // more specific code, e.g. item_duplicate_id; may be empty
	Detail string
}

func (e *OutputError) Error() string {
	if e.Cause != "" {
		return fmt.Sprintf("extraction output: %s (%s): %s", e.Reason, e.Cause, e.Detail)
	}
	return fmt.Sprintf("extraction output: %s: %s", e.Reason, e.Detail)
}

// Unwrap lets errors.Is(err, model.ErrInvalid) hold.
func (e *OutputError) Unwrap() error { return model.ErrInvalid }

func schemaInvalid(cause model.ReasonCode, format string, a ...any) *OutputError {
	return &OutputError{Reason: model.ReasonSchemaInvalid, Cause: cause, Detail: fmt.Sprintf(format, a...)}
}

// DecodeOutput decodes a schema-valid payload strictly (unknown fields are an error).
func DecodeOutput(payload []byte) (ExtractionOutput, error) {
	var out ExtractionOutput
	d := json.NewDecoder(bytes.NewReader(payload))
	d.DisallowUnknownFields()
	if err := d.Decode(&out); err != nil {
		return ExtractionOutput{}, schemaInvalid("", "cannot decode")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return ExtractionOutput{}, schemaInvalid("", "trailing data")
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// validation

// ItemVerdict is the outcome for one item. Item is the (possibly time-downgraded) copy to map.
type ItemVerdict struct {
	Index    int
	LocalID  string
	Item     ExtractionItem
	Rejected bool
	Reason   model.ReasonCode   // set when Rejected
	Cause    model.ReasonCode   // for evidence_unresolved: the first unresolved quote's code
	Notes    []model.ReasonCode // accepted with a caveat: time_anchor_unknown, time_zone_unknown
}

func (v *ItemVerdict) reject(r model.ReasonCode) {
	if !v.Rejected {
		v.Rejected, v.Reason = true, r
	}
}

// ValidatedOutput is the per-item result of Validate.
type ValidatedOutput struct {
	Verdicts []ItemVerdict
}

// Accepted counts items that are not rejected.
func (v ValidatedOutput) Accepted() int {
	n := 0
	for _, x := range v.Verdicts {
		if !x.Rejected {
			n++
		}
	}
	return n
}

// Validate applies RFC-014 §1 to an output for one window without touching storage. A returned
// *OutputError means: write nothing for the window (schema_invalid). Otherwise every item has
// a verdict; rejected items are coverage, not failure. Quote resolution happens later (MapOutput).
func (o ExtractionOutput) Validate(w model.WindowRef) (ValidatedOutput, error) {
	if o.SchemaVersion != OutputSchemaVersion {
		return ValidatedOutput{}, schemaInvalid("", "schema_version %q", o.SchemaVersion)
	}
	if len(o.Items) > MaxItems {
		return ValidatedOutput{}, schemaInvalid("", "more than %d items", MaxItems)
	}
	slices := make(map[string]model.WindowSlice, len(w.Slices))
	for _, s := range w.Slices {
		slices[s.Alias] = s
	}
	ids := make(map[string]int, len(o.Items))
	for i, it := range o.Items {
		if n := utf8.RuneCountInString(it.LocalID); n < 1 || n > MaxLocalIDRunes || !utf8.ValidString(it.LocalID) {
			return ValidatedOutput{}, schemaInvalid("", "item %d: local_id must be 1..%d runes", i, MaxLocalIDRunes)
		}
		if _, dup := ids[it.LocalID]; dup {
			return ValidatedOutput{}, schemaInvalid(model.ReasonItemDuplicateID, "item %d: duplicate local_id", i)
		}
		ids[it.LocalID] = i
		if err := checkEnums(i, it); err != nil {
			return ValidatedOutput{}, err
		}
	}
	vs := make([]ItemVerdict, len(o.Items))
	for i, it := range o.Items {
		v := ItemVerdict{Index: i, LocalID: it.LocalID, Item: it}
		if n := utf8.RuneCountInString(it.Statement); n < 1 || n > MaxStatementRunes {
			return ValidatedOutput{}, schemaInvalid("", "item %d: statement must be 1..%d runes", i, MaxStatementRunes)
		}
		if len(it.Statement) > MaxStatementBytes || !utf8.ValidString(it.Statement) {
			v.reject(model.ReasonStatementInvalid)
		}
		if it.Lang != nil && utf8.RuneCountInString(*it.Lang) > MaxLangRunes {
			return ValidatedOutput{}, schemaInvalid("", "item %d: lang over %d runes", i, MaxLangRunes)
		}
		if it.Scope.Note != nil {
			if n := utf8.RuneCountInString(*it.Scope.Note); n < 1 || n > MaxScopeNoteRunes {
				return ValidatedOutput{}, schemaInvalid("", "item %d: scope note must be 1..%d runes", i, MaxScopeNoteRunes)
			}
			if !utf8.ValidString(*it.Scope.Note) || it.Scope.Kind == "global" {
				v.reject(model.ReasonScopeInvalid) // a global scope carries no note; invalid UTF-8 is unusable
			}
		}
		if n := len(it.Evidence); n < 1 || n > MaxEvidenceItems {
			return ValidatedOutput{}, schemaInvalid("", "item %d: evidence must have 1..%d entries", i, MaxEvidenceItems)
		}
		for j, e := range it.Evidence {
			if n := utf8.RuneCountInString(e.Alias); n < 1 || n > MaxAliasRunes {
				return ValidatedOutput{}, schemaInvalid("", "item %d evidence %d: alias must be 1..%d runes", i, j, MaxAliasRunes)
			}
			if n := utf8.RuneCountInString(e.Quote); n < 1 || n > MaxQuoteRunes {
				return ValidatedOutput{}, schemaInvalid("", "item %d evidence %d: quote must be 1..%d runes", i, j, MaxQuoteRunes)
			}
			if len(e.Quote) > MaxQuoteBytes || !utf8.ValidString(e.Quote) {
				v.reject(model.ReasonEvidenceUnresolved)
				v.Cause = model.ReasonQuoteNotFound
			}
		}
		for _, f := range []struct {
			field string
			t     *ItemTime
		}{{"occurred_at", &v.Item.OccurredAt}, {"valid_from", &v.Item.ValidFrom}} {
			res, err := NormalizeTime(f.field, *f.t, w)
			if err != nil {
				v.reject(model.ReasonTimeInvalid)
				continue
			}
			v.Notes = append(v.Notes, res.Notes...)
			if len(res.Notes) > 0 {
				*f.t = ItemTime{Kind: TimeUnknown} // downgraded: the anchor is unknown, the item stays
			}
		}
		if it.Actor == "user" || it.Actor == "assistant" {
			for _, e := range it.Evidence {
				if s, ok := slices[e.Alias]; ok && s.Role != it.Actor {
					v.reject(model.ReasonActorRoleMismatch)
					break
				}
			}
		}
		if h := it.SupersedesHint; h != nil {
			if n := utf8.RuneCountInString(*h); n < 1 || n > MaxLocalIDRunes {
				return ValidatedOutput{}, schemaInvalid("", "item %d: supersedes_hint must be 1..%d runes", i, MaxLocalIDRunes)
			}
			j, known := ids[*h]
			switch {
			case !known:
				v.reject(model.ReasonSupersedesUnknownID)
			case j >= i:
				v.reject(model.ReasonSupersedesForwardRef)
			}
		}
		vs[i] = v
	}
	out := ValidatedOutput{Verdicts: vs}
	out.propagateSupersedes(o.Items)
	return out, nil
}

// propagateSupersedes rejects an item whose predecessor was rejected. Items are in output
// order and a predecessor is always earlier, so one pass cascades correctly.
func (v *ValidatedOutput) propagateSupersedes(items []ExtractionItem) {
	idx := make(map[string]int, len(items))
	for i, it := range items {
		idx[it.LocalID] = i
	}
	for i := range v.Verdicts {
		h := items[i].SupersedesHint
		if h == nil || v.Verdicts[i].Rejected {
			continue
		}
		if j, ok := idx[*h]; ok && j < i && v.Verdicts[j].Rejected {
			v.Verdicts[i].reject(model.ReasonSupersedesPredecessorRejected)
		}
	}
}

func checkEnums(i int, it ExtractionItem) *OutputError {
	bad := func(field, val string) *OutputError {
		return schemaInvalid("", "item %d: unknown %s %q", i, field, val)
	}
	switch {
	case !in(it.Basis, bases):
		return bad("basis", it.Basis)
	case !in(it.RecordKind, recordKinds):
		return bad("record_kind", it.RecordKind)
	case !in(it.Actor, actors):
		return bad("actor", it.Actor)
	case !in(it.Scope.Kind, scopeKinds):
		return bad("scope kind", it.Scope.Kind)
	case !in(it.OccurredAt.Kind, timeKinds):
		return bad("occurred_at kind", it.OccurredAt.Kind)
	case !in(it.ValidFrom.Kind, timeKinds):
		return bad("valid_from kind", it.ValidFrom.Kind)
	}
	return nil
}

// checkTimeShape enforces the allowed field combinations of an ItemTime.
func checkTimeShape(t ItemTime) error {
	switch t.Kind {
	case TimeUnknown:
		if t.Anchor != nil || t.Date != nil || t.OffsetDays != nil {
			return fmt.Errorf("unknown time carries fields")
		}
	case TimeMessage:
		if t.Anchor == nil || t.Date != nil || t.OffsetDays != nil {
			return fmt.Errorf("message_time needs only an anchor")
		}
	case TimeStatedDate:
		if t.Date == nil || t.Anchor != nil || t.OffsetDays != nil {
			return fmt.Errorf("stated_date needs only a date")
		}
		if _, err := parseDate(*t.Date); err != nil {
			return err
		}
	case TimeAnchorOffsetDays:
		if t.Anchor == nil || t.OffsetDays == nil || t.Date != nil {
			return fmt.Errorf("anchor_offset_days needs an anchor and an offset")
		}
		if *t.OffsetDays > MaxOffsetDays || *t.OffsetDays < -MaxOffsetDays {
			return fmt.Errorf("offset over %d days", MaxOffsetDays)
		}
	default:
		return fmt.Errorf("unknown time kind")
	}
	return nil
}

func parseDate(s string) (time.Time, error) {
	if len(s) != dateLen || strings.ContainsAny(s, " \t") {
		return time.Time{}, fmt.Errorf("date must be YYYY-MM-DD")
	}
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("date must be YYYY-MM-DD")
	}
	return d, nil
}

// QuoteRules is the evidence-quote instruction appended to a P2 prompt (quote-resolver/2).
// Using it changes the prompt hash, so the config ID.
const QuoteRules = `Evidence quotes: copy a short, contiguous passage from one message, verbatim, keeping all of its original markup (asterisks, backticks, brackets, list marks) and punctuation. Never use ellipses, never join separate passages, never paraphrase or translate.`
