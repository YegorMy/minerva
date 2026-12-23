// Package armadapter lets the generic static arm (evalkit/arm) ask the model exactly what the
// G3 answer stage asks: same instructions, schema, input template, limits and C1 check.
package armadapter

import (
	"encoding/json"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
)

// Limits are the runner limits of a G3 answer request (armdb.Config.Limits).
var Limits = answer.RequestFor("", "").Limits

// payload is the packed G3 payload; a no_hit pack (nil) is G3's empty context.
func payload(packed []byte) ([]byte, error) {
	if packed != nil {
		return packed, nil
	}
	pc, err := retrieve.Pack(retrieve.DefaultH1(), retrieve.Candidates{})
	return pc.Payload, err
}

// Render builds the G3 answer request from the question and the pack tool result.
func Render(packed []byte, in arm.CaseInput) (arm.ModelRequest, error) {
	body, err := payload(packed)
	if err != nil {
		return arm.ModelRequest{}, err
	}
	input, err := answer.RenderInput(in.Question, body)
	if err != nil {
		return arm.ModelRequest{}, err
	}
	r := answer.RequestFor("", input)
	return arm.ModelRequest{Instructions: r.Instructions, Input: r.Input, Schema: r.Schema}, nil
}

// Parse applies the G3 C1 check; the accepted payload is the Final answer unchanged.
func Parse(accepted, packed []byte) (arm.Final, error) {
	out, perr := answer.ParseOutput(accepted)
	if perr != nil {
		return arm.Final{}, perr
	}
	body, err := payload(packed)
	if err != nil {
		return arm.Final{}, err
	}
	var container struct {
		Items []retrieve.WireItem `json:"items"`
	}
	if err := json.Unmarshal(body, &container); err != nil {
		return arm.Final{}, err
	}
	var pc retrieve.PackedContext
	for _, it := range container.Items {
		pc.Included = append(pc.Included, retrieve.ContextID(it.ID))
	}
	if perr := answer.Validate(out, pc); perr != nil {
		return arm.Final{}, perr
	}
	return arm.Final{Answer: accepted}, nil
}
