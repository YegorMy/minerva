package minerva_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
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
			if len(got) > 9 {
				t.Fatal("cursor did not advance")
			}
			r.Before = p.NextBefore
		}
		return got
	}
	if got, want := pageIDs(cid), ids(conv, "c", "b", "a"); !reflect.DeepEqual(got, want) {
		t.Fatalf("rotated session: %v, want %v", got, want)
	}
	// The tree saw b after a. A later single-file pass starts its native seq
	// over, but all three new events must appear above b and c in stream order.
	write("a.jsonl", strings.Join([]string{message("a", "", "user", "first fragment"), message("z-new", "a", "user", "third"), message("y-new", "z-new", "assistant", "fourth"), message("x-new", "y-new", "user", "fifth")}, "\n"))
	for round := 0; round < 2; round++ {
		r, err := s.SyncOnce(ctx, owner, "claude", "test-laptop", "p", filepath.Join(dir, "a.jsonl"))
		if err != nil || round == 0 && r.Created != 3 || round == 1 && r.Status != "unchanged" {
			t.Fatalf("single file replay %+v: %v", r, err)
		}
		if got, want := pageIDs(cid), ids(conv, "x-new", "y-new", "z-new", "c", "b", "a"); !reflect.DeepEqual(got, want) {
			t.Fatalf("appended batch: %v, want %v", got, want)
		}
	}
	child := conv + "/agent:child.jsonl"
	if got := pageIDs(app.ConversationID("p", "claude", "test-laptop", child)); !reflect.DeepEqual(got, ids(child, "child")) {
		t.Fatalf("misattributed nested subagent: %v", got)
	}
}
