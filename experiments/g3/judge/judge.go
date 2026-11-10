package judge

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/store"
	"aluna/minerva/experiments/g3/suite"
	"aluna/minerva/runner"
)

//go:embed instructions.txt
var instructions string

//go:embed schema.json
var schemaBytes []byte

//go:embed rubric.json
var rubricBytes []byte

//go:embed input-template.txt
var templateBytes []byte

//go:embed synthetic.json
var syntheticBytes []byte

func Instructions() string       { return instructions }
func SchemaBytes() []byte        { return append([]byte(nil), schemaBytes...) }
func RubricSetBytes() []byte     { return append([]byte(nil), rubricBytes...) }
func InputTemplateBytes() []byte { return append([]byte(nil), templateBytes...) }

const (
	parserVersion = "g3-judge-parser/1: one object {explanation, verdict}; verdict is ASCII-trimmed, ASCII-lowercased yes|no; strict JSON; no free-text extraction"
	retryPolicy   = `{"max_attempts":3,"timeout_seconds":300,"concurrency":2,"retry":["transport","http_status","malformed_response","malformed_json","schema_violation"],"unparsed_verdict_retry":false,"voting":false}`
)

// DefaultIdentity is the g3-judge/1 identity over the copied files and the exact judge
// runner profile bytes.
func DefaultIdentity(profileBytes []byte) JudgeIdentity {
	return JudgeIdentity{Version: Version,
		PromptSetSHA: ident.HashBytes([]byte(instructions)), InputTemplateSHA: ident.HashBytes(templateBytes), SchemaSHA: ident.HashBytes(schemaBytes),
		ParserSHA: ident.HashBytes([]byte(parserVersion)), RetryPolicySHA: ident.HashBytes([]byte(retryPolicy)), RubricSetSHA: ident.HashBytes(rubricBytes),
		RunnerProfileSHA: ident.HashBytes(profileBytes)}
}

// ID is the content identity of the whole judge.
func (j JudgeIdentity) ID() ident.SHA256 {
	h, err := ident.HashArray("g3-judge-id/1", j.Version, string(j.PromptSetSHA), string(j.InputTemplateSHA), string(j.SchemaSHA), string(j.ParserSHA),
		string(j.RetryPolicySHA), string(j.RubricSetSHA), string(j.RunnerProfileSHA))
	if err != nil {
		return ""
	}
	return h
}

// Commitment is the public pin of the private blind key.
func (k HMACKey) Commitment() ident.SHA256 {
	h, _ := ident.HashArray("g3-blind-seed/1", string(k))
	return h
}

// ---- rubric ----

type rubricDoc struct {
	Schema string            `json:"schema"`
	Rows   map[string]string `json:"rows"`
}

func rubricRows() (map[string]string, error) {
	var d rubricDoc
	if err := ident.DecodeJSON(rubricBytes, &d); err != nil || d.Schema != "g3-judge-rubric/1" {
		return nil, ident.Fail(ident.CodeStrictJSON, "rubric")
	}
	return d.Rows, nil
}

// RubricFor returns the g3-judge/1 rubric row: an absent_* answerability uses its own row,
// every answerable item uses its category row.
func RubricFor(category, answerability string) (string, error) {
	rows, err := rubricRows()
	if err != nil {
		return "", err
	}
	key := category
	switch {
	case strings.HasPrefix(answerability, "absent_"):
		key = answerability
	case answerability != "answerable":
		return "", ident.Fail(ident.CodeUsage, "answerability")
	case strings.HasPrefix(category, "absent"):
		return "", ident.Fail(ident.CodeUsage, "answerable absent category")
	}
	txt, ok := rows[key]
	if !ok || txt == "" {
		return "", ident.Fail(ident.CodeUsage, "no rubric row for the category")
	}
	return txt, nil
}

// SyntheticCases are the pre-written critical counterexamples for the calibration gate. The
// file stores no rubric: each packet gets the current RubricFor row, so a stale copy of a row
// can never outlive a rubric change; a case that stores one is refused.
func SyntheticCases() ([]SyntheticCase, error) {
	var cs []SyntheticCase
	if err := ident.DecodeJSON(syntheticBytes, &cs); err != nil {
		return nil, err
	}
	for i := range cs {
		if cs[i].Packet.Rubric != "" {
			return nil, ident.Fail(ident.CodeUsage, "synthetic case "+cs[i].Name+" stores a rubric")
		}
		r, err := RubricFor(cs[i].Category, cs[i].Packet.Answerability)
		if err != nil {
			return nil, err
		}
		cs[i].Packet.Rubric = r
	}
	return cs, nil
}

// ---- input ----

type hypothesis struct {
	Answer    string `json:"answer"`
	Abstained bool   `json:"abstained"`
}

// RenderInput is the one JSON object a judge receives. Everything in it is data. Gold is never
// truncated: an input over the cap is refused.
func RenderInput(p BlindPacket) (string, error) {
	nz := func(s []string) []string {
		if s == nil {
			return []string{}
		}
		return s
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		BlindID    string     `json:"blind_id"`
		Query      string     `json:"query"`
		Required   []string   `json:"required_claims"`
		Prohibited []string   `json:"prohibited_claims"`
		Answerab   string     `json:"answerability"`
		Rubric     string     `json:"rubric"`
		Hyp        hypothesis `json:"hypothesis"`
	}{p.BlindID, p.Query, nz(p.Required), nz(p.Prohibited), p.Answerability, p.Rubric, hypothesis{p.Answer, p.Abstained}}); err != nil {
		return "", err
	}
	s := strings.TrimSuffix(buf.String(), "\n")
	if len(s)+len(instructions)+len(schemaBytes) > MaxInputBytes {
		return "", ident.Fail(ident.CodeOversize, "judge input")
	}
	return s, nil
}

// ---- parser ----

func asciiSpace(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// ParseFull decodes a judge output strictly. A defective explanation never unparses a
// verdict that is valid; everything else is unparsed and no text is ever extracted.
func ParseFull(raw []byte) (Parsed, *ParseError) {
	bad := func(r string) (Parsed, *ParseError) { return Parsed{}, &ParseError{Reason: r} }
	if len(raw) == 0 || len(raw) > MaxOutputBytes {
		return bad("output size")
	}
	if runner.ValidateStrictJSON(raw, 8) != nil {
		return bad("not strict json")
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return bad("not an object")
	}
	for k := range obj {
		if k != "verdict" && k != "explanation" {
			return bad("unexpected field")
		}
	}
	vraw, ok := obj["verdict"]
	var verdict string
	if !ok || json.Unmarshal(vraw, &verdict) != nil {
		return bad("verdict is not a string")
	}
	v := asciiLower(strings.TrimFunc(verdict, asciiSpace))
	if v != "yes" && v != "no" {
		return bad("off-protocol verdict")
	}
	p := Parsed{Verdict: v}
	eraw, ok := obj["explanation"]
	switch {
	case !ok:
		p.ExplanationDefect = "missing"
	case bytes.Equal(bytes.TrimSpace(eraw), []byte("null")) || json.Unmarshal(eraw, &p.Explanation) != nil:
		p.Explanation, p.ExplanationDefect = "", "not_string"
	case utf8.RuneCountInString(p.Explanation) > MaxExplanationRune:
		p.Explanation, p.ExplanationDefect = string([]rune(p.Explanation)[:MaxExplanationRune]), "too_long"
	}
	return p, nil
}

// Parse returns the verdict and explanation, or the reason the output is unparsed.
func Parse(raw []byte) (verdict, explanation string, err *ParseError) {
	p, e := ParseFull(raw)
	if e != nil {
		return "", "", e
	}
	return p.Verdict, p.Explanation, nil
}

// ---- plan ----

// JudgeTaskKey = HashArray("g3-judge-task/1", AnswerPlanID, AnswerTaskID, JudgeID, AnswerSHA).
func JudgeTaskKey(answerPlanID ident.SHA256, answerTaskID string, j ident.SHA256, answerSHA ident.SHA256) string {
	h, _ := ident.HashArray("g3-judge-task/1", string(answerPlanID), answerTaskID, string(j), string(answerSHA))
	return string(h)
}

func mac(key HMACKey, parts ...string) string {
	m := hmac.New(sha256.New, key)
	for _, p := range parts {
		m.Write([]byte(strconv.Itoa(len(p)) + ":" + p))
	}
	return hex.EncodeToString(m.Sum(nil))
}

func blindID(key HMACKey, planID ident.SHA256, taskID string) string {
	return "b-" + mac(key, "g3-blind/1", string(planID), taskID)[:24]
}

func planID(p JudgePlan) ident.SHA256 {
	p.JudgePlanID = ""
	b, _ := json.Marshal(p)
	return ident.HashBytes(append([]byte("g3-judge-plan/1\n"), b...))
}

func goldSHA(g suite.Gold) ident.SHA256 {
	b, _ := json.Marshal(g)
	return ident.HashBytes(b)
}

func packetSHA(p BlindPacket) ident.SHA256 {
	b, _ := json.Marshal(p)
	return ident.HashBytes(b)
}

func nonNil(s []string) []string {
	return append([]string{}, s...)
}

func drift(where string) error { return ident.Fail(ident.CodeIdentityDrift, where) }

// BuildPlan builds the judge plan and the blind packets, ordered by the keyed blind id. A
// mismatch between question, gold, selected answer and answer plan is an error; accepted
// answers only are packaged, the other tasks stay in the answer plan.
func BuildPlan(g GoldLookup, qs []question.Question, sel map[string]answer.SelectedAnswer, ap answer.AnswerPlan, id JudgeIdentity, key HMACKey) (JudgePlan, []BlindPacket, error) {
	if ap.Suite.Split == "eval" { // the eval judge has its own scope; its cap is sealed from the scheduled tasks
		return buildPlan(EvalScope, len(ap.Tasks), g, qs, sel, ap, id, key)
	}
	return buildPlan(BudgetScope, 0, g, qs, sel, ap, id, key)
}

// BuildReferencePlan is BuildPlan for a reference judge (the Sonnet secondary reference): the
// same blind packets, its own judge identity, scope, stage, calls cap and results. A reference
// is never a fallback for the primary judge and never an owner label.
func BuildReferencePlan(g GoldLookup, qs []question.Question, sel map[string]answer.SelectedAnswer, ap answer.AnswerPlan, id JudgeIdentity, key HMACKey) (JudgePlan, []BlindPacket, error) {
	if ap.Suite.Split == "eval" {
		return JudgePlan{}, nil, ident.Fail(ident.CodeUsage, "a reference judge plan is not part of eval")
	}
	return buildPlan(ReferenceScope, 0, g, qs, sel, ap, id, key)
}

func buildPlan(scope string, scheduled int, g GoldLookup, qs []question.Question, sel map[string]answer.SelectedAnswer, ap answer.AnswerPlan, id JudgeIdentity, key HMACKey) (JudgePlan, []BlindPacket, error) {
	if len(key) < 32 {
		return JudgePlan{}, nil, ident.Fail(ident.CodeUsage, "blind key too short")
	}
	if err := ap.CheckSchedule(); err != nil {
		return JudgePlan{}, nil, err
	}
	query := map[question.OpaqueID]string{}
	for _, q := range qs {
		query[q.ID] = q.Query
	}
	tasks := map[string]answer.PlanTask{}
	for _, t := range ap.Tasks {
		tasks[t.TaskID] = t
	}
	ids := make([]string, 0, len(sel))
	for k := range sel {
		ids = append(ids, k)
	}
	sort.Strings(ids)
	jid := id.ID()
	plan := JudgePlan{AnswerPlanID: ap.PlanID, Judge: id, BudgetScope: scope, SeedCommitment: key.Commitment(), Scheduled: scheduled}
	type item struct {
		link   PacketLink
		packet BlindPacket
	}
	var items []item
	seenKey := map[string]bool{}
	for _, tid := range ids {
		s := sel[tid]
		t, ok := tasks[tid]
		if !ok || s.TaskID != tid || s.Output.AnswerSHA() != s.AnswerSHA {
			return JudgePlan{}, nil, drift("selected answer " + tid)
		}
		q, ok := query[t.Question]
		if !ok {
			return JudgePlan{}, nil, drift("question of " + tid)
		}
		gold, ok := g.Gold(t.Question)
		if !ok || gold.ID != t.Question {
			return JudgePlan{}, nil, drift("gold of " + tid)
		}
		cat, ok := g.Category(t.Question)
		if !ok {
			return JudgePlan{}, nil, drift("category of " + tid)
		}
		rubric, err := RubricFor(cat, gold.Answerability)
		if err != nil {
			return JudgePlan{}, nil, err
		}
		pk := BlindPacket{BlindID: blindID(key, ap.PlanID, tid), Query: q, Required: nonNil(gold.Required), Prohibited: nonNil(gold.Prohibited),
			Answerability: gold.Answerability, Rubric: rubric, Answer: s.Output.Answer, Abstained: s.Output.Abstained}
		att, err := ident.HashArray("g3-attempt/1", tid, s.AttemptID, string(s.OutputSHA))
		if err != nil {
			return JudgePlan{}, nil, err
		}
		jk := JudgeTaskKey(ap.PlanID, tid, jid, s.AnswerSHA)
		if seenKey[jk] {
			return JudgePlan{}, nil, ident.Fail(ident.CodeDuplicateID, "judge task")
		}
		seenKey[jk] = true
		items = append(items, item{PacketLink{BlindID: pk.BlindID, TaskID: tid, Cell: answer.CellName(t.Cell), AnswerPlanID: ap.PlanID, AnswerSHA: s.AnswerSHA,
			AttemptSHA: att, GoldSHA: goldSHA(gold), PacketSHA: packetSHA(pk)}, pk})
		plan.JudgeTaskIDs = append(plan.JudgeTaskIDs, jk)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].packet.BlindID < items[j].packet.BlindID })
	sort.Strings(plan.JudgeTaskIDs)
	var packets []BlindPacket
	for _, it := range items {
		plan.Links = append(plan.Links, it.link)
		packets = append(packets, it.packet)
	}
	plan.JudgePlanID = planID(plan)
	return plan, packets, nil
}

// ---- O2 ----

type counter map[string]int

func sampleID(m O2SampleManifest) ident.SHA256 {
	m.SampleID = ""
	b, _ := json.Marshal(m)
	return ident.HashBytes(append([]byte("g3-o2-sample/1\n"), b...))
}

// SelectO2 seals the O2 sample into the plan, once. The choice is metadata-only (cell,
// category, answerability, abstained, and for policy v2 the structural Empty), never a verdict,
// winner, cost or gold content. Version 0/1 is the legacy greedy policy; version 2 gives every
// listed cell its quota. Fewer packets than requested are recorded, never padded.
func SelectO2(p JudgePlan, meta map[string]StratumMeta, pol O2Policy, key HMACKey) (JudgePlan, error) {
	switch pol.Version {
	case 0, 1:
		if pol.Cells != nil || pol.PerCell != 0 || pol.Core != 0 {
			return JudgePlan{}, ident.Fail(ident.CodeUsage, "o2 policy v1 takes no cell quota")
		}
		return selectO2V1(p, meta, pol, key)
	case 2:
		return selectO2V2(p, meta, pol, key)
	}
	return JudgePlan{}, ident.Fail(ident.CodeUsage, "o2 policy version")
}

func selectO2V1(p JudgePlan, meta map[string]StratumMeta, pol O2Policy, key HMACKey) (JudgePlan, error) {
	if pol.N < 1 || p.O2.SampleID != "" || len(p.O2.Selected) > 0 {
		return JudgePlan{}, ident.Fail(ident.CodeUsage, "o2 policy or sealed sample")
	}
	if key.Commitment() != p.SeedCommitment {
		return JudgePlan{}, drift("blind key")
	}
	type cand struct {
		link  PacketLink
		m     StratumMeta
		score string
	}
	var cs []cand
	for _, l := range p.Links {
		m, ok := meta[l.BlindID]
		if !ok {
			return JudgePlan{}, drift("o2 metadata of " + l.BlindID)
		}
		cs = append(cs, cand{l, m, mac(key, "g3-o2/1", l.BlindID)})
	}
	dims := func(m StratumMeta) [4]string {
		return [4]string{"cell:" + m.Cell, "cat:" + m.Category, "ans:" + m.Answerability, "abs:" + strconv.FormatBool(m.Abstained)}
	}
	count := counter{}
	var picked []SampleEntry
	for len(picked) < pol.N && len(cs) > 0 {
		best, bestCost := -1, 0
		for i, c := range cs {
			cost := 0
			for _, d := range dims(c.m) {
				cost += count[d]
			}
			if best < 0 || cost < bestCost || (cost == bestCost && c.score < cs[best].score) {
				best, bestCost = i, cost
			}
		}
		c := cs[best]
		for _, d := range dims(c.m) {
			count[d]++
		}
		picked = append(picked, SampleEntry{BlindID: c.link.BlindID, AnswerTaskID: c.link.TaskID, AnswerSHA: c.link.AnswerSHA})
		cs = append(cs[:best], cs[best+1:]...)
	}
	sort.Slice(picked, func(i, j int) bool { return picked[i].BlindID < picked[j].BlindID })
	pol256, _ := ident.HashArray("g3-o2-policy/1", "greedy-least-represented", strconv.Itoa(pol.N))
	m := O2SampleManifest{AnswerPlanID: p.AnswerPlanID, PolicySHA: pol256, SeedCommitment: p.SeedCommitment, Requested: pol.N, Available: len(p.Links), Selected: picked}
	m.SampleID = sampleID(m)
	p.O2 = m
	p.JudgePlanID = planID(p)
	return p, nil
}

// ---- O2 policy v2: per-cell quotas ----

const (
	o2MaxCells   = 16
	o2MaxPerCell = 1000
)

func knownCell(name string) bool {
	for _, c := range store.CalCells() {
		if answer.CellName(c) == name {
			return true
		}
	}
	return false
}

func substantive(m StratumMeta) bool { return !m.Abstained && !m.Empty }

type o2Cand struct {
	link  PacketLink
	m     StratumMeta
	score string
}

// o2Pick takes the best of the candidates by (local cost, global cost, keyed tie order) and
// counts its strata. local counts the picks of its cell, global all picks.
func o2Pick(cs []o2Cand, local, global counter, withAbs bool) int {
	dims := func(m StratumMeta) []string {
		d := []string{"cat:" + m.Category, "ans:" + m.Answerability}
		if withAbs {
			d = append(d, "abs:"+strconv.FormatBool(m.Abstained))
		}
		return d
	}
	best, bl, bg := -1, 0, 0
	for i, c := range cs {
		l, g := 0, 0
		for _, d := range dims(c.m) {
			l += local[d]
			g += global[d]
		}
		if best < 0 || l < bl || (l == bl && (g < bg || (g == bg && c.score < cs[best].score))) {
			best, bl, bg = i, l, g
		}
	}
	return best
}

func selectO2V2(p JudgePlan, meta map[string]StratumMeta, pol O2Policy, key HMACKey) (JudgePlan, error) {
	if p.O2.SampleID != "" || len(p.O2.Selected) > 0 {
		return JudgePlan{}, ident.Fail(ident.CodeUsage, "sealed sample")
	}
	if len(pol.Cells) < 1 || len(pol.Cells) > o2MaxCells || pol.PerCell < 1 || pol.PerCell > o2MaxPerCell || pol.Core < 0 || pol.Core > pol.PerCell {
		return JudgePlan{}, ident.Fail(ident.CodeUsage, "o2 policy v2 parameters")
	}
	cells := append([]string(nil), pol.Cells...)
	sort.Strings(cells)
	for i, c := range cells {
		if !knownCell(c) || (i > 0 && cells[i-1] == c) {
			return JudgePlan{}, ident.Fail(ident.CodeUsage, "o2 policy v2 cells")
		}
	}
	requested := pol.PerCell * len(cells)
	if pol.N != 0 && pol.N != requested {
		return JudgePlan{}, ident.Fail(ident.CodeUsage, "o2 policy v2 N")
	}
	if key.Commitment() != p.SeedCommitment {
		return JudgePlan{}, drift("blind key")
	}
	byCell := map[string][]o2Cand{}
	for _, l := range p.Links {
		m, ok := meta[l.BlindID]
		if !ok || m.Cell != l.Cell {
			return JudgePlan{}, drift("o2 metadata of " + l.BlindID)
		}
		byCell[l.Cell] = append(byCell[l.Cell], o2Cand{l, m, mac(key, "g3-o2/2", l.BlindID)})
	}
	global := counter{}
	var picked []SampleEntry
	var quotas []O2CellQuota
	for _, cell := range cells {
		pool := byCell[cell]
		q := O2CellQuota{Cell: cell, Requested: pol.PerCell, CoreRequested: pol.Core, Eligible: len(pool)}
		var core []o2Cand
		for _, c := range pool {
			if substantive(c.m) {
				core = append(core, c)
			}
		}
		q.EligibleCore = len(core)
		local := counter{}
		take := func(c o2Cand) {
			for _, d := range []string{"cat:" + c.m.Category, "ans:" + c.m.Answerability, "abs:" + strconv.FormatBool(c.m.Abstained)} {
				local[d]++
				global[d]++
			}
			picked = append(picked, SampleEntry{BlindID: c.link.BlindID, AnswerTaskID: c.link.TaskID, AnswerSHA: c.link.AnswerSHA})
			q.Selected++
			if substantive(c.m) {
				q.SelectedCore++
			}
		}
		used := map[string]bool{}
		for q.Selected < pol.Core && len(core) > 0 { // stage A: the core, from non-abstained non-empty answers
			i := o2Pick(core, local, global, false)
			c := core[i]
			core = append(core[:i], core[i+1:]...)
			used[c.link.BlindID] = true
			take(c)
		}
		var rest []o2Cand
		for _, c := range pool {
			if !used[c.link.BlindID] {
				rest = append(rest, c)
			}
		}
		for q.Selected < pol.PerCell && len(rest) > 0 { // stage B: spread and fill from everything left in the cell
			i := o2Pick(rest, local, global, true)
			c := rest[i]
			rest = append(rest[:i], rest[i+1:]...)
			take(c)
		}
		q.Shortage = pol.PerCell - q.Selected
		quotas = append(quotas, q)
	}
	sort.Slice(picked, func(i, j int) bool { return picked[i].BlindID < picked[j].BlindID })
	sha, err := ident.HashArray("g3-o2-policy/2", "cell-quota-spread", strings.Join(cells, ","), strconv.Itoa(pol.PerCell), strconv.Itoa(pol.Core),
		"core=abstained:false+trim(answer)!=empty;unique=task", "dims=cat,ans,abs", "order=local,global,hmac:g3-o2/2")
	if err != nil {
		return JudgePlan{}, err
	}
	m := O2SampleManifest{AnswerPlanID: p.AnswerPlanID, PolicySHA: sha, SeedCommitment: p.SeedCommitment, Requested: requested, Available: len(p.Links), Selected: picked,
		PolicyVersion: 2, PerCell: pol.PerCell, CoreTarget: pol.Core * len(cells), Cells: quotas}
	m.SampleID = sampleID(m)
	p.O2 = m
	p.JudgePlanID = planID(p)
	return p, nil
}

// BuildO2 expands the sealed sample into O2 packets with the fixed gold support of the
// question. Every entry is re-checked against its link, packet and gold; support never comes
// from citations.
func BuildO2(p JudgePlan, g GoldLookup, packets []BlindPacket) ([]O2Packet, error) {
	if p.O2.SampleID == "" || sampleID(p.O2) != p.O2.SampleID || p.O2.AnswerPlanID != p.AnswerPlanID {
		return nil, drift("o2 sample")
	}
	links := map[string]PacketLink{}
	for _, l := range p.Links {
		links[l.BlindID] = l
	}
	byBlind := map[string]BlindPacket{}
	for _, pk := range packets {
		byBlind[pk.BlindID] = pk
	}
	var out []O2Packet
	for _, e := range p.O2.Selected {
		l, ok := links[e.BlindID]
		pk, ok2 := byBlind[e.BlindID]
		if !ok || !ok2 || l.TaskID != e.AnswerTaskID || l.AnswerSHA != e.AnswerSHA || packetSHA(pk) != l.PacketSHA {
			return nil, drift("o2 entry " + e.BlindID)
		}
		qid := question.OpaqueID(l.TaskID[strings.LastIndex(l.TaskID, "/")+1:])
		gold, ok := g.Gold(qid)
		if !ok || goldSHA(gold) != l.GoldSHA {
			return nil, drift("o2 gold " + e.BlindID)
		}
		sup, err := g.SupportText(qid)
		if err != nil {
			return nil, err
		}
		out = append(out, O2Packet{BlindPacket: pk, SupportText: nonNil(sup)})
	}
	return out, nil
}

// ---- API judge ----

// RetryWhitelist is the frozen list of error codes a judge call may be retried on.
func RetryWhitelist() []string { return append([]string(nil), retryCodes...) }

// WithPricing returns the plan with the pricing binding stored beside the identity.
func (p JudgePlan) WithPricing(b JudgePricingBinding) JudgePlan {
	p.Pricing = &b
	p.JudgePlanID = planID(p)
	return p
}
