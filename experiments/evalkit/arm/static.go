package arm

import (
	"encoding/json"
	"errors"
)

// StaticArm is the generic static arm: one bootstrap pack tool (named by
// ArmSpec.Bootstrap), exactly one ModelRequest, then Final. MaxDecisions must be 1. The
// real G3 pack tool lives in a G3 adapter; this type only wires the three steps.
type StaticArm struct {
	ArmSpec ArmSpec
	// Render builds the one ModelRequest from the packed bytes.
	Render func(packed []byte, in CaseInput) (ModelRequest, error)
	// Parse turns the accepted payload into the Final (packed is what Render saw); an
	// error becomes protocol_error.
	Parse func(payload, packed []byte) (Final, error)
}

// staticState is the arm state: the case, and the packed bytes once the pack tool ran.
type staticState struct {
	In     CaseInput
	Packed []byte
}

// Spec implements Arm.
func (s *StaticArm) Spec() ArmSpec { return s.ArmSpec }

// Begin implements Arm: the explicit bootstrap pack ToolRequest.
func (s *StaticArm) Begin(in CaseInput) (State, Decision, error) {
	if s.ArmSpec.Bootstrap == nil || s.ArmSpec.Kind != KindStatic || s.ArmSpec.Limits.MaxDecisions != 1 {
		return State{}, nil, errors.New("arm: static arm needs a bootstrap tool, kind static and MaxDecisions 1")
	}
	data, err := json.Marshal(staticState{In: in})
	if err != nil {
		return State{}, nil, err
	}
	args, err := json.Marshal(map[string]string{"question": in.Question, "query_now": in.QueryNow})
	if err != nil {
		return State{}, nil, err
	}
	return State{Version: 1, Data: data}, ToolRequest{Name: s.ArmSpec.Bootstrap.Name, Args: args}, nil
}

// Advance implements Arm.
func (s *StaticArm) Advance(st State, o Observation) (State, Decision, error) {
	switch v := o.(type) {
	case ToolObservation:
		switch v.Code {
		case ToolOK, ToolTruncated, ToolNoHit:
		default:
			return st, Stop{Code: OutcomeProtocolError}, nil
		}
		var ss staticState
		if err := json.Unmarshal(st.Data, &ss); err != nil {
			return st, nil, err
		}
		req, err := s.Render(v.Result, ss.In)
		if err != nil {
			return st, Stop{Code: OutcomeProtocolError}, nil
		}
		ss.Packed = v.Result
		data, err := json.Marshal(ss)
		if err != nil {
			return st, nil, err
		}
		return State{Version: 1, Data: data}, req, nil
	case ModelObservation:
		var ss staticState
		if err := json.Unmarshal(st.Data, &ss); err != nil {
			return st, nil, err
		}
		f, err := s.Parse(v.Payload, ss.Packed)
		if err != nil {
			return st, Stop{Code: OutcomeProtocolError}, nil
		}
		return st, f, nil
	}
	return st, nil, errors.New("arm: unknown observation")
}
