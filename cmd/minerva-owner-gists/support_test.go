package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/model"
)

func TestSupportFailureCodes(t *testing.T) {
	e := newEnv(t)
	g := e.p.Groups[0]
	var input struct {
		Windows []model.WireConversation `json:"windows"`
	}
	if err := json.Unmarshal([]byte(g.Input), &input); err != nil {
		t.Fatal(err)
	}
	ev := input.Windows[0].Events[0]
	base := map[string]any{"summary": "Synthetic source-backed note", "fact_ids": []string{g.Facts[0].Alias}, "evidence": []map[string]string{{"alias": ev.EventID, "quote": ev.Text[:20]}}}
	for _, code := range []string{"ok", "gist_json", "gist_summary_empty", "gist_summary_bytes", "gist_fact_limit", "gist_evidence_count", "gist_missing_premises", "gist_unknown_fact", "gist_duplicate_fact", "gist_plan_input", "gist_unknown_alias", "gist_quote_empty", "gist_quote_limit", "gist_quote_not_found", "gist_quote_ambiguous", "gist_duplicate_span", "gist_native_write"} {
		t.Run(code, func(t *testing.T) {
			b, _ := json.Marshal(base)
			var out gistOutput
			json.Unmarshal(b, &out)
			trial := g
			switch code {
			case "gist_json":
				b = []byte("{")
			case "gist_summary_empty":
				out.Summary = " "
			case "gist_summary_bytes":
				out.Summary = strings.Repeat("é", 3001)
			case "gist_fact_limit":
				out.Facts = make([]string, 9)
			case "gist_evidence_count":
				out.Evidence = nil
			case "gist_missing_premises":
				out.Facts = nil
			case "gist_unknown_fact":
				out.Facts = []string{"invented"}
			case "gist_duplicate_fact":
				out.Facts = append(out.Facts, out.Facts[0])
			case "gist_plan_input":
				trial.Input = "{"
			case "gist_unknown_alias":
				out.Evidence[0].Alias = "invented"
			case "gist_quote_empty":
				out.Evidence[0].Quote = ""
			case "gist_quote_limit":
				out.Evidence[0].Quote = strings.Repeat("é", 201)
			case "gist_quote_not_found":
				out.Evidence[0].Quote = "synthetic missing quote"
			case "gist_quote_ambiguous":
				out.Evidence[0].Quote = "padding "
			case "gist_duplicate_span":
				out.Evidence = append(out.Evidence, out.Evidence[0])
			case "gist_native_write":
				trial.Context = ""
			}
			if code != "gist_json" {
				b, _ = json.Marshal(out)
			}
			_, err := trial.write(b)
			if code == "ok" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || supportCode(err) != code {
				t.Fatalf("got %v, want %s", err, code)
			}
		})
	}
}

func TestOfflinePilotPreservesParentAndDoesNotAllocate(t *testing.T) {
	e := newEnv(t)
	e.be.invalid = true
	if _, err := e.p.run(context.Background(), e.dir, e.be); err == nil {
		t.Fatal("expected rejected support")
	}
	before := ledgerLines(t, e.ledger)
	calls := e.be.calls.Load()
	dir := filepath.Join(e.root, "pilot")
	tempData := filepath.Join(e.root, "temporary", "store-b")
	err := filepath.WalkDir(e.data, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, e := filepath.Rel(e.data, path)
		if e != nil {
			return e
		}
		dest := filepath.Join(tempData, rel)
		if d.IsDir() {
			return os.MkdirAll(dest, 0700)
		}
		b, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		return os.WriteFile(dest, b, 0600)
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := preparePilot(context.Background(), e.dir, dir, tempData)
	if err != nil {
		t.Fatal(err)
	}
	if p.RetryOf != e.p.ID || p.cap() != pilotCap || len(p.Groups) > 20 || p.ParentInvalid != len(e.p.Groups) {
		t.Fatalf("bad pilot selection: groups=%d parent=%d", len(p.Groups), p.ParentInvalid)
	}
	if ledgerLines(t, e.ledger) != before || e.be.calls.Load() != calls {
		t.Fatal("offline prepare allocated or called a model")
	}
	if p.Groups[0].Order < 1 {
		t.Fatal("lost parent temporal order")
	}
	if _, err := loadPlan(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := preparePilot(context.Background(), e.dir, filepath.Join(e.root, "unsafe"), e.data); err == nil {
		t.Fatal("pilot allowed original B")
	}
	if _, err := loadPlan(e.dir); err != nil {
		t.Fatal("legacy plan changed", err)
	}
	if _, err := preparePilot(context.Background(), dir, filepath.Join(e.root, "nested"), tempData); err == nil {
		t.Fatal("recursive retry allowed")
	}
}
