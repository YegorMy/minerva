package judge

import (
	"errors"

	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/question"
)

var errNotImplemented = errors.New("judge: not implemented")

func (j JudgeIdentity) ID() ident.SHA256                       { return "" }
func DefaultIdentity(profileBytes []byte) JudgeIdentity        { return JudgeIdentity{} }
func Instructions() string                                     { return "" }
func SchemaBytes() []byte                                      { return nil }
func RubricSetBytes() []byte                                   { return nil }
func InputTemplateBytes() []byte                               { return nil }
func RubricFor(category, answerability string) (string, error) { return "", errNotImplemented }
func RenderInput(p BlindPacket) (string, error)                { return "", errNotImplemented }
func SyntheticCases() ([]SyntheticCase, error)                 { return nil, errNotImplemented }
func (k HMACKey) Commitment() ident.SHA256                     { return "" }

func Parse(raw []byte) (verdict, explanation string, err *ParseError) {
	return "", "", &ParseError{"not implemented"}
}
func ParseFull(raw []byte) (Parsed, *ParseError) { return Parsed{}, &ParseError{"not implemented"} }

// JudgeTaskKey = HashArray("g3-judge-task/1", AnswerPlanID, AnswerTaskID, JudgeID, AnswerSHA).
func JudgeTaskKey(answerPlanID ident.SHA256, answerTaskID string, j ident.SHA256, answerSHA ident.SHA256) string {
	return ""
}

// BuildPlan builds the judge plan and the shuffled blind packets. Any mismatch between the
// question, gold, selected answer and answer plan is an error.
func BuildPlan(g GoldLookup, qs []question.Question, sel map[string]answer.SelectedAnswer, ap answer.AnswerPlan, id JudgeIdentity, key HMACKey) (JudgePlan, []BlindPacket, error) {
	return JudgePlan{}, nil, errNotImplemented
}

// SelectO2 seals the O2 sample into the plan (stratified by metadata, seeded, label-free).
func SelectO2(p JudgePlan, meta map[string]StratumMeta, pol O2Policy, key HMACKey) (JudgePlan, error) {
	return JudgePlan{}, errNotImplemented
}

// BuildO2 expands the sealed sample into O2 packets with the fixed gold support.
func BuildO2(p JudgePlan, g GoldLookup, packets []BlindPacket) ([]O2Packet, error) {
	return nil, errNotImplemented
}
