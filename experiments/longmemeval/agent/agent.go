// Package agent runs the LME agent cells on the shared Arm executor: agent-drill (beliefs
// first, evidence on request) and agent-raw (the same loop with raw search only). The model
// answers each turn with one flat JSON action; the final is the plain G3 answer envelope.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armdb"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	lme "github.com/YegorMy/minerva/experiments/longmemeval"
	"github.com/YegorMy/minerva/experiments/longmemeval/static"
	"github.com/YegorMy/minerva/runner"
)

// Cells.
const (
	Drill = "lme-agent-drill"
	Raw   = "lme-agent-raw"
)

// Caps are the loop limits, equal for both cells.
type Caps struct {
	Decisions   int // model decisions including the final
	ResultBytes int // delivered bytes per tool result
	TotalBytes  int // delivered bytes per case
}

// Schema is the flat action schema; every field is required so providers accept it.
const Schema = `{"type":"object","additionalProperties":false,"required":["action","query","handle","answer","abstained","citations"],` +
	`"properties":{"action":{"type":"string","enum":["recall","evidence","search_evidence","final"]},"query":{"type":"string","maxLength":2048},` +
	`"handle":{"type":"string","maxLength":16},"answer":{"type":"string","maxLength":4096},"abstained":{"type":"boolean"},` +
	`"citations":{"type":"array","maxItems":32,"items":{"type":"string","minLength":1,"maxLength":16}}}}`

const instructions = `You answer one question about a person's chat history using only the actions below.
Reply every turn with ONE JSON object with all six fields: action, query, handle, answer, abstained, citations. Fields an action does not use are "", false or [].
Actions:
%s- final: answer, abstained, citations. Ends the task.
Tool results list items as "[hN] text". Cite only handles you were shown; never invent one.
The question date is given; interpret relative times against it and each source's own date.
If the history does not contain the answer, abstain: abstained true, answer "", citations [].
A non-abstaining final needs at least one citation. You have at most %d decisions including the final.`

const (
	drillActions = "- recall: query. Searches remembered facts (beliefs). Items are summaries; use evidence to see their sources.\n" +
		"- evidence: handle of a belief. Shows the source quotes behind it.\n"
	searchAction = "- search_evidence: query. Searches the raw conversations and returns quotes.\n"
)

// Decide parses an accepted model payload into a tool request or the final answer.
func Decide(payload []byte) (arm.Decision, error) {
	var d struct {
		Action, Query, Handle, Answer string
		Abstained                     bool
		Citations                     []string
	}
	if err := json.Unmarshal(payload, &d); err != nil {
		return nil, err
	}
	tool := func(name, key, val string) (arm.Decision, error) {
		if val == "" {
			return nil, errors.New("agent: empty " + key)
		}
		args, _ := json.Marshal(map[string]string{key: val})
		return arm.ToolRequest{Name: name, Args: args}, nil
	}
	switch d.Action {
	case "recall", "search_evidence":
		return tool(d.Action, "query", d.Query)
	case "evidence":
		return tool(d.Action, "handle", d.Handle)
	case "final":
		out := answer.Output{Answer: d.Answer, Abstained: d.Abstained, Citations: append([]string{}, d.Citations...)}
		// Membership of the citations in the delivered handles is the executor's check; here
		// they count as "packed" so Validate checks only the envelope rules.
		var pc retrieve.PackedContext
		cited := make([]arm.Handle, len(out.Citations))
		for i, c := range out.Citations {
			pc.Included = append(pc.Included, retrieve.ContextID(c))
			cited[i] = arm.Handle(c)
		}
		if perr := answer.Validate(out, pc); perr != nil {
			return nil, perr
		}
		envelope, _ := json.Marshal(out)
		return arm.Final{Answer: envelope, Cited: cited}, nil
	}
	return nil, errors.New("agent: unknown action")
}

// ParseCitations reads the citations of the plain answer envelope.
func ParseCitations(envelope []byte) ([]arm.Handle, error) {
	out, perr := answer.ParseOutput(envelope)
	if perr != nil {
		return nil, perr
	}
	hs := make([]arm.Handle, len(out.Citations))
	for i, c := range out.Citations {
		hs[i] = arm.Handle(c)
	}
	return hs, nil
}

// Run seals every case as a scheduled parent, then runs them one by one through the shared
// executor and bridge and finalizes each outcome. The cases are the static LME cases: the
// same question, store binding and index identity. cfg.DB and cfg.Scope are the same for
// every case and on restart. The scheduled parents are returned even on an error.
func Run(ctx context.Context, cfg armdb.Config, cell string, caps Caps, cases []static.Case) ([]armdb.ParentSpec, error) {
	if (cell != Drill && cell != Raw) || caps.Decisions < 1 || caps.ResultBytes < 1 || caps.TotalBytes < caps.ResultBytes {
		return nil, errors.New("agent: bad cell or caps")
	}
	br, err := armdb.NewBridge(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Limits.MaxInputBytes <= answer.FramingBytes {
		return nil, errors.New("agent: input limit leaves no framing room")
	}
	actions, tools := searchAction, []arm.ToolSpec{{Name: "search_evidence", ArgsSchema: json.RawMessage(`{"type":"object"}`)}}
	// Matched bootstrap: both cells start with the retrieval of the question itself (drill:
	// recall, raw: raw search), under the same byte cap, counted in the total.
	bootstrap := &arm.ToolSpec{Name: "search_start", ArgsSchema: json.RawMessage(`{"type":"object"}`)}
	if cell == Drill {
		bootstrap.Name = "recall_start"
		actions = drillActions + searchAction
		tools = []arm.ToolSpec{{Name: "recall"}, {Name: "evidence"}, tools[0]}
		for i := range tools {
			tools[i].ArgsSchema = json.RawMessage(`{"type":"object"}`)
		}
	}
	text := lme.FramingText + "\n" + fmt.Sprintf(instructions, actions, caps.Decisions)
	policy, _ := json.Marshal(struct {
		Retrieval    retrieve.RetrievalPolicy
		Profile      runner.Profile
		Limits       runner.Limits
		Caps         Caps
		Instructions string
		Schema       string
	}{retrieve.DefaultH1(), cfg.Backend.Profile(), cfg.Limits, caps, text, Schema})
	spec := arm.ArmSpec{ID: arm.ArmID(cell), Version: "lme-agent/1", Kind: arm.KindAgent, Tools: tools, Bootstrap: bootstrap, PolicyConfig: policy,
		Limits: arm.Limits{MaxDecisions: caps.Decisions, MaxTechnicalRetriesPerDecision: 1, MaxToolResultBytes: caps.ResultBytes, MaxBootstrapBytes: caps.ResultBytes,
			MaxDeliveredBytes: caps.TotalBytes, MaxModelInputBytes: cfg.Limits.MaxInputBytes - answer.FramingBytes}}
	specJSON, _ := json.Marshal(spec)

	key := store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}
	if cell == Drill {
		key = store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtLuna}
	}
	parents := make([]armdb.ParentSpec, len(cases))
	seen := map[string]bool{}
	for i, c := range cases {
		q := c.Question
		a, b := slices.Clone(q.ContextIDs), slices.Clone(c.Binding.Scope.Conversations)
		slices.Sort(a)
		slices.Sort(b)
		if q.CaseID == "" || q.Question == "" || q.QuestionDate.Normal == "" || seen[q.CaseID] || !slices.Equal(a, b) || c.Index.Cell != key {
			return nil, errors.New("agent: case, source scope or cell mismatch")
		}
		seen[q.CaseID] = true
		parents[i] = armdb.ParentSpec{Task: arm.TaskKey{CaseID: q.CaseID, Cell: cell}, QID: q.CaseID}
	}
	if err = br.Init(); err != nil {
		return parents, err
	}
	if err = br.Seal(parents); err != nil {
		return parents, err
	}
	for i, c := range cases {
		a := &arm.AgentArm{ArmSpec: spec, Instructions: text, Schema: []byte(Schema), Decide: Decide}
		ex := arm.NewExecutor(arm.ExecConfig{Journal: br.Journal(), Admission: br.Admission(), Model: br.Model(), Tools: newTools(c),
			ProfileID: cfg.ProfileID, SpecDigest: string(ident.HashBytes(specJSON)), ParseCitations: ParseCitations})
		out, err := ex.Run(ctx, a, parents[i].Task, arm.CaseInput{CaseID: c.Question.CaseID, StorePin: string(c.Index.ID()), Question: c.Question.Question, QueryNow: c.Question.QuestionDate.Normal})
		if err != nil {
			return parents, err
		}
		if out.Code == arm.OutcomeDrift { // a changed configuration must not replace an earlier final
			return parents, arm.ErrDrift
		}
		if err = br.FinalizeParent(parents[i].Task, out); err != nil {
			return parents, err
		}
	}
	return parents, nil
}
