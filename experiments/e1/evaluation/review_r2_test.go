package evaluation

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/harness"
	"github.com/YegorMy/minerva/model"
)

// P2: reviewer-visible citation refs/quotes differ structurally by arm. Arm C cites canonical
// projector chunks; A/B cite the short quote spans of admitted records. A reviewer who sees
// ref ranges and quote text can separate C from A/B (and often A from B by span granularity).
func TestBlindCitationContextHidesSpanShape(t *testing.T) {
	l, o, _ := readyFixture(t)
	p, err := Prepare(context.Background(), l, o)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ReviewResults(l, o.RunDir, receipt(t, o.RunDir))
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		var pl struct {
			Memory []struct {
				Sources []model.SpanRef `json:"sources"`
			} `json:"memory"`
		}
		if err := json.Unmarshal(p.Rows[i].Retrieval.Packed.Payload, &pl); err != nil || len(pl.Memory) == 0 {
			t.Fatal(err, "no memory for", rows[i].Key)
		}
		rows[i].Status = "accepted"
		rows[i].Answer = &harness.Answer{Answer: "Amber is ready.", Citations: pl.Memory[0].Sources}
	}
	gold, seed := blindFixture(t, l)
	out := filepath.Join(t.TempDir(), "blind")
	if _, err := WriteBlind(l, rows, gold, seed, out); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(out, "review", "packets.jsonl"))
	shapes := map[string]bool{}
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var pk BlindPacket
		if err := artifact.DecodeStrict(line, &pk); err != nil {
			t.Fatal(err)
		}
		shapes[string(mustJSON(t, pk.CitationContexts))] = true
		if len(pk.CitationContexts) != 1 || pk.CitationContexts[0].Text != "Synthetic amber is ready." {
			t.Fatal("incorrect normalized context")
		}
	}
	if len(shapes) > 1 {
		t.Fatalf("packets show %d distinct citation shapes -> arm inferable: %v", len(shapes), shapes)
	}
}

func receipt(t *testing.T, dir string) string {
	t.Helper()
	s, e := ReceiptSHA256(dir)
	if e != nil {
		t.Fatal(e)
	}
	return s
}

func TestExistingPlanCannotResealMissingReceipt(t *testing.T) {
	l, o, e := readyFixture(t)
	if _, err := Prepare(context.Background(), l, o); err != nil {
		t.Fatal(err)
	}
	calls := e.n
	if err := os.Remove(filepath.Join(o.RunDir, "RETRIEVAL-RECEIPT.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(context.Background(), l, o); err == nil {
		t.Fatal("resealed completed plan without original receipt")
	}
	if e.n != calls {
		t.Fatal("dispatched before detecting missing receipt")
	}
}

func TestExpectedReceiptIsRequiredAndDetectsReplacedSeal(t *testing.T) {
	l, o, e := readyFixture(t)
	p, err := Prepare(context.Background(), l, o)
	if err != nil {
		t.Fatal(err)
	}
	expected := receipt(t, o.RunDir)
	if _, err = ReadPlan(l, o.RunDir, ""); err == nil {
		t.Fatal("accepted no expected receipt")
	}
	// Replace plan, row and local receipt coherently. The externally retained hash must reject this.
	p.Rows[0].Retrieval.DenseScores[0] += 1
	key, _ := artifact.HashArray("e1-case-key/1", p.Rows[0].Key)
	pin(t, filepath.Join(o.RunDir, "rows", key, "RESULT.json"), mustJSON(t, p.Rows[0]))
	pin(t, filepath.Join(o.RunDir, "RETRIEVAL-PLAN.json"), mustJSON(t, p))
	r, err := expectedReceipt(o.RunDir, p)
	if err != nil {
		t.Fatal(err)
	}
	pin(t, filepath.Join(o.RunDir, "RETRIEVAL-RECEIPT.json"), mustJSON(t, r))
	calls := e.n
	if _, err = ReadPlan(l, o.RunDir, expected); err == nil {
		t.Fatal("changed seal accepted")
	}
	if _, err = ReviewResults(l, o.RunDir, expected); err == nil {
		t.Fatal("blind source accepted changed seal")
	}
	if _, err = RunAnswers(context.Background(), l, o.RunDir, expected, false); err == nil {
		t.Fatal("answer accepted changed seal")
	}
	if e.n != calls {
		t.Fatal("verification dispatched")
	}
}

func TestSchemaCorruptionIsNotTornRetrieval(t *testing.T) {
	l, o, e := readyFixture(t)
	p, err := Prepare(context.Background(), l, o)
	if err != nil {
		t.Fatal(err)
	}
	calls := e.n
	key, _ := artifact.HashArray("e1-case-key/1", p.Rows[0].Key)
	dir := filepath.Join(o.RunDir, "rows", key)
	pin(t, filepath.Join(dir, "RESULT.json"), []byte(`{"status":"ready","unexpected":"changed"}`))
	os.Remove(filepath.Join(o.RunDir, "RETRIEVAL-PLAN.json"))
	os.Remove(filepath.Join(o.RunDir, "RETRIEVAL-RECEIPT.json"))
	if _, err = Prepare(context.Background(), l, o); err == nil {
		t.Fatal("schema corruption downgraded")
	}
	if _, err = os.Stat(filepath.Join(dir, "RECOVERED.json")); !os.IsNotExist(err) {
		t.Fatal("made recovery from decodable corruption")
	}
	if e.n != calls {
		t.Fatal("corruption retried")
	}
}

func TestProtocolErrorGroupsAndBlindSufficiency(t *testing.T) {
	l, _, _ := readyFixture(t)
	l.Manifest.Schedule = append(l.Manifest.Schedule, harness.CaseKey{CaseID: "q", Arm: "A", ReplicateID: "r1"})
	rows := []ReviewAnswer{}
	for _, key := range l.Manifest.Schedule {
		rows = append(rows, ReviewAnswer{Key: key, Status: "accepted", Answer: &harness.Answer{Abstained: true, Citations: []model.SpanRef{}}, ProtocolErrorsByClass: map[string]int{}})
	}
	rows[0].ProtocolErrors = 2
	rows[0].ProtocolErrorsByClass["invalid_answer"] = 2
	rows[3].ProtocolErrors = 1
	rows[3].ProtocolErrorsByClass["duplicate_citation"] = 1
	gold, seed := blindFixture(t, l)
	out := filepath.Join(t.TempDir(), "blind")
	report, err := WriteBlind(l, rows, gold, seed, out)
	if err != nil {
		t.Fatal(err)
	}
	ratings := RatingsFile{Schema: "e1-blind-ratings/1", PacketsSHA256: report.PacketsSHA256, Rows: []Rating{}}
	path := filepath.Join(t.TempDir(), "ratings.json")
	pin(t, path, mustJSON(t, ratings))
	scores, err := Score(l, out, gold, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(scores.ProtocolErrors) != 4 {
		t.Fatal("merged repeats")
	}
	a0, a1 := scores.ProtocolErrors[0], scores.ProtocolErrors[3]
	if a0.ErrorAttempts != 2 || a1.ErrorAttempts != 1 || a0.ReplicateID != "r0" || a1.ReplicateID != "r1" || a0.RowFraction != 1 || a1.ByClass["duplicate_citation"] != 1 {
		t.Fatalf("bad groups: %+v", scores.ProtocolErrors)
	}
	raw, _ := os.ReadFile(filepath.Join(out, "review", "packets.jsonl"))
	var first BlindPacket
	if err = artifact.DecodeStrict(bytes.Split(raw, []byte("\n"))[0], &first); err != nil {
		t.Fatal(err)
	}
	yes := true
	ratings.Rows = []Rating{{PacketID: first.PacketID, Status: "scored", Correct: &yes, CitationsSufficient: &yes, Reviewer: "human", Rationale: "test"}}
	pin(t, path, mustJSON(t, ratings))
	if _, err = Score(l, out, gold, path); err == nil {
		t.Fatal("blind context used as exact citation evidence")
	}
}
