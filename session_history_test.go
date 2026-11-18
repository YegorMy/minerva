package minerva_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
)

func TestSessionPagesAcrossClaudeArtifactsAndSubagent(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	write := func(rel, line string) {
		t.Helper()
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(line+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.jsonl", message("a", "", "user", "first fragment"))
	write("b.jsonl", message("b", "a", "user", "second fragment"))
	write("subagents/child.jsonl", message("child", "", "user", "separate conversation"))
	s := open(t, t.TempDir())
	importFile(t, s, "p", dir)
	// A separate, rotated source restarts its ordinal at one. The known order
	// of the original tree survives a replay even if b now has ordinal one.
	importFile(t, s, "p", filepath.Join(dir, "b.jsonl"))
	write("c.jsonl", message("c", "", "user", "rotated fragment"))
	importFile(t, s, "p", filepath.Join(dir, "c.jsonl"))
	conv := "claude:session:session-1"
	cid := app.ConversationID("p", "claude", "test-laptop", conv)
	ids := func(conv string, keys ...string) []string {
		var result []string
		for _, k := range keys {
			result = append(result, app.EventID("p", "claude", "test-laptop", conv, "claude:event:"+k))
		}
		return result
	}
	pageIDs := func(cid string) []string {
		t.Helper()
		r := model.SourceTimelineRequest{SpaceID: "p", Scope: model.SourceScope{ConversationID: cid}, Order: "session_back", Limit: 1}
		var got []string
		for {
			p, err := s.SourceTimeline(ctx, owner, r)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range p.Items {
				got = append(got, m.Ref.EventID)
			}
			if p.NextBefore == nil {
				break
			}
			if len(got) > 3 {
				t.Fatal("cursor did not advance")
			}
			r.Before = p.NextBefore
		}
		return got
	}
	ties := ids(conv, "a", "c")
	sort.Sort(sort.Reverse(sort.StringSlice(ties)))
	want := append(ids(conv, "b"), ties...)
	if got := pageIDs(cid); !reflect.DeepEqual(got, want) {
		t.Fatalf("session lost, duplicated or reordered fragments: %v, want %v", got, want)
	}
	child := conv + "/agent:child.jsonl"
	if got := pageIDs(app.ConversationID("p", "claude", "test-laptop", child)); !reflect.DeepEqual(got, ids(child, "child")) {
		t.Fatalf("misattributed nested subagent: %v", got)
	}
}
