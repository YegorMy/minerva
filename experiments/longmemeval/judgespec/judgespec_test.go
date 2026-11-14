package judgespec

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func shaHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// TestV2PromptSetPinned pins the live judge v2 identity: prompts, input template and schema.
func TestV2PromptSetPinned(t *testing.T) {
	var prompts, inputs strings.Builder
	for _, id := range judgePromptOrder {
		prompts.WriteString(id + "\n" + judgePromptsV2[id] + "\n--\n")
		inputs.WriteString(id + "\n" + JudgeInputV2(JudgeRequest{PromptID: id, Question: "{question}", Gold: "{reference}", Hypothesis: "{response}"}) + "\n--\n")
	}
	for name, c := range map[string][2]string{
		"prompts": {shaHex([]byte(prompts.String())), "1cbcbfc0178e207e49bff164115204261c0a99675d2f0b60140639198ef9073a"},
		"input":   {shaHex([]byte(inputs.String())), "242f6765aa3ff17f8d3c8af9fac6bf58c7f95dbb191be34014a2d65dac11b540"},
		"schema":  {shaHex(JudgeV2Schema), "7ae0fb91ffc9b248ea2a410f894f8dd1f08077de735d39fb30238c034f502104"},
	} {
		if c[0] != c[1] {
			t.Errorf("judge v2 %s identity changed: re-pin deliberately (got %s)", name, c[0])
		}
	}
}
