// Package pilotrun is the runtime of the LongMemEval pilot (PILOT-DESIGN.md): request wrapper,
// unit rendering and packing, durable model-call executor, retrieval, answers, the Haiku judge,
// scoring and the launcher. Every model call goes through the runner.Backend contract; nothing
// here reads credentials or the network by itself. The frozen E1 packages are reused, not edited.
package pilotrun

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"aluna/minerva/experiments/longmemeval"
	"aluna/minerva/experiments/longmemeval/pilot"
)

// FrameBlock is the one block prepended to the Input of every extraction and answer request:
// FramingBegin + the exact lme-framing/1 text + FramingEnd. Same bytes for both models and both
// stages.
func FrameBlock() string { return pilot.FramingBegin + longmemeval.FramingText + pilot.FramingEnd }

// WrapID is the extraction wrapper identity handed to extract.Options.WrapperID: the wrapper
// version plus the framing sha, so a changed framing text changes every run, task and request id.
func WrapID() string { return pilot.RequestWrapperID + "+" + longmemeval.FramingSHA256() }

// WrapInput prepends the framing block to a frozen E1 extraction wire input (pure function).
func WrapInput(wire []byte) []byte {
	b := FrameBlock()
	out := make([]byte, 0, len(b)+len(wire))
	return append(append(out, b...), wire...)
}

// NowBlock renders the question date as the answerer's "now": the original string and the
// normalized floating form. It is used only in answer requests.
func NowBlock(d longmemeval.SessionTime) string {
	return "<lme-now>\noriginal: " + d.Original + "\nnormalized: " + d.Normal + "\n</lme-now>\n"
}

type answerInput struct {
	Question string          `json:"question"`
	Context  json.RawMessage `json:"context"`
}

// AnswerInput builds the answer request input: framing block, now block, then the frozen E1
// shape {"question","context"} with the packed memory payload as context.
func AnswerInput(question string, date longmemeval.SessionTime, payload []byte) (string, error) {
	b, err := json.Marshal(answerInput{Question: question, Context: payload})
	if err != nil {
		return "", err
	}
	return FrameBlock() + NowBlock(date) + string(b), nil
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// ExtractIdentityOf builds the framed extraction identity of a request for the record trail.
func ExtractIdentityOf(base, profileID, profileSHA, finalFP, promptSHA, schemaSHA string, rep pilot.Representation) (pilot.ExtractIdentity, error) {
	x := pilot.ExtractIdentity{Stage: pilot.StageExtract, WrapperID: pilot.RequestWrapperID, FramingID: longmemeval.FramingID,
		FramingSHA256: longmemeval.FramingSHA256(), BaseRequestSHA256: base, ProfileID: profileID, ProfileSHA256: profileSHA,
		FinalRequestSHA: finalFP, PromptSHA256: promptSHA, SchemaSHA256: schemaSHA, Representation: string(rep)}
	if _, err := x.Hash(); err != nil {
		return x, fmt.Errorf("extract identity: %w", err)
	}
	return x, nil
}
