package retrieval_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
)

// Independent stores receive the same imports. One rebuilds from canonical
// sources; the other rotates its copies and replays the SQLite journal.
func TestIncrementalEvidenceMatchesFullAndExpiresOldPins(t *testing.T) {
	ctx := context.Background()
	inc, full := newHarness(t), newHarness(t)
	kinds := []model.GenerationKind{model.GenerationLexical, model.GenerationVector}
	active := [2]map[model.GenerationKind]string{{}, {}}
	oldPins := map[model.GenerationKind][]string{}
	for step, n := range []int{1, 2, 3, 4, 14, 114, 114, 114, 0} {
		for _, h := range []*harness{inc, full} {
			if n == 0 {
				ref, err := h.service.LookupCurrent(ctx, owner, model.LookupKey{Space: "personal", Provider: "chatgpt", Origin: "eval-synthetic", ConversationExternalID: "conv-eval", EventExternalID: "u1"})
				if err != nil {
					t.Fatal(err)
				}
				e, err := h.service.OpenSource(ctx, owner, model.SourceRef{EventID: ref.EventID, Revision: ref.Revision})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = h.service.DeleteArtifact(ctx, owner, e.ArtifactID); err != nil {
					t.Fatal(err)
				}
			} else if step != 7 {
				h.importLinearEvents(t, n, func(i int) string {
					if step >= 6 && i == 0 {
						return "revised transcript unicorn delta"
					}
					return eventText(i, "unique")
				})
			}
		}
		// The three warm copies have the same missing bucket state as migrated v2 slots.
		if step == 3 {
			db, err := sql.Open("sqlite", filepath.Join(inc.root, "minerva.db"))
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec("DELETE FROM evidence_manifest_buckets")
			db.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		for _, kind := range kinds {
			var gens [2]model.GenerationManifest
			for i, h := range []*harness{inc, full} {
				var logbuf bytes.Buffer
				buildCtx := ownertrace.WithPollLogger(ctx, log.New(&logbuf, "", 0))
				g, err := h.engine.Build(buildCtx, owner, model.BuildRequest{Kind: kind, SpaceID: "personal", ExpectedActive: active[i][kind], Incremental: i == 0})
				if err != nil {
					t.Fatalf("step %d store %d %s: %v", step, i, kind, err)
				}
				if got, want := strings.Contains(logbuf.String(), "stage=descriptors "), i == 0 && step >= 3 && step <= 5; got != want {
					t.Fatalf("step %d bootstrap=%v, want %v: %s", step, got, want, &logbuf)
				}
				active[i][kind] = g.ID
				gens[i] = g
			}
			g := gens[0]
			if g.ManifestSHA256 != gens[1].ManifestSHA256 || *g.Documents != *gens[1].Documents || g.Incremental != (step >= 3 && step != 7) || g.Unchanged != (step == 7) {
				t.Fatalf("step %d %s bad receipt %+v vs %+v", step, kind, g, gens[1])
			}
			if !g.Unchanged {
				oldPins[kind] = append(oldPins[kind], g.ID)
			}
			pins := oldPins[kind]
			if len(pins) >= 3 {
				if _, err := inc.store.OpenGeneration(ctx, owner, "personal", pins[len(pins)-3]); !errors.Is(err, model.ErrNotFound) {
					t.Fatalf("expired pin returned %v", err)
				}
				prev, err := inc.store.OpenGeneration(ctx, owner, "personal", pins[len(pins)-2])
				if err != nil || prev.State != model.GenerationRetired {
					t.Fatalf("previous pin %v %v", prev, err)
				}
			}
			if kind == model.GenerationVector {
				if !reflect.DeepEqual(persistedVectors(t, inc, g.ID), persistedVectors(t, full, gens[1].ID)) {
					t.Fatal("stored vector bytes differ")
				}
			} else {
				a, err := inc.store.QueryLexical(ctx, owner, "personal", g.ID, "unique", 20)
				if err != nil {
					t.Fatal(err)
				}
				b, err := full.store.QueryLexical(ctx, owner, "personal", gens[1].ID, "unique", 20)
				if err != nil || !reflect.DeepEqual(a, b) {
					t.Fatalf("lexical page differs: %v", err)
				}
			}
		}
	}
	// Reopen in read-only RAM mode and compare global and scoped ties with the
	// full build. Open quotes through each reader as well as comparing span IDs.
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "unique", Strategy: model.StrategyDenseOnlyV1, MaxItems: 20}
	var baseline [2][]model.EvidenceHit
	for i, h := range []*harness{full, inc} {
		ref, err := h.service.LookupCurrent(ctx, owner, model.LookupKey{Space: "personal", Provider: "chatgpt", Origin: "eval-synthetic", ConversationExternalID: "conv-batch", EventExternalID: "m0"})
		if err != nil {
			t.Fatal(err)
		}
		if err = h.service.Close(); err != nil {
			t.Fatal(err)
		}
		reader, err := minerva.OpenReadRuntime(ctx, h.root, minerva.WithEmbedder(fake.New()))
		if err != nil {
			t.Fatal(err)
		}
		for j, scope := range []*model.SourceScope{nil, {Source: &model.SourceRef{EventID: ref.EventID, Revision: ref.Revision}}} {
			req.Scope = scope
			r, err := reader.SearchEvidence(ctx, owner, req)
			if err != nil || len(r.Hits) == 0 {
				t.Fatalf("read runtime: %v %s", err, r.Status)
			}
			if i == 0 {
				baseline[j] = r.Hits
			} else if !reflect.DeepEqual(baseline[j], r.Hits) {
				t.Fatalf("different ranked spans for scope %d", j)
			}
			for _, hit := range r.Hits {
				for _, sp := range hit.Spans {
					if q, err := reader.OpenSpan(ctx, owner, sp); err != nil || q.Text == "" {
						t.Fatalf("missing quote: %v", err)
					}
				}
			}
		}
		if err = reader.Close(); err != nil {
			t.Fatal(err)
		}
	}

}

func TestInterruptedEvidenceCopyCanReplayAndKeepActive(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := &reuseFake{Embedder: fake.New(), policy: fake.New().DocumentReusePolicy()}
	engine := retrieval.New(h.store, h.service, f)
	req := model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, Incremental: true}
	for i := 1; i <= 3; i++ {
		h.importLinearEvents(t, i, func(j int) string { return fmt.Sprint("warm ", j) })
		g, err := engine.Build(ctx, owner, req)
		if err != nil {
			t.Fatal(err)
		}
		req.ExpectedActive = g.ID
	}
	h.importLinearEvents(t, 4, func(j int) string { return fmt.Sprint("warm ", j) })
	run, cancel := context.WithCancel(ctx)
	f.beforeEmbed = cancel
	bad, err := engine.Build(run, owner, req)
	if !errors.Is(err, context.Canceled) || bad.State != model.GenerationFailed {
		t.Fatalf("interrupted: %+v %v", bad, err)
	}
	active, err := h.store.ActiveGeneration(ctx, owner, "personal", req.Kind)
	if err != nil || active.ID != req.ExpectedActive {
		t.Fatal("lost active pin")
	}
	f.beforeEmbed = nil
	next, err := engine.Build(ctx, owner, req)
	if err != nil || !next.Incremental {
		t.Fatalf("retry failed %+v %v", next, err)
	}
}

func TestWarmThreeEvidenceCopiesWithoutImport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fakeModel := &reuseFake{Embedder: fake.New(), policy: fake.New().DocumentReusePolicy()}
	engine := retrieval.New(h.store, h.service, fakeModel)
	req := model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, Incremental: true}
	first, err := engine.Build(ctx, owner, req)
	if err != nil || len(fakeModel.seen) == 0 {
		t.Fatal("cold build", err)
	}
	req.ExpectedActive = first.ID
	req.WarmCopy = true
	fakeModel.seen = nil
	for i := 0; i < 2; i++ {
		g, err := engine.Build(ctx, owner, req)
		if err != nil || g.ID == req.ExpectedActive || g.ManifestSHA256 != first.ManifestSHA256 || len(fakeModel.seen) != 0 || g.ReusedVectors != *first.Documents {
			t.Fatalf("warm copy %d: %+v, %v", i, g, err)
		}
		req.ExpectedActive = g.ID
	}
	req.WarmCopy = false
	idle, err := engine.Build(ctx, owner, req)
	if err != nil || !idle.Unchanged || idle.ID != req.ExpectedActive || len(fakeModel.seen) != 0 {
		t.Fatal("empty pass", err)
	}
}
