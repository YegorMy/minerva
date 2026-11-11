package arm

import "errors"

// StaticArm is the generic static arm: bootstrap pack tool, one ModelRequest, Final.
type StaticArm struct {
	ArmSpec ArmSpec
	// Render builds the one ModelRequest from the packed bytes.
	Render func(packed []byte, in CaseInput) (ModelRequest, error)
	// Parse turns the accepted payload into the Final.
	Parse func(payload []byte) (Final, error)
}

// Spec implements Arm.
func (s *StaticArm) Spec() ArmSpec { return s.ArmSpec }

// Begin implements Arm.
func (s *StaticArm) Begin(in CaseInput) (State, Decision, error) {
	return State{}, nil, errors.New("not implemented")
}

// Advance implements Arm.
func (s *StaticArm) Advance(st State, o Observation) (State, Decision, error) {
	return State{}, nil, errors.New("not implemented")
}
