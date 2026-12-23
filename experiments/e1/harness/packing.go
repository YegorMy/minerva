// Package harness contains offline E1 experiment primitives. It neither authorizes
// model calls nor treats derived memory as canonical evidence.
package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
)

const (
	PayloadVersion = "e1-memory-payload/1"
	MaxMemoryBytes = 8192
	MaxCandidates  = 50
)

// Metadata is the allowlisted derived-record metadata. Quotes, storage identities,
// attempt diagnostics, model names and arm labels have no place in this type.
type Metadata struct {
	Basis       string
	RecordKind  string
	Subject     string
	Attribution string
	Scope       string
	ValidFrom   *string
	ValidTo     *string
	Flags       []string
}

// Unit is a whole admitted record, or a canonical raw chunk when Derived is nil.
// ID is used only for ordering/diagnostics. Text is the sole embedding/rerank input.
// Before packing, the caller must validate EVERY source against the active snapshot;
// an unavailable source removes the entire unit, never just the offending ref.
type Unit struct {
	ID      string
	Text    string
	Sources []model.SpanRef
	Derived *Metadata
}

// payloadRef deliberately omits diagnostic PartSHA256 and carries no quote text.
type payloadRef struct {
	EventID   string `json:"event_id"`
	Revision  int64  `json:"revision"`
	PartIndex int    `json:"part_index"`
	Start     int    `json:"utf8_start"`
	End       int    `json:"utf8_end"`
}

type derivedItem struct {
	Text        string       `json:"text"`
	Basis       string       `json:"basis"`
	RecordKind  string       `json:"record_kind"`
	Subject     string       `json:"subject"`
	Attribution string       `json:"attribution"`
	Scope       string       `json:"scope"`
	ValidFrom   *string      `json:"valid_from"`
	ValidTo     *string      `json:"valid_to"`
	Sources     []payloadRef `json:"sources"`
	Flags       []string     `json:"flags,omitempty"`
}

type rawItem struct {
	Text    string       `json:"text"`
	Sources []payloadRef `json:"sources"`
}

type memoryPayload struct {
	Memory []json.RawMessage `json:"memory"`
}

// Packed includes the exact model-visible bytes. All identifiers below are private
// diagnostics, separate from Payload. Bytes count the entire JSON container.
type Packed struct {
	Payload            []byte
	SHA256             string
	RankedIDs          []string
	IncludedIDs        []string
	OversizedIDs       []string
	BudgetDroppedIDs   []string
	CandidateTextBytes int
	PackedTextBytes    int
}

func invalid() error { return fmt.Errorf("e1 harness: invalid input: %w", model.ErrInvalid) }

func compact(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, invalid()
	}
	return bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), nil
}

func item(u Unit) ([]byte, error) {
	if u.ID == "" || u.Text == "" || !utf8.ValidString(u.ID) || !utf8.ValidString(u.Text) || len(u.Sources) == 0 {
		return nil, invalid()
	}
	refs := make([]payloadRef, len(u.Sources))
	for i, r := range u.Sources {
		if r.ValidateShape() != nil || !utf8.ValidString(r.EventID) {
			return nil, invalid()
		}
		refs[i] = payloadRef{r.EventID, r.Revision, r.PartIndex, r.Start, r.End}
	}
	if u.Derived == nil {
		return compact(rawItem{u.Text, refs})
	}
	m := u.Derived
	for _, s := range []string{m.Basis, m.RecordKind, m.Subject, m.Attribution, m.Scope} {
		if !utf8.ValidString(s) {
			return nil, invalid()
		}
	}
	for _, p := range []*string{m.ValidFrom, m.ValidTo} {
		if p != nil && !utf8.ValidString(*p) {
			return nil, invalid()
		}
	}
	for _, flag := range m.Flags {
		if flag != "inference_source_count_violation" {
			return nil, invalid()
		}
	}
	return compact(derivedItem{u.Text, m.Basis, m.RecordKind, m.Subject,
		m.Attribution, m.Scope, m.ValidFrom, m.ValidTo, refs, m.Flags})
}

// Pack sorts all (at most 50) reranked units by descending finite score and ID
// ascending on ties. It skips units that do not fit and continues, without splitting,
// truncation, a five-hit cutoff, or refill. budget bounds the FULL serialized payload.
// Admission/schema/source-liveness checks belong to the artifact reader, not Pack.
func Pack(units []Unit, scores []float64, budget int) (Packed, error) {
	var out Packed
	empty, _ := compact(memoryPayload{[]json.RawMessage{}})
	if len(units) > MaxCandidates || budget < len(empty) || budget > MaxMemoryBytes {
		return out, invalid()
	}
	keys := make([]string, len(units))
	items := make([]json.RawMessage, len(units))
	for i, u := range units {
		keys[i] = u.ID
		var err error
		items[i], err = item(u)
		if err != nil {
			return Packed{}, err
		}
		out.CandidateTextBytes += len(u.Text)
	}
	order, err := rerank.Order(scores, keys)
	if err != nil {
		return Packed{}, invalid()
	}
	payload := memoryPayload{[]json.RawMessage{}}
	out.Payload = empty
	for _, i := range order {
		out.RankedIDs = append(out.RankedIDs, keys[i])
		if len(empty)+len(items[i]) > budget {
			out.OversizedIDs = append(out.OversizedIDs, keys[i])
			continue
		}
		trial := memoryPayload{append(payload.Memory, items[i])}
		raw, err := compact(trial)
		if err != nil {
			return Packed{}, err
		}
		if len(raw) > budget {
			out.BudgetDroppedIDs = append(out.BudgetDroppedIDs, keys[i])
			continue
		}
		payload, out.Payload = trial, raw
		out.IncludedIDs = append(out.IncludedIDs, keys[i])
		out.PackedTextBytes += len(units[i].Text)
	}
	sum := sha256.Sum256(out.Payload)
	out.SHA256 = hex.EncodeToString(sum[:])
	return out, nil
}
