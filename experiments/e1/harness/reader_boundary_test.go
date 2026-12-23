package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/internal/worktest"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

func TestSharedPartKeepsContextRangesSeparate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "export")
	text := []byte("firstSECOND")
	hash := artifact.SHA256Hex(text)
	b := artifact.ExportBuild{Suite: artifact.SuiteSynth, SnapshotID: "scoped", InputFormat: artifact.InputFormat{ID: "test", SHA256: strings.Repeat("a", 64)}}
	for i, id := range []string{"c1", "c2"} {
		r := [][2]int{{0, 5}, {5, len(text)}}[i]
		wire, err := artifact.MarshalWire(artifact.WireConversation{ConversationID: id, ContextID: id,
			Events: []artifact.WireEvent{{EventID: "shared", Role: "user", Text: string(text[r[0]:r[1]])}}})
		if err != nil {
			t.Fatal(err)
		}
		b.Contexts = append(b.Contexts, artifact.ContextBuild{ContextID: id, FamilyID: "f", Segments: []artifact.SegmentBuild{{
			SegmentID: id, WireInput: wire, Canonical: map[string][]byte{hash: text},
			Aliases: []artifact.Alias{{Alias: "shared", EventID: "source", Revision: 1, PartIndex: 0,
				SliceStart: r[0], SliceEnd: r[1], CanonicalTextSHA256: hash}},
		}}})
	}
	if _, err := artifact.WriteExport(dir, b); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	ref := model.SpanRef{EventID: "source", Revision: 1, Start: 0, End: 5}
	if quote, ok := s.span(ref, "c1"); !ok || string(quote) != "first" {
		t.Fatal("own range disappeared")
	}
	if _, ok := s.span(ref, "c2"); ok {
		t.Fatal("range from another context leaked")
	}
	if _, err := s.SourceContext(ref, []string{"c1"}); err == nil {
		t.Fatal("citation window exposed bytes outside the selected context")
	}
	if q, err := s.SourceContext(ref, []string{"c1", "c2"}); err != nil || q != string(text) {
		t.Fatal("full visible citation context unavailable", err)
	}
	if _, err := s.RawUnits(context.Background(), []string{"c1"}, retrieval.DefaultProjection()); err == nil {
		t.Fatal("partial context exposed a whole part")
	}
	units, err := s.RawUnits(context.Background(), []string{"c1", "c2"}, retrieval.DefaultProjection())
	if err != nil || len(units) != 1 || units[0].Text != string(text) {
		t.Fatalf("selected union: %v, %d", err, len(units))
	}
	packed, err := Pack(units, []float64{1}, MaxMemoryBytes)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareAnswer(AnswerOptions{TaskID: "t", AttemptID: "a", Question: "q", Packed: packed,
		Profile: answerBackend{}.Profile(), Current: s, ContextIDs: []string{"c1", "c2"}})
	if err != nil {
		t.Fatal("raw union could not be used by answerer", err)
	}
	result, err := runner.Run(context.Background(), answerBackend{output: mustJSON(t, Answer{Answer: "Both parts.", Citations: units[0].Sources})}, prepared.Request())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepared.Validate(result, s); err != nil {
		t.Fatal("raw union citation failed validation", err)
	}
}

func TestSharedPartRawScopeDeduplicatesCanonicalUnit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "export")
	writeExport(t, dir, []string{"c1", "c2"}, [][]fixtureEvent{{{"e1", "Shared text.", 0}}, {{"e1", "Shared text.", 0}}})
	s, err := OpenSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ids := range [][]string{{"c1"}, {"c2"}, {"c1", "c2"}} {
		units, err := s.RawUnits(context.Background(), ids, retrieval.DefaultProjection())
		if err != nil || len(units) != 1 {
			t.Fatalf("scope=%v count=%d err=%v", ids, len(units), err)
		}
	}
}

func TestSelectDeepCopiesNestedMetadata(t *testing.T) {
	from, to := "2026-01-01", "2026-02-01"
	c := ArmCorpus{currentContexts: map[string]bool{"c": true}, Tasks: []ReadTask{{ContextID: "c", SegmentID: "s", ReplicateID: "r0", Status: "ok",
		Units: []Unit{{ID: "u", Text: "unchanged", Sources: []model.SpanRef{{EventID: "e", Revision: 1, End: 1}},
			Derived: &Metadata{ValidFrom: &from, ValidTo: &to, Flags: []string{artifact.FlagInferenceSourceCount}}}},
	}}}
	first, err := c.Select([]string{"c"}, "r0")
	if err != nil {
		t.Fatal(err)
	}
	*first[0].Derived.ValidFrom, *first[0].Derived.ValidTo = "mutated", "mutated"
	first[0].Derived.Flags[0], first[0].Sources[0].EventID = "mutated", "mutated"
	second, err := c.Select([]string{"c"}, "r0")
	if err != nil {
		t.Fatal(err)
	}
	if *second[0].Derived.ValidFrom != "2026-01-01" || *second[0].Derived.ValidTo != "2026-02-01" ||
		second[0].Derived.Flags[0] != artifact.FlagInferenceSourceCount || second[0].Sources[0].EventID != "e" {
		t.Fatal("selected units alias stored state")
	}
}

func TestReadArmRejectsForeignRequestIdentity(t *testing.T) {
	for _, field := range []string{"request_sha256", "fingerprint"} {
		t.Run(field, func(t *testing.T) {
			o := readerFixture(t)
			b := worktest.Rows(t, o.RunDir)
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			for i, l := range lines {
				var m map[string]any
				if err := json.Unmarshal([]byte(l), &m); err != nil {
					t.Fatal(err)
				}
				if m["type"] == artifact.TypeAttemptStarted {
					m[field] = strings.Repeat("f", 64)
					lines[i] = string(mustJSON(t, m))
				}
			}
			worktest.Rewrite(t, o.RunDir, []byte(strings.Join(lines, "\n")+"\n"))
			if _, err := ReadArm(o); err == nil {
				t.Fatalf("foreign %s accepted", field)
			}
		})
	}
}

func TestReadArmRequiresExecutionProfileMatchingSettings(t *testing.T) {
	for _, field := range []string{"model", "revision", "base", "adapter", "missing"} {
		t.Run(field, func(t *testing.T) {
			o := readerFixture(t)
			switch field {
			case "model":
				o.ExpectedProfile.Model = "foreign"
			case "revision":
				o.ExpectedProfile.ModelRevision = "foreign"
			case "base":
				o.ExpectedProfile.BaseURL = "https://other.invalid"
			case "adapter":
				o.ExpectedProfile.AdapterVersion = "foreign"
			case "missing":
				o.ExpectedProfile.AdapterVersion = ""
			}
			if _, err := ReadArm(o); err == nil {
				t.Fatal("mismatched execution profile accepted")
			}
		})
	}
}

func TestReadArmKeepsTerminalFailedTaskLocal(t *testing.T) {
	o := readerFixture(t)
	rewriteFinished(t, o, func(m map[string]any) {
		result, ok := m["result"].(map[string]any)
		if ok && result["admitted"].(float64) == 0 {
			m["status"], m["error_code"], m["result"] = "failed", "http_status", nil
		}
	})
	c, err := ReadArm(o)
	if err != nil {
		t.Fatal(err)
	}
	if units, err := c.Select([]string{"c1"}, "r0"); err != nil || len(units) != 3 {
		t.Fatal("unrelated failed task blocked accepted context", err)
	}
	if _, err := c.Select([]string{"c2"}, "r0"); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("failed became empty: %v", err)
	}
}

func TestReadArmAppliesLimitsBeforeParsing(t *testing.T) {
	for _, kind := range []string{"journal", "output", "records", "provenance"} {
		t.Run(kind, func(t *testing.T) {
			o := readerFixture(t)
			st, err := artifact.ReadJournal(o.RunDir)
			if err != nil {
				t.Fatal(err)
			}
			state := st.Tasks[st.Order[0]]
			result := state.Finished[state.Accepted].Result
			name, size := artifact.JournalName, int64(maxReadJournalBytes+1)
			switch kind {
			case "output":
				name, size = result.OutputRef, 32<<10+1
			case "records":
				name, size = result.RecordsRef, maxReadRecordsBytes+1
			case "provenance":
				name, size = result.ProvenanceRef, maxReadProvenanceBytes+1
			}
			// Sparse growth needs negligible disk and makes the file both oversized and invalid.
			if kind == "journal" {
				worktest.Exec(t, o.RunDir, "UPDATE event SET body=zeroblob(?) WHERE seq=1", size)
			} else if err := os.Truncate(filepath.Join(o.RunDir, name), size); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadArm(o); !errors.Is(err, artifact.ErrTooLarge) {
				t.Fatalf("%s was parsed before the size gate: %v", kind, err)
			}
		})
	}
}
