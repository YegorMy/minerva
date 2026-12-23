package segment

// E05 (P2.2a): extraction/segment switches to the pure renderer in model without changing a byte.
// The golden test (TestWindowsEqualExperimentsVersion) stays the byte-for-byte guard against the
// experiments version; this test pins that the wire a segment carries IS model.RenderWire of its events.

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestE05SegmentWireIsModelRenderWire(t *testing.T) {
	n := 0
	for _, c := range goldenCases() {
		r, err := Build("ctx1", c.parts, c.limit)
		if err != nil {
			continue
		}
		for _, s := range r.Segments {
			var w model.WireConversation
			if err := json.Unmarshal(s.Wire, &w); err != nil {
				t.Fatal(err)
			}
			got, err := model.RenderWire(w)
			if err != nil || !bytes.Equal(got, s.Wire) {
				t.Fatalf("%s %s: model.RenderWire differs from the segment wire: %v", c.name, s.ID, err)
			}
			n++
		}
	}
	if n < 5 {
		t.Fatalf("only %d segments compared", n)
	}
}
