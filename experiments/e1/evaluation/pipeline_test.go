package evaluation

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/answerexec"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/harness"
	"github.com/YegorMy/minerva/runner"
)

type answerBackend struct{ p runner.Profile }

func (b answerBackend) Profile() runner.Profile { return b.p }
func (b answerBackend) Generate(context.Context, runner.Request) runner.Completion {
	one, zero := int64(1), int64(0)
	return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"answer":"","abstained":true,"citations":[]}`), Usage: runner.Usage{ProviderRequests: &one, InputTokens: &one, OutputTokens: &one, CacheReadTokens: &zero, CacheWriteTokens: &zero}}
}
func blindFixture(t *testing.T, l *Loaded) (string, string) {
	t.Helper()
	root := t.TempDir()
	g := GoldFile{Schema: "minerva-e1-gold-v1", Cases: []GoldCase{{ID: "q", FamilyID: "f", SnapshotID: "initial", SourceLanguage: "en", Query: "What is ready?", RequiredClaims: []string{"amber is ready"}, ProhibitedClaims: []string{"anything else"}, SupportGroups: [][]GoldRef{{{EventID: "e", Revision: 1, Start: 0, End: len("Synthetic amber is ready."), Text: "Synthetic amber is ready."}}}, Rubric: "The answer must identify amber."}}}
	gold := pin(t, filepath.Join(root, "gold.json"), mustJSON(t, g))
	seed := pin(t, filepath.Join(root, "seed"), bytes.Repeat([]byte{0x45}, 32))
	l.Manifest.GoldSHA256 = gold.SHA256
	l.Manifest.BlindSeed = seed.SHA256
	return gold.Path, seed.Path
}
func TestAnswerBlindScorePipeline(t *testing.T) {
	l, o, _ := readyFixture(t)
	p, err := Prepare(context.Background(), l, o)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ReviewResults(l, o.RunDir, receipt(t, o.RunDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Status != "unrun" {
			t.Fatal("absent run not unrun")
		}
	}
	opts := AnswerOptions(l, p, o.RunDir)
	opts.Backend = answerBackend{l.Manifest.AnswerProfile}
	if _, err = answerexec.Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	checkMixedModelLedger(t, l, o)
	rows, err = ReviewResults(l, o.RunDir, receipt(t, o.RunDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Status != "accepted" || !r.Answer.Abstained {
			t.Fatalf("bad result: %+v", r)
		}
	}
	// Downstream scoring preserves all execution classes in the full denominator.
	rows[1].Status = "error"
	rows[1].ErrorClass = "retrieval_failed"
	rows[1].Answer = nil
	rows[2].Status = "unrun"
	rows[2].Answer = nil
	gold, seed := blindFixture(t, l)
	out := filepath.Join(t.TempDir(), "blind")
	report, err := WriteBlind(l, rows, gold, seed, out)
	if err != nil {
		t.Fatal(err)
	}
	if report.Planned != 3 || report.Packets != 1 || report.Errors != 1 || report.Unrun != 1 {
		t.Fatalf("%+v", report)
	}
	raw, err := os.ReadFile(filepath.Join(out, "review", "packets.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`"arm"`, `"case_id"`, `"replicate_id"`, `"protocol_errors"`, `"provider"`, `"basis"`, `"record_kind"`, `"elapsed"`, `"unit_id"`, l.Manifest.BlindSeed} {
		if bytes.Contains(raw, []byte(s)) {
			t.Fatalf("blind packet leaks %s", s)
		}
	}
	var packet BlindPacket
	if err = artifact.DecodeStrict(raw, &packet); err != nil {
		t.Fatal(err)
	}
	if len(packet.SupportGroups) != 1 || packet.SupportGroups[0][0].Text != "Synthetic amber is ready." {
		t.Fatal("missing source quote")
	}
	if _, err = WriteBlind(l, rows, gold, seed, out); err == nil {
		t.Fatal("overwrote released packets")
	}
	ratingsPath := filepath.Join(t.TempDir(), "ratings.json")
	rf := RatingsFile{Schema: "e1-blind-ratings/1", PacketsSHA256: report.PacketsSHA256, Rows: []Rating{}}
	pin(t, ratingsPath, mustJSON(t, rf))
	scored, err := Score(l, out, gold, ratingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if scored.Outcomes.Rows[0].Status != "needs_review" || scored.Outcomes.Rows[1].Status != "error" || scored.Outcomes.Rows[2].Status != "unrun" {
		t.Fatalf("%+v", scored)
	}
	if scored.Outcomes.Groups[0].Accuracy != nil || scored.Outcomes.Groups[2].Accuracy != nil {
		t.Fatal("pending became scored")
	}
	no := false
	rf.Rows = []Rating{{PacketID: packet.PacketID, Status: "scored", Correct: &no, Reviewer: "synthetic-reviewer", Rationale: "Abstains despite available gold."}}
	pin(t, ratingsPath, mustJSON(t, rf))
	scored, err = Score(l, out, gold, ratingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if scored.Outcomes.Groups[0].Accuracy == nil || *scored.Outcomes.Groups[0].Accuracy != 0 {
		t.Fatal("wrong grade")
	}
	rf.Rows = append(rf.Rows, rf.Rows[0])
	pin(t, ratingsPath, mustJSON(t, rf))
	if _, err = Score(l, out, gold, ratingsPath); err == nil {
		t.Fatal("duplicate rating accepted")
	}
	rf.Rows = rf.Rows[:1]
	rf.Rows[0].PacketID = strings.Repeat("f", 64)
	pin(t, ratingsPath, mustJSON(t, rf))
	if _, err = Score(l, out, gold, ratingsPath); err == nil {
		t.Fatal("foreign rating accepted")
	}
}
func TestGoldQuoteMustMatchAndSeedPrivate(t *testing.T) {
	l, _, _ := readyFixture(t)
	gold, seed := blindFixture(t, l)
	raw, _ := os.ReadFile(gold)
	var g GoldFile
	artifact.DecodeStrict(raw, &g)
	g.Cases[0].SupportGroups[0][0].Text = "wrong"
	p := pin(t, gold, mustJSON(t, g))
	l.Manifest.GoldSHA256 = p.SHA256
	if _, err := loadGold(l, gold); err == nil {
		t.Fatal("false source quote accepted")
	}
	gold, _ = blindFixture(t, l)
	pin(t, seed, bytes.Repeat([]byte{1}, 32))
	if _, err := WriteBlind(l, nil, gold, seed, filepath.Join(t.TempDir(), "blind")); err == nil {
		t.Fatal("foreign seed accepted")
	}
}
func TestBuildPinRequiresExactCleanRevision(t *testing.T) {
	commit := strings.Repeat("a", 40)
	info := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: commit}, {Key: "vcs.modified", Value: "false"}}}
	if !verifyBuild(info, commit) {
		t.Fatal("clean pin failed")
	}
	for _, test := range []struct{ revision, modified string }{{strings.Repeat("b", 40), "false"}, {commit, "true"}, {commit, ""}} {
		info.Settings = []debug.BuildSetting{{Key: "vcs.revision", Value: test.revision}, {Key: "vcs.modified", Value: test.modified}}
		if verifyBuild(info, commit) {
			t.Fatal("unverified source accepted")
		}
	}
}
func TestTornRetrievalDoesNotRedispatch(t *testing.T) {
	for _, file := range []string{"STARTED.json", "RESULT.json"} {
		t.Run(file, func(t *testing.T) {
			l, o, e := readyFixture(t)
			p, err := Prepare(context.Background(), l, o)
			if err != nil {
				t.Fatal(err)
			}
			calls := e.n
			key, _ := artifact.HashArray("e1-case-key/1", p.Rows[0].Key)
			dir := filepath.Join(o.RunDir, "rows", key)
			if file == "STARTED.json" {
				if err = os.Remove(filepath.Join(dir, "RESULT.json")); err != nil {
					t.Fatal(err)
				}
			}
			if err = os.WriteFile(filepath.Join(dir, file), []byte(`{"`), 0600); err != nil {
				t.Fatal(err)
			}
			os.Remove(filepath.Join(o.RunDir, "RETRIEVAL-PLAN.json"))
			os.Remove(filepath.Join(o.RunDir, "RETRIEVAL-RECEIPT.json"))
			p, err = Prepare(context.Background(), l, o)
			if err != nil {
				t.Fatal(err)
			}
			if p.Rows[0].ErrorClass != "retrieval_interrupted" || e.n != calls {
				t.Fatal("lost interrupted row or reran")
			}
			if _, err = ReadPlan(l, o.RunDir, receipt(t, o.RunDir)); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestReceiptCoversScoresAndVectors(t *testing.T) {
	for _, kind := range []string{"scores", "vectors"} {
		t.Run(kind, func(t *testing.T) {
			l, o, _ := readyFixture(t)
			p, err := Prepare(context.Background(), l, o)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "scores" {
				p.Rows[0].Retrieval.DenseScores[0] += 1
				key, _ := artifact.HashArray("e1-case-key/1", p.Rows[0].Key)
				pin(t, filepath.Join(o.RunDir, "rows", key, "RESULT.json"), mustJSON(t, p.Rows[0]))
				pin(t, filepath.Join(o.RunDir, "RETRIEVAL-PLAN.json"), mustJSON(t, p))
			} else {
				path := filepath.Join(o.RunDir, "indexes", p.Rows[0].IndexKey, "RESULT.json")
				raw, _ := os.ReadFile(path)
				var ir indexResult
				if err = artifact.DecodeStrict(raw, &ir); err != nil {
					t.Fatal(err)
				}
				ir.Index.Vectors[0][0] += 1
				pin(t, path, mustJSON(t, ir))
			}
			if _, err = ReadPlan(l, o.RunDir, receipt(t, o.RunDir)); err == nil {
				t.Fatal("changed output accepted against original receipt")
			}
		})
	}
}
func TestManifestRejectsUnimplementedPolicies(t *testing.T) {
	for _, kind := range []string{"projection", "batch", "timeout", "replicate"} {
		t.Run(kind, func(t *testing.T) {
			path, _ := fixture(t)
			l, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "projection":
				l.Manifest.Projection.Version = "1"
			case "batch":
				l.Manifest.EmbeddingBatchSize = 1
			case "timeout":
				l.Manifest.IndexTimeoutMS = 1
			case "replicate":
				l.Manifest.Schedule = append(l.Manifest.Schedule, harness.CaseKey{CaseID: "q", Arm: "A", ReplicateID: "r1"})
			}
			pin(t, path, mustJSON(t, l.Manifest))
			if _, err = Load(path); err == nil {
				t.Fatal("unsupported freeze accepted")
			}
		})
	}
}
