package g3

import (
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/answer"
)

// calibrate and o2 export build the stratum through the same function; the structural Empty flag is
// derived from the stored answer text, not from correctness.
func TestStratumOfDerivesTheStructuralFlags(t *testing.T) {
	for name, c := range map[string]struct {
		out              answer.Output
		abstained, empty bool
	}{
		"answer":      {answer.Output{Answer: "ответ", Citations: []string{"c001"}}, false, false},
		"blank":       {answer.Output{Answer: " \t\n", Citations: []string{"c001"}}, false, true},
		"abstention":  {answer.Output{Abstained: true, Citations: []string{}}, true, true},
		"no citation": {answer.Output{Answer: "x"}, false, false},
	} {
		m := stratumOf("raw", "temporal", "answerable", c.out)
		if m.Abstained != c.abstained || m.Empty != c.empty || m.Cell != "raw" || m.Category != "temporal" || m.Answerability != "answerable" {
			t.Errorf("%s: %+v", name, m)
		}
	}
}
