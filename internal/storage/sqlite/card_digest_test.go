package sqlite

import (
	"testing"

	"github.com/YegorMy/minerva/model"
)

// A receipt keeps the digest of the request that wrote it. A new field that shows
// up in an earlier publish request would break its replay by request_id.
func TestCardWriteDigestOfEarlierRequestIsUnchanged(t *testing.T) {
	ref := &model.SourceRef{EventID: "evt", Revision: 1}
	src := []model.CardBasis{
		{TaskSourceChoice: model.TaskSourceChoice{Kind: "ref", Ref: ref, Quote: "q", Span: &model.SpanRef{EventID: "evt", Revision: 1, End: 1}}},
		{TaskSourceChoice: model.TaskSourceChoice{Kind: "assistant_turn"}, Reason: "why"},
	}
	w := model.CardWrite{SpaceID: "personal", SessionID: "s", RequestID: "r", Action: "publish", ID: "card_x", ExpectedRevision: 2,
		DistinctFrom: []string{"card_y"}, Kind: "event", Title: "T", Aliases: []string{"A"}, Sources: src,
		Lines: []model.CardLine[model.CardBasis]{{Text: "line", Sources: src}},
		Links: []model.CardLink[model.CardBasis]{{Kind: "context", TargetID: "ctx", Sources: src}},
		Date:  &model.CardDate{From: "2026-12-01", To: "2026-12-01", Precision: "day"}, EventStatus: "planned"}
	got, err := schemeDigest("card_write_v1", w)
	// Computed by the code at 408e109, before action=edit existed.
	if err != nil || got != "01950edcf769cf146612c7bc13289639b21c70d824f8c192e86c53b4d789c019" {
		t.Fatal(got, err)
	}
}
