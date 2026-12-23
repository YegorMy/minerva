package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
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
		{"source", "timeline", "source.timeline", model.SourceTimelineRequest{SpaceID: "personal", Scope: model.SourceScope{ConversationID: event.ConversationID}, Order: "branch_back", Limit: 1}},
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

func TestHistoricalSourceAroundThroughCLIAndMCP(t *testing.T) {
	e := newEvEnv(t)
	raw, _, err := e.run("search", "--space", "personal", "--query", "зимородок")
	var hits model.SearchPage
	if err != nil || json.Unmarshal([]byte(raw), &hits) != nil || len(hits.Results) != 1 {
		t.Fatal(raw, err)
	}
	export := filepath.Join(e.dir, "export")
	updated := strings.NewReplacer("вопрос про", "уточнение про", `"current_node":"n2"`, `"current_node":"n1"`).Replace(evConv)
	if err = os.WriteFile(filepath.Join(export, "conversations.json"), []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err = e.run("import", "--provider", "chatgpt", "--path", export, "--origin", "web", "--space", "personal", "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	ref := hits.Results[0].Ref
	request := model.SourceAroundRequest{Ref: ref, After: 1}
	raw, _, err = e.run("source", "around", "--request", toolRequest(t, e.dir, request))
	var cli struct{ Result model.SourcePage }
	if err != nil || json.Unmarshal([]byte(raw), &cli) != nil || len(cli.Result.Items) != 1 || cli.Result.Items[0].Ref != ref ||
		cli.Result.Items[0].Parts[0].Text != "вопрос про зимородок на реке" || cli.Result.AfterBoundary != "unproven" {
		t.Fatal(raw, err)
	}
	startTestOwner(t, e, nil, nil)
	cs := noteClient(t, e)
	request.Ref = model.SourceRef{}
	request.Span = &model.SpanRef{EventID: ref.EventID, Revision: ref.Revision, End: len("вопрос")}
	result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "source_around", Arguments: request})
	var viaMCP model.SourcePage
	if err != nil || result.IsError || len(result.Content) != 1 || json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &viaMCP) != nil || !reflect.DeepEqual(viaMCP, cli.Result) {
		t.Fatal(result, err)
	}
	branch := model.SourceTimelineRequest{SpaceID: "personal", Scope: model.SourceScope{ConversationID: cli.Result.Items[0].ConversationID}, Order: "branch_back"}
	result, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "source_timeline", Arguments: branch})
	if err != nil || result.IsError || len(result.Content) != 1 || json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &viaMCP) != nil ||
		viaMCP.PathStatus != "branch" || len(viaMCP.Items) != 1 || viaMCP.Items[0].Ref != (model.SourceRef{EventID: ref.EventID, Revision: 2}) {
		t.Fatal(result, err)
	}
}
