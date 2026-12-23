package store_test

import (
	"context"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/model"
)

var scopeSHA = ident.HashBytes([]byte("scope-cal"))

type built struct {
	src *g3fx.Source
	b   store.StoreBinding
	svc store.Service
	id  store.StoreIndexIdentity
}

// buildCell imports the demo corpus (+extra), optionally remembers beliefs, and builds cell k.
func buildCell(t *testing.T, k store.CellKey, extra []g3fx.Conv, scoped []string, tag string) built {
	t.Helper()
	convs := append(g3fx.DemoConvs(), extra...)
	src := g3fx.NewSource(t, convs)
	if tag != "" {
		src.Remember(t, g3fx.Beliefs(src, tag)...)
	}
	scope := src.Scope("cal", scopeSHA)
	if scoped != nil {
		scope.Conversations = nil
		for _, e := range scoped {
			scope.Conversations = append(scope.Conversations, src.ConvID[e])
		}
	}
	b := src.Binding(scope)
	if k.Arm != store.ArmRaw {
		b.Extraction = store.ExtractionPin{ConfigID: "cfg-" + tag, JobID: "job-1", ReportSHA: ident.HashBytes([]byte(tag)), Holes: 2}
	}
	svc, err := store.Open(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	id, err := store.Build(context.Background(), svc, b, k)
	return built{src, b, svc, id}.withErr(t, err)
}

func (b built) withErr(t *testing.T, err error) built {
	t.Helper()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return b
}

func TestG02BuildRefusesForeignAndMissingSources(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		extra  []g3fx.Conv
		scoped []string
	}{
		"foreign twin in store":        {[]g3fx.Conv{g3fx.ForeignConv()}, []string{"conv-a", "conv-b"}},
		"scope names a missing source": {nil, []string{"conv-a", "conv-b", "conv-ghost"}},
	} {
		t.Run(name, func(t *testing.T) {
			src := g3fx.NewSource(t, append(g3fx.DemoConvs(), tc.extra...))
			scope := src.Scope("cal", scopeSHA)
			scope.Conversations = nil
			for _, e := range tc.scoped {
				id, ok := src.ConvID[e]
				if !ok {
					id = "conv_ghost"
				}
				scope.Conversations = append(scope.Conversations, id)
			}
			b := src.Binding(scope)
			svc, err := store.Open(ctx, b)
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			_, err = store.Build(ctx, svc, b, store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone})
			if ident.CodeOf(err) != ident.CodeScopeMismatch {
				t.Fatalf("want scope_mismatch, got %v", err)
			}
			if g, err := svc.ActiveEvidenceGeneration(ctx, g3fx.Owner(), g3fx.Space, model.GenerationVector); err == nil && g.ID != "" {
				t.Fatalf("index was built before the scope check: %+v", g)
			}
		})
	}
}

func TestG03IdentityCarriesThreeHashesAndRawIsExtractorFree(t *testing.T) {
	raw := buildCell(t, store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}, nil, nil, "")
	terra := buildCell(t, store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtTerra}, nil, nil, "terra")
	luna := buildCell(t, store.CellKey{Arm: store.ArmMemory, Extractor: store.ExtLuna}, nil, nil, "luna")
	if err := store.SameCorpus(raw.id, terra.id, luna.id); err != nil {
		t.Fatal(err)
	}
	if raw.id.Belief != nil || raw.id.ExtractionConfigID != "" || raw.id.ExtractionReportSHA != "" || raw.id.Evidence.ID == "" {
		t.Fatalf("raw identity: %+v", raw.id)
	}
	if terra.id.Belief == nil || terra.id.Evidence.ID == "" || terra.id.ExtractionConfigID != "cfg-terra" || terra.id.Holes != 2 {
		t.Fatalf("hybrid identity: %+v", terra.id)
	}
	if luna.id.Belief == nil || luna.id.Evidence.ID != "" {
		t.Fatalf("memory cell builds beliefs only: %+v", luna.id)
	}
	if raw.id.LogicalSourceSHA != terra.id.LogicalSourceSHA || terra.id.LogicalSourceSHA != luna.id.LogicalSourceSHA || !raw.id.LogicalSourceSHA.Valid() {
		t.Fatal("logical source identity must not depend on extractor")
	}
	if raw.id.SnapshotSHA == terra.id.SnapshotSHA || raw.id.ScopeSHA != scopeSHA {
		t.Fatalf("snapshot/scope: %v %v", raw.id.SnapshotSHA, raw.id.ScopeSHA)
	}
	ids := map[ident.SHA256]bool{raw.id.ID(): true, terra.id.ID(): true, luna.id.ID(): true}
	if len(ids) != 3 || !raw.id.ID().Valid() {
		t.Fatal("store identities must differ")
	}
	// raw refuses extraction pins, memory cells demand them
	ctx := context.Background()
	b := raw.b
	b.Extraction = store.ExtractionPin{ConfigID: "x"}
	if _, err := store.Build(ctx, raw.svc, b, store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}); err == nil {
		t.Fatal("raw accepted an extraction pin")
	}
	b = luna.b
	b.Extraction = store.ExtractionPin{}
	if _, err := store.Build(ctx, luna.svc, b, store.CellKey{Arm: store.ArmMemory, Extractor: store.ExtLuna}); err == nil {
		t.Fatal("memory cell accepted no extraction pin")
	}
}

func TestG02SameCorpusRejectsDifferentSourcesOrScope(t *testing.T) {
	a := buildCell(t, store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}, nil, nil, "")
	extra := g3fx.Conv{Ext: "conv-c", Msgs: []g3fx.Msg{{ID: "m7", Role: "user", Text: "ещё один разговор", Time: 1700003000}}}
	b := buildCell(t, store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}, []g3fx.Conv{extra}, nil, "")
	if ident.CodeOf(store.SameCorpus(a.id, b.id)) != ident.CodeScopeMismatch {
		t.Fatal("different logical sources accepted")
	}
	c := a.id
	c.ScopeSHA = ident.HashBytes([]byte("other-scope"))
	if ident.CodeOf(store.SameCorpus(a.id, c)) != ident.CodeScopeMismatch {
		t.Fatal("different scopes accepted")
	}
}

func TestG03VerifyDetectsEveryDrift(t *testing.T) {
	ctx := context.Background()
	h := buildCell(t, store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtTerra}, nil, nil, "terra")
	if err := store.Verify(ctx, h.svc, h.b, h.id); err != nil {
		t.Fatalf("clean verify: %v", err)
	}
	other := h.b
	other.Scope.ScopeSHA = ident.HashBytes([]byte("someone else"))
	if err := store.Verify(ctx, h.svc, other, h.id); ident.CodeOf(err) != ident.CodeScopeMismatch {
		t.Fatalf("scope binding differing from the identity: %v", err)
	}
	// a rebuilt belief generation is a different generation: refusal, not a silent rebuild
	g, err := h.svc.ActiveBeliefGeneration(ctx, g3fx.Owner(), g3fx.Space, model.GenerationBeliefVector)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.BuildBeliefIndex(ctx, g3fx.Owner(), model.BuildRequest{SpaceID: g3fx.Space, Kind: model.GenerationBeliefVector, ExpectedActive: g.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(ctx, h.svc, h.b, h.id); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("generation change: %v", err)
	}
	// a changed identity record (watermark) is drift too
	w := h.id
	w.CorpusWM++
	if err := store.Verify(ctx, h.svc, h.b, w); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("watermark: %v", err)
	}
}
