package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
)

// Opt in on a disposable clone. The marker is created by the operator alongside
// the cloned DB. This test imports synthetic events and writes a populated graph.
func TestCardSurfaceLatencyOnClone(t *testing.T) {
	data := os.Getenv("MINERVA_CARD_BENCH_CLONE")
	if data == "" {
		t.Skip("set MINERVA_CARD_BENCH_CLONE to a disposable database clone")
	}
	if _, err := os.Stat(filepath.Join(data, ".card-surface-benchmark")); err != nil {
		t.Fatal("missing disposable clone marker")
	}
	emb, err := loadEmbedder(os.Getenv("MINERVA_CARD_BENCH_EMBED"), false, "query")
	if err != nil {
		t.Fatal(err)
	}
	opts, err := serveOptions(commandOptions{rerankConfig: os.Getenv("MINERVA_CARD_BENCH_RERANK")}, emb)
	if err != nil {
		t.Fatal(err)
	}
	svc, _ := startTestOwner(t, &evEnv{data: data}, nil, nil, opts...)
	cl, err := ownerclient.Open(t.Context(), data)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	const space = "owner"
	const origin = "surface-latency-fixture"
	owner := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	agent := model.Auth{Principal: "agent:load", Spaces: []string{space}, Writable: true}
	key := fmt.Sprintf("surface%d", time.Now().UnixNano())
	dir := t.TempDir()
	journal := filepath.Join(dir, key+".jsonl")
	file, err := os.Create(journal)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	enc := json.NewEncoder(file)
	seq := 0
	appendRows := func(n int) error {
		for range n {
			seq++
			row := map[string]any{"conversation_id": key, "event_id": fmt.Sprintf("e%06d", seq), "turn_id": "t0001", "role": "owner", "kind": "message", "time": time.Now().UTC().Format(time.RFC3339Nano), "text": "synthetic surface workload " + key + "direct"}
			if seq == 1 {
				row["role"], row["kind"] = "system", "conversation_start"
				row["data"] = map[string]string{"format": "aluna-journal/1"}
				delete(row, "text")
			}
			if err := enc.Encode(row); err != nil {
				return err
			}
		}
		return nil
	}
	if err = appendRows(2); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.SyncOnce(t.Context(), owner, "aluna", origin, space, journal); err != nil {
		t.Fatal(err)
	}
	source := model.CardBasis{TaskSourceChoice: model.TaskSourceChoice{Kind: "ref", Ref: &model.SourceRef{EventID: app.EventID(space, "aluna", origin, aluna.SessionKey(key), "e000002"), Revision: 1}}}
	project, err := svc.WriteOwnerContext(t.Context(), owner, model.ContextWrite{SpaceID: space, Name: key, Action: "create"})
	if err != nil {
		t.Fatal(err)
	}
	src := []model.CardBasis{source}
	w := model.CardWrite{SpaceID: space, SessionID: key, Action: "publish", Kind: "person", Sources: src}
	amb := key + "namesake"
	direct := key + "direct"
	first, directID := "", ""
	for i := range 256 {
		w.Title = fmt.Sprintf("%s person %d", key, i)
		w.RequestID = w.Title
		w.Aliases = nil
		w.DistinctFrom = nil
		switch i {
		case 0:
			w.Aliases = []string{direct}
		case 1:
			w.Aliases = []string{amb}
		case 2:
			w.Aliases = []string{amb}
			w.DistinctFrom = []string{first}
		}
		rec, err := svc.WriteCard(t.Context(), agent, model.CardMutation{CardWrite: w})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			directID = rec.Card.ID
		}
		if i == 1 {
			first = rec.Card.ID
		}
	}
	// The direct person has more than 32 events in the area: three cards are returned.
	const events = 40
	w.Kind, w.Aliases, w.DistinctFrom = "event", nil, nil
	w.EventStatus, w.Date = "happened", &model.CardDate{From: "2026-11-09", To: "2026-11-12", Precision: "day"}
	for i := range events {
		w.Title = fmt.Sprintf("%s event %d", key, i)
		w.RequestID = w.Title
		w.Links = []model.CardLink[model.CardBasis]{{Kind: "participant", TargetID: directID, Sources: src}, {Kind: "context", TargetID: project.ID, Sources: src}}
		if _, err := svc.WriteCard(t.Context(), agent, model.CardMutation{CardWrite: w}); err != nil {
			t.Fatal(err)
		}
	}
	queries := []string{"empty", "direct", "homonym", "name+area"}
	req := []model.SurfaceCardsRequest{{}, {Text: direct}, {Text: amb}, {Text: direct, ContextIDs: []string{project.ID}}}
	var times [4][]float64
	ctx, stop := context.WithTimeout(t.Context(), 120*time.Second)
	defer stop()
	var wg sync.WaitGroup
	defer func() { stop(); wg.Wait() }()
	var imported, searches atomic.Int64
	fail := make(chan error, 2)
	wg.Go(func() {
		for ctx.Err() == nil {
			if e := appendRows(16); e != nil {
				fail <- e
				return
			}
			r, e := svc.SyncOnce(ctx, owner, "aluna", origin, space, journal)
			if e != nil {
				if ctx.Err() == nil {
					fail <- e
				}
				return
			}
			imported.Add(int64(r.Created))
			time.Sleep(10 * time.Millisecond)
		}
	})
	wg.Go(func() {
		for ctx.Err() == nil {
			r, e := cl.SearchEvidence(ctx, model.SearchEvidenceRequest{SpaceID: space, Query: "проверка работы поиска", MaxItems: 3, MaxTokens: 500})
			if ctx.Err() != nil {
				return
			}
			if e != nil {
				fail <- e
				return
			}
			if len(r.Hits) == 0 || r.Coverage.Rerank == nil || r.Coverage.Rerank.Status != model.RerankOK {
				fail <- fmt.Errorf("background search returned %s, %d results", r.Status, len(r.Hits))
				return
			}
			searches.Add(1)
		}
	})
	want := []int{0, 1, 2, 3} // the last is the person plus two linked events
	for i := 0; i < 400 || searches.Load() < 3 || imported.Load() == 0; i++ {
		select {
		case e := <-fail:
			t.Fatal(e)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		default:
		}
		j := i % 4
		r := req[j]
		r.SpaceID = space
		r.ConversationID = key
		start := time.Now()
		res, e := cl.SurfaceCards(ctx, r)
		if e != nil {
			t.Fatal(e)
		}
		times[j] = append(times[j], float64(time.Since(start))/float64(time.Millisecond))
		if len(res.Cards) != want[j] {
			t.Fatalf("%s: got %d cards, want %d", queries[j], len(res.Cards), want[j])
		}
		time.Sleep(5 * time.Millisecond)
	}
	for i, label := range queries {
		v := times[i]
		sort.Float64s(v)
		p95 := v[int(math.Ceil(.95*float64(len(v))))-1]
		t.Logf("%s n=%d p50=%.2fms p95=%.2fms", label, len(v), v[(len(v)-1)/2], p95)
		if p95 > 150 {
			t.Errorf("%s exceeded 150 ms", label)
		}
	}
	t.Logf("simultaneous imported events=%d completed searches=%d graph=%d cards; workloads=%s", imported.Load(), searches.Load(), 256+events, strings.Join(queries, ","))
}
