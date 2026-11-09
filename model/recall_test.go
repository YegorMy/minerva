package model

import (
	"errors"
	"testing"
)

func TestRecallRequestValidate(t *testing.T) {
	tests := []struct {
		name string
		r    RecallRequest
		ok   bool
	}{
		{"empty mode, no position", RecallRequest{Queries: []string{"tea"}}, true},
		{"current", RecallRequest{Mode: "current"}, true},
		{"historical", RecallRequest{Mode: "historical"}, false},
		{"unknown mode", RecallRequest{Mode: "future"}, false},
		{"position", RecallRequest{Position: "ctx1"}, false},
		{"position and current", RecallRequest{Position: "ctx1", Mode: "current"}, false},
	}
	for _, tc := range tests {
		err := tc.r.Validate()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}
