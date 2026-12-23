package suite_test

import (
	"encoding/json"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
)

// Golden taken on the unchanged reader: the cal scope and pin of the default fixture. The eval
// slice may only add refusals; what the old reader accepted opens to these exact bytes.
const goldScopeAndPin = "f1a073084119e1b32c723b9b791f47292f75d83047fbfe821e7c9673050fbb57"

func TestEvalGoldenReaderScopeAndPinAreByteIdentical(t *testing.T) {
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: convs})
	l, err := open(fx, "cal", fx.FreezeSHA)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal([]any{l.SourceScope(), l.Pin})
	if got := ident.HashBytes(b); string(got) != goldScopeAndPin {
		t.Fatalf("scope/pin bytes changed: %s", got)
	}
}
