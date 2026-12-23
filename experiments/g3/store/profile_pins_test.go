package store_test

import (
	"context"
	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"testing"
)

func TestVerifyProfilePins(t *testing.T) {
	h := buildCell(t, store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtTerra}, nil, nil, "terra")
	for _, name := range []string{"embedding_settings", "reranker_settings", "reranker_profile", "search_pool", "snapshot"} {
		t.Run(name, func(t *testing.T) {
			b := h.b
			switch name {
			case "embedding_settings":
				b.Embedding.SettingsSHA = ident.HashBytes([]byte("changed"))
			case "reranker_settings":
				b.Reranker.SettingsSHA = ident.HashBytes([]byte("changed"))
			case "reranker_profile":
				b.Reranker.ID = string(ident.HashBytes([]byte("changed")))
			case "search_pool":
				b.Search.DenseTopK = 1
				b.Search.MaxPairs = 1
			case "snapshot":
				b.SnapshotSHA = ident.HashBytes([]byte("changed"))
			}
			if err := store.Verify(context.Background(), h.svc, b, h.id); err == nil {
				t.Fatal("Verify accepted changed " + name)
			}
		})
	}
}

func TestLiveMemoryChange(t *testing.T) {
	h := buildCell(t, store.CellKey{Arm: store.ArmMemory, Extractor: store.ExtTerra}, nil, nil, "terra")
	ws := g3fx.Beliefs(h.src, "new")
	ws[0].RequestID = "sol-later-belief"
	ws[0].SpaceID = g3fx.Space
	if _, err := h.svc.(*minerva.Service).Remember(context.Background(), g3fx.Owner(), ws[0]); err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(context.Background(), h.svc, h.b, h.id); err == nil {
		t.Error("Verify accepted memory change after index build")
	}
	newer, err := store.Build(context.Background(), h.svc, h.b, h.id.Cell)
	if err != nil {
		t.Fatal(err)
	}
	if newer.Belief.ID == h.id.Belief.ID {
		t.Error("Build reused stale belief generation after a new belief")
	}
}

func TestSameCorpusPreservesRoleAndTime(t *testing.T) {
	a := buildCell(t, store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}, nil, nil, "")
	cs := g3fx.DemoConvs()
	cs[0].Msgs[0].Role = "assistant"
	cs[0].Msgs[0].Time += 3600
	src := g3fx.NewSource(t, cs)
	b := src.Binding(src.Scope("cal", scopeSHA))
	svc, err := store.Open(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	id, err := store.Build(context.Background(), svc, b, a.id.Cell)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SameCorpus(a.id, id); err == nil {
		t.Fatal("SameCorpus accepted different source actor/time")
	}
}
