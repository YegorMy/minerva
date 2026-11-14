package answer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/store"
)

func TestG08SealKeepsEveryRowAndIsAtomic(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	raw := answer.TaskIDFor("raw", "q002")
	big := answer.TaskIDFor("memory-terra", "q003")
	f := newFx(t, fxOpts{failTask: raw, bigTask: big, ledger: ledger})
	plan := f.seal(t)
	if len(plan.Tasks) != 6 {
		t.Fatalf("%d rows: failed and oversize rows must stay", len(plan.Tasks))
	}
	by := map[string]answer.PlanTask{}
	for _, x := range plan.Tasks {
		by[x.TaskID] = x
	}
	if x := by[raw]; x.State != answer.StateRetrievalFailed || x.Reason != ident.CodeRetrievalFailed || x.RequestSHA != "" {
		t.Errorf("failed retrieval row %+v", x)
	}
	if x := by[big]; x.State != answer.StateRetrievalFailed || x.Reason != ident.CodePreflightSize {
		t.Errorf("oversize row %+v", x)
	}
	ok := by[answer.TaskIDFor("raw", "q001")]
	if ok.State != answer.StateUnrun || !ok.RequestSHA.Valid() || !ok.PayloadSHA.Valid() || ok.RunnerFP == "" || ok.ReservePico != goodReserve {
		t.Errorf("planned row %+v", ok)
	}
	pf := filepath.Join(f.dir, "PLAN.json")
	st, err := os.Stat(pf)
	if err != nil || st.Mode().Perm() != 0o444 {
		t.Fatalf("PLAN.json %v %v", st, err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "run.db")); err != nil {
		t.Fatalf("run.db: %v", err)
	}
	loaded, err := answer.LoadPlan(f.dir)
	if err != nil || loaded.PlanID != plan.PlanID || !plan.PlanID.Valid() || len(loaded.Tasks) != 6 {
		t.Fatalf("reload %v %+v", err, loaded.PlanID)
	}
	for _, id := range []ident.SHA256{plan.InstructionsSHA, plan.SchemaSHA, plan.ProfileSHA, plan.AnswerReserveSHA, plan.CodeSHA, plan.RendererVersionSHA, plan.Policy} {
		if !id.Valid() {
			t.Errorf("plan identity missing: %+v", plan)
		}
	}
	if plan.InstructionsSHA != answer.InstructionsSHA() || plan.SchemaSHA != answer.SchemaSHA() || plan.ProfileSHA != ident.HashBytes(f.in.ProfileBytes) || plan.AnswerReserveSHA != ident.HashBytes(f.in.Reserve) {
		t.Error("plan identities are not the exact-byte hashes")
	}
	// the durable store holds the same rows with the same states
	d, err := rundb.OpenReadOnly(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ts, _ := d.Tasks(answer.DefaultBudgetScope)
	if len(ts) != 6 {
		t.Fatalf("run.db rows %d", len(ts))
	}
	var rf int
	for _, x := range ts {
		if x.State == rundb.StateRetrievalFailed {
			rf++
		}
	}
	if rf != 2 {
		t.Fatalf("retrieval_failed rows in run.db: %d", rf)
	}
	// no overwrite: a second seal leaves every byte
	before, _ := os.ReadFile(pf)
	if _, err := answer.Seal(context.Background(), f.dir, f.in); ident.CodeOf(err) != ident.CodeExists {
		t.Fatalf("second seal: %v", err)
	}
	if after, _ := os.ReadFile(pf); !bytes.Equal(before, after) {
		t.Fatal("PLAN.json overwritten")
	}
}

func TestG08PlanHoldsNoQueryGoldOrCategory(t *testing.T) {
	f := newFx(t, fxOpts{})
	f.seal(t)
	b, err := os.ReadFile(filepath.Join(f.dir, "PLAN.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"владелец", "тему номер", sentinel, "user_fact", "-Q-", "case_id"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("PLAN.json leaks %q", leak)
		}
	}
	var generic map[string]any
	if err := json.Unmarshal(b, &generic); err != nil {
		t.Fatal(err)
	}
	if _, ok := generic["PlanID"]; !ok {
		t.Error("plan has no PlanID")
	}
}

func TestG08RequestSHAIsLogicalNotPerTask(t *testing.T) {
	f := newFx(t, fxOpts{same: true, cells: []store.CellKey{{Arm: store.ArmRaw, Extractor: store.ExtNone}, {Arm: store.ArmMemory, Extractor: store.ExtTerra}}})
	plan := f.seal(t)
	a, b := planTask(plan, answer.TaskIDFor("raw", "q001")), planTask(plan, answer.TaskIDFor("memory-terra", "q001"))
	if a.PayloadSHA != b.PayloadSHA || a.RequestSHA != b.RequestSHA || a.RunnerFP != b.RunnerFP {
		t.Fatalf("same payload, same request must hash alike regardless of task and cell: %+v %+v", a, b)
	}
	c := planTask(plan, answer.TaskIDFor("raw", "q002"))
	if c.RequestSHA == a.RequestSHA {
		t.Fatal("different question, same request")
	}
}

func planTask(p answer.AnswerPlan, id string) answer.PlanTask {
	for _, x := range p.Tasks {
		if x.TaskID == id {
			return x
		}
	}
	return answer.PlanTask{}
}

func TestG08PrepareWritesNothingAndRefusesMissingRetrieval(t *testing.T) {
	f := newFx(t, fxOpts{})
	before := listing(t, f.dir)
	plan, pf, err := answer.Prepare(f.dir, f.in)
	if err != nil || len(plan.Tasks) != 6 || pf.Tasks != 6 || pf.Dispatchable != 6 || pf.ReservePico != goodReserve || pf.WorstCasePico != 6*2*goodReserve {
		t.Fatalf("prepare %+v %v", pf, err)
	}
	if after := listing(t, f.dir); after != before {
		t.Fatalf("Prepare wrote files:\n%s\n%s", before, after)
	}
	// a cell whose retrieval never ran cannot be planned: refuse, never silently shrink the denominator
	f.in.Cells = append(f.in.Cells, answer.CellInput{Cell: store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtLuna}, StoreID: ident.HashBytes([]byte("x"))})
	if _, _, err := answer.Prepare(f.dir, f.in); ident.CodeOf(err) != ident.CodeRetrievalFailed {
		t.Fatalf("missing retrieval: %v", err)
	}
	if _, err := answer.Seal(context.Background(), f.dir, f.in); err == nil {
		t.Fatal("sealed a plan with missing retrieval")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "PLAN.json")); err == nil {
		t.Fatal("PLAN.json written for a refused plan")
	}
}

func listing(t *testing.T, dir string) string {
	t.Helper()
	var sb strings.Builder
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		st, _ := d.Info()
		sb.WriteString(p + " " + st.Mode().String() + "\n")
		return nil
	})
	return sb.String()
}

func TestG08SealRefusesDriftedRetrievalIdentity(t *testing.T) {
	f := newFx(t, fxOpts{})
	f.in.Cells[0].StoreID = ident.HashBytes([]byte("another store"))
	if _, err := answer.Seal(context.Background(), f.dir, f.in); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("record bound to another store: %v", err)
	}
	f = newFx(t, fxOpts{})
	f.in.PolicyID = ident.HashBytes([]byte("another policy"))
	if _, err := answer.Seal(context.Background(), f.dir, f.in); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("record bound to another policy: %v", err)
	}
	f = newFx(t, fxOpts{})
	f.in.Questions[0].Query = "Другой вопрос?"
	if _, err := answer.Seal(context.Background(), f.dir, f.in); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("query differs from the retrieved one: %v", err)
	}
}

func TestG09SealWritesOneAllocationLine(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	f := newFx(t, fxOpts{ledger: ledger})
	plan := f.seal(t)
	b, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(b), &line); err != nil {
		t.Fatalf("ledger %q: %v", b, err)
	}
	if line["kind"] != "allocation" || line["budget_scope"] != answer.DefaultBudgetScope || line["parent_plan_id"] != string(plan.PlanID) {
		t.Fatalf("allocation line %v", line)
	}
	root, _ := filepath.EvalSymlinks(f.dir)
	if line["canonical_root"] != root {
		t.Fatalf("binding root %v want %v", line["canonical_root"], root)
	}
	// a second seal fails before touching the aggregate ledger
	_, _ = answer.Seal(context.Background(), f.dir, f.in)
	if b2, _ := os.ReadFile(ledger); !bytes.Equal(b, b2) {
		t.Fatal("aggregate ledger changed by a refused seal")
	}
}

func TestG09SealRefusesWhenWorstCaseExceedsTheStageCap(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	f := newFx(t, fxOpts{capPico: 6*2*goodReserve - 1, ledger: ledger})
	_, err := answer.Seal(context.Background(), f.dir, f.in)
	if ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("worst case over the cap: %v", err)
	}
	for _, name := range []string{"PLAN.json", "run.db"} {
		if _, err := os.Stat(filepath.Join(f.dir, name)); err == nil {
			t.Errorf("%s written for a refused seal", name)
		}
	}
	if _, err := os.Stat(ledger); err == nil {
		t.Error("aggregate ledger written for a refused seal")
	}
	// exactly at the cap is fine; the harness never raises the cap itself
	f = newFx(t, fxOpts{capPico: 6 * 2 * goodReserve})
	if p := f.seal(t); p.Budget.StageCapPico != 6*2*goodReserve {
		t.Fatalf("cap changed: %d", p.Budget.StageCapPico)
	}
}
