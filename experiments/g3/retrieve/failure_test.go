package retrieve_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/model"
)

func retrieveErr(t *testing.T, c *cell, q question.Question) (retrieve.Candidates, *retrieve.RetrievalError) {
	t.Helper()
	got, err := retrieve.Retrieve(context.Background(), c.spy, retrieve.DefaultH1(), c.b, c.id, c.key, q)
	var re *retrieve.RetrievalError
	if err != nil && !errors.As(err, &re) {
		t.Fatalf("unexpected error type: %v", err)
	}
	return got, re
}

func TestG05FailedAndUnavailableRoutesAreErrorsNotAbsence(t *testing.T) {
	for _, status := range []string{"route_failed", "route_unavailable"} {
		t.Run(status, func(t *testing.T) {
			c := newCell(t, rawKey, "", 0, false)
			c.spy.search = &model.SearchEvidenceResult{Status: status}
			got, re := retrieveErr(t, c, qZimorodok)
			if re == nil || re.Code != ident.CodeRetrievalFailed || re.Route == "" {
				t.Fatalf("want retrieval_failed, got %+v", re)
			}
			if len(got.Raw)+len(got.Memory)+len(got.Evidence) != 0 {
				t.Fatal("candidates returned with a failed route")
			}
			// no fallback: nothing else was tried
			if c.spy.total() != 1 {
				t.Fatalf("fallback calls: %v", c.spy.calls)
			}
		})
	}
}

func TestG05RerankFailureOfTheRealRouteIsNotNoMatches(t *testing.T) {
	c := newCell(t, rawKey, "", 0, false)
	c.svc.Close()
	c.b.Rerank = failingReranker{c.b.Rerank}
	svc, err := store.Open(context.Background(), c.b)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	c.spy = newSpy(svc)
	_, re := retrieveErr(t, c, qZimorodok)
	if re == nil || re.Code != ident.CodeRetrievalFailed {
		t.Fatalf("rerank failure was swallowed: %+v", re)
	}
}

func TestG05HonestEmptyAndPartialResults(t *testing.T) {
	// empty rerank result: honest no_matches, empty context, no error
	c := newCell(t, rawKey, "", 0, false)
	c.spy.search = &model.SearchEvidenceResult{Status: "no_matches_in_searched_slice"}
	got, re := retrieveErr(t, c, qZimorodok)
	if re != nil || len(got.Raw) != 0 {
		t.Fatalf("empty: %+v %v", got, re)
	}
	pc, _ := retrieve.Pack(retrieve.DefaultH1(), got)
	if pc.Reason != retrieve.ReasonNoMatches || pc.Delivered != 0 {
		t.Fatalf("reason %s", pc.Reason)
	}
	// partial: items are kept and the partial route is visible
	real := newCell(t, rawKey, "", 0, false)
	full, err := real.svc.SearchEvidence(context.Background(), g3fx.Owner(), model.SearchEvidenceRequest{SpaceID: g3fx.Space, Query: qZimorodok.Query, Strategy: model.StrategyDenseRerankV1})
	if err != nil || len(full.Hits) == 0 {
		t.Fatalf("seed search: %v %+v", err, full)
	}
	full.Status = "partial_index"
	full.Coverage.Truncated = true
	full.Coverage.TruncationReason = "candidate_limit"
	real.spy.search = &full
	got, re = retrieveErr(t, real, qZimorodok)
	if re != nil || len(got.Raw) == 0 {
		t.Fatalf("partial dropped items: %+v %v", got, re)
	}
	var partial bool
	for _, r := range got.Routes {
		partial = partial || r.Partial && r.Limit != ""
	}
	if !partial {
		t.Fatalf("partial route invisible: %+v", got.Routes)
	}
}

func TestG05EvidenceTruncationAndHolesAreCoverageNotAbsence(t *testing.T) {
	c := newCell(t, hybridKey, "terra", 3, true)
	c.spy.evidence = &model.EvidenceResult{Truncated: true, TruncationReason: model.TruncatedItems, NoContinuation: "single page", Items: nil}
	got := run(t, c, question.Question{ID: "q005", Query: "владелец любит зелёный чай редактор vim"})
	if got.Holes != 3 || !got.PlanUnknown {
		t.Fatalf("holes/plan_unknown lost: %+v", got)
	}
	var ev bool
	for _, r := range got.Routes {
		ev = ev || r.Route == "evidence" && r.Partial
	}
	if !ev {
		t.Fatalf("evidence truncation not recorded: %+v", got.Routes)
	}
	empty := retrieve.Candidates{Holes: got.Holes, PlanUnknown: got.PlanUnknown}
	pc, _ := retrieve.Pack(retrieve.DefaultH1(), empty)
	if pc.Reason != retrieve.ReasonPartialEmpty {
		t.Fatalf("holes with no items must not read as no_matches: %s", pc.Reason)
	}
}

func TestG05ChangedGenerationRefusesBeforeAnyCall(t *testing.T) {
	c := newCell(t, hybridKey, "terra", 0, false)
	g, err := c.svc.ActiveBeliefGeneration(context.Background(), g3fx.Owner(), g3fx.Space, model.GenerationBeliefVector)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.svc.BuildBeliefIndex(context.Background(), g3fx.Owner(), model.BuildRequest{SpaceID: g3fx.Space, Kind: model.GenerationBeliefVector, ExpectedActive: g.ID}); err != nil {
		t.Fatal(err)
	}
	_, re := retrieveErr(t, c, qZimorodok)
	if re == nil || re.Code != ident.CodeIdentityDrift {
		t.Fatalf("stale generation: %+v", re)
	}
	if c.spy.total() != 0 {
		t.Fatalf("calls made on a drifted store: %v", c.spy.calls)
	}
}

func TestG05RetrievalRecordSurvivesReloadAndRefusesTamper(t *testing.T) {
	run := t.TempDir()
	huge := strings.Repeat("я", 9000)
	c := retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, huge)}, Holes: 2, PlanUnknown: true,
		Routes: []retrieve.RouteStatus{{Route: "search", Status: "partial", Partial: true, Limit: "budget"}}}
	pc, err := retrieve.Pack(retrieve.DefaultH1(), c)
	if err != nil || pc.Reason != retrieve.ReasonAllBudgetDropped {
		t.Fatalf("pack %v %s", err, pc.Reason)
	}
	rec := retrieve.RetrievalRecord{TaskID: "raw/q001", Question: "q001", QuerySHA: ident.HashBytes([]byte("q")), PolicyID: retrieve.DefaultH1().ID(), StoreID: ident.HashBytes([]byte("s"))}
	if err := retrieve.SaveRecord(run, pc, rec); err != nil {
		t.Fatal(err)
	}
	if err := retrieve.SaveRecord(run, pc, rec); ident.CodeOf(err) != ident.CodeExists {
		t.Fatalf("overwrite allowed: %v", err)
	}
	pc2, rec2, err := retrieve.LoadRecord(run, "raw/q001")
	if err != nil {
		t.Fatal(err)
	}
	if pc2.Reason != retrieve.ReasonAllBudgetDropped || pc2.Delivered != 0 || string(pc2.Payload) != string(pc.Payload) || pc2.PayloadSHA != pc.PayloadSHA ||
		rec2.PayloadSHA != pc.PayloadSHA || !rec2.MapSHA.Valid() || !rec2.DiagSHA.Valid() || rec2.Reason != pc.Reason || len(pc2.Diag.Oversized) != 1 || pc2.Diag.Holes != 2 || !pc2.Diag.PlanUnknown {
		t.Fatalf("reload lost data: %+v %+v", pc2, rec2)
	}
	// a delivered record round-trips its citation map
	ok, _ := retrieve.Pack(retrieve.DefaultH1(), retrieve.Candidates{Raw: []retrieve.RawItem{raw(1, "hello")}})
	if err := retrieve.SaveRecord(run, ok, retrieve.RetrievalRecord{TaskID: "raw/q002", Question: "q002"}); err != nil {
		t.Fatal(err)
	}
	okLoaded, _, err := retrieve.LoadRecord(run, "raw/q002")
	if err != nil {
		t.Fatal(err)
	}
	tg, found := okLoaded.Map.Resolve(okLoaded.Included[0])
	if !found || tg.Span == nil || *tg.Span != span(1) || tg.TextSHA != ident.HashBytes([]byte("hello")) {
		t.Fatalf("map after reload: %+v", tg)
	}
	// tampering any stage file is refused
	var files []string
	_ = filepath.WalkDir(run, func(p string, d os.DirEntry, _ error) error {
		if !d.IsDir() && strings.Contains(p, "q001") {
			files = append(files, p)
		}
		return nil
	})
	if len(files) < 3 {
		t.Fatalf("stage files: %v", files)
	}
	for _, f := range files {
		orig, _ := os.ReadFile(f)
		_ = os.Chmod(f, 0o600)
		_ = os.WriteFile(f, append(append([]byte{}, orig...), ' '), 0o600)
		if _, _, err := retrieve.LoadRecord(run, "raw/q001"); err == nil {
			t.Fatalf("tampered %s accepted", filepath.Base(f))
		}
		_ = os.WriteFile(f, orig, 0o600)
	}
	if _, _, err := retrieve.LoadRecord(run, "raw/q001"); err != nil {
		t.Fatalf("restored record: %v", err)
	}
}
