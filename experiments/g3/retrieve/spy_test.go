package retrieve_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
)

var scopeSHA = ident.HashBytes([]byte("scope-cal"))

// spy counts product API calls and records every request as JSON; canned results replace the
// real answer of one API when set.
type spy struct {
	retrieve.Service
	mu       sync.Mutex
	calls    map[string]int
	reqs     []string
	search   *model.SearchEvidenceResult
	recall   *model.RecallResult
	evidence *model.EvidenceResult
	evReqs   []model.EvidenceRequest
	rcReqs   []model.RecallRequest
	seReqs   []model.SearchEvidenceRequest
}

func newSpy(s retrieve.Service) *spy { return &spy{Service: s, calls: map[string]int{}} }

func (s *spy) note(name string, req any) {
	b, _ := json.Marshal(req)
	s.mu.Lock()
	s.calls[name]++
	s.reqs = append(s.reqs, name+" "+string(b))
	s.mu.Unlock()
}

func (s *spy) SearchEvidence(ctx context.Context, a model.Auth, r model.SearchEvidenceRequest) (model.SearchEvidenceResult, error) {
	s.note("search", r)
	s.seReqs = append(s.seReqs, r)
	if s.search != nil {
		return *s.search, nil
	}
	return s.Service.SearchEvidence(ctx, a, r)
}

func (s *spy) Recall(ctx context.Context, a model.Auth, r model.RecallRequest) (model.RecallResult, error) {
	s.note("recall", r)
	s.rcReqs = append(s.rcReqs, r)
	if s.recall != nil {
		return *s.recall, nil
	}
	return s.Service.Recall(ctx, a, r)
}

func (s *spy) Evidence(ctx context.Context, a model.Auth, r model.EvidenceRequest) (model.EvidenceResult, error) {
	s.note("evidence", r)
	s.evReqs = append(s.evReqs, r)
	if s.evidence != nil {
		return *s.evidence, nil
	}
	return s.Service.Evidence(ctx, a, r)
}

func (s *spy) OpenSpan(ctx context.Context, a model.Auth, r model.SpanRef) (model.SpanQuote, error) {
	s.note("openspan", r)
	return s.Service.OpenSpan(ctx, a, r)
}

func (s *spy) total() int {
	n := 0
	for _, c := range s.calls {
		n += c
	}
	return n
}

type cell struct {
	src *g3fx.Source
	b   store.StoreBinding
	svc *minerva.Service
	id  store.StoreIndexIdentity
	key store.CellKey
	spy *spy
}

// newCell builds a synthetic store for key. tag "" means no beliefs (raw).
func newCell(t *testing.T, key store.CellKey, tag string, holes int, planUnknown bool) *cell {
	t.Helper()
	src := g3fx.NewSource(t, g3fx.DemoConvs())
	if tag != "" {
		src.Remember(t, g3fx.Beliefs(src, tag)...)
	}
	b := src.Binding(src.Scope("cal", scopeSHA))
	if key.Arm != store.ArmRaw {
		b.Extraction = store.ExtractionPin{ConfigID: "cfg-" + tag, JobID: "job", ReportSHA: ident.HashBytes([]byte(tag)), Holes: holes, PlanUnknown: planUnknown}
	}
	svc, err := store.Open(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	id, err := store.Build(context.Background(), svc, b, key)
	if err != nil {
		t.Fatal(err)
	}
	return &cell{src: src, b: b, svc: svc, id: id, key: key, spy: newSpy(svc)}
}

type failingReranker struct{ rerank.Reranker }

func (failingReranker) Rerank(context.Context, string, []string) ([]float64, model.RerankUsage, error) {
	return nil, model.RerankUsage{}, errors.New("synthetic reranker outage")
}
