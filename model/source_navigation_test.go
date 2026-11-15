package model

import (
	"testing"
	"time"
)

func TestSourceNavigationRejectsAmbiguousOrInvalidRequests(t *testing.T) {
	ref := SourceRef{EventID: "e", Revision: 1}
	span := SpanRef{EventID: "e", Revision: 1, End: 1}
	from := time.Now()
	until := from.Add(-time.Hour)
	for _, r := range []SourceScope{{ConversationID: "c", Source: &ref}, {Source: &SourceRef{EventID: "e"}}, {WorkspacePrefix: "relative"}, {Memory: &MemoryRef{Kind: RefCorrection, ID: "x", Revision: 1}}} {
		if r.Validate() == nil {
			t.Fatalf("scope accepted %+v", r)
		}
	}
	for _, r := range []SourceAroundRequest{{Ref: ref, Span: &span}, {Ref: ref, Before: 50, After: 1}, {Ref: ref, After: -1}, {Ref: ref, MaxBytes: 65537}, {Span: &SpanRef{EventID: "e", Revision: 1}}} {
		if r.Validate() == nil {
			t.Fatalf("around accepted %+v", r)
		}
	}
	if (SourceAroundRequest{Span: &span}).Validate() != nil {
		t.Fatal("span-only around rejected")
	}
	if (SourceTimelineRequest{SpaceID: "a", From: &from, Until: &until}).Validate() == nil {
		t.Fatal("reversed range accepted")
	}
	for _, scope := range []SourceScope{{}, {WorkspacePrefix: "/work"}} {
		if (SourceTimelineRequest{SpaceID: "a", Scope: scope, From: &until, Until: &from}).Validate() == nil {
			t.Fatal("timeline without a bounded anchor accepted")
		}
	}
	if (SearchQuery{SpaceID: "a", Text: "needle", From: &from, Until: &from}).Validate() == nil {
		t.Fatal("empty range accepted")
	}
}
