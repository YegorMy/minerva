package retrieval_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
)

// foreignChat is a ChatGPT export of one conversation whose six messages all match the query exactly.
func foreignChat(t *testing.T) string {
	t.Helper()
	mapping := map[string]any{"root": map[string]any{"id": "root", "parent": nil, "children": []string{"m1"}, "message": nil}}
	for i := 1; i <= 6; i++ {
		id, children := fmt.Sprint("m", i), []string{}
		if i < 6 {
			children = []string{fmt.Sprint("m", i+1)}
		}
		parent := "root"
		if i > 1 {
			parent = fmt.Sprint("m", i-1)
		}
		mapping[id] = map[string]any{"id": id, "parent": parent, "children": children, "message": map[string]any{"id": id,
			"author": map[string]any{"role": []string{"user", "assistant"}[i%2]}, "create_time": 1793491200 + i,
			"content": map[string]any{"content_type": "text", "parts": []string{"memory"}}}}
	}
	data, err := json.Marshal([]any{map[string]any{"id": "conv-other", "title": "Other", "mapping": mapping, "current_node": "m6"}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "conversations.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// An area holds one conversation. Strong foreign fragments outnumber each branch's top-k, yet only the
// area's own fragments reach the reranker, and a different selection changes the snapshot without a rebuild.
func TestAutoQuoteSelectsBeforeTopKInBothBranches(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if _, err := h.service.ImportPath(ctx, owner, "chatgpt", "eval-synthetic", "personal", foreignChat(t)); err != nil {
		t.Fatal(err)
	}
	h.build(t, model.GenerationVector)
	h.build(t, model.GenerationLexical)
	area := func(name, conversation, event string) string {
		c, err := h.store.WriteOwnerContext(ctx, owner, model.ContextWrite{Action: "create", SpaceID: "personal", Name: name, SessionID: "s", RequestID: name, Source: &model.TaskSourceChoice{Kind: "self"}})
		if err != nil {
			t.Fatal(err)
		}
		ref, err := h.service.LookupCurrent(ctx, owner, model.LookupKey{Provider: "chatgpt", Origin: "eval-synthetic", Space: "personal", ConversationExternalID: conversation, EventExternalID: event})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.store.WriteOwnerMark(ctx, owner, model.MarkWrite{SpaceID: "personal", Action: "attach", ContextID: c.ID, Scope: "conversation", SessionID: "s", Evidence: &model.SourceRef{EventID: ref.EventID, Revision: ref.Revision}}); err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	own, other := area("Own", "conv-eval", "u1"), area("Other", "conv-other", "m1")

	r := &probeReranker{Reranker: rrfake.New()}
	p := rerankProfile(r, model.StrategyRerankV1)
	p.DenseTopK, p.LexicalTopK, p.MaxPairs = 2, 2, 4
	p.ID = model.SearchProfileID(p)
	var submitted []model.SpanRef
	e, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), r, p, func(sp []model.SpanRef) { submitted = sp })
	if err != nil {
		t.Fatal(err)
	}
	conversations := func() []string {
		var out []string
		for _, sp := range submitted {
			ev, err := h.service.OpenSource(ctx, owner, model.SourceRef{EventID: sp.EventID})
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, ev.ConversationID)
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	search := func(auto string) model.SearchEvidenceResult {
		t.Helper()
		submitted = nil
		out, err := e.Search(ctx, owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyRerankV1, AutoContextID: auto})
		if err != nil || out.Coverage.Rerank.Status != model.RerankOK || len(submitted) == 0 {
			t.Fatalf("search %q: %+v %v", auto, out, err)
		}
		return out
	}

	mine := search(own)
	if got := conversations(); len(got) != 1 {
		t.Fatalf("the reranker saw %d conversations, want only the area's", len(got))
	}
	both := false
	for _, hit := range mine.Hits {
		both = both || slices.Contains(hit.Routes, "lexical") && slices.Contains(hit.Routes, "vector")
	}
	if !both {
		t.Fatalf("no own hit came from both branches: %+v", mine.Hits)
	}
	ownConv := conversations()[0]
	if got := search(other); conversations()[0] == ownConv || got.Coverage.Snapshot == mine.Coverage.Snapshot {
		t.Fatal("another selection must give other quotes and another snapshot")
	}
	if again := search(own); again.Coverage.Snapshot != mine.Coverage.Snapshot {
		t.Fatal("same selection changed the snapshot")
	}
	search("") // no field: the old path, where the foreign fragments push the own ones out
	if got := conversations(); len(got) != 1 || got[0] == ownConv {
		t.Fatalf("global search did not stay global: %v", got)
	}

	before := r.calls
	for name, req := range map[string]model.SearchEvidenceRequest{
		"unknown id":    {Strategy: model.StrategyRerankV1, AutoContextID: "nope"},
		"auto strategy": {AutoContextID: own},
		"dense rerank":  {Strategy: model.StrategyDenseRerankV1, AutoContextID: own},
		"with a scope":  {Strategy: model.StrategyRerankV1, AutoContextID: own, Scope: &model.SourceScope{ConversationID: ownConv}},
	} {
		req.SpaceID, req.Query = "personal", "memory"
		if _, err := e.Search(ctx, owner, req); err == nil || name != "unknown id" && !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if r.calls != before {
		t.Fatal("a refused query reached the reranker")
	}
}
