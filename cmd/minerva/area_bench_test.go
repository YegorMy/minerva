package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
	"github.com/YegorMy/minerva/policy"
)

// Each method gets a freshly opened owner with 128 children, one open task
// per child, and a real Aluna JSONL import on the same store.
func BenchmarkAreaNavigationUnderImport(b *testing.B) {
	for _, notes := range []int{0, 24} {
		b.Run(fmt.Sprintf("%d_notes", notes), func(b *testing.B) { benchmarkAreaReads(b, notes) })
	}
}

func benchmarkAreaReads(b *testing.B, notes int) {
	methods := []string{"area_tree", "context_find"}
	if notes > 0 {
		methods = append(methods, "items")
	}
	for _, method := range methods {
		b.Run(method, func(b *testing.B) {
			ctx := b.Context()
			env := &evEnv{data: filepath.Join(b.TempDir(), "data")}
			writer := model.Auth{Principal: "agent:aluna", Spaces: []string{"personal"}, Writable: true}
			seed, err := minerva.Open(ctx, env.data)
			if err != nil {
				b.Fatal(err)
			}
			dir := b.TempDir()
			var journal strings.Builder
			for i := range 256 {
				fmt.Fprintf(&journal, "{\"conversation_id\":\"import\",\"event_id\":\"e%06d\",\"turn_id\":\"t%04d\",\"role\":\"owner\",\"kind\":\"message\",\"time\":\"2026-11-19T19:28:00Z\",\"text\":\"проверка импорта %d\"}\n", i+1, i+1, i+1)
			}
			if err := os.WriteFile(filepath.Join(dir, "import.jsonl"), []byte(journal.String()), 0600); err != nil {
				b.Fatal(err)
			}
			if _, err := seed.SyncOnce(ctx, writer, "aluna", "seed", "personal", dir); err != nil {
				b.Fatal(err)
			}
			page, err := seed.SearchSources(ctx, writer, model.SearchQuery{SpaceID: "personal", Text: "проверка", Limit: 1})
			if err != nil || len(page.Results) != 1 {
				b.Fatal("fixture source", err)
			}
			source := model.TaskSourceChoice{Kind: model.TaskSourceRef, Ref: &page.Results[0].Ref}
			around, err := seed.SourceAround(ctx, writer, model.SourceAroundRequest{Ref: *source.Ref})
			if err != nil || len(around.Items) == 0 || len(around.Items[0].Parts) == 0 {
				b.Fatal("fixture citation", err)
			}
			part := around.Items[0].Parts[0]
			citations := []model.NoteCitation{{Span: part.Ref, Quote: part.Text}}
			root, err := seed.WriteOwnerContext(ctx, writer, model.ContextWrite{Action: "create", Name: "Центр", SpaceID: "personal"})
			if err != nil {
				b.Fatal(err)
			}
			for i := range 128 {
				name := fmt.Sprintf("Область %03d", i)
				child, err := seed.WriteOwnerContext(ctx, writer, model.ContextWrite{Action: "create", Name: name, ParentIDs: []string{root.ID}, SpaceID: "personal", RequestID: name, Source: &model.TaskSourceChoice{Kind: "self"}})
				if err != nil {
					b.Fatal(err)
				}
				_, err = seed.WriteAgentNote(ctx, writer, model.AgentNoteWrite{Action: "create", ContextID: child.ID, SpaceID: "personal", SessionID: "bench", RequestID: name, RecordKind: "plan", Assignee: "self", Statement: "Проверить " + name, TransitionSource: &source})
				if err != nil {
					b.Fatal(err)
				}
				home := child.ID
				if method == "items" {
					home = root.ID
				}
				if method == "area_tree" {
					_, err := seed.EditTag(ctx, writer, model.TagEdit{SpaceID: "personal", Kind: "area", ID: child.ID, Op: "tag", Tag: "rust", RequestID: "tag-" + name, Source: &model.TaskSourceChoice{Kind: "self"}})
					if err != nil {
						b.Fatal(err)
					}
				}
				for j := range notes {
					label := fmt.Sprintf("Решение %d, %s", j, name)
					_, err := seed.WriteAgentNote(ctx, writer, model.AgentNoteWrite{Action: "create", ContextID: home, SpaceID: "personal", SessionID: "bench", RequestID: label, RecordKind: "decision", Statement: label, Citations: citations})
					if err != nil {
						b.Fatal(err)
					}
				}
			}
			if err := seed.Close(); err != nil {
				b.Fatal(err)
			}
			entered := make(chan struct{})
			var once sync.Once
			svc, _ := startTestOwner(b, env, nil, nil, minerva.WithPolicyGate(policy.GateFunc(func(ctx context.Context, r policy.Request) error {
				if r.Operation == policy.SourceIngest && r.ObjectID != "" {
					once.Do(func() { close(entered) })
				}
				return nil
			})))
			window, err := ownerclient.OpenForAgent(ctx, env.data, "aluna")
			if err != nil {
				b.Fatal(err)
			}
			defer window.Close()
			stop, done := make(chan struct{}), make(chan error, 1)
			go func() {
				for batch := 0; ; batch++ {
					receipt, err := svc.SyncOnce(ctx, writer, "aluna", fmt.Sprint("bench", batch), "personal", dir)
					if err == nil && receipt.Created == 0 {
						err = fmt.Errorf("empty fixture import: %+v", receipt)
					}
					if err != nil {
						done <- err
						return
					}
					select {
					case <-stop:
						done <- nil
						return
					default:
					}
				}
			}()
			select {
			case <-entered:
			case err := <-done:
				b.Fatal(err)
			case <-time.After(10 * time.Second):
				close(stop)
				<-done
				b.Fatal("import did not start")
			}
			defer func() {
				close(stop)
				if err := <-done; err != nil {
					b.Error(err)
				}
			}()
			read := func() {
				if method == "area_tree" {
					page, err := window.AreaTree(ctx, model.AreaTreeRequest{SpaceID: "personal", AreaID: root.ID})
					if err != nil || len(page.Children) != 12 || page.Children[0].OpenTasks != 1 || page.Children[0].Notes != notes || !slices.Contains(page.Children[0].Tags, "rust") || len([]rune(page.Block)) > 3000 {
						b.Fatalf("area_tree: %v, %d rows", err, len(page.Children))
					}
				} else if method == "items" {
					page, err := window.AreaTree(ctx, model.AreaTreeRequest{SpaceID: "personal", AreaID: root.ID, View: "items"})
					if err != nil || len(page.Items) != 12 || page.NextCursor == "" || page.Items[0].Placement.Version != 1 {
						b.Fatalf("items: %v, %d rows", err, len(page.Items))
					}
				} else {
					page, err := window.FindOwnerContexts(ctx, model.ContextLookup{SpaceID: "personal"})
					if err != nil || len(page.Candidates) != 12 {
						b.Fatalf("context_find: %v, %d rows", err, len(page.Candidates))
					}
				}
			}
			start := time.Now()
			read()
			cold := time.Since(start)
			var warm []time.Duration
			for b.Loop() {
				start = time.Now()
				read()
				warm = append(warm, time.Since(start))
			}
			slices.Sort(warm)
			ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
			b.ReportMetric(ms(cold), "cold-ms")
			b.ReportMetric(ms(warm[(len(warm)-1)/2]), "warm-p50-ms")
			b.ReportMetric(ms(warm[(95*len(warm)+99)/100-1]), "warm-p95-ms")
		})
	}
}
