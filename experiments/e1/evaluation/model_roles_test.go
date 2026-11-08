package evaluation

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"aluna/minerva/experiments/e1/artifact"
)

// The full fixture pipeline runs two Terra extractions then three Luna answers,
// all through the same real ledger. Fixed synthetic usage is one input and one
// output token per call, with known zero cache tokens.
func checkMixedModelLedger(t *testing.T, l *Loaded) {
	t.Helper()
	if l.Manifest.ExtractionProfile.Model != ExtractorModel || l.Manifest.AnswerProfile.Model != AnswererModel || l.Extract.PriceKey != "openai/"+ExtractorModel || l.Manifest.PriceKey != "openai/"+AnswererModel {
		t.Fatal("model roles or tariff keys mixed")
	}
	b, err := os.ReadFile(l.Manifest.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, line := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		var e artifact.LedgerEntry
		if err = artifact.DecodeStrict(line, &e); err != nil {
			t.Fatal(err)
		}
		if e.Type != "settle" {
			continue
		}
		want := ""
		switch e.Model {
		case ExtractorModel:
			want = "0.000006"
		case AnswererModel:
			want = "0.0000006"
		default:
			t.Fatal("unexpected model in shared ledger", e.Model)
		}
		if e.AmountUSD == nil {
			t.Fatal("lost known fixture cost")
		}
		got, err := artifact.ParseMoney(*e.AmountUSD)
		if err != nil {
			t.Fatal(err)
		}
		amount, err := artifact.ParseMoney(want)
		if err != nil || got != amount {
			t.Fatalf("%s cost = %s, want %s", e.Model, *e.AmountUSD, want)
		}
		counts[e.Model]++
	}
	if counts[ExtractorModel] != 2 || counts[AnswererModel] != 3 {
		t.Fatalf("split or incomplete shared ledger: %v", counts)
	}
}

func TestLoaderBindsEachModelAndTariffToItsRole(t *testing.T) {
	for _, kind := range []string{"extractor_luna", "answerer_terra", "extractor_luna_tariff", "answerer_terra_tariff", "missing_answer_tariff"} {
		t.Run(kind, func(t *testing.T) {
			path, _ := fixture(t)
			l, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			m := l.Manifest
			f := l.Extract.Freeze
			switch kind {
			case "extractor_luna":
				f.RunnerSettings.Path, f.RunnerSettings.SHA256 = m.AnswerSettings.Path, m.AnswerSettings.SHA256
				f.PriceKey = m.PriceKey
				m.ExtractionProfile = m.AnswerProfile
			case "answerer_terra":
				m.AnswerSettings.Path, m.AnswerSettings.SHA256 = f.RunnerSettings.Path, f.RunnerSettings.SHA256
				m.AnswerProfile = m.ExtractionProfile
				m.PriceKey = f.PriceKey
			case "extractor_luna_tariff":
				f.PriceKey = m.PriceKey
			case "answerer_terra_tariff":
				m.PriceKey = f.PriceKey
			case "missing_answer_tariff":
				var table map[string]any
				if err = artifact.DecodeKnown(l.PriceBytes, &table); err != nil {
					t.Fatal(err)
				}
				delete(table["models"].(map[string]any), "openai/"+AnswererModel)
				pp := pin(t, filepath.Join(t.TempDir(), "price.json"), mustJSON(t, table))
				m.PriceTable = pp
				f.PriceTable.Path, f.PriceTable.SHA256 = pp.Path, pp.SHA256
			}
			m.ExtractionFreeze = pin(t, m.ExtractionFreeze.Path, mustJSON(t, f))
			pin(t, path, mustJSON(t, m))
			if _, err = Load(path); err == nil {
				t.Fatal("invalid model/tariff role accepted")
			}
		})
	}
}
