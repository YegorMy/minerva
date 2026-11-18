package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"testing"
	"time"

	"aluna/minerva"
	"aluna/minerva/model"
)

func TestSourceToolsCLIAndRPCParity(t *testing.T) {
	e := newEvEnv(t)
	ctx := context.Background()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	svc, err := minerva.Open(ctx, e.data)
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.SearchSources(ctx, auth, model.SearchQuery{SpaceID: "personal", Text: "зимородок", Limit: 1})
	if err != nil || len(p.Results) != 1 {
		t.Fatalf("source %+v %v", p, err)
	}
	event, err := svc.OpenSource(ctx, auth, p.Results[0].Ref)
	if err != nil {
		t.Fatal(err)
	}
	span := model.SpanRef{EventID: event.ID, Revision: event.Revision, PartIndex: 0, End: len(event.Parts[0].Text)}
	b, err := svc.Remember(ctx, auth, model.BeliefWrite{SpaceID: "personal", RequestID: "navigation", Statement: "kingfisher river", RecordKind: model.RecordFact, Attribution: model.AttributionUser, Basis: model.BasisReported, Status: model.StatusActive, Evidence: []model.EvidenceRef{{Span: &span}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		group, command, method string
		request                any
	}{
		{"memory", "status", "memory.status", model.MemoryStatusRequest{SpaceID: "personal", ConversationID: event.ConversationID}},
		{"source", "search", "source.search", model.SearchQuery{SpaceID: "personal", Text: "зимородок", Scope: model.SourceScope{Memory: &b.Ref}}},
		{"source", "timeline", "source.timeline", model.SourceTimelineRequest{SpaceID: "personal", Scope: model.SourceScope{Source: &p.Results[0].Ref}}},
		{"source", "timeline", "source.timeline", model.SourceTimelineRequest{SpaceID: "personal", Scope: model.SourceScope{ConversationID: event.ConversationID}, Order: "session_back", Limit: 1}},
		{"source", "search", "source.search", model.SearchQuery{SpaceID: "personal", Text: "зимородок", Tier: "short"}},
		{"source", "around", "source.around", model.SourceAroundRequest{Span: &span, Before: 1, After: 1}},
	}
	for _, tc := range []struct {
		tier string
		want int
	}{{"short", 1}, {"long", 0}} {
		raw, _, err := e.run("search", "--space", "personal", "--query", "зимородок", "--limit", "1", "--tier", tc.tier)
		var page model.SearchPage
		if err != nil || json.Unmarshal([]byte(raw), &page) != nil || page.Tier != tc.tier || len(page.Results) != tc.want {
			t.Fatalf("CLI tier=%s: %s %v", tc.tier, raw, err)
		}
	}
	before := storeBytes(t, e.data)
	var input, output bytes.Buffer
	var want []any
	for i, tc := range cases {
		raw, stderr, err := e.run(tc.group, tc.command, "--request", toolRequest(t, e.dir, tc.request))
		if err != nil || stderr != "" {
			t.Fatalf("%s %v %s", tc.command, err, stderr)
		}
		var reply struct{ Result any }
		if err = json.Unmarshal([]byte(raw), &reply); err != nil {
			t.Fatal(err)
		}
		if tc.method == "memory.status" {
			got := reply.Result.(map[string]any)
			if got["accuracy"] != "unknown" || got["reason"] != "unsupported_provider" {
				t.Fatal(got)
			}
		}
		want = append(want, reply.Result)
		params, _ := json.Marshal(tc.request)
		if err = encode(&input, readRequest{ID: int64(i + 1), Method: tc.method, Params: params}); err != nil {
			t.Fatal(err)
		}
	}
	if err = runServe(ctx, io.NopCloser(&input), &output, e.data, commandOptions{timeout: time.Second}, nil); err != nil {
		t.Fatal(err)
	}
	d := json.NewDecoder(&output)
	var ready any
	if err = d.Decode(&ready); err != nil {
		t.Fatal(err)
	}
	for i, tc := range cases {
		var got struct {
			ID     int64
			Result any
			Error  string
		}
		if err = d.Decode(&got); err != nil || got.Error != "" || got.ID != int64(i+1) || !reflect.DeepEqual(got.Result, want[i]) {
			t.Fatalf("%s parity %+v %v", tc.method, got, err)
		}
	}
	if !reflect.DeepEqual(before, storeBytes(t, e.data)) {
		t.Fatal("source navigation changed store files")
	}
}
