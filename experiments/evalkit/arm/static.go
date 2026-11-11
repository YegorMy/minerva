package arm

import (
	"bytes"
	"encoding/json"
	"errors"
)

// StaticArm is the generic static arm: one bootstrap pack tool (named by
// ArmSpec.Bootstrap), exactly one ModelRequest, then Final. MaxDecisions must be 1. The
// real G3 pack tool lives in a G3 adapter; this type only wires the three steps. The pack
// tool must return the whole payload as one item: Render and Parse get that item's text
// without the executor's "[hN] " prefix and newline (nil for a no_hit pack).
type StaticArm struct {
	ArmSpec ArmSpec
	// Render builds the one ModelRequest from the packed text.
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
		packed, ok := packedText(v)
		if !ok {
			return st, Stop{Code: OutcomeProtocolError}, nil
		}
		var ss staticState
		if err := json.Unmarshal(st.Data, &ss); err != nil {
			return st, nil, err
		}
		req, err := s.Render(packed, ss.In)
		if err != nil {
			return st, Stop{Code: OutcomeProtocolError}, nil
		}
		ss.Packed = packed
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

// packedText undoes the executor's delivery of a one-item result ("[h1] text\n"). It
// reports false for anything but an ok result of one item, or a no_hit (nil).
func packedText(o ToolObservation) ([]byte, bool) {
	switch {
	case o.Code == ToolNoHit || (o.Code == ToolOK && len(o.Result) == 0):
		return nil, true
	case o.Code != ToolOK:
		return nil, false
	}
	text, ok := bytes.CutPrefix(o.Result, []byte("[h1] "))
	text, ok2 := bytes.CutSuffix(text, []byte("\n"))
	if !ok || !ok2 || bytes.Contains(text, []byte("\n[h")) {
		return nil, false
	}
	return text, true
}
