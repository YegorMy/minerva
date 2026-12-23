package static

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
	"github.com/YegorMy/minerva/experiments/g3/answer/armadapter"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	lme "github.com/YegorMy/minerva/experiments/longmemeval"
	"github.com/YegorMy/minerva/runner"
)

const (
	Raw    = "lme-static-raw"
	Hybrid = "lme-static-c20-evraw"
)

// Case contains only answering inputs. Both cells open the same per-case store;
// Binding/Index describe the indexes needed by this cell (raw has no extraction pin).
type Case struct {
	Question lme.QuestionRow
	Binding  store.StoreBinding
	Index    store.StoreIndexIdentity
}

// Policy is raw or the c20_evraw recipe. The context cap is explicit: live selection of
// the cap and hybrid recipe belongs to the owner, not to this fake-tested adapter.
func Policy(cell string, capBytes int) (retrieve.RetrievalPolicy, store.CellKey, error) {
	p := retrieve.DefaultH1()
	p.ContextCapBytes = capBytes
	if capBytes < 12 || capBytes > answer.MaxInputBytes {
		return p, store.CellKey{}, errors.New("LME: invalid context cap")
	}
	switch cell {
	case Raw:
		p.PackOrder = []string{"raw"}
		return p, store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}, nil
	case Hybrid:
		p.EvidenceRefs, p.EvidenceMaxItems, p.EvidenceBytes = 20, 40, 65536
		p.PackOrder = []string{"evidence", "raw"}
		return p, store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtLuna}, nil
	}
	return p, store.CellKey{}, errors.New("LME: unknown static cell")
}

// RunCell seals all scheduled parents before running them sequentially. cfg.DB and
// cfg.Scope are the SAME run.db and cell scope for every case, including on restart.
// The caller first EnsureRun's that scope with the whole-cell caps and holds its Lease.
// cfg.Limits and ReserveBound are the existing bridge's request/output and money bounds.
// The returned parent list is the denominator, even if execution stops with an error.
func RunCell(ctx context.Context, cfg armdb.Config, cell string, capBytes int, cases []Case) ([]armdb.ParentSpec, error) {
	p, key, err := Policy(cell, capBytes)
	if err != nil {
		return nil, err
	}
	br, err := armdb.NewBridge(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Limits.MaxInputBytes <= answer.FramingBytes {
		return nil, errors.New("LME: input limit leaves no framing room")
	}
	parents := make([]armdb.ParentSpec, len(cases))
	seen := map[string]bool{}
	for i, c := range cases {
		q := c.Question
		a, b := slices.Clone(q.ContextIDs), slices.Clone(c.Binding.Scope.Conversations)
		slices.Sort(a)
		slices.Sort(b)
		if q.CaseID == "" || q.Question == "" || q.QuestionDate.Normal == "" || seen[q.CaseID] || !slices.Equal(a, b) || c.Index.Cell != key {
			return nil, errors.New("LME: case, source scope or cell mismatch")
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
	policy, _ := json.Marshal(struct {
		Retrieval    retrieve.RetrievalPolicy
		Profile      runner.Profile
		Limits       runner.Limits
		Instructions string
		Schema       string
	}{p, cfg.Backend.Profile(), cfg.Limits, lme.FramingText + "\n" + answer.Instructions(), string(answer.SchemaBytes())})
	// The six wrapper bytes are journal transport, stripped before the model sees JSON.
	maxPack := capBytes + len("[h1] \n")
	spec := arm.ArmSpec{ID: arm.ArmID(cell), Version: "lme-static/1", Kind: arm.KindStatic, PolicyConfig: policy,
		Bootstrap: &arm.ToolSpec{Name: "pack", ArgsSchema: json.RawMessage(`{"type":"object"}`)},
		Limits:    arm.Limits{MaxDecisions: 1, MaxTechnicalRetriesPerDecision: 1, MaxToolResultBytes: maxPack, MaxDeliveredBytes: maxPack, MaxBootstrapBytes: maxPack, MaxModelInputBytes: cfg.Limits.MaxInputBytes - answer.FramingBytes}}
	specJSON, _ := json.Marshal(spec)
	for i, c := range cases {
		a := &arm.StaticArm{ArmSpec: spec, Render: render, Parse: armadapter.Parse}
		ex := arm.NewExecutor(arm.ExecConfig{Journal: br.Journal(), Admission: br.Admission(), Model: br.Model(), Tools: packTool{c, p, key}, ProfileID: cfg.ProfileID, SpecDigest: string(ident.HashBytes(specJSON))})
		out, err := ex.Run(ctx, a, parents[i].Task, arm.CaseInput{CaseID: c.Question.CaseID, StorePin: string(c.Index.ID()), Question: c.Question.Question, QueryNow: c.Question.QuestionDate.Normal})
		if err != nil {
			return parents, err
		}
		// A changed configuration must not replace an earlier final.
		if out.Code == arm.OutcomeDrift {
			return parents, arm.ErrDrift
		}
		if err = br.FinalizeParent(parents[i].Task, out); err != nil {
			return parents, err
		}
	}
	return parents, nil
}

// render keeps the shared envelope and packed context, adding LME's explicit clock and
// source-time interpretation. The query used for retrieval remains the original question.
func render(packed []byte, in arm.CaseInput) (arm.ModelRequest, error) {
	req, err := armadapter.Render(packed, in)
	if err != nil {
		return req, err
	}
	var body map[string]json.RawMessage
	if err = json.Unmarshal([]byte(req.Input), &body); err != nil {
		return req, err
	}
	body["query_now"], _ = json.Marshal(in.QueryNow)
	input, err := json.Marshal(body)
	req.Input = string(input)
	req.Instructions = lme.FramingText + "\n" + req.Instructions
	return req, err
}

type packTool struct {
	c      Case
	policy retrieve.RetrievalPolicy
	key    store.CellKey
}

func (t packTool) Dispatch(ctx context.Context, call arm.ToolCall) (arm.ToolResult, error) {
	res := arm.ToolResult{Code: arm.ToolRouteFailed, StoreIdentity: string(t.c.Index.ID())}
	svc, err := store.Open(ctx, t.c.Binding)
	if err != nil {
		return res, err
	}
	defer svc.Close()
	candidates, err := retrieve.Retrieve(ctx, svc, t.policy, t.c.Binding, t.c.Index, t.key, question.Question{ID: question.OpaqueID(t.c.Question.CaseID), Query: t.c.Question.Question})
	if err != nil {
		return res, err
	}
	pc, err := retrieve.Pack(t.policy, candidates)
	if err != nil {
		return res, err
	}
	if len(pc.Included) == 0 {
		res.Code = arm.ToolNoHit
		if pc.Reason != retrieve.ReasonNoMatches {
			res.Code = arm.ToolOK // packing succeeded; the chosen budget delivered no items
		}
		return res, nil
	}
	// Static citations are validated by armadapter.Parse against the packed cNNN IDs.
	// The pack delivery itself uses a real first target, never a fabricated product ref.
	first, ok := pc.Map.Resolve(pc.Included[0])
	if !ok {
		return res, fmt.Errorf("LME: packed target missing")
	}
	res.Code = arm.ToolOK
	res.Items = []arm.ToolItem{{Target: arm.HandleTarget{Span: first.Span, Memory: first.Mem}, Text: string(pc.Payload)}}
	return res, nil
}
