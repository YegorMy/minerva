package armtest

import (
	"encoding/json"
	"errors"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
)

// Payload shapes of the scripted agent's model decisions:
//
//	{"op":"tool","name":"search","args":{...}}
//	{"op":"final","answer":"...","cited":["h1"],"cache":["h1"]}   (cache optional)
//	{"op":"stop"}  {"op":"stop_budget"}  (arm tries to emit a Stop)
type decision struct {
	Op     string          `json:"op"`
	Name   string          `json:"name"`
	Args   json.RawMessage `json:"args"`
	Cited  []arm.Handle    `json:"cited"`
	Cache  *[]arm.Handle   `json:"cache"`
	Answer string          `json:"answer"`
}

// ParseCited extracts the citations from a final payload (the source of truth).
func ParseCited(answer []byte) ([]arm.Handle, error) {
	var d decision
	if err := json.Unmarshal(answer, &d); err != nil {
		return nil, err
	}
	return d.Cited, nil
}

type agentState struct {
	In   arm.CaseInput `json:"in"`
	Hist string        `json:"hist"`
}

// ScriptedAgent is a test-only agent arm: optional bootstrap, then model decisions
// parsed from the scripted payloads above.
type ScriptedAgent struct{ ArmSpec arm.ArmSpec }

// Spec implements arm.Arm.
func (a *ScriptedAgent) Spec() arm.ArmSpec { return a.ArmSpec }

func (a *ScriptedAgent) model(s agentState) (arm.State, arm.Decision, error) {
	data, _ := json.Marshal(s)
	return arm.State{Version: 1, Data: data}, arm.ModelRequest{Instructions: "agent", Input: s.Hist, Schema: []byte(`{}`)}, nil
}

// Begin implements arm.Arm.
func (a *ScriptedAgent) Begin(in arm.CaseInput) (arm.State, arm.Decision, error) {
	s := agentState{In: in, Hist: "Q:" + in.Question}
	if b := a.ArmSpec.Bootstrap; b != nil {
		data, _ := json.Marshal(s)
		args, _ := json.Marshal(map[string]string{"question": in.Question})
		return arm.State{Version: 1, Data: data}, arm.ToolRequest{Name: b.Name, Args: args}, nil
	}
	return a.model(s)
}

// Advance implements arm.Arm.
func (a *ScriptedAgent) Advance(st arm.State, o arm.Observation) (arm.State, arm.Decision, error) {
	var s agentState
	if err := json.Unmarshal(st.Data, &s); err != nil {
		return arm.State{}, nil, err
	}
	switch v := o.(type) {
	case arm.ToolObservation:
		s.Hist += "\nT[" + string(v.Code) + "]:" + string(v.Result)
		return a.model(s)
	case arm.ModelObservation:
		var d decision
		if err := json.Unmarshal(v.Payload, &d); err != nil {
			return arm.State{}, nil, err
		}
		s.Hist += "\nM:" + string(v.Payload)
		data, _ := json.Marshal(s)
		ns := arm.State{Version: 1, Data: data}
		switch d.Op {
		case "tool":
			return ns, arm.ToolRequest{Name: d.Name, Args: d.Args}, nil
		case "final":
			f := arm.Final{Answer: v.Payload, Cited: d.Cited}
			if d.Cache != nil {
				f.Cited = *d.Cache
			}
			return ns, f, nil
		case "stop":
			return ns, arm.Stop{Code: arm.OutcomeProtocolError}, nil
		case "stop_budget":
			return ns, arm.Stop{Code: arm.OutcomeBudgetBlocked}, nil
		}
	}
	return arm.State{}, nil, errors.New("armtest: bad observation")
}
