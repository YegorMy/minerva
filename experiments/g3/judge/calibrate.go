package judge

import (
	"context"
	"sort"
	"strings"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/runner"
)

// Gate parameters (decisions): at least 20 decisive owner labels, at least 90% agreement.
const (
	GateMinDecisive = 20
	GateAgreeNum    = 9
	GateAgreeDen    = 10
)

// OwnerLabel is a human label (yes|no|uncertain); SonnetLabel is the separate LLM-assisted
// reference. They are never merged.
type OwnerLabel struct {
	BlindID string `json:"blind_id"`
	Label   string `json:"label"`
}

type SonnetLabel struct {
	BlindID string `json:"blind_id"`
	Label   string `json:"label"`
}

// SyntheticResult records the pre-written critical cases. A fake judge proves the plumbing
// only; SemanticClaim is always false.
type SyntheticResult struct {
	Run           bool     `json:"run"`
	Total         int      `json:"total"`
	Passed        int      `json:"passed"`
	Failures      []string `json:"failures,omitempty"`
	SemanticClaim bool     `json:"semantic_claim"`
	// Binding of a result produced on a real judge: the judge it was produced by and the case
	// set it ran. Calibrate refuses a result bound to another judge or case set, and an API
	// judge's calibration accepts no unbound result.
	JudgeID  ident.SHA256 `json:"judge_id,omitempty"`
	CasesSHA ident.SHA256 `json:"cases_sha256,omitempty"`
}

// RubricDefect is the disposition of one repeatable rubric error: closed or open.
type RubricDefect struct {
	ID          string `json:"id"`
	Description string `json:"description,omitempty"`
	Status      string `json:"status"`
}

// Counts is the confusion of one slice.
type Counts struct {
	Decisive  int `json:"decisive"`
	Agree     int `json:"agree"`
	FP        int `json:"fp"`
	FN        int `json:"fn"`
	Unparsed  int `json:"unparsed"`
	Uncertain int `json:"uncertain"`
	Missing   int `json:"missing"`
}

// GateResult says whether the human gate passed and why not.
type GateResult struct {
	Passed  bool     `json:"passed"`
	Reasons []string `json:"reasons,omitempty"`
}

// Calibration is the owner-gated calibration of one final judge over the sealed O2 sample.
type Calibration struct {
	FinalJudge        ident.SHA256      `json:"final_judge"`
	SampleID          ident.SHA256      `json:"sample_id"`
	Status            string            `json:"status"` // calibrated | exploratory
	OwnerDecisive     int               `json:"owner_decisive"`
	OwnerAgree        int               `json:"owner_agree"`
	FP                int               `json:"fp"`
	FN                int               `json:"fn"`
	Unparsed          int               `json:"unparsed"`
	Uncertain         int               `json:"uncertain"`
	Missing           int               `json:"missing"`
	Duplicates        []string          `json:"duplicates"`
	OutOfSample       []string          `json:"out_of_sample"`
	MissingSelected   []string          `json:"missing_selected"`
	Stale             []string          `json:"stale"`
	SonnetDecisive    int               `json:"sonnet_decisive"`
	SonnetAgree       int               `json:"sonnet_agree"`
	BySlice           map[string]Counts `json:"by_slice"`
	Gate              GateResult        `json:"gate"`
	RubricDisposition []RubricDefect    `json:"rubric_disposition"`
	// FPCoverage is set for a policy v2 sample only: how far the sample tested false positives on
	// non-abstained, non-empty answers. nil (and absent from the JSON) for the legacy policy.
	FPCoverage *FPCoverage `json:"fp_coverage,omitempty"`
}

// FPCoverage reports false-positive coverage separately from the gate. Tested is true only when
// at least one substantive entry has an owner "no" and a current judge verdict yes|no.
type FPCoverage struct {
	Substantive int    `json:"substantive"` // sealed entries that are non-abstained and non-empty
	Decisive    int    `json:"decisive"`    // valid yes/no owner labels on those
	HumanNo     int    `json:"human_no"`    // valid owner "no" labels on those
	FP          int    `json:"fp"`          // judge yes where the owner said no, over the usable pairs
	Tested      bool   `json:"tested"`
	Note        string `json:"note"` // "FP on substantive errors not tested" when !Tested; never "FP rate 0"
}

// CalibrationInput gathers everything Calibrate needs. Meta supplies the metadata-only slices.
type CalibrationInput struct {
	Plan      JudgePlan
	Sample    O2SampleManifest
	Outcomes  []Outcome
	Owner     []OwnerLabel
	Sonnet    []SonnetLabel
	Meta      map[string]StratumMeta
	Synthetic SyntheticResult
	Defects   []RubricDefect
}

func normLabel(s string) (string, bool) {
	l := asciiLower(strings.TrimFunc(s, asciiSpace))
	return l, l == "yes" || l == "no" || l == "uncertain"
}

// labelSet drops every copy of a duplicated id and every id outside the sample.
func labelSet(ids []string, labels []string, inSample map[string]bool) (ok map[string]string, dup, out []string, err error) {
	count := map[string]int{}
	for _, id := range ids {
		count[id]++
	}
	ok = map[string]string{}
	for i, id := range ids {
		l, valid := normLabel(labels[i])
		switch {
		case !valid:
			return nil, nil, nil, ident.Fail(ident.CodeUsage, "label value")
		case !inSample[id]:
			if count[id] == 1 || !contains(out, id) {
				out = append(out, id)
			}
		case count[id] > 1:
			if !contains(dup, id) {
				dup = append(dup, id)
			}
		default:
			ok[id] = l
		}
	}
	sort.Strings(dup)
	sort.Strings(out)
	return ok, dup, out, nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// Calibrate scores the final judge against the owner's labels over the sealed sample. Only
// owner labels decide the gate; Sonnet labels are counted on their own and never satisfy it.
// Duplicate, out-of-sample and invalid labels cannot reach the minimum; unparsed, failed,
// unknown, unrun and stale judge outcomes stay in the denominator as non-agreement.
func Calibrate(in CalibrationInput) (Calibration, error) {
	p := in.Plan
	if p.O2.SampleID == "" || sampleID(p.O2) != p.O2.SampleID || sampleID(in.Sample) != in.Sample.SampleID || in.Sample.SampleID != p.O2.SampleID || in.Sample.AnswerPlanID != p.AnswerPlanID {
		return Calibration{}, drift("o2 sample")
	}
	jid := p.Judge.ID()
	if err := checkSyntheticBinding(p, jid, in.Synthetic); err != nil {
		return Calibration{}, err
	}
	byTask := map[string]Outcome{}
	for _, o := range in.Outcomes {
		if o.JudgeID != jid {
			return Calibration{}, drift("outcome of another judge")
		}
		if _, dup := byTask[o.TaskID]; dup {
			return Calibration{}, ident.Fail(ident.CodeDuplicateID, "outcome")
		}
		byTask[o.TaskID] = o
	}
	inSample := map[string]SampleEntry{}
	member := map[string]bool{}
	for _, e := range in.Sample.Selected {
		if _, ok := in.Meta[e.BlindID]; !ok && in.Sample.PolicyVersion == 2 { // v2 reads the structural metadata of every entry
			return Calibration{}, drift("o2 metadata of " + e.BlindID)
		}
		inSample[e.BlindID] = e
		member[e.BlindID] = true
	}
	split := func(n int, id func(int) string, lab func(int) string) ([]string, []string) {
		var ids, ls []string
		for i := 0; i < n; i++ {
			ids, ls = append(ids, id(i)), append(ls, lab(i))
		}
		return ids, ls
	}
	oi, ol := split(len(in.Owner), func(i int) string { return in.Owner[i].BlindID }, func(i int) string { return in.Owner[i].Label })
	owner, dup, outside, err := labelSet(oi, ol, member)
	if err != nil {
		return Calibration{}, err
	}
	si, sl := split(len(in.Sonnet), func(i int) string { return in.Sonnet[i].BlindID }, func(i int) string { return in.Sonnet[i].Label })
	sonnet, _, _, err := labelSet(si, sl, member)
	if err != nil {
		return Calibration{}, err
	}
	for _, d := range in.Defects {
		if d.ID == "" || (d.Status != "open" && d.Status != "closed") {
			return Calibration{}, ident.Fail(ident.CodeUsage, "rubric disposition")
		}
	}
	c := Calibration{FinalJudge: jid, SampleID: p.O2.SampleID, Duplicates: nonNilS(dup), OutOfSample: nonNilS(outside), MissingSelected: []string{}, Stale: []string{},
		BySlice: map[string]Counts{}, RubricDisposition: append([]RubricDefect{}, in.Defects...)}
	bump := func(m StratumMeta, f func(*Counts)) {
		for _, k := range []string{"cell:" + m.Cell, "category:" + m.Category, "answerability:" + m.Answerability, "abstained:" + boolStr(m.Abstained)} {
			s := c.BySlice[k]
			f(&s)
			c.BySlice[k] = s
		}
	}
	// judge verdict of a selected entry: yes|no, or "" when there is none that can be used
	verdict := func(e SampleEntry) (string, bool) {
		o, ok := byTask[e.AnswerTaskID]
		if !ok {
			return "", false
		}
		if o.AnswerSHA != e.AnswerSHA {
			c.Stale = append(c.Stale, e.BlindID)
			return "", false
		}
		if o.State == StateYes || o.State == StateNo {
			return string(o.State), true
		}
		return "", true // present but unresolved: unparsed, failed, unknown, unrun, budget
	}
	var fp *FPCoverage
	usable := 0
	if in.Sample.PolicyVersion == 2 {
		fp = &FPCoverage{}
	}
	for _, e := range in.Sample.Selected {
		m := in.Meta[e.BlindID]
		subst := fp != nil && substantive(m)
		if subst {
			fp.Substantive++
		}
		v, present := verdict(e)
		if s, ok := sonnet[e.BlindID]; ok && s != "uncertain" {
			c.SonnetDecisive++
			if v == s {
				c.SonnetAgree++
			}
		}
		l, ok := owner[e.BlindID]
		if !ok {
			c.MissingSelected = append(c.MissingSelected, e.BlindID)
			continue
		}
		if l == "uncertain" {
			c.Uncertain++
			bump(m, func(s *Counts) { s.Uncertain++ })
			continue
		}
		c.OwnerDecisive++
		bump(m, func(s *Counts) { s.Decisive++ })
		if subst {
			fp.Decisive++
			if l == "no" {
				fp.HumanNo++
				if v == "yes" || v == "no" { // a current judge verdict: the false-positive check really happened
					usable++
					if v == "yes" {
						fp.FP++
					}
				}
			}
		}
		switch {
		case v == l:
			c.OwnerAgree++
			bump(m, func(s *Counts) { s.Agree++ })
		case v == "yes":
			c.FP++
			bump(m, func(s *Counts) { s.FP++ })
		case v == "no":
			c.FN++
			bump(m, func(s *Counts) { s.FN++ })
		case present:
			c.Unparsed++
			bump(m, func(s *Counts) { s.Unparsed++ })
		default:
			c.Missing++
			bump(m, func(s *Counts) { s.Missing++ })
		}
	}
	if fp != nil {
		fp.Tested = usable > 0
		if !fp.Tested {
			fp.Note = "FP on substantive errors not tested"
		}
		c.FPCoverage = fp
	}
	sort.Strings(c.MissingSelected)
	sort.Strings(c.Stale)
	var why []string
	switch {
	case c.OwnerDecisive == 0 && len(owner) == 0:
		why = append(why, "no human labels: Sonnet labels never satisfy the gate")
	case c.OwnerDecisive < GateMinDecisive:
		why = append(why, "fewer than 20 decisive human labels")
	case c.OwnerAgree*GateAgreeDen < c.OwnerDecisive*GateAgreeNum:
		why = append(why, "agreement with decisive human labels is below 90%")
	}
	if !in.Synthetic.Run || in.Synthetic.Total == 0 || in.Synthetic.Passed != in.Synthetic.Total || len(in.Synthetic.Failures) > 0 {
		why = append(why, "synthetic critical cases did not all pass")
	}
	for _, d := range in.Defects {
		if d.Status == "open" {
			why = append(why, "rubric defect open: "+d.ID)
		}
	}
	c.Gate = GateResult{Passed: len(why) == 0, Reasons: why}
	c.Status = "exploratory"
	if c.Gate.Passed {
		c.Status = "calibrated"
	}
	return c, nil
}

func nonNilS(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// RunSynthetic sends the pre-written critical cases through the real renderer, the given
// generator and the real parser. It proves the plumbing, not the semantic validity of the
// rubric: that is what calibration against the owner is for.
func RunSynthetic(ctx context.Context, b runner.Backend) (SyntheticResult, error) {
	if b.Profile().Kind == "anthropic" {
		// this path has no admission: an API call must reserve its hard reserve first
		return SyntheticResult{}, ident.Fail(ident.CodeBudget, "synthetic cases on an API judge need metered admission")
	}
	cases, err := SyntheticCases()
	if err != nil {
		return SyntheticResult{}, err
	}
	res := SyntheticResult{Run: true, Total: len(cases), Failures: []string{}}
	for _, c := range cases {
		input, err := RenderInput(c.Packet)
		if err != nil {
			return res, err
		}
		cctx, cancel := context.WithTimeout(ctx, CallTimeout)
		r, rerr := runner.Run(cctx, b, requestFor("synthetic/"+c.Name, input))
		cancel()
		r.AttemptID = c.Name
		ok := false
		if rerr == nil && r.Status == runner.StatusOK {
			if v, _, perr := Parse(r.Payload); perr == nil && v == c.Expected {
				ok = true
			}
		}
		if ok {
			res.Passed++
		} else {
			res.Failures = append(res.Failures, c.Name)
		}
	}
	return res, nil
}

// checkSyntheticBinding refuses a synthetic result produced by another judge or on another case
// set, and an unbound result for an API judge (a result that never ran has nothing to bind).
func checkSyntheticBinding(p JudgePlan, jid ident.SHA256, s SyntheticResult) error {
	if s.JudgeID != "" && s.JudgeID != jid {
		return drift("synthetic result of another judge")
	}
	if s.CasesSHA != "" {
		cases, err := SyntheticCases()
		if err != nil {
			return err
		}
		if s.CasesSHA != SyntheticCasesSHA() || s.Total != len(cases) {
			return drift("synthetic result of another case set")
		}
	}
	if p.Pricing != nil && s.Run && (s.JudgeID == "" || s.CasesSHA == "") {
		return drift("synthetic result of an API judge must be bound to its judge id and case set")
	}
	return nil
}
