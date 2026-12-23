package harness

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// ErrDuplicateCitation is a protocol error, not a semantic judgement. The evaluator
// must count it separately by arm/replicate while retaining the frozen denominator.
var ErrDuplicateCitation = fmt.Errorf("e1 harness: duplicate answer citation: %w", model.ErrInvalid)

const (
	AnswerVersion         = "e1-answer/1"
	MaxQuestionBytes      = 4096
	MaxAnswerBytes        = 16 << 10
	AnswerMaxOutputTokens = 16000
	MaxAnswerInputBytes   = 6*MaxQuestionBytes + MaxMemoryBytes + 64
)

//go:embed answer-instructions.txt
var answerInstructions string

//go:embed answer-schema.json
var answerSchema []byte

// AnswerProtocol exposes copies of the exact bytes to commit in the experiment freeze.
// These drafts become frozen only when the complete G2 manifest is agreed.
func AnswerProtocol() (instructions string, schema []byte) {
	return answerInstructions, bytes.Clone(answerSchema)
}

type answerInput struct {
	Question string          `json:"question"`
	Context  json.RawMessage `json:"context"`
}

// PreparedAnswer binds a request to the exact packed memory and its supplied references.
// Its private source allowlist prevents output validation against a different payload.
type PreparedAnswer struct {
	request             runner.Request
	sources             map[payloadRef]bool
	payloadSHA          string
	fingerprint         string
	snapshotSHA         string
	snapshotManifestSHA string
	contexts            map[string]bool
}

type AnswerOptions struct {
	TaskID, AttemptID, Question string
	Packed                      Packed
	Profile                     runner.Profile
	Current                     *Snapshot
	ContextIDs                  []string
}

// Request returns an owned copy suitable for one runner.Run attempt. It contains no arm,
// corpus family, gold, private provenance quote, or extraction-attempt metadata in the input.
// The orchestrator must reserve budget and durably record dispatch before calling Runner.
func (p *PreparedAnswer) Request() runner.Request {
	r := p.request
	r.Schema = bytes.Clone(r.Schema)
	return r
}

func (p *PreparedAnswer) PayloadSHA256() string { return p.payloadSHA }

// PrepareAnswer uses the same instructions, schema and limits for A/B/C. Model selection,
// timeout and durable attempt/budget handling belong to the frozen orchestrator. This
// function never dispatches a model request.
func PrepareAnswer(o AnswerOptions) (*PreparedAnswer, error) {
	taskID, attemptID, question, packed := o.TaskID, o.AttemptID, o.Question, o.Packed
	contexts, err := contextSet(o.ContextIDs)
	if err != nil || o.Current == nil {
		return nil, invalid()
	}
	for id := range contexts {
		if !o.Current.contexts[id] {
			return nil, ErrContextUnavailable
		}
	}
	if taskID == "" || attemptID == "" || strings.TrimSpace(question) == "" ||
		!utf8.ValidString(question) || len(question) > MaxQuestionBytes || len(packed.Payload) > MaxMemoryBytes ||
		artifact.SHA256Hex(packed.Payload) != packed.SHA256 {
		return nil, invalid()
	}
	var memory memoryPayload
	if err := artifact.DecodeStrict(packed.Payload, &memory); err != nil || memory.Memory == nil || len(memory.Memory) > MaxCandidates {
		return nil, invalid()
	}
	sources := map[payloadRef]bool{}
	for _, raw := range memory.Memory {
		// Decode the same allowlist emitted by Pack. Derived fields are optional for raw C;
		// arbitrary diagnostics, quotes and model/arm labels are never accepted in the input.
		var item derivedItem
		if err := artifact.DecodeKnown(raw, &item); err != nil || item.Text == "" || len(item.Sources) == 0 {
			return nil, invalid()
		}
		for _, ref := range item.Sources {
			if ref.span().ValidateShape() != nil {
				return nil, invalid()
			}
			sources[ref] = true
			_, valid := o.Current.spanInScope(ref.span(), contexts)
			if !valid {
				return nil, invalid()
			}
		}
	}
	input, err := compact(answerInput{question, packed.Payload})
	if err != nil {
		return nil, err
	}
	p := &PreparedAnswer{
		request: runner.Request{TaskID: taskID, AttemptID: attemptID, Instructions: answerInstructions,
			Input: string(input), Schema: bytes.Clone(answerSchema),
			Limits: runner.Limits{MaxInputBytes: MaxAnswerInputBytes,
				MaxOutputBytes: MaxAnswerBytes, MaxOutputTokens: AnswerMaxOutputTokens}},
		sources: sources, payloadSHA: packed.SHA256, snapshotSHA: o.Current.sourceSHA, contexts: contexts,
		snapshotManifestSHA: o.Current.manifestSHA,
	}
	p.fingerprint, err = runner.Fingerprint(p.request, o.Profile)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (r payloadRef) span() model.SpanRef {
	return model.SpanRef{EventID: r.EventID, Revision: r.Revision, PartIndex: r.PartIndex, Start: r.Start, End: r.End}
}

// Answer is the model-visible response envelope. A syntactically accepted answer still
// requires blinded semantic review; citation validity alone is not factual support.
type Answer struct {
	Answer    string          `json:"answer"`
	Abstained bool            `json:"abstained"`
	Citations []model.SpanRef `json:"citations"`
}

// Validate checks an OK Runner result against its prepared request, supplied refs and the
// current scoped source snapshot. Any failure remains an evaluation error, never a repaired
// answer or an automatic abstention. It does not infer semantic correctness.
func (p *PreparedAnswer) Validate(result runner.Result, current *Snapshot) (Answer, error) {
	var out Answer
	if current == nil || p == nil || result.Status != runner.StatusOK ||
		result.TaskID != p.request.TaskID || result.AttemptID != p.request.AttemptID ||
		result.Fingerprint != p.fingerprint || current.sourceSHA != p.snapshotSHA || current.manifestSHA != p.snapshotManifestSHA {
		return out, invalid()
	}
	for id := range p.contexts {
		if !current.contexts[id] {
			return out, invalid()
		}
	}
	schema, err := runner.CompileSchema(answerSchema)
	if err != nil {
		return out, err
	}
	raw, code, _ := schema.Validate(result.Payload, MaxAnswerBytes)
	if code != "" || json.Unmarshal(raw, &out) != nil {
		return Answer{}, invalid()
	}
	if out.Abstained {
		if out.Answer != "" || len(out.Citations) != 0 {
			return Answer{}, invalid()
		}
		return out, nil
	}
	if strings.TrimSpace(out.Answer) == "" || len(out.Citations) == 0 {
		return Answer{}, invalid()
	}
	seen := map[payloadRef]bool{}
	for _, ref := range out.Citations {
		k := payloadRef{ref.EventID, ref.Revision, ref.PartIndex, ref.Start, ref.End}
		if ref.ValidateShape() != nil || !p.sources[k] {
			return Answer{}, invalid()
		}
		if seen[k] {
			return Answer{}, ErrDuplicateCitation
		}
		seen[k] = true
		_, valid := current.spanInScope(ref, p.contexts)
		if !valid {
			return Answer{}, invalid()
		}
	}
	return out, nil
}
