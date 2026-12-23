package answer

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/runner"
)

//go:embed instructions.txt
var instructions string

//go:embed schema.json
var schemaBytes []byte

// Instructions is the copied answer instruction text (identity: InstructionsSHA).
func Instructions() string { return instructions }

// SchemaBytes is the copied g3-answer/1 JSON schema (identity: SchemaSHA).
func SchemaBytes() []byte { return append([]byte(nil), schemaBytes...) }

func InstructionsSHA() ident.SHA256    { return ident.HashBytes([]byte(instructions)) }
func SchemaSHA() ident.SHA256          { return ident.HashBytes(schemaBytes) }
func RendererVersionSHA() ident.SHA256 { return ident.HashBytes([]byte(RendererVersion)) }

// CellName is the task-id spelling of a cell: raw, memory-terra, hybrid-luna.
func CellName(k store.CellKey) string {
	if k.Arm == store.ArmRaw {
		return "raw"
	}
	return string(k.Arm) + "-" + string(k.Extractor)
}

// TaskIDFor is the task id of a cell name and an opaque question id.
func TaskIDFor(cellName, qid string) string { return cellName + "/" + qid }

// ProtocolError is a C1 violation; it is never a semantic "no".
type ProtocolError struct{ Reason string }

func (e *ProtocolError) Error() string    { return "protocol_error: " + e.Reason }
func (e *ProtocolError) Code() ident.Code { return ident.CodeProtocol }

func protocol(reason string) *ProtocolError { return &ProtocolError{Reason: reason} }

// Validate applies C1: an abstention carries nothing; an answer is non-empty and cites at
// least one, at most 32, unique ids from the items actually packed (never a dropped, foreign,
// duplicate or invented id).
func Validate(o Output, pc retrieve.PackedContext) *ProtocolError {
	if !utf8.ValidString(o.Answer) || utf8.RuneCountInString(o.Answer) > MaxAnswerRunes {
		return protocol("answer length")
	}
	if o.Abstained {
		if o.Answer != "" || len(o.Citations) > 0 {
			return protocol("abstention with content")
		}
		return nil
	}
	if strings.TrimSpace(o.Answer) == "" {
		return protocol("empty answer")
	}
	if len(o.Citations) == 0 {
		return protocol("no citation")
	}
	if len(o.Citations) > MaxCitations {
		return protocol("too many citations")
	}
	packed := make(map[string]bool, len(pc.Included))
	for _, id := range pc.Included {
		packed[string(id)] = true
	}
	seen := map[string]bool{}
	for _, c := range o.Citations {
		switch {
		case seen[c]:
			return protocol("duplicate citation")
		case !packed[c]:
			return protocol("citation is not a packed item")
		}
		seen[c] = true
	}
	return nil
}

// ParseOutput strictly decodes a g3-answer/1 payload: one object, exactly the three fields.
func ParseOutput(payload []byte) (Output, *ProtocolError) {
	if len(payload) == 0 || len(payload) > MaxOutputBytes {
		return Output{}, protocol("output size")
	}
	if runner.ValidateStrictJSON(payload, 8) != nil {
		return Output{}, protocol("not strict json")
	}
	var raw struct {
		Answer    *string   `json:"answer"`
		Abstained *bool     `json:"abstained"`
		Citations *[]string `json:"citations"`
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if dec.Decode(&raw) != nil || raw.Answer == nil || raw.Abstained == nil || raw.Citations == nil {
		return Output{}, protocol("envelope shape")
	}
	return Output{Answer: *raw.Answer, Abstained: *raw.Abstained, Citations: append([]string{}, *raw.Citations...)}, nil
}

// normalized is the canonical envelope bytes (citations never null).
func (o Output) normalized() []byte {
	if o.Citations == nil {
		o.Citations = []string{}
	}
	b, _ := json.Marshal(o)
	return b
}

// AnswerSHA is the sha of the normalized envelope; the judge binds to it.
func (o Output) AnswerSHA() ident.SHA256 { return ident.HashBytes(o.normalized()) }

// RenderInput builds the model input: the question and the exact packed context payload.
func RenderInput(query string, payload []byte) (string, error) {
	if query == "" || len(query) > MaxQueryBytes || !utf8.ValidString(query) {
		return "", ident.Fail(ident.CodeOversize, "query")
	}
	if !json.Valid(payload) {
		return "", ident.Fail(ident.CodeStrictJSON, "context payload")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		Question string          `json:"question"`
		Context  json.RawMessage `json:"context"`
	}{query, payload}); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// fullInputBytes is the harness check Runner.MaxInputBytes cannot make: input plus effective
// instructions and schema framing.
func fullInputBytes(input string) int {
	return len(input) + len(instructions) + len(schemaBytes) + FramingBytes
}
