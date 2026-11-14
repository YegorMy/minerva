package common

import (
	"encoding/json"
	"testing"
)

func TestUsageCountGolden(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", "null"}, {"null", "null"}, {`"7"`, "null"},
		{"0", "0"}, {" 42\n", "42"}, {"999999999999999999", "999999999999999999"},
		{"01", "null"}, {"-1", "null"}, {"1.5", "null"}, {"1e2", "null"},
		{"1000000000000000000", "null"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := json.Marshal(UsageCount(json.RawMessage(tc.raw)))
			if err != nil || string(got) != tc.want {
				t.Fatalf("counter %q: %s (%v), want %s", tc.raw, got, err, tc.want)
			}
		})
	}
}
