package arm

import (
	"encoding/json"
	"errors"
	"fmt"
)

// AgentArm is the generic agent arm: an optional bootstrap tool, then model decisions, each
// either one tool or the final. The history the model sees is the question, then every
// action it took and every tool result (with the handles the executor issued). Order,
// limits and step_limit stay with the executor.
type AgentArm struct {
	ArmSpec      ArmSpec
	Instructions string
	Schema       []byte
	// Decide turns an accepted model payload into a ToolRequest or a Final. An error
	// becomes protocol_error.
	Decide func(payload []byte) (Decision, error)
}

type agentState struct {
	In      CaseInput
	Hist    string
	Pending string // tool whose result comes next
}

// Spec implements Arm.
func (a *AgentArm) Spec() ArmSpec { return a.ArmSpec }

func (a *AgentArm) next(s agentState) (State, Decision, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return State{}, nil, err
	}
	return State{Version: 1, Data: data}, ModelRequest{Instructions: a.Instructions, Input: s.Hist, Schema: a.Schema}, nil
}

// Begin implements Arm.
func (a *AgentArm) Begin(in CaseInput) (State, Decision, error) {
	s := agentState{In: in, Hist: fmt.Sprintf("Question date: %s\nQuestion: %s", in.QueryNow, in.Question)}
	b := a.ArmSpec.Bootstrap
	if b == nil {
		return a.next(s)
	}
	args, err := json.Marshal(map[string]string{"question": in.Question, "query_now": in.QueryNow})
	if err != nil {
		return State{}, nil, err
	}
	s.Pending = b.Name
	data, err := json.Marshal(s)
	return State{Version: 1, Data: data}, ToolRequest{Name: b.Name, Args: args}, err
}

// Advance implements Arm.
func (a *AgentArm) Advance(st State, o Observation) (State, Decision, error) {
	var s agentState
	if err := json.Unmarshal(st.Data, &s); err != nil {
		return st, nil, err
	}
	switch v := o.(type) {
	case ToolObservation:
		s.Hist += fmt.Sprintf("\n\nResult of %s (%s):\n%s", s.Pending, v.Code, v.Result)
		return a.next(s)
	case ModelObservation:
		d, err := a.Decide(v.Payload)
		if err != nil {
			return st, Stop{Code: OutcomeProtocolError}, nil
		}
		if t, ok := d.(ToolRequest); ok {
			s.Hist += "\n\nYour action: " + string(v.Payload)
			s.Pending = t.Name
			data, err := json.Marshal(s)
			return State{Version: 1, Data: data}, t, err
		}
		return st, d, nil
	}
	return st, nil, errors.New("arm: unknown observation")
}
