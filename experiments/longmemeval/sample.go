package longmemeval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
)

// PilotSeed is the recorded literal seed of pilot50 and dev3.
const PilotSeed = "lme-pilot/1:20261109"

// MinPerType is the pilot minimum per answerable question type.
const MinPerType = 3

// SelectionSpec is the canonical text of the selection method; its hash is MethodSHA256.
const SelectionSpec = `lme-select/1
input: for every question only (original id, question_type, abstention flag). Answers, sessions and model output are never read.
strata: answerable questions by question_type (exactly six types required) and the abstention stratum (ids ending in _abs).
order: inside a stratum candidates are ordered by hex(sha256(seed || 0x00 || original_question_id)) ascending.
pilot: 44 answerable + 6 abstention. Answerable: 3 per type, then 26 more distributed by largest remainder of 26*count/answerable_total (ties by type name), capped by availability; each stratum takes its first k candidates. Abstention: first 6.
dev: three answerable questions outside the pilot, one from each of the three types with the largest answerable populations (ties by type name); in a type the first non-pilot candidate.
hash of a list: sha256 of the compact JSON array of the ids sorted ascending.
`

// Meta is all the selection may look at.
type Meta struct {
	ID         string
	Type       string
	Abstention bool
}

// ListSHA256 is the sha256 of the canonical (compact JSON) sorted array of ids.
func ListSHA256(ids []string) (string, error) {
	s := append([]string(nil), ids...)
	sort.Strings(s)
	b, err := artifact.Marshal(s)
	if err != nil {
		return "", err
	}
	return artifact.SHA256Hex(b), nil
}

func rank(seed, id string) string {
	h := sha256.Sum256([]byte(seed + "\x00" + id))
	return hex.EncodeToString(h[:])
}

// Select builds the sample plan. It is deterministic in (metas as a set, seed).
func Select(metas []Meta, seed, datasetSHA string) (SamplePlan, error) {
	byType := map[string][]Meta{}
	var abs []Meta
	seen := map[string]bool{}
	for _, m := range metas {
		if m.ID == "" || seen[m.ID] {
			return SamplePlan{}, fmt.Errorf("empty or duplicate question id in selection input")
		}
		seen[m.ID] = true
		if m.Abstention {
			abs = append(abs, m)
		} else {
			byType[m.Type] = append(byType[m.Type], m)
		}
	}
	if len(byType) != 6 {
		return SamplePlan{}, fmt.Errorf("expected 6 answerable question types, found %d", len(byType))
	}
	order := func(ms []Meta) {
		sort.Slice(ms, func(i, j int) bool { return rank(seed, ms[i].ID) < rank(seed, ms[j].ID) })
	}
	types := make([]string, 0, 6)
	total := 0
	pop := map[string]int{}
	for t, ms := range byType {
		types = append(types, t)
		order(ms)
		total += len(ms)
		pop[t] = len(ms)
		if len(ms) < MinPerType {
			return SamplePlan{}, fmt.Errorf("type %q has fewer than %d questions", t, MinPerType)
		}
	}
	sort.Strings(types)
	order(abs)
	if len(abs) < PilotAbstention {
		return SamplePlan{}, fmt.Errorf("only %d abstention questions", len(abs))
	}
	rest := PilotAnswerable - MinPerType*len(types)
	target := map[string]int{}
	rem := map[string]int{}
	given := 0
	for _, t := range types {
		num := rest * pop[t]
		q := num / total
		if q > pop[t]-MinPerType {
			q = pop[t] - MinPerType
		}
		target[t], rem[t] = q, num%total
		given += q
	}
	byRem := append([]string(nil), types...)
	sort.SliceStable(byRem, func(i, j int) bool { return rem[byRem[i]] > rem[byRem[j]] })
	for given < rest {
		progress := false
		for _, t := range byRem {
			if given < rest && target[t] < pop[t]-MinPerType {
				target[t]++
				given++
				progress = true
			}
		}
		if !progress {
			return SamplePlan{}, fmt.Errorf("cannot allocate pilot quota")
		}
	}
	plan := SamplePlan{Schema: SamplePlanSchema, DatasetSHA256: datasetSHA, Seed: seed,
		MethodSHA256: artifact.SHA256Hex([]byte(SelectionSpec)), StratumPop: map[string]int{}, StratumTarget: map[string]int{}}
	inPilot := map[string]bool{}
	for _, t := range types {
		k := MinPerType + target[t]
		plan.StratumPop[t] = pop[t]
		plan.StratumTarget[t] = k
		for _, m := range byType[t][:k] {
			plan.PilotIDs = append(plan.PilotIDs, m.ID)
			inPilot[m.ID] = true
		}
	}
	plan.StratumPop["abstention"], plan.StratumTarget["abstention"] = len(abs), PilotAbstention
	for _, m := range abs[:PilotAbstention] {
		plan.PilotIDs = append(plan.PilotIDs, m.ID)
	}
	bySize := append([]string(nil), types...)
	sort.SliceStable(bySize, func(i, j int) bool { return pop[bySize[i]] > pop[bySize[j]] })
	for _, t := range bySize[:DevQuestions] {
		found := false
		for _, m := range byType[t] {
			if !inPilot[m.ID] {
				plan.DevIDs = append(plan.DevIDs, m.ID)
				found = true
				break
			}
		}
		if !found {
			return SamplePlan{}, fmt.Errorf("no non-pilot candidate in type %q", t)
		}
	}
	sort.Strings(plan.PilotIDs)
	sort.Strings(plan.DevIDs)
	var err error
	if plan.PilotSHA256, err = ListSHA256(plan.PilotIDs); err != nil {
		return plan, err
	}
	if plan.DevSHA256, err = ListSHA256(plan.DevIDs); err != nil {
		return plan, err
	}
	return plan, plan.Validate()
}

// VerifyPlan checks a decoded plan against the dataset: schema, dataset hash, seed, method hash,
// list hashes and the full selection, recomputed from metadata only. Any difference is an error.
func VerifyPlan(p SamplePlan, metas []Meta, datasetSHA string) error {
	if p.Schema != SamplePlanSchema {
		return fmt.Errorf("plan schema %q, want %q", p.Schema, SamplePlanSchema)
	}
	if p.DatasetSHA256 != datasetSHA {
		return fmt.Errorf("plan dataset sha256 differs from the dataset")
	}
	if p.Seed != PilotSeed {
		return fmt.Errorf("plan seed differs from the pinned seed")
	}
	if p.MethodSHA256 != artifact.SHA256Hex([]byte(SelectionSpec)) {
		return fmt.Errorf("plan method sha256 differs from the selection spec")
	}
	if err := p.Validate(); err != nil {
		return err
	}
	for name, pair := range map[string]struct {
		ids []string
		sha string
	}{"pilot": {p.PilotIDs, p.PilotSHA256}, "dev": {p.DevIDs, p.DevSHA256}} {
		h, err := ListSHA256(pair.ids)
		if err != nil || h != pair.sha {
			return fmt.Errorf("%s list hash does not match its ids", name)
		}
	}
	want, err := Select(metas, p.Seed, datasetSHA)
	if err != nil {
		return err
	}
	a, err := artifact.Marshal(want)
	if err != nil {
		return err
	}
	b, err := artifact.Marshal(p)
	if err != nil {
		return err
	}
	if !bytes.Equal(a, b) {
		return fmt.Errorf("plan differs from the selection recomputed from metadata (ids, quotas or partition)")
	}
	return nil
}
